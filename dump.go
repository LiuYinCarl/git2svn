// dump mode: generate the whole history as an SVN dump file in-process and
// load it with a single `svnadmin load`.  This is the fast path: no per-commit
// svn client subprocesses, real git commit dates, and it is the standard
// migration mechanism (svnadmin dump/load).
//
// Usage:  git2svn dump <git-repo> <svn-repo-dir> <branch> [map-file]
package main

import (
	"crypto/md5"
	"crypto/sha1"
	"encoding/hex"
	"fmt"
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

// dumpMode produces an SVN dump for the whole first-parent history and loads
// it into a fresh repository.
func dumpMode(gitRepo, svnRepoDir, branch, mapFile string) {
	repo, chain, err := openChain(gitRepo, branch)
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
	w := newDumpWriter(dumpFile)

	// revision 1: standard layout
	if err := w.revision(1, "kenshin", nowISO(), "create standard svn layout",
		func() error {
			for _, d := range []string{"trunk", "branches", "tags"} {
				if err := w.nodeDirAdd(d); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
		fail("dump layout: %v", err)
	}

	// track repository state (files + dirs) as we go
	files := map[string]bool{}
	dirs := map[string]bool{} // dirs currently present in the repository

	mapFH, err := os.OpenFile(mapFile, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0644)
	if err != nil {
		fail("map file: %v", err)
	}
	defer mapFH.Close()

	rev := 1

	// ---- phase 1 (parallel): compute the change set for every commit ----
	type prep struct {
		idx     int
		changes []change
		err     error
	}
	results := make(chan prep, runtime.NumCPU()*2)
	go func() {
		var wg sync.WaitGroup
		sem := make(chan struct{}, runtime.NumCPU())
		for i, info := range chain {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, info *commitInfo) {
				defer wg.Done()
				defer func() { <-sem }()
				curTree, err := info.commit.Tree()
				if err != nil {
					results <- prep{i, nil, err}
					return
				}
				changes, _, err := changesFor(repo, info, curTree)
				results <- prep{i, changes, err}
			}(i, info)
		}
		wg.Wait()
		close(results)
	}()

	// ---- phase 2 (sequential): emit revisions, keeping order ----
	next := 0
	pending := map[int]prep{}
	genStart := time.Now()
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
			if p.err != nil {
				fail("commit %s: diff: %v", info.sha[:min(8, len(info.sha))], p.err)
			}
			i := p.idx
			short := info.sha[:min(8, len(info.sha))]
			subject := strings.TrimSpace(strings.SplitN(info.commit.Message, "\n", 2)[0])
			fmt.Printf("[%d/%d] %s %s\n", i+1, total, short, subject)
			changes := p.changes

			// compute the new file set and dir set
			newFiles := map[string]bool{}
			for f := range files {
				newFiles[f] = true
			}
			for _, c := range changes {
				if c.st == "A" {
					newFiles[c.path] = true
				} else if c.st == "D" {
					delete(newFiles, c.path)
				}
			}
			newDirs := map[string]bool{}
			for f := range newFiles {
				for d := filepath.Dir(f); d != "." && d != "/"; d = filepath.Dir(d) {
					newDirs[d] = true
				}
			}

			// dirs to delete: currently in repo, empty in the new tree,
			// and not nested under another deleted dir
			toDelete := map[string]bool{}
			for d := range dirs {
				if !newDirs[d] {
					toDelete[d] = true
				}
			}
			for d := range toDelete {
				for p2 := filepath.Dir(d); p2 != "." && p2 != "/"; p2 = filepath.Dir(p2) {
					if toDelete[p2] {
						delete(toDelete, d)
						break
					}
				}
			}
			// dirs to add: in the new tree, not yet in the repo
			toAdd := map[string]bool{}
			for d := range newDirs {
				if !dirs[d] {
					toAdd[d] = true
				}
			}

			rev++
			author := info.commit.Author.Name
			if author == "" {
				author = "unknown"
			}
			date := info.commit.Author.When.UTC().Format("2006-01-02T15:04:05.000000Z")
			msg := normalizeLF(strings.TrimRight(info.commit.Message, "\n"))

			hasNodes := len(changes) > 0 || len(toDelete) > 0 || len(toAdd) > 0
			err = w.revision(rev, author, date, msg, func() error {
				if !hasNodes {
					return nil
				}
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
				// phase 2: dir deletes, deepest first
				var delDirs []string
				for d := range toDelete {
					delDirs = append(delDirs, "trunk/"+d)
				}
				sort.Slice(delDirs, func(i, j int) bool { return depth(delDirs[i]) > depth(delDirs[j]) })
				for _, p := range delDirs {
					if err := w.nodeDelete(p); err != nil {
						return err
					}
				}
				// phase 3: dir adds, shallowest first
				var addDirs []string
				for d := range toAdd {
					addDirs = append(addDirs, "trunk/"+d)
				}
				sort.Slice(addDirs, func(i, j int) bool { return depth(addDirs[i]) < depth(addDirs[j]) })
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
					execProp := c.newMode == "100755"
					hadExec := c.st == "M" && c.oldMode == "100755"
					propChange := execProp != hadExec // add: execProp=true vs hadExec=false -> emit props
					if err := w.nodeFile("trunk/"+c.path, c.st == "A", execProp, propChange, c.content); err != nil {
						return err
					}
				}
				return nil
			})
			if err != nil {
				fail("dump commit %s: %v", short, err)
			}
			fmt.Fprintf(mapFH, "%d\t%s\n", rev, info.sha)
			files, dirs = newFiles, newDirs
		}
	}
	fmt.Printf("== dump generated (%d revisions) in %s\n", rev, time.Since(genStart).Round(time.Millisecond))

	dumpFile.Close()

	// load into a fresh repository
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
	fmt.Printf("== loaded %d revisions into %s\n", rev, svnRepoDir)
}

func normalizeLF(s string) string {
	// svn:log (and all svn properties) must use LF line endings
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.ReplaceAll(s, "\r", "\n")
}

func nowISO() string {
	// deterministic-ish marker time for the synthetic layout revision
	return "2026-01-01T00:00:00.000000Z"
}

func depth(p string) int {
	return strings.Count(p, "/")
}

func openChain(gitRepo, branch string) (*git.Repository, []*commitInfo, error) {
	repo, err := git.PlainOpen(gitRepo)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot open git repo %s: %w", gitRepo, err)
	}
	ref, err := repo.Reference(plumbing.NewBranchReferenceName(branch), true)
	if err != nil {
		return nil, nil, fmt.Errorf("cannot resolve branch %q: %w", branch, err)
	}
	var chain []*commitInfo
	h := ref.Hash()
	for {
		c, err := repo.CommitObject(h)
		if err != nil {
			return nil, nil, fmt.Errorf("cannot read commit %s: %w", h, err)
		}
		info := &commitInfo{sha: h.String(), commit: c}
		if c.NumParents() > 0 {
			info.prev = c.ParentHashes[0].String()
		}
		chain = append(chain, info)
		if c.NumParents() == 0 {
			break
		}
		h = c.ParentHashes[0]
	}
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return repo, chain, nil
}

// ---- dump writer ----

type dumpWriter struct {
	f   *os.File
	buf []byte
}

func newDumpWriter(f *os.File) *dumpWriter {
	w := &dumpWriter{f: f}
	w.buf = append(w.buf, "SVN-fs-dump-format-version: 2\n\n"...)
	return w
}

type kv struct{ k, v string }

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
		w.f.Write(w.buf)
		w.buf = w.buf[:0]
	}
}

// revision writes a revision record (revprops + node body).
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

// nodeFile emits a file add/change node. propChange controls whether the
// property block is present (always true for adds, true for changes when the
// executable bit flips); text may be nil for a prop-only change.
func (w *dumpWriter) nodeFile(path string, add, execProp, propChange bool, text []byte) error {
	action := "change"
	if add {
		action = "add"
	}
	props := propsBody(nil)
	if execProp && propChange {
		props = propsBody([]kv{{"svn:executable", "*"}})
	}
	hasText := text != nil
	var extra []string
	if hasText {
		sum := md5.Sum(text)
		sum1 := sha1.Sum(text)
		extra = append(extra,
			fmt.Sprintf("Text-content-md5: %s", hex.EncodeToString(sum[:])),
			fmt.Sprintf("Text-content-sha1: %s", hex.EncodeToString(sum1[:])))
	}
	if propChange {
		extra = append(extra, fmt.Sprintf("Prop-content-length: %d", len(props)))
	}
	if hasText {
		extra = append(extra, fmt.Sprintf("Text-content-length: %d", len(text)))
	}
	bodyLen := 0
	if propChange {
		bodyLen += len(props)
	}
	if hasText {
		bodyLen += len(text)
	}
	w.nodeHeader(path, "file", action, extra, bodyLen)
	if propChange {
		w.buf = append(w.buf, props...)
	}
	if hasText {
		w.buf = append(w.buf, text...)
	}
	w.buf = append(w.buf, '\n', '\n')
	return nil
}
