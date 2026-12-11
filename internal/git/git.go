package git

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"strings"
)

// WorktreeAdd creates a linked worktree at destPath for the given branch,
// using the repo at sourcePath as the git directory. A local branch is checked
// out directly; otherwise a remote-tracking branch of the same name is used as
// the start point, and failing that the branch is created from HEAD.
func WorktreeAdd(sourcePath, destPath, branch string) error {
	if BranchExists(sourcePath, branch) {
		return run(sourcePath, "worktree", "add", destPath, branch)
	}
	if remote, ok := remoteTrackingRef(sourcePath, branch); ok {
		return run(sourcePath, "worktree", "add", "--track", "-b", branch, destPath, remote)
	}
	if !refExists(sourcePath, "HEAD") && refExists(sourcePath, "refs/remotes/origin/HEAD") {
		return run(sourcePath, "worktree", "add", "--no-track", "-b", branch, destPath, "origin/HEAD")
	}
	return run(sourcePath, "worktree", "add", "-b", branch, destPath)
}

func refExists(repoPath, ref string) bool {
	cmd := exec.Command("git", "-C", repoPath, "rev-parse", "--verify", "--quiet", ref)
	return cmd.Run() == nil
}

// BranchExists reports whether branch exists as a local branch in the repo at
// repoPath. It deliberately verifies refs/heads/ rather than the bare name: a
// bare name also resolves tags and remote-tracking refs, which would make
// callers check out a detached HEAD instead of the branch they asked for.
func BranchExists(repoPath, branch string) bool {
	cmd := exec.Command("git", "-C", repoPath, "rev-parse", "--verify", "--quiet",
		"refs/heads/"+branch)
	return cmd.Run() == nil
}

// remoteTrackingRef returns the remote-tracking ref for branch (preferring
// origin) if exactly one remote has it.
func remoteTrackingRef(repoPath, branch string) (string, bool) {
	cmd := exec.Command("git", "-C", repoPath, "for-each-ref", "--format=%(refname:short)",
		"refs/remotes/*/"+branch)
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", false
	}
	// Ref names cannot contain whitespace, so Fields is a safe line split.
	refs := strings.Fields(stdout.String())
	for _, ref := range refs {
		if ref == "origin/"+branch {
			return ref, true
		}
	}
	if len(refs) == 1 {
		return refs[0], true
	}
	return "", false
}

// IsGitRepo reports whether path is a git repository.
func IsGitRepo(path string) bool {
	cmd := exec.Command("git", "-C", path, "rev-parse", "--git-dir")
	return cmd.Run() == nil
}

// SwitchBranch checks out branch in the worktree at worktreePath. If the branch
// does not exist locally it is created from a matching remote-tracking branch,
// or from HEAD if there is none.
func SwitchBranch(worktreePath, branch string) error {
	if BranchExists(worktreePath, branch) {
		return run(worktreePath, "checkout", branch)
	}
	if remote, ok := remoteTrackingRef(worktreePath, branch); ok {
		return run(worktreePath, "checkout", "--track", "-b", branch, remote)
	}
	return run(worktreePath, "checkout", "-b", branch)
}

// Clone creates a bare clone of remoteURL at localPath configured with a
// standard origin fetch refspec (+refs/heads/*:refs/remotes/origin/*).
//
// Using a bare clone means no branch is checked out in the cache directory
// itself, so groves can check out the default branch (e.g. main) as a worktree
// without colliding with the cache. Keeping remote branches under
// refs/remotes/origin/* lets subsequent Fetch calls stay up to date without
// conflicting with branches checked out in worktrees.
func Clone(remoteURL, localPath string) error {
	if err := runCmd("git", "init", "--bare", "--quiet", localPath); err != nil {
		return fmt.Errorf("git clone %s: %w", remoteURL, err)
	}
	cleanup := func() { _ = os.RemoveAll(localPath) }
	if err := run(localPath, "remote", "add", "origin", remoteURL); err != nil {
		cleanup()
		return fmt.Errorf("git clone %s: %w", remoteURL, err)
	}
	if err := run(localPath, "fetch", "--prune", "origin"); err != nil {
		cleanup()
		return fmt.Errorf("git clone %s: %w", remoteURL, err)
	}
	// Record origin's default branch in refs/remotes/origin/HEAD so creating a
	// brand-new branch has a valid start point without checking out any branch
	// in the bare cache.
	_ = run(localPath, "remote", "set-head", "origin", "--auto")
	return nil
}

// Fetch updates remote-tracking refs in repoPath from origin.
func Fetch(repoPath string) error {
	return run(repoPath, "fetch", "--prune", "origin")
}

func runCmd(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s %v: %w — %s", name, args, err, stderr.String())
	}
	return nil
}

// WorktreeRemove removes the worktree at destPath.
// The force flag removes the worktree even if it has uncommitted changes.
func WorktreeRemove(sourcePath, destPath string, force bool) error {
	args := []string{"worktree", "remove", destPath}
	if force {
		args = append(args, "--force")
	}
	return run(sourcePath, args...)
}

// WorktreePrune cleans up stale worktree administrative files.
func WorktreePrune(sourcePath string) error {
	return run(sourcePath, "worktree", "prune")
}

// WorktreeForBranch reports the worktree path where branch is currently checked
// out in repoPath (including the main working tree if non-bare), if any.
func WorktreeForBranch(repoPath, branch string) (string, bool) {
	cmd := exec.Command("git", "-C", repoPath, "worktree", "list", "--porcelain")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return "", false
	}

	wantRef := "refs/heads/" + branch
	var currentPath string
	for _, line := range strings.Split(stdout.String(), "\n") {
		line = strings.TrimRight(line, "\r")
		switch {
		case line == "":
			currentPath = ""
		case strings.HasPrefix(line, "worktree "):
			currentPath = strings.TrimPrefix(line, "worktree ")
		case strings.HasPrefix(line, "branch "):
			if strings.TrimPrefix(line, "branch ") == wantRef && currentPath != "" {
				return currentPath, true
			}
		}
	}
	return "", false
}

// CurrentBranch returns the name of the branch currently checked out in the
// worktree at the given path.
func CurrentBranch(worktreePath string) (string, error) {
	cmd := exec.Command("git", "-C", worktreePath, "rev-parse", "--abbrev-ref", "HEAD")
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return "", fmt.Errorf("git rev-parse in %s: %w — %s", worktreePath, err, stderr.String())
	}
	branch := string(bytes.TrimSpace(stdout.Bytes()))
	return branch, nil
}

func run(repoPath string, args ...string) error {
	fullArgs := append([]string{"-C", repoPath}, args...)
	cmd := exec.Command("git", fullArgs...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("git %v: %w — %s", args, err, stderr.String())
	}
	return nil
}
