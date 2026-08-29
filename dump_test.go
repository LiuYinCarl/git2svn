// Tests for the dump path (dump.go): writer unit tests plus an end-to-end
// integration test that loads the generated dump with svnadmin and compares
// the resulting repository against the git fixture (skipped when subversion
// is not installed).
package main

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-git/go-git/v5/plumbing/filemode"
)

// ---- pure helpers ----

func TestNormalizeLF(t *testing.T) {
	if got := normalizeLF("a\r\nb\rc"); got != "a\nb\nc" {
		t.Errorf("normalizeLF = %q", got)
	}
	if got := normalizeLF("plain\n"); got != "plain\n" {
		t.Errorf("normalizeLF should be a no-op for LF: %q", got)
	}
}

func TestPropsBody(t *testing.T) {
	if got := string(propsBody(nil)); got != "PROPS-END\n" {
		t.Errorf("empty props = %q", got)
	}
	got := string(propsBody([]kv{{"svn:executable", "*"}}))
	want := "K 14\nsvn:executable\nV 1\n*\nPROPS-END\n"
	if got != want {
		t.Errorf("propsBody = %q, want %q", got, want)
	}
}

// ---- dump writer ----

func TestDumpWriterRevision(t *testing.T) {
	var buf bytes.Buffer
	w := newDumpWriter(&buf)
	if err := w.revision(1, "author", "2026-01-01T00:00:00.000000Z", "hello", nil); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{
		"SVN-fs-dump-format-version: 2\n\n",
		"Revision-number: 1\n",
		"K 10\nsvn:author\nV 6\nauthor\n",
		"K 8\nsvn:date\nV 27\n2026-01-01T00:00:00.000000Z\n",
		"K 7\nsvn:log\nV 5\nhello\n",
		"PROPS-END\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("revision output missing %q\n%s", want, out)
		}
	}
	// Prop-content-length must equal Content-length and match the body
	pl := lineValue(t, out, "Prop-content-length")
	cl := lineValue(t, out, "Content-length")
	if pl != cl {
		t.Errorf("Prop-content-length %s != Content-length %s", pl, cl)
	}
}

func TestDumpWriterNodeFile(t *testing.T) {
	var buf bytes.Buffer
	w := newDumpWriter(&buf)
	text := []byte("hello\n")
	if err := w.nodeFile("trunk/a.txt", true, []kv{{"svn:executable", "*"}}, text); err != nil {
		t.Fatal(err)
	}
	w.flush()
	out := buf.String()
	sum := md5.Sum(text)
	if !strings.Contains(out, "Node-kind: file\nNode-action: add\n") {
		t.Errorf("missing node header:\n%s", out)
	}
	if !strings.Contains(out, "Text-content-md5: "+hex.EncodeToString(sum[:])) {
		t.Errorf("missing md5:\n%s", out)
	}
	if got := lineValue(t, out, "Text-content-length"); got != "6" {
		t.Errorf("Text-content-length = %s", got)
	}
	// body must be props + text with the declared total length
	idx := strings.Index(out, "Content-length: 42\n\n")
	body := strings.TrimSuffix(out[idx+len("Content-length: 42\n\n"):], "\n\n")
	want := "K 14\nsvn:executable\nV 1\n*\nPROPS-END\nhello\n"
	if body != want {
		t.Errorf("body = %q, want %q", body, want)
	}
	if got := lineValue(t, out, "Content-length"); got != "42" { // 36 bytes props + 6 bytes text
		t.Errorf("Content-length = %s", got)
	}
}

func TestDumpWriterNodeFilePropOnly(t *testing.T) {
	// removing svn:executable = a change node with an empty props block
	var buf bytes.Buffer
	w := newDumpWriter(&buf)
	if err := w.nodeFile("trunk/a.txt", false, []kv{}, nil); err != nil {
		t.Fatal(err)
	}
	w.flush()
	out := buf.String()
	if strings.Contains(out, "Text-content-length") {
		t.Errorf("prop-only change must not carry text:\n%s", out)
	}
	if !strings.Contains(out, "Prop-content-length: 10\nContent-length: 10\n\nPROPS-END\n") {
		t.Errorf("expected empty props block:\n%s", out)
	}
}

func lineValue(t *testing.T, out, key string) string {
	t.Helper()
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, key+": ") {
			return strings.TrimPrefix(line, key+": ")
		}
	}
	t.Fatalf("no %s in:\n%s", key, out)
	return ""
}

// ---- concurrent phase 1 ----

// TestGenerateDumpConcurrent hammers the parallel change-set phase against a
// packed repository.  Reading one go-git *git.Repository from many goroutines
// races inside packfile access (shared scanner, pack-handle cache, delta-base
// cache) and fails with spurious "object not found" errors; generateDump
// therefore gives every worker its own repository handle.  Run with -race.
func TestGenerateDumpConcurrent(t *testing.T) {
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
	git("init", "-q", "-b", "main")
	git("config", "user.email", "t@t")
	git("config", "user.name", "T")

	// enough commits (and delta chains) to keep several workers busy
	const n = 64
	for i := 0; i < n; i++ {
		for j := 0; j < 4; j++ {
			p := filepath.Join(dir, fmt.Sprintf("dir%d/f%d.txt", j, i%8))
			if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(p, []byte(strings.Repeat(fmt.Sprintf("i=%d j=%d\n", i, j), i+1)), 0644); err != nil {
				t.Fatal(err)
			}
		}
		git("add", "-A")
		git("commit", "-q", "-m", fmt.Sprintf("c%d", i))
	}
	// force all objects into a packfile: the race this guards against only
	// shows on packed storage
	git("repack", "-a", "-d", "-q")
	git("prune-packed", "-q")

	_, chain, err := openChain(dir, "main")
	if err != nil {
		t.Fatal(err)
	}

	var d1 bytes.Buffer
	revs, err := generateDump(dir, chain, newDumpWriter(&d1), nil)
	if err != nil {
		t.Fatal(err)
	}
	if want := len(chain) + 1; revs != want {
		t.Fatalf("generated %d revisions, want %d", revs, want)
	}

	// the parallel phase must stay deterministic: a second run is byte-equal
	var d2 bytes.Buffer
	if _, err := generateDump(dir, chain, newDumpWriter(&d2), nil); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(d1.Bytes(), d2.Bytes()) {
		t.Error("two generateDump runs produced different output")
	}
}

// ---- end-to-end: generateDump -> svnadmin load -> compare with git ----

func TestGenerateDumpEndToEnd(t *testing.T) {
	if _, err := exec.LookPath("svnadmin"); err != nil {
		t.Skip("svnadmin not installed")
	}
	dir, _ := buildFixture(t)
	repo, chain, err := openChain(dir, "main")
	if err != nil {
		t.Fatal(err)
	}

	// generate the dump in memory
	var dump bytes.Buffer
	revs, err := generateDump(dir, chain, newDumpWriter(&dump), nil)
	if err != nil {
		t.Fatal(err)
	}
	wantRevs := len(chain) + 1 // +1 for the layout revision
	if revs != wantRevs {
		t.Fatalf("generated %d revisions, want %d", revs, wantRevs)
	}

	// load into a fresh repository
	repoDir := t.TempDir()
	if out, err := exec.Command("svnadmin", "create", repoDir).CombinedOutput(); err != nil {
		t.Fatalf("svnadmin create: %v\n%s", err, out)
	}
	cmd := exec.Command("svnadmin", "load", repoDir)
	cmd.Stdin = &dump
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("svnadmin load: %v\n%s", err, out)
	}
	url := "file://" + repoDir

	// the HEAD tree must match the git HEAD tree exactly
	head := chain[len(chain)-1]
	cur, err := head.commit.Tree()
	if err != nil {
		t.Fatal(err)
	}
	wantFiles := map[string]string{} // path -> expected svn cat content
	wantExec := map[string]bool{}
	wantSpecial := map[string]bool{}
	iter := cur.Files()
	for {
		f, err := iter.Next()
		if err != nil {
			break
		}
		if f.Mode.String() == "160000" {
			continue
		}
		blob, err := repo.BlobObject(f.Hash)
		if err != nil {
			t.Fatal(err)
		}
		r, err := blob.Reader()
		if err != nil {
			t.Fatal(err)
		}
		b, err := io.ReadAll(r)
		r.Close()
		if err != nil {
			t.Fatal(err)
		}
		if f.Mode == filemode.Symlink {
			// svn stores symlinks as special files with content "link <target>"
			wantFiles[f.Name] = "link " + string(b)
			wantSpecial[f.Name] = true
		} else {
			wantFiles[f.Name] = string(b)
		}
		wantExec[f.Name] = f.Mode == filemode.Executable
	}

	svn := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("svn", append(args, url+"/trunk")...).Output()
		if err != nil {
			t.Fatalf("svn %v: %v", args, err)
		}
		return string(out)
	}
	gotFiles := map[string]string{}
	for _, line := range strings.Split(svn("ls", "-R"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasSuffix(line, "/") {
			continue
		}
		out, err := exec.Command("svn", "cat", url+"/trunk/"+line).Output()
		if err != nil {
			t.Fatalf("svn cat %s: %v", line, err)
		}
		gotFiles[line] = string(out)
	}
	if len(gotFiles) != len(wantFiles) {
		t.Fatalf("file count differs: svn=%d git=%d", len(gotFiles), len(wantFiles))
	}
	for p, content := range wantFiles {
		if gotFiles[p] != content {
			t.Errorf("content of %s differs", p)
		}
	}

	// svn props must match git modes: svn:executable vs 100755,
	// svn:special vs symlinks (120000)
	for p := range wantFiles {
		out, err := exec.Command("svn", "propget", "svn:executable", url+"/trunk/"+p).Output()
		got := err == nil && strings.Contains(string(out), "*")
		if got != wantExec[p] {
			t.Errorf("exec prop of %s: svn=%v git=%v", p, got, wantExec[p])
		}
		out, err = exec.Command("svn", "propget", "svn:special", url+"/trunk/"+p).Output()
		got = err == nil && strings.Contains(string(out), "*")
		if got != wantSpecial[p] {
			t.Errorf("special prop of %s: svn=%v git=%v", p, got, wantSpecial[p])
		}
	}

	// dates are preserved: HEAD revision date equals the git commit date
	headDate := head.commit.Author.When.UTC().Format("2006-01-02T15:04:05.000000Z")
	out, err := exec.Command("svn", "log", "-r", "HEAD", "-v", "--xml", url).Output()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(out), headDate) {
		t.Errorf("svn HEAD date %q not found in log:\n%s", headDate, out)
	}

	// a real checkout must materialize the symlink (not a regular-file copy)
	wc := filepath.Join(t.TempDir(), "wc")
	if out, err := exec.Command("svn", "co", "-q", url+"/trunk", wc).CombinedOutput(); err != nil {
		t.Fatalf("svn co: %v\n%s", err, out)
	}
	linkTarget, err := os.Readlink(filepath.Join(wc, "feat-link"))
	if err != nil {
		t.Fatalf("feat-link is not a symlink after checkout: %v", err)
	}
	if linkTarget != "feat.txt" {
		t.Errorf("feat-link -> %q, want feat.txt", linkTarget)
	}
}
