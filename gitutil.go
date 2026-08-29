// gitutil.go — the git side of the conversion, read entirely in-process with
// go-git (no per-commit git subprocesses).
//
// The core concept is the "first-parent chain": the linear history of a
// branch's mainline (each merge contributes only its net change against its
// first parent).  Every commit in that chain becomes one SVN revision.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"sort"

	git "github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/go-git/go-git/v5/utils/merkletrie"
)

// commitInfo describes one commit of the first-parent chain.
type commitInfo struct {
	sha    string
	prev   string // first-parent sha; "" for the root commit
	commit *object.Commit
}

// change is a single path-level change between two trees.
type change struct {
	path    string
	st      string // "A" added / "M" modified / "D" deleted
	oldMode string // octal like "100644", "100755"; "000000" for adds
	newMode string // "000000" for deletes
	binary  bool
	content []byte // new file content for A/M; nil for D
}

// openChain resolves the branch and returns its first-parent chain, oldest first.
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
	for h := ref.Hash(); ; {
		c, err := repo.CommitObject(h)
		if err != nil {
			// Shallow-clone boundary: the parent object is simply absent,
			// so the last readable commit becomes the chain's root (its
			// whole tree is emitted as additions) instead of failing.
			if errors.Is(err, plumbing.ErrObjectNotFound) && len(chain) > 0 {
				chain[len(chain)-1].prev = ""
				break
			}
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
	// the walk above goes newest -> oldest; reverse for oldest -> newest
	for i, j := 0, len(chain)-1; i < j; i, j = i+1, j-1 {
		chain[i], chain[j] = chain[j], chain[i]
	}
	return repo, chain, nil
}

// changesFor computes the A/M/D list for a commit vs its first parent
// (or vs the empty tree for the root commit).  It also returns the set of
// directories present in the previous tree — the repo state — which the
// working-copy mode needs to compute commit targets.
//
// Three git quirks are handled here:
//   - renames come back as Modify with differing paths; SVN gets D+A
//   - file<->symlink type changes cannot flip a node's type in place; D+A
//   - git submodules (gitlink entries) cannot be represented in SVN; skipped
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
	dirsOf := func(t *object.Tree) (map[string]bool, error) {
		dirs := map[string]bool{}
		iter := t.Files()
		for {
			f, err := iter.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, err
			}
			for d := filepath.Dir(f.Name); d != "." && d != "/"; d = filepath.Dir(d) {
				dirs[d] = true
			}
		}
		return dirs, nil
	}
	empty := func(m filemode.FileMode) bool { return m == filemode.Submodule }

	var out []change
	if info.prev == "" {
		// root commit: the whole tree is one big addition
		iter := curTree.Files()
		for {
			f, err := iter.Next()
			if err == io.EOF {
				break
			}
			if err != nil {
				return nil, nil, err
			}
			if empty(f.Mode) {
				continue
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
	existing, err := dirsOf(prevTree)
	if err != nil {
		return nil, nil, err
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
			// go-git reports renames as Modify with differing paths
			if empty(c.From.TreeEntry.Mode) || empty(c.To.TreeEntry.Mode) {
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
		ch := change{path: path, oldMode: modeString(c.From.TreeEntry.Mode), newMode: modeString(c.To.TreeEntry.Mode)}
		switch action {
		case merkletrie.Insert:
			if empty(c.To.TreeEntry.Mode) {
				continue
			}
			ch.st = "A"
			content, err := read(c.To.TreeEntry.Hash)
			if err != nil {
				return nil, nil, err
			}
			ch.content = content
			ch.binary = isBinary(content)
		case merkletrie.Delete:
			if empty(c.From.TreeEntry.Mode) {
				continue
			}
			ch.st = "D"
		case merkletrie.Modify:
			if empty(c.From.TreeEntry.Mode) || empty(c.To.TreeEntry.Mode) {
				continue
			}
			fromMode := modeString(c.From.TreeEntry.Mode)
			toMode := modeString(c.To.TreeEntry.Mode)
			if (fromMode == "120000") != (toMode == "120000") {
				// file<->symlink type change: SVN cannot flip a node's type
				// in place, so emit a replace (delete + add of the same path)
				content, err := read(c.To.TreeEntry.Hash)
				if err != nil {
					return nil, nil, err
				}
				out = append(out,
					change{path: path, st: "D", oldMode: fromMode, newMode: "000000"},
					change{path: path, st: "A", oldMode: "000000", newMode: toMode, binary: isBinary(content), content: content},
				)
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

// modeString maps a go-git file mode to the octal string used by git/SVN.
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

// isBinary applies git's heuristic: a file is binary if it contains a NUL
// byte within its first 8000 bytes.
func isBinary(b []byte) bool {
	n := len(b)
	if n > 8000 {
		n = 8000
	}
	return bytes.IndexByte(b[:n], 0) >= 0
}

// hasDirFileConflict reports whether a commit turns a directory into a file
// or a file into a directory (A path that has D paths below it, or vice versa).
// SVN cannot express such a replacement through `svn patch`, so these commits
// go through the manual sync path in working-copy mode.
//
// Equivalent to the naive "for every A/D path, scan every path below it" scan,
// but walks each path's own ancestors instead: O(n * depth), not O(n^2).
func hasDirFileConflict(changes []change) bool {
	adPaths := map[string]bool{}
	for _, c := range changes {
		if c.st == "A" || c.st == "D" {
			adPaths[c.path] = true
		}
	}
	if len(adPaths) == 0 {
		return false
	}
	for _, c := range changes {
		for d := filepath.Dir(c.path); d != "." && d != "/"; d = filepath.Dir(d) {
			if adPaths[d] {
				return true
			}
		}
	}
	return false
}
