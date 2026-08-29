// Tests for the git layer (gitutil.go).  The fixture repository is built
// with the git CLI (skipped when git is unavailable) and read back with
// go-git, so the tests exercise the same code paths as the real tool.
package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/filemode"
)

// ---- fixture ----

// buildFixture creates a git repo covering the interesting change kinds:
// adds, modifies, deletes, a rename, a mode change, a binary file, symlink
// adds/retargets/type-changes, an empty commit and a merge.  It returns the
// repo dir and the first-parent shas (oldest first).
func buildFixture(t *testing.T) (string, []string) {
	t.Helper()
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	dir := t.TempDir()
	git := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	write := func(name, content string) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0644); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(msg string) {
		t.Helper()
		git("add", "-A")
		git("commit", "-q", "-m", msg)
	}

	git("init", "-q", "-b", "main")
	git("config", "user.email", "t@t")
	git("config", "user.name", "T")

	// c1 (root): text, executable, nested file, binary, symlink
	write("a.txt", "a1\n")
	write("run.sh", "#!/bin/sh\necho hi\n")
	os.Chmod(filepath.Join(dir, "run.sh"), 0755)
	write("dir/c.txt", "c1\n")
	write("bin.dat", "\x00\x01\x02bin\xff")
	if err := os.Symlink("a.txt", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	commit("c1")

	// c2: modify + add + chmod +x + symlink retarget
	write("a.txt", "a2\n")
	write("d.txt", "d1\n")
	os.Chmod(filepath.Join(dir, "dir/c.txt"), 0755)
	os.Remove(filepath.Join(dir, "link"))
	if err := os.Symlink("run.sh", filepath.Join(dir, "link")); err != nil {
		t.Fatal(err)
	}
	commit("c2")

	// c3: delete + rename (dir/c.txt -> dir/c2.txt, content changed) + symlink -> file
	os.Remove(filepath.Join(dir, "run.sh"))
	if err := os.Rename(filepath.Join(dir, "dir/c.txt"), filepath.Join(dir, "dir/c2.txt")); err != nil {
		t.Fatal(err)
	}
	write("dir/c2.txt", "c2\n")
	os.Remove(filepath.Join(dir, "link"))
	write("link", "now-regular\n")
	commit("c3")

	// c4: empty commit
	git("commit", "--allow-empty", "-q", "-m", "c4 empty")

	// c5: merge a feature branch that adds one file and one symlink
	git("checkout", "-q", "-b", "feat")
	write("feat.txt", "f1\n")
	if err := os.Symlink("feat.txt", filepath.Join(dir, "feat-link")); err != nil {
		t.Fatal(err)
	}
	commit("c5 feat")
	git("checkout", "-q", "main")
	git("merge", "-q", "--no-ff", "feat", "-m", "c6 merge")

	git("log", "--format=%H", "--reverse", "--first-parent", "main")
	out, err := exec.Command("git", "-C", dir, "log", "--format=%H", "--reverse", "--first-parent", "main").Output()
	if err != nil {
		t.Fatal(err)
	}
	shas := strings.Fields(string(out))
	return dir, shas
}

// ---- changesFor ----

func TestChangesFor(t *testing.T) {
	dir, shas := buildFixture(t)
	repo, chain, err := openChain(dir, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != len(shas) {
		t.Fatalf("chain length %d != %d", len(chain), len(shas))
	}
	for i, info := range chain {
		if info.sha != shas[i] {
			t.Fatalf("chain[%d] = %s, want %s", i, info.sha, shas[i])
		}
	}

	// helper: changes of the i-th commit (oldest first)
	got := func(i int) map[string]change {
		t.Helper()
		cur, err := chain[i].commit.Tree()
		if err != nil {
			t.Fatal(err)
		}
		changes, _, err := changesFor(repo, chain[i], cur)
		if err != nil {
			t.Fatal(err)
		}
		m := map[string]change{}
		for _, c := range changes {
			m[c.path] = c
		}
		return m
	}
	byPath := func(m map[string]change, p string) change {
		t.Helper()
		c, ok := m[p]
		if !ok {
			t.Fatalf("commit %d: expected change for %s, got %v", 0, p, keys(m))
		}
		return c
	}

	// c1: everything added
	c1 := got(0)
	if len(c1) != 5 {
		t.Fatalf("c1: want 5 changes, got %d (%v)", len(c1), keys(c1))
	}
	if c := byPath(c1, "run.sh"); c.st != "A" || c.newMode != "100755" {
		t.Errorf("run.sh: %+v", c)
	}
	if c := byPath(c1, "bin.dat"); !c.binary {
		t.Errorf("bin.dat should be binary: %+v", c)
	}
	if c := byPath(c1, "link"); c.st != "A" || c.newMode != "120000" || string(c.content) != "a.txt" {
		t.Errorf("link: %+v", c)
	}

	// c2: modify + add + chmod + symlink retarget
	c2 := got(1)
	if c := byPath(c2, "a.txt"); c.st != "M" || string(c.content) != "a2\n" {
		t.Errorf("a.txt: %+v", c)
	}
	if c := byPath(c2, "d.txt"); c.st != "A" {
		t.Errorf("d.txt: %+v", c)
	}
	if c := byPath(c2, "dir/c.txt"); c.st != "M" || c.oldMode != "100644" || c.newMode != "100755" {
		t.Errorf("dir/c.txt mode change: %+v", c)
	}
	if c := byPath(c2, "link"); c.st != "M" || c.oldMode != "120000" || c.newMode != "120000" || string(c.content) != "run.sh" {
		t.Errorf("link retarget: %+v", c)
	}

	// c3: delete + rename (rename becomes D+A) + symlink->file replace
	c3 := got(2)
	if c := byPath(c3, "run.sh"); c.st != "D" {
		t.Errorf("run.sh: %+v", c)
	}
	if c := byPath(c3, "dir/c.txt"); c.st != "D" {
		t.Errorf("dir/c.txt should be deleted by rename: %+v", c)
	}
	if c := byPath(c3, "dir/c2.txt"); c.st != "A" || string(c.content) != "c2\n" {
		t.Errorf("dir/c2.txt: %+v", c)
	}
	// the symlink->file type change must appear as exactly one D + one A at
	// the same path (the map helper would collapse them, so scan the slice)
	{
		cur, err := chain[2].commit.Tree()
		if err != nil {
			t.Fatal(err)
		}
		raw, _, err := changesFor(repo, chain[2], cur)
		if err != nil {
			t.Fatal(err)
		}
		del, add := 0, 0
		for _, c := range raw {
			if c.path != "link" {
				continue
			}
			switch c.st {
			case "D":
				del++
				if c.oldMode != "120000" {
					t.Errorf("link D: %+v", c)
				}
			case "A":
				add++
				if c.newMode != "100644" || string(c.content) != "now-regular\n" {
					t.Errorf("link A: %+v", c)
				}
			}
		}
		if del != 1 || add != 1 {
			t.Errorf("symlink->file: want 1 D + 1 A for link, got %d + %d (%v)", del, add, raw)
		}
	}

	// c4: empty commit -> no changes
	if c := got(3); len(c) != 0 {
		t.Errorf("c4 should be empty: %v", keys(c))
	}

	// c5: merge brings feat.txt and the feat-link symlink
	c5 := got(4)
	if c := byPath(c5, "feat.txt"); c.st != "A" {
		t.Errorf("feat.txt: %+v", c)
	}
	if c := byPath(c5, "feat-link"); c.st != "A" || c.newMode != "120000" {
		t.Errorf("feat-link: %+v", c)
	}
}

func keys(m map[string]change) []string {
	var k []string
	for p := range m {
		k = append(k, p)
	}
	return k
}

// TestOpenChainShallowClone exercises the shallow-clone boundary: the
// oldest readable commit must become the chain root instead of failing
// with "object not found".
func TestOpenChainShallowClone(t *testing.T) {
	dir, shas := buildFixture(t)
	// --depth only applies over a transport (file://); a plain local
	// clone would hardlink the whole object store
	clone := filepath.Join(t.TempDir(), "clone")
	cmd := exec.Command("git", "clone", "-q", "--depth", "3", "--single-branch", "file://"+dir, clone)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git clone: %v\n%s", err, out)
	}
	_, chain, err := openChain(clone, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(chain) != 3 {
		t.Fatalf("want the 3 newest first-parent commits, got %d", len(chain))
	}
	for i, info := range chain {
		if info.sha != shas[len(shas)-3+i] {
			t.Fatalf("chain[%d] = %s, want %s", i, info.sha, shas[len(shas)-3+i])
		}
	}
	// the oldest commit of the truncated chain becomes the new root
	if chain[0].prev != "" {
		t.Fatalf("boundary commit should become the root, prev=%q", chain[0].prev)
	}
}

// ---- small pure helpers ----

func TestModeString(t *testing.T) {
	cases := []struct {
		m    filemode.FileMode
		want string
	}{
		{filemode.Regular, "100644"},
		{filemode.Deprecated, "100644"},
		{filemode.Executable, "100755"},
		{filemode.Symlink, "120000"},
		{filemode.Submodule, "160000"},
	}
	for _, c := range cases {
		if got := modeString(c.m); got != c.want {
			t.Errorf("modeString(%o) = %s, want %s", c.m, got, c.want)
		}
	}
}

func TestIsBinary(t *testing.T) {
	if isBinary(nil) {
		t.Error("empty is not binary")
	}
	if isBinary([]byte("hello\nworld")) {
		t.Error("plain text is not binary")
	}
	if !isBinary([]byte("a\x00b")) {
		t.Error("NUL byte should be binary")
	}
	// NUL beyond the 8000-byte inspection window is not detected
	long := bytes.Repeat([]byte("a"), 9000)
	long[8500] = 0
	if isBinary(long) {
		t.Error("NUL beyond window should not count")
	}
}

func TestHasDirFileConflict(t *testing.T) {
	dirToFile := []change{{path: "dir/x.txt", st: "D"}, {path: "dir", st: "A"}}
	if !hasDirFileConflict(dirToFile) {
		t.Error("dir->file should conflict")
	}
	fileToDir := []change{{path: "plain", st: "D"}, {path: "plain/c.txt", st: "A"}}
	if !hasDirFileConflict(fileToDir) {
		t.Error("file->dir should conflict")
	}
	normal := []change{{path: "a.txt", st: "M"}, {path: "b.txt", st: "A"}}
	if hasDirFileConflict(normal) {
		t.Error("plain changes should not conflict")
	}
}
