package testrun

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"
)

// Git is the git access `test run` needs. ExecGit runs the git binary; tests
// use it on temp repos.
type Git interface {
	// RepoRoot is the absolute path of the working tree's top level.
	RepoRoot() (string, error)
	// CurrentBranch is the checked-out branch, or "HEAD" when detached.
	CurrentBranch() (string, error)
	// RevParse resolves a revision to a full SHA.
	RevParse(rev string) (string, error)
	// ShowFile returns a file's content at a commit; ok is false when the
	// file isn't in that commit.
	ShowFile(sha, path string) (data []byte, ok bool, err error)
	// ListFiles lists every file in a commit.
	ListFiles(sha string) ([]string, error)
	// Uncommitted lists repo-relative paths with uncommitted changes,
	// including untracked files that aren't ignored.
	Uncommitted() ([]string, error)
	// IsAncestor reports whether sha is reachable from ref. A missing ref
	// is not an error: it returns false.
	IsAncestor(sha, ref string) (bool, error)
	// RemoteBranchHead asks the remote for a branch's head (git ls-remote).
	RemoteBranchHead(remote, branch string) (string, error)
	// RemoteBranchesContaining lists remote-tracking branches (without the
	// remote prefix) whose history contains sha.
	RemoteBranchesContaining(remote, sha string) ([]string, error)
	// DefaultBranch is the remote's default branch, e.g. "main".
	DefaultBranch(remote string) (string, error)
	// MergeBase returns the best common ancestor of two revisions.
	MergeBase(a, b string) (string, error)
	// ChangedFiles lists files that differ between base and sha.
	ChangedFiles(base, sha string) ([]ChangedFile, error)
	// RemoteURL returns a remote's URL.
	RemoteURL(remote string) (string, error)
	// Push pushes sha to the remote branch.
	Push(remote, sha, branch string) error
	// CommonDir is the git directory shared by all worktrees.
	CommonDir() (string, error)
}

// ExecGit runs git in Dir.
type ExecGit struct {
	Dir string
}

func (g ExecGit) run(args ...string) (string, error) {
	out, err := g.runBytes(args...)
	return strings.TrimSpace(string(out)), err
}

func (g ExecGit) runBytes(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = g.Dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GIT_OPTIONAL_LOCKS=0", "LC_ALL=C")
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return out, fmt.Errorf("git %s: %s", strings.Join(args, " "), msg)
	}
	return out, nil
}

func (g ExecGit) RepoRoot() (string, error) { return g.run("rev-parse", "--show-toplevel") }

func (g ExecGit) CurrentBranch() (string, error) {
	return g.run("rev-parse", "--abbrev-ref", "HEAD")
}

func (g ExecGit) RevParse(rev string) (string, error) {
	return g.run("rev-parse", "--verify", "--quiet", rev+"^{commit}")
}

func (g ExecGit) ShowFile(sha, path string) ([]byte, bool, error) {
	spec := sha + ":" + path
	if _, err := g.runBytes("cat-file", "-e", spec); err != nil {
		return nil, false, nil
	}
	out, err := g.runBytes("cat-file", "-p", spec)
	if err != nil {
		return nil, false, err
	}
	return out, true, nil
}

func (g ExecGit) ListFiles(sha string) ([]string, error) {
	out, err := g.runBytes("ls-tree", "-r", "-z", "--name-only", "--full-tree", sha)
	if err != nil {
		return nil, err
	}
	return splitNUL(out), nil
}

func (g ExecGit) Uncommitted() ([]string, error) {
	out, err := g.runBytes("status", "--porcelain=v1", "-z", "--untracked-files=all")
	if err != nil {
		return nil, err
	}
	var paths []string
	entries := splitNUL(out)
	for i := 0; i < len(entries); i++ {
		e := entries[i]
		if len(e) < 4 {
			continue
		}
		paths = append(paths, e[3:])
		// Renames and copies carry the original path as the next entry.
		if e[0] == 'R' || e[0] == 'C' {
			if i+1 < len(entries) {
				paths = append(paths, entries[i+1])
			}
			i++
		}
	}
	return paths, nil
}

func (g ExecGit) IsAncestor(sha, ref string) (bool, error) {
	if _, err := g.run("rev-parse", "--verify", "--quiet", ref); err != nil {
		return false, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", "merge-base", "--is-ancestor", sha, ref)
	cmd.Dir = g.Dir
	err := cmd.Run()
	if err == nil {
		return true, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) && ee.ExitCode() == 1 {
		return false, nil
	}
	return false, err
}

func (g ExecGit) RemoteBranchHead(remote, branch string) (string, error) {
	out, err := g.run("ls-remote", "--heads", remote, "refs/heads/"+branch)
	if err != nil {
		return "", err
	}
	if f := strings.Fields(out); len(f) > 0 {
		return f[0], nil
	}
	return "", nil
}

func (g ExecGit) RemoteBranchesContaining(remote, sha string) ([]string, error) {
	out, err := g.run("for-each-ref", "--format=%(refname)", "--contains", sha, "refs/remotes/"+remote+"/")
	if err != nil {
		return nil, err
	}
	var branches []string
	for _, l := range strings.Split(out, "\n") {
		b := strings.TrimPrefix(strings.TrimSpace(l), "refs/remotes/"+remote+"/")
		if b == "" || b == "HEAD" || strings.HasPrefix(l, "refs/remotes/"+remote+"/HEAD") {
			continue
		}
		branches = append(branches, b)
	}
	return branches, nil
}

func (g ExecGit) DefaultBranch(remote string) (string, error) {
	if out, err := g.run("symbolic-ref", "--quiet", "refs/remotes/"+remote+"/HEAD"); err == nil && out != "" {
		return strings.TrimPrefix(out, "refs/remotes/"+remote+"/"), nil
	}
	for _, b := range []string{"main", "master"} {
		if _, err := g.run("rev-parse", "--verify", "--quiet", "refs/remotes/"+remote+"/"+b); err == nil {
			return b, nil
		}
	}
	return "", fmt.Errorf("can't tell the default branch of %s: no %s/HEAD, %s/main or %s/master", remote, remote, remote, remote)
}

func (g ExecGit) MergeBase(a, b string) (string, error) { return g.run("merge-base", a, b) }

func (g ExecGit) ChangedFiles(base, sha string) ([]ChangedFile, error) {
	out, err := g.runBytes("diff", "--name-status", "-z", "--no-renames", base, sha)
	if err != nil {
		return nil, err
	}
	var files []ChangedFile
	entries := splitNUL(out)
	for i := 0; i+1 < len(entries); i += 2 {
		status, p := entries[i], entries[i+1]
		files = append(files, ChangedFile{Path: p, Deleted: strings.HasPrefix(status, "D")})
	}
	return files, nil
}

func (g ExecGit) RemoteURL(remote string) (string, error) {
	return g.run("config", "--get", "remote."+remote+".url")
}

func (g ExecGit) Push(remote, sha, branch string) error {
	_, err := g.run("push", remote, sha+":refs/heads/"+branch)
	return err
}

func (g ExecGit) CommonDir() (string, error) {
	dir, err := g.run("rev-parse", "--git-common-dir")
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dir) {
		dir = filepath.Join(g.Dir, dir)
	}
	return dir, nil
}

func splitNUL(b []byte) []string {
	var out []string
	for _, s := range bytes.Split(b, []byte{0}) {
		if len(s) > 0 {
			out = append(out, string(s))
		}
	}
	return out
}
