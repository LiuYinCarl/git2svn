// git2svn converts a git branch's full first-parent history into a simulated
// SVN repository: every git commit becomes one SVN revision.
//
// Two conversion modes:
//
//	dump (recommended): generate the whole history as an SVN dump in-process
//	  and load it with a single `svnadmin load`.  Fast (~26 revs/s on a
//	  real project), preserves real git commit dates, atomic.
//
//	working copy (default): apply each commit to an SVN working copy with
//	  `svn patch` + `svn commit`.  Slower, but resumable and WC-based.
//
// Usage:
//
//	git2svn dump <git-repo> <svn-repo-dir> <branch> [map-file]
//	git2svn <git-repo> <svn-repo-dir> [branch] [map-file] [wc-dir]
package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// version is injected at build time via -ldflags "-X main.version=...".
var version = "dev"

func main() {
	if len(os.Args) >= 2 && (os.Args[1] == "--version" || os.Args[1] == "-v") {
		fmt.Println("git2svn " + version)
		return
	}
	if len(os.Args) >= 2 && os.Args[1] == "dump" {
		runDump(os.Args[2:])
		return
	}
	runWC(os.Args[1:])
}

// runDump handles: git2svn dump <git-repo> <svn-repo-dir> <branch> [map-file]
func runDump(args []string) {
	if len(args) < 3 {
		usage()
		os.Exit(2)
	}
	mapFile := defaultMapFile(args[0])
	if len(args) > 3 {
		mapFile = args[3]
	}
	dumpMode(args[0], args[1], args[2], mapFile)
}

// runWC handles: git2svn <git-repo> <svn-repo-dir> [branch] [map-file] [wc-dir]
func runWC(args []string) {
	if len(args) < 2 {
		usage()
		os.Exit(2)
	}
	svnRepoDir, err := filepath.Abs(args[1])
	if err != nil {
		fail("bad svn repo path: %v", err)
	}
	branch := "unstable"
	if len(args) > 2 {
		branch = args[2]
	}
	mapFile := defaultMapFile(args[0])
	if len(args) > 3 {
		mapFile = args[3]
	}
	wcDir := filepath.Join(filepath.Dir(args[0]), "git2svn-wc")
	if len(args) > 4 {
		wcDir = args[4]
	}
	wcMode(args[0], svnRepoDir, branch, mapFile, wcDir)
}

// defaultMapFile places the rev<->sha map next to the git repo by default.
func defaultMapFile(gitRepo string) string {
	return filepath.Join(filepath.Dir(gitRepo), "git2svn-map.txt")
}

func usage() {
	fmt.Fprintf(os.Stderr, `git2svn %s — convert a git branch's full history into a simulated SVN repository

usage:
  git2svn dump <git-repo> <svn-repo-dir> <branch> [map-file]   (fast path)
  git2svn <git-repo> <svn-repo-dir> [branch] [map-file] [wc-dir]  (working copy)
  git2svn --version
`, version)
}

// fail prints a fatal error and exits non-zero.
func fail(format string, a ...any) {
	fmt.Fprintf(os.Stderr, "FATAL: "+format+"\n", a...)
	os.Exit(1)
}
