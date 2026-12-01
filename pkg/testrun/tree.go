package testrun

import (
	"sort"
	"strings"
)

// Tree is the set of files in one commit, as `git ls-tree -r --name-only`
// lists them. Inputs are checked against the commit, not the working tree.
type Tree struct {
	files  []string // sorted
	isFile map[string]bool
	isDir  map[string]bool
}

// NewTree builds a tree from repo-relative file paths.
func NewTree(files []string) *Tree {
	t := &Tree{isFile: map[string]bool{}, isDir: map[string]bool{}}
	for _, f := range files {
		f = strings.Trim(f, "/")
		if f == "" || t.isFile[f] {
			continue
		}
		t.isFile[f] = true
		t.files = append(t.files, f)
		for d := parentDir(f); d != ""; d = parentDir(d) {
			if t.isDir[d] {
				break
			}
			t.isDir[d] = true
		}
	}
	sort.Strings(t.files)
	return t
}

// HasFile reports whether p is a file in the commit.
func (t *Tree) HasFile(p string) bool { return t.isFile[p] }

// HasDir reports whether p is a directory in the commit. The repo root ("")
// counts as a directory.
func (t *Tree) HasDir(p string) bool { return p == "" || t.isDir[p] }

// Files returns every file in the commit, sorted.
func (t *Tree) Files() []string { return t.files }

// FilesUnder returns the files under dir, sorted. dir "" means all files.
func (t *Tree) FilesUnder(dir string) []string {
	if dir == "" {
		return t.files
	}
	prefix := dir + "/"
	i := sort.SearchStrings(t.files, prefix)
	j := i
	for j < len(t.files) && strings.HasPrefix(t.files[j], prefix) {
		j++
	}
	return t.files[i:j]
}

// Glob returns the files matching a path glob, sorted.
func (t *Tree) Glob(pattern string) []string {
	pattern = strings.Trim(pattern, "/")
	var out []string
	for _, f := range t.FilesUnder(globBase(pattern)) {
		if MatchPath(pattern, f) {
			out = append(out, f)
		}
	}
	return out
}

func parentDir(p string) string {
	i := strings.LastIndex(p, "/")
	if i < 0 {
		return ""
	}
	return p[:i]
}
