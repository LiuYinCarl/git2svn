// wc.go — the working-copy mode: apply every commit to an SVN working copy
// with `svn patch` and commit it with `svn commit`.
//
// This is the straightforward "patch one by one" flow, but it is much slower
// than the dump mode (a few commits per second: every commit spawns svn
// client subprocesses and SVN revisions are strictly serial).  It is kept as
// an alternative for incremental use (it resumes from a map file) and as the
// flow the conversion was originally designed around.
//
// SVN quirks handled here:
//   - `svn patch` cannot express executable-bit changes, binary files,
//     symlinks or dir<->file replacements -> handled with direct svn ops
//     (manual sync)
//   - committing a replaced node needs `svn update` first or the commit
//     fails with E160028 "out of date" (wc-ng bookkeeping) -> auto-retry
//   - the author is passed as --username=<name> so names with spaces survive
//     svn's token-based option parsing
package main

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	git "github.com/go-git/go-git/v5"
)

// wcMode converts the branch's first-parent history, one svn revision per
// git commit, applied to a working copy.  Resumable: commits already recorded
// in mapFile are skipped.
func wcMode(gitRepo, svnRepoDir, branch, mapFile, wcDir string) {
	repo, chain, err := openChain(gitRepo, branch)
	if err != nil {
		fail("%v", err)
	}
	total := len(chain)
	svnURL := "file://" + svnRepoDir
	fmt.Printf("== git2svn: repo=%s branch=%s commits=%d svn=%s\n", gitRepo, branch, total, svnURL)

	// ---- create / prepare the SVN repository and working copy ----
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

	// ---- resume point: last sha already converted ----
	resume := ""
	if data, err := os.ReadFile(mapFile); err == nil {
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		if len(lines) > 0 && lines[len(lines)-1] != "" {
			if f := strings.Split(lines[len(lines)-1], "\t"); len(f) == 2 {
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
	converted := 0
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

		// dir<->file, binary and symlink changes cannot go through `svn patch`
		manual := hasDirFileConflict(changes)
		for j := range changes {
			if changes[j].binary || changes[j].oldMode == "120000" || changes[j].newMode == "120000" {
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
		converted++
		fmt.Printf("  -> r%s\n", rev)
	}
	// a resume sha that matches nothing on this branch must not pass silently
	if skipping {
		fail("resume sha %s not found on branch %s: wrong map file or branch?",
			resume[:min(12, len(resume))], branch)
	}
	fmt.Printf("== done: %d revisions converted\n", converted)
}

// run executes a command and returns its combined output.
func run(dir string, argv ...string) (string, error) {
	cmd := exec.Command(argv[0], argv[1:]...)
	cmd.Dir = dir
	var buf bytes.Buffer
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	err := cmd.Run()
	return buf.String(), err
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
	if err := fixExecProps(wcDir, changes); err != nil {
		return "", err
	}
	return commitWC(info, wcDir, changes, existingDirs)
}

// syncManually applies a commit by direct file ops (svn add/rm/propset).
// Used for dir<->file and binary commits, and as the `svn patch` fallback.
func syncManually(repo *git.Repository, info *commitInfo, wcDir string, changes []change, existingDirs map[string]bool) (string, error) {
	// phase 0: dir->file — a path that is currently a versioned directory must
	// be scheduled for deletion so the same-path file can replace it (svn "R")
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
		if c.newMode == "120000" {
			// create a real symlink: svn add/status sets svn:special itself,
			// and the stored content becomes "link <target>"
			if err := os.Remove(dst); err != nil && !os.IsNotExist(err) {
				return "", err
			}
			if err := os.Symlink(string(c.content), dst); err != nil {
				return "", err
			}
		} else if err := os.WriteFile(dst, c.content, mode); err != nil {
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
	// Commit only the changed paths (fast) instead of scanning the whole WC.
	// SVN requires every ancestor of a target to exist in the repository or be
	// part of the commit, so newly added directories must be targets too, and
	// deleted paths (gone from disk) target their parent dir instead.
	seen := map[string]bool{}
	var targets []string
	for _, c := range changes {
		switch c.st {
		case "A":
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
			run("", "svn", "update", wcDir) // refresh wc-ng bookkeeping, then retry
			continue
		}
		return "", fmt.Errorf("svn commit: %v\n%s", err, out)
	}
	return "", fmt.Errorf("svn commit: retry after update still failed")
}
