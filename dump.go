// dump.go — the fast conversion path: generate the whole history as an SVN
// dump file in-process and load it with a single `svnadmin load`.
//
// Why this is the fast path: the git side runs entirely in-process (parallel
// workers compute every commit's change set), there are no per-commit svn
// client subprocesses, and `svnadmin load` is the standard migration tool.
// Bonus: svn:date is taken from the real git commit date.
//
// Usage:  git2svn dump <git-repo> <svn-repo-dir> <branch> [map-file]
package main

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
)

// dumpMode orchestrates the dump path: generate the dump, then load it into a
// fresh repository with svnadmin.
func dumpMode(gitRepo, svnRepoDir, branch, mapFile string) {
	// the chain alone is kept: workers open their own repo handles (see
	// generateDump), the shared one would race under parallel packfile reads
	_, chain, err := openChain(gitRepo, branch)
	if err != nil {
		fail("%v", err)
	}
	total := len(chain)
	fmt.Printf("== git2svn dump: repo=%s branch=%s commits=%d svn=%s\n", gitRepo, branch, total, svnRepoDir)

	if _, err := os.Stat(svnRepoDir); !os.IsNotExist(err) {
		fail("dump mode needs a fresh (non-existing) svn repo dir: %s", svnRepoDir)
	}

	dumpFile, err := os.CreateTemp("", "git2svn-*.dump")
	if err != nil {
		fail("temp file: %v", err)
	}
	keepDump := os.Getenv("G2S_KEEP_DUMP") != ""
	if keepDump {
		fmt.Printf("== dump kept at %s\n", dumpFile.Name())
	}
	defer func() {
		if !keepDump {
			os.Remove(dumpFile.Name())
		}
	}()

	var mapW io.Writer
	if mapFile != "" {
		fh, err := os.Create(mapFile)
		if err != nil {
			fail("map file: %v", err)
		}
		defer fh.Close()
		mapW = fh
	}

	genStart := time.Now()
	revs, err := generateDump(gitRepo, chain, newDumpWriter(dumpFile), mapW)
	if err != nil {
		fail("%v", err)
	}
	fmt.Printf("== dump generated (%d revisions) in %s\n", revs, time.Since(genStart).Round(time.Millisecond))
	dumpFile.Close()

	// load the dump into a fresh repository (svnadmin is the ground truth)
	if out, err := exec.Command("svnadmin", "create", svnRepoDir).CombinedOutput(); err != nil {
		fail("svnadmin create: %v\n%s", err, out)
	}
	in, err := os.Open(dumpFile.Name())
	if err != nil {
		fail("reopen dump: %v", err)
	}
	defer in.Close()
	cmd := exec.Command("svnadmin", "load", svnRepoDir)
	cmd.Stdin = in
	if out, err := cmd.CombinedOutput(); err != nil {
		fail("svnadmin load: %v\n%s", err, out)
	}
	fmt.Printf("== loaded %d revisions into %s\n", revs, svnRepoDir)
}

// generateDump writes the whole first-parent history as an SVN dump:
// revision 1 creates trunk/branches/tags, revisions 2..N+1 mirror the git
// commits in order.  If mapW is non-nil, "<rev>\t<sha>" lines are appended
// as the map file.  It returns the number of revisions written.
func generateDump(gitRepo string, chain []*commitInfo, w *dumpWriter, mapW io.Writer) (int, error) {
	// revision 1: standard layout
	if err := w.revision(1, "git2svn", nowISO(), "create standard svn layout",
		func() error {
			for _, d := range []string{"trunk", "branches", "tags"} {
				if err := w.nodeDirAdd(d); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
		return 0, fmt.Errorf("dump layout: %w", err)
	}

	// track the repository state (files + dirs) as revisions are emitted;
	// git does not track directories, but SVN does, so empty dirs must be
	// added and deleted explicitly
	files := map[string]bool{}
	dirs := map[string]bool{}

	// ---- phase 1 (parallel): compute every commit's change set ----
	// Each commit is independent of the others, so this is the embarrassingly
	// parallel part.  The results channel is bounded so memory stays flat.
	//
	// go-git's filesystem storage is NOT safe for concurrent reads: packfile
	// lookups through a shared *git.Repository mutate shared state (the
	// pack-handle cache, the per-packfile scanner, the delta-base cache), and
	// under parallel access reads corrupt each other and fail with spurious
	// "object not found" errors.  So every worker opens its own repository
	// handle and reuses it for all commits it processes; PlainOpen only
	// re-reads the pack indexes, which is cheap next to the object reads.
	type prep struct {
		idx     int
		changes []change
		err     error
	}
	jobs := make(chan int)
	results := make(chan prep, runtime.NumCPU()*2)
	var wg sync.WaitGroup
	for range runtime.NumCPU() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			repo, err := git.PlainOpen(gitRepo)
			if err != nil {
				for i := range jobs {
					results <- prep{i, nil, fmt.Errorf("open worker repo: %w", err)}
				}
				return
			}
			for i := range jobs {
				info := chain[i]
				// re-resolve the commit through the worker's own handle: an
				// object.Commit stays bound to the storer that created it,
				// so info.commit.Tree() would read through the shared
				// (racy) repository again
				c, err := repo.CommitObject(plumbing.NewHash(info.sha))
				if err != nil {
					results <- prep{i, nil, err}
					continue
				}
				curTree, err := c.Tree()
				if err != nil {
					results <- prep{i, nil, err}
					continue
				}
				changes, _, err := changesFor(repo, info, curTree)
				results <- prep{i, changes, err}
			}
		}()
	}
	go func() {
		for i := range chain {
			jobs <- i
		}
		close(jobs)
		wg.Wait()
		close(results)
	}()

	// ---- phase 2 (sequential): emit revisions, preserving order ----
	rev := 1
	next := 0
	pending := map[int]prep{}
	for r := range results {
		pending[r.idx] = r
		for {
			p, ok := pending[next]
			if !ok {
				break
			}
			delete(pending, next)
			next++

			info := chain[p.idx]
			short := info.sha[:min(8, len(info.sha))]
			if p.err != nil {
				return rev, fmt.Errorf("commit %s: diff: %w", short, p.err)
			}
			subject := strings.TrimSpace(strings.SplitN(info.commit.Message, "\n", 2)[0])
			fmt.Printf("[%d/%d] %s %s\n", p.idx+1, len(chain), short, subject)

			// apply the changes to the tracked file set
			newFiles := map[string]bool{}
			for f := range files {
				newFiles[f] = true
			}
			for _, c := range p.changes {
				if c.st == "A" {
					newFiles[c.path] = true
				} else if c.st == "D" {
					delete(newFiles, c.path)
				}
			}
			// derive the dir sets: a dir exists iff some file lives under it
			newDirs := map[string]bool{}
			for f := range newFiles {
				for d := filepath.Dir(f); d != "." && d != "/"; d = filepath.Dir(d) {
					newDirs[d] = true
				}
			}
			toDelete := diffDirs(dirs, newDirs)
			toAdd := diffDirs(newDirs, dirs)

			rev++
			author := info.commit.Author.Name
			if author == "" {
				author = "unknown"
			}
			date := info.commit.Author.When.UTC().Format("2006-01-02T15:04:05.000000Z")
			msg := normalizeLF(strings.TrimRight(info.commit.Message, "\n"))

			if err := w.revision(rev, author, date, msg, func() error {
				return emitRevisionNodes(w, p.changes, toDelete, toAdd)
			}); err != nil {
				return rev, fmt.Errorf("dump commit %s: %w", short, err)
			}
			if mapW != nil {
				fmt.Fprintf(mapW, "%d\t%s\n", rev, info.sha)
			}
			files, dirs = newFiles, newDirs
		}
	}
	return rev, nil
}

// diffDirs returns the dirs present in a but missing from b.
func diffDirs(a, b map[string]bool) map[string]bool {
	out := map[string]bool{}
	for d := range a {
		if !b[d] {
			out[d] = true
		}
	}
	return out
}

// emitRevisionNodes writes one revision's nodes in an order the loader
// accepts: deletes first (files, then emptied dirs deepest-first), then new
// dirs (shallowest first), then file adds/changes.
func emitRevisionNodes(w *dumpWriter, changes []change, toDelete, toAdd map[string]bool) error {
	// phase 1: file deletes
	var dels []string
	for _, c := range changes {
		if c.st == "D" {
			dels = append(dels, "trunk/"+c.path)
		}
	}
	sort.Strings(dels)
	for _, p := range dels {
		if err := w.nodeDelete(p); err != nil {
			return err
		}
	}
	// phase 2: dir deletes, deepest first (a single delete removes the subtree)
	var delDirs []string
	for d := range toDelete {
		delDirs = append(delDirs, "trunk/"+d)
	}
	sort.Slice(delDirs, func(i, j int) bool {
		if depth(delDirs[i]) != depth(delDirs[j]) {
			return depth(delDirs[i]) > depth(delDirs[j])
		}
		return delDirs[i] < delDirs[j]
	})
	for _, p := range delDirs {
		if err := w.nodeDelete(p); err != nil {
			return err
		}
	}
	// phase 3: dir adds, shallowest first (parents before children)
	var addDirs []string
	for d := range toAdd {
		addDirs = append(addDirs, "trunk/"+d)
	}
	sort.Slice(addDirs, func(i, j int) bool {
		if depth(addDirs[i]) != depth(addDirs[j]) {
			return depth(addDirs[i]) < depth(addDirs[j])
		}
		return addDirs[i] < addDirs[j]
	})
	for _, p := range addDirs {
		if err := w.nodeDirAdd(p); err != nil {
			return err
		}
	}
	// phase 4: file adds and changes
	var ups []change
	for _, c := range changes {
		if c.st != "D" {
			ups = append(ups, c)
		}
	}
	sort.Slice(ups, func(i, j int) bool { return ups[i].path < ups[j].path })
	for _, c := range ups {
		text := c.content
		execProp := c.newMode == "100755"
		hadExec := c.st == "M" && c.oldMode == "100755"
		// emit a property block only when a property actually changes:
		// adding svn:executable / svn:special, or an empty block to remove it
		var props []kv
		switch {
		case c.newMode == "120000":
			// git symlink -> svn special file: the stored content is
			// "link <target>" (verified: checkout recreates a real symlink)
			text = append([]byte("link "), text...)
			if c.st == "A" {
				props = []kv{{"svn:special", "*"}}
			}
		case execProp && !hadExec:
			props = []kv{{"svn:executable", "*"}}
		case !execProp && hadExec:
			props = []kv{}
		}
		if err := w.nodeFile("trunk/"+c.path, c.st == "A", props, text); err != nil {
			return err
		}
	}
	return nil
}

// normalizeLF converts line endings to LF: svn properties (including svn:log)
// only allow LF.
func normalizeLF(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

// nowISO returns a fixed timestamp for the synthetic layout revision.  It is
// deterministic so a re-run produces a byte-identical dump.
func nowISO() string {
	return "2026-01-01T00:00:00.000000Z"
}

// depth counts the path separators, used to order dir adds/deletes.
func depth(p string) int {
	return strings.Count(p, "/")
}

// ---- dump writer ----
//
// The dump format is the one produced by `svnadmin dump` (FSFS format v2).
// Two layout rules matter for byte-exactness:
//   - a revision record: header + blank + revprops body + ONE newline
//   - a node record:     header + blank + body + TWO newlines
//   - Content-length is the exact body length (revision: == prop length;
//     node: props + text)

type dumpWriter struct {
	w   io.Writer
	buf []byte
}

func newDumpWriter(w io.Writer) *dumpWriter {
	d := &dumpWriter{w: w}
	d.buf = append(d.buf, "SVN-fs-dump-format-version: 2\n\n"...)
	return d
}

type kv struct{ k, v string }

// propsBody renders svn property pairs ("K <len>\n<name>\nV <len>\n<value>\n")
// terminated by "PROPS-END\n".
func propsBody(props []kv) []byte {
	var b []byte
	for _, p := range props {
		b = append(b, fmt.Sprintf("K %d\n%s\nV %d\n%s\n", len(p.k), p.k, len(p.v), p.v)...)
	}
	b = append(b, "PROPS-END\n"...)
	return b
}

func (w *dumpWriter) flush() {
	if len(w.buf) > 0 {
		w.w.Write(w.buf)
		w.buf = w.buf[:0]
	}
}

// revision writes a revision record: revprops (author/date/log) + nodes.
func (w *dumpWriter) revision(rev int, author, date, logMsg string, nodes func() error) error {
	props := propsBody([]kv{
		{"svn:author", author},
		{"svn:date", date},
		{"svn:log", logMsg},
	})
	w.buf = append(w.buf, fmt.Sprintf("Revision-number: %d\nProp-content-length: %d\nContent-length: %d\n\n", rev, len(props), len(props))...)
	w.buf = append(w.buf, props...)
	w.buf = append(w.buf, '\n')
	if nodes != nil {
		if err := nodes(); err != nil {
			return err
		}
	}
	w.flush()
	return nil
}

// nodeHeader emits the header lines for a node (before its body).
func (w *dumpWriter) nodeHeader(path, kind, action string, extra []string, bodyLen int) {
	w.buf = append(w.buf, fmt.Sprintf("Node-path: %s\n", path)...)
	if kind != "" {
		w.buf = append(w.buf, fmt.Sprintf("Node-kind: %s\n", kind)...)
	}
	w.buf = append(w.buf, fmt.Sprintf("Node-action: %s\n", action)...)
	for _, e := range extra {
		w.buf = append(w.buf, e...)
		w.buf = append(w.buf, '\n')
	}
	w.buf = append(w.buf, fmt.Sprintf("Content-length: %d\n\n", bodyLen)...)
}

func (w *dumpWriter) nodeDirAdd(path string) error {
	body := propsBody(nil) // "PROPS-END\n"
	w.nodeHeader(path, "dir", "add", []string{fmt.Sprintf("Prop-content-length: %d", len(body))}, len(body))
	w.buf = append(w.buf, body...)
	w.buf = append(w.buf, '\n', '\n')
	return nil
}

func (w *dumpWriter) nodeDelete(path string) error {
	w.buf = append(w.buf, fmt.Sprintf("Node-path: %s\nNode-action: delete\n\n", path)...)
	w.buf = append(w.buf, '\n')
	return nil
}

// nodeFile emits a file add/change node.  props may be nil (no property
// block); text may be nil for a prop-only change.
func (w *dumpWriter) nodeFile(path string, add bool, props []kv, text []byte) error {
	action := "change"
	if add {
		action = "add"
	}
	propBytes := propsBody(props)
	hasText := text != nil

	var extra []string
	if hasText {
		sum := md5.Sum(text)
		sum1 := sha1.Sum(text)
		extra = append(extra,
			fmt.Sprintf("Text-content-md5: %s", hex.EncodeToString(sum[:])),
			fmt.Sprintf("Text-content-sha1: %s", hex.EncodeToString(sum1[:])))
	}
	if props != nil {
		extra = append(extra, fmt.Sprintf("Prop-content-length: %d", len(propBytes)))
	}
	if hasText {
		extra = append(extra, fmt.Sprintf("Text-content-length: %d", len(text)))
	}
	bodyLen := 0
	if props != nil {
		bodyLen += len(propBytes)
	}
	if hasText {
		bodyLen += len(text)
	}
	w.nodeHeader(path, "file", action, extra, bodyLen)
	if props != nil {
		w.buf = append(w.buf, propBytes...)
	}
	if hasText {
		w.buf = append(w.buf, text...)
	}
	w.buf = append(w.buf, '\n', '\n')
	return nil
}
