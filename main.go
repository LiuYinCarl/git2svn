// git2svn — mirror every first-parent commit of a git branch into an SVN
// repository, one SVN revision per git commit.
//
// Approach (simple, per-commit, standard svn client tools):
//   for each git commit (oldest first):
//     1. generate the diff via `git diff` (or diff-tree for the root commit)
//     2. apply it to the SVN working copy with `svn patch`
//     3. fix up what svn patch cannot express (executable-bit changes,
//        binary files, dir<->file transitions) with direct svn ops
//     4. `svn commit` with the git message and author
//
// Commit metadata (changed paths, modes, contents) is read in-process with
// go-git, so no per-commit git subprocesses are needed for the walk.
package main

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/utils/merkletrie"
)

type commitInfo struct {
	sha   string
	prev  string // "" for the root commit
	commit *object.Commit
}

type change struct {
	path    string
	st      string // A / M / D
	oldMode string // "100644", "100755", "000000" for A
	newMode string // "000000" for D
	binary  bool
	content []byte // new content (A/M); nil for D
}

func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "FATAL: "+format+"\n", a...)
	os.Exit(1)
}

func run(dir string, argv ...string) (string, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
}

func modeString(m filemode.FileMode) string {
	switch m {
	case filemode.Executable:
		return "100755"
	case filemode.Regular, filemode.Deprecated:
		return "100644"
	case filemode.Symlink:
		return "120000"
	case filemode.Submodule:
		return "160000"
	default:
		return fmt.Sprintf("%o", uint32(m))
	}
}

func isBinary(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

func main() {
	if len(os.Args) >= 2 && os.Args[1] == "dump" {
		args := os.Args[2:]
		if len(args) < 3 {
			fmt.Fprintln(os.Stderr, "usage: git2svn dump <git-repo> <svn-repo-dir> <branch> [map-file]")
			os.Exit(2)
		}
		mapFile := filepath.Join(filepath.Dir(args[0]), "git2svn-map.txt")
		if len(args) > 3 {
			mapFile = args[3]
		}
		dumpMode(args[0], args[1], args[2], mapFile)
		return
	}
	if len(os.Args) < 3 {
		fmt.Fprintf(os.Stderr, "usage: %s <git-repo> <svn-repo-dir> [branch] [map-file] [wc-dir]\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "       %s dump <git-repo> <svn-repo-dir> <branch> [map-file]\n", os.Args[0])
		os.Exit(2)
	}
	gitRepo := os.Args[1]
	svnRepoDir, err := filepath.Abs(os.Args[2])
	if err != nil {
		fail("bad svn repo path: %v", err)
	}
	branch := "unstable"
	if len(os.Args) > 3 {
		branch = os.Args[3]
	}
	mapFile := filepath.Join(filepath.Dir(gitRepo), "git2svn-map.txt")
	if len(os.Args) > 4 {
		mapFile = os.Args[4]
	}
	wcDir := filepath.Join(filepath.Dir(gitRepo), "git2svn-wc")
	if len(os.Args) > 5 {
		wcDir = os.Args[5]
	}
	svnURL := "file://" + svnRepoDir

	// ---- open git repo and walk the first-parent chain (oldest first) ----
	repo, chain, err := openChain(gitRepo, branch)
	if err != nil {
		fail("%v", err)
	}
	total := len(chain)
	fmt.Printf("== git2svn: repo=%s branch=%s commits=%d svn=%s\n", gitRepo, branch, total, svnURL)

	// ---- create / prepare the SVN repository ----
	if _, err := os.Stat(svnRepoDir); os.IsNotExist(err) {
		if out, err := run("", "svnadmin", "create", svnRepoDir); err != nil {
			fail("svnadmin create: %v\n%s", err, out)
		}
		fmt.Println("== svnadmin create", svnRepoDir)
	}
	if _, err := run("", "svn", "ls", svnURL+"/trunk"); err != nil {
		if out2, err2 := run("", "svnmucc", "-U", svnURL, "-m", "create standard svn layout", "--non-interactive",
			"mkdir", "/trunk", "mkdir", "/branches", "mkdir", "/tags"); err2 != nil {
			fail("cannot create layout: %v\n%s", err2, out2)
		}
		fmt.Println("== created trunk/branches/tags")
	}
	if _, err := os.Stat(wcDir); os.IsNotExist(err) {
		if out, err := run("", "svn", "checkout", "-q", svnURL+"/trunk", wcDir); err != nil {
			fail("svn checkout: %v\n%s", err, out)
		}
		fmt.Println("== svn checkout", wcDir)
	} else {
		// a failed/aborted run may have left the WC dirty: revert then update
		run("", "svn", "revert", "-R", wcDir)
		if out, err := run("", "svn", "update", "-q", wcDir); err != nil {
			fail("svn update: %v\n%s", err, out)
		}
		fmt.Println("== svn update", wcDir)
	}

	// ---- resume point ----
	resume := ""
	if data, err := os.ReadFile(mapFile); err == nil {
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			f := strings.Split(lines[len(lines)-1], "\t")
			if len(f) == 2 {
				resume = f[1]
			}
		}
	}
	skipping := resume != ""
	if skipping {
		fmt.Printf("== resuming after %s\n", resume[:min(12, len(resume))])
	}

	mapFH, err := os.OpenFile(mapFile, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0644)
	if err != nil {
		fail("cannot open map file: %v", err)
	}
	defer mapFH.Close()

	// ---- convert ----
	for i, info := range chain {
		if skipping {
			if info.sha == resume {
				skipping = false
			}
			continue
		}
		short := info.sha[:min(8, len(info.sha))]
		subject := strings.TrimSpace(strings.SplitN(info.commit.Message, "\n", 2)[0])
		fmt.Printf("[%d/%d] %s %s\n", i+1, total, short, subject)

		// compute the change set (in-process)
		curTree, err := info.commit.Tree()
		if err != nil {
			fail("commit %s: tree: %v", short, err)
		}
		changes, existing, err := changesFor(repo, info, curTree)
		if err != nil {
			fail("commit %s: diff: %v", short, err)
		}
		if len(changes) == 0 {
			fmt.Println("  (empty tree change - no svn revision)")
			continue
		}

		// route pathological commits (dir<->file, binaries) to manual sync
		manual := hasDirFileConflict(changes)
		for j := range changes {
			if changes[j].binary {
				manual = true
			}
		}

		rev := ""
		if !manual {
			rev, err = applyWithPatch(gitRepo, info, wcDir, changes, existing)
			if err != nil {
				fmt.Printf("  svn patch failed (%v) - falling back to manual sync\n", err)
				manual = true
			}
		}
		if manual {
			rev, err = syncManually(repo, info, wcDir, changes, existing)
			if err != nil {
				fmt.Printf("  manual sync: %v\n", err)
				fail("commit %s: manual sync failed", short)
			}
		}
		if rev == "" {
			fmt.Println("  (nothing committed)")
			continue
		}
		fmt.Fprintf(mapFH, "%s\t%s\n", rev, info.sha)
		fmt.Printf("  -> r%s\n", rev)
	}
	fmt.Printf("== done: %d revisions converted\n", len(chain))
}

func min(a, b int) int {
	if a < b {
		return a
	}
	return b
}

// changesFor computes the A/M/D change list for a commit vs its first parent
// (or vs the empty tree for the root commit), reading contents and marking
// binary files.
func changesFor(repo *git.Repository, info *commitInfo, curTree *object.Tree) ([]change, map[string]bool, error) {
	read := func(h plumbing.Hash) ([]byte, error) {
		blob, err := repo.BlobObject(h)
		if err != nil {
			return nil, err
		}
		r, err := blob.Reader()
		if err != nil {
			return nil, err
		}
		defer r.Close()
		return io.ReadAll(r)
	}
	var out []change
	if info.prev == "" {
		// root commit: everything added, no existing dirs
		iter := curTree.Files()
		for {
			f, err := iter.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, nil, err
			}
			if f.Mode == filemode.Submodule {
				continue // git submodules cannot be represented in SVN
			}
			content, err := read(f.Hash)
			if err != nil {
				return nil, nil, err
			}
			out = append(out, change{
				path:    f.Name,
				st:      "A",
				oldMode: "000000",
				newMode: modeString(f.Mode),
				binary:  isBinary(content),
				content: content,
			})
		}
		sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
		return out, map[string]bool{}, nil
	}
	prevCommit, err := repo.CommitObject(plumbing.NewHash(info.prev))
	if err != nil {
		return nil, nil, err
	}
	prevTree, err := prevCommit.Tree()
	if err != nil {
		return nil, nil, err
	}
	existing := map[string]bool{}
	iter := prevTree.Files()
	for {
		f, err := iter.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		for d := filepath.Dir(f.Name); d != "." && d != "/"; d = filepath.Dir(d) {
			existing[d] = true
		}
	}
	changes, err := prevTree.Diff(curTree)
	if err != nil {
		return nil, nil, err
	}
	for _, c := range changes {
		action, err := c.Action()
		if err != nil {
			return nil, nil, err
		}
		if action == merkletrie.Modify && c.From.Name != c.To.Name {
			// go-git reports renames as Modify with differing paths; SVN gets D+A
			if c.From.TreeEntry.Mode == filemode.Submodule || c.To.TreeEntry.Mode == filemode.Submodule {
				continue
			}
			content, err := read(c.To.TreeEntry.Hash)
			if err != nil {
				return nil, nil, err
			}
			out = append(out,
				change{path: c.From.Name, st: "D", oldMode: modeString(c.From.TreeEntry.Mode), newMode: "000000"},
				change{path: c.To.Name, st: "A", oldMode: "000000", newMode: modeString(c.To.TreeEntry.Mode), binary: isBinary(content), content: content},
			)
			continue
		}
		path := c.To.Name
		if path == "" {
			path = c.From.Name
		}
		ch := change{
			path:    path,
			oldMode: modeString(c.From.TreeEntry.Mode),
			newMode: modeString(c.To.TreeEntry.Mode),
		}
		switch action {
		case merkletrie.Insert:
			if c.To.TreeEntry.Mode == filemode.Submodule {
				continue // submodules are not representable in SVN
			}
			ch.st = "A"
			content, err := read(c.To.TreeEntry.Hash)
			if err != nil {
				return nil, nil, err
			}
			ch.content = content
			ch.binary = isBinary(content)
		case merkletrie.Delete:
			if c.From.TreeEntry.Mode == filemode.Submodule {
				continue
			}
			ch.st = "D"
		case merkletrie.Modify:
			if c.From.TreeEntry.Mode == filemode.Submodule || c.To.TreeEntry.Mode == filemode.Submodule {
				continue
			}
			ch.st = "M"
			content, err := read(c.To.TreeEntry.Hash)
			if err != nil {
				return nil, nil, err
			}
			ch.content = content
			ch.binary = isBinary(content)
		}
		out = append(out, ch)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].path < out[j].path })
	return out, existing, nil
}

func hasDirFileConflict(changes []change) bool {
	paths := map[string]bool{}
	for _, c := range changes {
		paths[c.path] = true
	}
	for _, c := range changes {
		if c.st == "A" {
			for d := range paths {
				if d != c.path && strings.HasPrefix(d, c.path+"/") {
					return true // dir became a file
				}
			}
		}
		if c.st == "D" {
			for a := range paths {
				if a != c.path && strings.HasPrefix(a, c.path+"/") {
					return true // file became a dir
				}
			}
		}
	}
	return false
}

// applyWithPatch generates the git diff, applies it with `svn patch`, then
// fixes executable props for mode changes.
func applyWithPatch(gitRepo string, info *commitInfo, wcDir string, changes []change, existingDirs map[string]bool) (string, error) {
	// exclude binary files from the patch; they are synced separately
	var excludes []string
	for _, c := range changes {
		if c.binary {
			excludes = append(excludes, ":!"+c.path)
		}
	}
	var patch string
	var err error
	if info.prev == "" {
		patch, err = run(gitRepo, append([]string{"git", "diff-tree", "--root", "--no-commit-id", "-p", info.sha, "--"}, excludes...)...)
	} else {
		patch, err = run(gitRepo, append([]string{"git", "diff", "--no-renames", info.prev, info.sha, "--"}, excludes...)...)
	}
	if err != nil {
		return "", fmt.Errorf("git diff: %v", err)
	}
	patch = strings.TrimSpace(patch)
	if patch != "" {
		patchFile, err := os.CreateTemp("", "git2svn-*.patch")
		if err != nil {
			return "", err
		}
		defer os.Remove(patchFile.Name())
		if _, err := patchFile.WriteString(patch + "\n"); err != nil {
			return "", err
		}
		patchFile.Close()
		if out, err := run(wcDir, "svn", "patch", patchFile.Name()); err != nil {
			return "", fmt.Errorf("svn patch: %v\n%s", err, out)
		}
	}
	// executable-bit changes on modified files
	if err := fixExecProps(wcDir, changes); err != nil {
		return "", err
	}
	return commitWC(info, wcDir, changes, existingDirs)
}

// syncManually applies a commit by direct file ops (svn add/rm/propset),
// used for pathological commits (dir<->file, binaries) and as the svn patch fallback.
func syncManually(repo *git.Repository, info *commitInfo, wcDir string, changes []change, existingDirs map[string]bool) (string, error) {
	// phase 0: dir->file — a path that is currently a versioned directory must
	// be scheduled for deletion so the same-path file can replace it (svn shows "R")
	replaced := map[string]bool{}
	for _, c := range changes {
		if c.st != "A" {
			continue
		}
		dst := filepath.Join(wcDir, c.path)
		if st, err := os.Lstat(dst); err == nil && st.IsDir() {
			run("", "svn", "rm", "--force", dst)
			os.RemoveAll(dst)
			replaced[c.path] = true
		}
	}
	// phase 1: deletions (skip paths already removed with a replaced dir)
	var dels []string
	for _, c := range changes {
		if c.st != "D" {
			continue
		}
		covered := false
		for r := range replaced {
			if strings.HasPrefix(c.path, r+"/") {
				covered = true
				break
			}
		}
		if !covered {
			dels = append(dels, filepath.Join(wcDir, c.path))
		}
	}
	if len(dels) > 0 {
		if out, err := run("", append([]string{"svn", "rm", "--force"}, dels...)...); err != nil {
			return "", fmt.Errorf("svn rm: %v\n%s", err, out)
		}
	}
	// phase 2: adds and modifications
	var adds []string
	for _, c := range changes {
		if c.st == "D" {
			continue
		}
		dst := filepath.Join(wcDir, c.path)
		// a stray leftover file at the target must go (dir->file with stray data)
		if st, err := os.Lstat(dst); err == nil && !st.IsDir() && c.st == "A" {
			run("", "svn", "rm", "--force", dst)
			os.Remove(dst)
		}
		// parents: a file in the way must go (file became a dir)
		for p := filepath.Dir(c.path); p != "." && p != "/"; p = filepath.Dir(p) {
			pp := filepath.Join(wcDir, p)
			if st, err := os.Lstat(pp); err == nil && !st.IsDir() {
				run("", "svn", "rm", "--force", pp)
				os.Remove(pp)
			}
		}
		mode := os.FileMode(0644)
		if c.newMode == "100755" {
			mode = 0755
		}
		if err := os.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return "", err
		}
		if err := os.WriteFile(dst, c.content, mode); err != nil {
			return "", err
		}
		if c.st == "A" {
			adds = append(adds, c.path)
		}
	}
	if len(adds) > 0 {
		args := []string{"svn", "add", "--parents"}
		for _, p := range adds {
			args = append(args, filepath.Join(wcDir, p))
		}
		if out, err := run("", args...); err != nil {
			return "", fmt.Errorf("svn add: %v\n%s", err, out)
		}
	}
	if err := fixExecProps(wcDir, changes); err != nil {
		return "", err
	}
	return commitWC(info, wcDir, changes, existingDirs)
}

// svnrm tries `svn rm --force`; ignores failures (e.g. unversioned items).
func svnrm(path string) {
	run("", "svn", "rm", "--force", path)
}

// fixExecProps sets/removes svn:executable for files whose git mode changed.
func fixExecProps(wcDir string, changes []change) error {
	for _, c := range changes {
		if c.st != "M" || c.oldMode == c.newMode {
			continue
		}
		p := filepath.Join(wcDir, c.path)
		if c.newMode == "100755" {
			if out, err := run("", "svn", "propset", "svn:executable", "*", p); err != nil {
				return fmt.Errorf("propset %s: %v\n%s", c.path, err, out)
			}
		} else if c.oldMode == "100755" {
			if out, err := run("", "svn", "propdel", "svn:executable", p); err != nil {
				return fmt.Errorf("propdel %s: %v\n%s", c.path, err, out)
			}
		}
	}
	return nil
}

// commitWC runs svn commit limited to the changed paths; returns "" when
// there is nothing to commit.  If the commit fails with an "out of date"
// error (svn wc-ng quirk after node deletions/replaces), it runs `svn update`
// once and retries.
func commitWC(info *commitInfo, wcDir string, changes []change, existingDirs map[string]bool) (string, error) {
	msg := strings.TrimRight(info.commit.Message, "\n")
	author := info.commit.Author.Name
	if author == "" {
		author = "unknown"
	}
	// commit only the changed paths (fast) instead of scanning the whole WC.
	// SVN requires every ancestor of a target to exist in the repository or be
	// part of the commit, so newly added directories must be targets too.
	// Deleted paths no longer exist on disk: target their parent dir instead.
	// The author is passed as --username=<name> so names containing spaces
	// survive svn's token-based option parsing.
	seen := map[string]bool{}
	var targets []string
	for _, c := range changes {
		switch c.st {
		case "A":
			// ancestors that are not in the previous tree are new dirs: add them
			for rel := filepath.Dir(c.path); rel != "." && rel != "/"; rel = filepath.Dir(rel) {
				if existingDirs[rel] {
					break
				}
				if !seen[rel] {
					seen[rel] = true
					targets = append(targets, filepath.Join(wcDir, rel))
				}
			}
			if !seen[c.path] {
				seen[c.path] = true
				targets = append(targets, filepath.Join(wcDir, c.path))
			}
		case "D":
			p := filepath.Dir(c.path)
			if p == "." || p == "/" {
				if !seen[""] {
					seen[""] = true
					targets = append(targets, wcDir)
				}
			} else if !seen[p] {
				seen[p] = true
				targets = append(targets, filepath.Join(wcDir, p))
			}
		default: // M
			if !seen[c.path] {
				seen[c.path] = true
				targets = append(targets, filepath.Join(wcDir, c.path))
			}
		}
	}
	for attempt := 0; attempt < 2; attempt++ {
		args := []string{"svn", "commit", "-m", msg, "--force-log", "--username=" + author}
		args = append(args, targets...)
		out, err := run("", args...)
		if err == nil {
			idx := strings.Index(out, "Committed revision ")
			if idx < 0 {
				return "", fmt.Errorf("cannot parse svn commit output: %s", out)
			}
			rest := out[idx+len("Committed revision "):]
			return strings.TrimSuffix(strings.Fields(rest)[0], "."), nil
		}
		if strings.Contains(out, "nothing to commit") || strings.Contains(out, "E200009") {
			if os.Getenv("G2S_DEBUG") != "" {
				fmt.Fprintf(os.Stderr, "[commitWC] skip: %s\n", strings.TrimSpace(out))
			}
			return "", nil
		}
		if strings.Contains(out, "out of date") && attempt == 0 {
			// svn wc-ng: refresh the WC, then retry
			run("", "svn", "update", wcDir)
			continue
		}
		return "", fmt.Errorf("svn commit: %v\n%s", err, out)
	}
	return "", fmt.Errorf("svn commit: retry after update still failed")
}
