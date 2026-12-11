package grove

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/catdevman/gitgrove/internal/config"
	"github.com/catdevman/gitgrove/internal/dirs"
	"github.com/catdevman/gitgrove/internal/git"
)

// Severity classifies a Doctor check result.
type Severity int

const (
	SeverityOK Severity = iota
	SeverityWarn
	SeverityError
)

// Issue is a single finding from Doctor.
type Issue struct {
	Repo     string
	Check    string
	Severity Severity
	Message  string
}

// Doctor validates the configuration for a grove and returns a list of findings.
// It is read-only and safe to call at any time.
func Doctor(name string, g *config.Grove, cacheDir string) []Issue {
	var issues []Issue
	seen := map[string]bool{}

	for _, repo := range g.Repos {
		dest := filepath.Join(g.Path, repo.Name)
		var localSource string

		if config.IsRemoteSource(repo.Source) {
			clonePath, err := config.RemoteClonePath(cacheDir, repo.Source)
			if err != nil {
				issues = append(issues, Issue{repo.Name, "source", SeverityError, fmt.Sprintf("could not resolve clone path: %v", err)})
				continue
			}
			if git.IsGitRepo(clonePath) {
				localSource = clonePath
				issues = append(issues, Issue{repo.Name, "source", SeverityOK, fmt.Sprintf("cached at %s", clonePath)})
			} else {
				issues = append(issues, Issue{repo.Name, "source", SeverityOK, fmt.Sprintf("remote URL (will clone to %s on sync)", clonePath)})
			}
		} else if !git.IsGitRepo(repo.Source) {
			issues = append(issues, Issue{repo.Name, "source", SeverityError, fmt.Sprintf("not a git repo: %s — add it without a branch to copy it in as a plain directory", repo.Source)})
		} else {
			localSource = repo.Source
			issues = append(issues, Issue{repo.Name, "source", SeverityOK, repo.Source})
		}

		if localSource != "" {
			if wtPath, ok := git.WorktreeForBranch(localSource, repo.Branch); ok && !samePath(wtPath, dest) {
				issues = append(issues, Issue{repo.Name, "branch", SeverityError, fmt.Sprintf("branch %q is already checked out at %s", repo.Branch, wtPath)})
			} else if !config.IsRemoteSource(repo.Source) {
				if !git.BranchExists(repo.Source, repo.Branch) {
					issues = append(issues, Issue{repo.Name, "branch", SeverityWarn, fmt.Sprintf("branch %q not found — will be created on sync", repo.Branch)})
				} else {
					issues = append(issues, Issue{repo.Name, "branch", SeverityOK, repo.Branch})
				}
			}
		}

		if seen[dest] {
			issues = append(issues, Issue{repo.Name, "dest", SeverityError, fmt.Sprintf("duplicate worktree path: %s", dest)})
		}
		seen[dest] = true

		issues = append(issues, doctorCopyFiles(repo)...)
	}

	for _, d := range g.Dirs {
		issues = append(issues, doctorDir(d)...)

		dest := filepath.Join(g.Path, d.Name)
		if seen[dest] {
			issues = append(issues, Issue{d.Name, "dest", SeverityError, fmt.Sprintf("duplicate path: %s", dest)})
		}
		seen[dest] = true
	}

	if err := checkPathCreatable(g.Path); err != nil {
		issues = append(issues, Issue{"", "grove-path", SeverityError, err.Error()})
	}

	return issues
}

// samePath reports whether a and b refer to the same filesystem path, resolving
// symlinks when both exist so macOS /var vs /private/var paths still match.
func samePath(a, b string) bool {
	if ra, err := filepath.EvalSymlinks(a); err == nil {
		a = ra
	}
	if rb, err := filepath.EvalSymlinks(b); err == nil {
		b = rb
	}
	return filepath.Clean(a) == filepath.Clean(b)
}

// validateCopyFilePath ensures a copy_files entry stays strictly inside the
// repo root (relative, non-empty, no ".." escape).
func validateCopyFilePath(rel string) error {
	if rel == "" {
		return fmt.Errorf("copy_files entry must not be empty")
	}
	if filepath.IsAbs(rel) {
		return fmt.Errorf("copy_files entry %q must be a relative path", rel)
	}
	clean := filepath.Clean(rel)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("copy_files entry %q escapes the repository root", rel)
	}
	return nil
}

func doctorCopyFiles(repo config.Repo) []Issue {
	var issues []Issue
	for _, rel := range repo.CopyFiles {
		if err := validateCopyFilePath(rel); err != nil {
			issues = append(issues, Issue{repo.Name, "copy-files", SeverityError, err.Error()})
			continue
		}
		if config.IsRemoteSource(repo.Source) {
			issues = append(issues, Issue{repo.Name, "copy-files", SeverityWarn,
				fmt.Sprintf("%q ignored for remote repo (no local working tree)", rel)})
			continue
		}
		src := filepath.Join(repo.Source, filepath.Clean(rel))
		if _, err := os.Lstat(src); os.IsNotExist(err) {
			issues = append(issues, Issue{repo.Name, "copy-files", SeverityWarn,
				fmt.Sprintf("%q not found in %s", rel, repo.Source)})
		} else if err != nil {
			issues = append(issues, Issue{repo.Name, "copy-files", SeverityError,
				fmt.Sprintf("cannot stat %s: %v", src, err)})
		} else {
			issues = append(issues, Issue{repo.Name, "copy-files", SeverityOK, rel})
		}
	}
	return issues
}

// syncCopyFiles copies configured gitignored/local files from the source repo
// into the worktree. Existing files in the worktree are never overwritten.
func syncCopyFiles(repo config.Repo, sourceRepo, worktreeDest string, out io.Writer) error {
	if len(repo.CopyFiles) == 0 || config.IsRemoteSource(repo.Source) {
		return nil
	}
	for _, rel := range repo.CopyFiles {
		if err := validateCopyFilePath(rel); err != nil {
			return err
		}
		clean := filepath.Clean(rel)
		dst := filepath.Join(worktreeDest, clean)
		if _, err := os.Lstat(dst); err == nil {
			continue
		}
		src := filepath.Join(sourceRepo, clean)
		if _, err := os.Lstat(src); os.IsNotExist(err) {
			return fmt.Errorf("copy_files %q: source %s does not exist", rel, src)
		} else if err != nil {
			return fmt.Errorf("copy_files %q: %w", rel, err)
		}
		if err := dirs.CopyEntry(src, dst); err != nil {
			return fmt.Errorf("copy_files %q: %w", rel, err)
		}
		fmt.Fprintf(out, "  copied %s → %s\n", rel, dst)
	}
	return nil
}

// doctorDir validates a single plain directory entry.
func doctorDir(d config.Dir) []Issue {
	mode := d.EffectiveMode()
	if !dirs.ValidMode(mode) {
		return []Issue{{d.Name, "dir-mode", SeverityError, fmt.Sprintf("unknown mode %q (want %q or %q)", mode, dirs.ModeCopy, dirs.ModeSymlink)}}
	}

	info, err := os.Stat(d.Source)
	switch {
	case os.IsNotExist(err):
		return []Issue{{d.Name, "dir-source", SeverityError, fmt.Sprintf("does not exist: %s", d.Source)}}
	case err != nil:
		return []Issue{{d.Name, "dir-source", SeverityError, fmt.Sprintf("cannot stat %s: %v", d.Source, err)}}
	case !info.IsDir():
		return []Issue{{d.Name, "dir-source", SeverityError, fmt.Sprintf("not a directory: %s", d.Source)}}
	}

	issues := []Issue{{d.Name, "dir-source", SeverityOK, fmt.Sprintf("%s (%s)", d.Source, mode)}}
	if git.IsGitRepo(d.Source) {
		issues = append(issues, Issue{d.Name, "dir-source", SeverityWarn,
			"is a git repo — adding it as source:branch would give you a worktree instead of a copy"})
	}
	return issues
}

// checkPathCreatable reports whether path either already exists as a writable
// directory, or could be created. It does not touch the filesystem: doctor is
// read-only, so it walks up to the nearest existing ancestor and inspects that.
func checkPathCreatable(path string) error {
	p := filepath.Clean(path)
	for {
		info, err := os.Stat(p)
		if err == nil {
			if !info.IsDir() {
				return fmt.Errorf("%s exists but is not a directory", p)
			}
			return nil
		}
		if !os.IsNotExist(err) {
			return fmt.Errorf("cannot stat %s: %v", p, err)
		}
		parent := filepath.Dir(p)
		if parent == p {
			return fmt.Errorf("cannot create %s: no existing ancestor directory", path)
		}
		p = parent
	}
}

// RepoStatus describes whether a repo's worktree is in sync with the config.
type RepoStatus struct {
	Name          string
	ConfigBranch  string
	ActualBranch  string // empty if worktree is missing
	Present       bool
	BranchMatches bool
}

// DirState classifies what is on disk for a plain directory entry.
type DirState int

const (
	DirMissing  DirState = iota // nothing at the destination yet
	DirOK                       // present, and matching the configured mode
	DirDrifted                  // present, but not the way the config says
	DirConflict                 // something else is occupying the destination
)

// DirStatus describes whether a plain directory matches the config.
type DirStatus struct {
	Name   string
	Source string
	Mode   string
	State  DirState
	Actual string // what is actually on disk, when drifted
}

// Status describes the sync state of a single grove.
type Status struct {
	GroveName string
	GrovePath string
	Repos     []RepoStatus
	Dirs      []DirStatus
}

// Sync creates any worktrees defined in the grove config that do not yet exist
// on disk. It does not remove worktrees that are on disk but not in config.
// Progress messages are written to out (or discarded if out is nil).
func Sync(name string, g *config.Grove, cacheDir string, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	if err := os.MkdirAll(g.Path, 0o755); err != nil {
		return fmt.Errorf("grove %s: could not create directory %s: %w", name, g.Path, err)
	}
	if err := syncRemotes(name, g.Repos, cacheDir, out); err != nil {
		return err
	}
	for _, repo := range g.Repos {
		effectiveSource, err := resolveSource(repo, cacheDir)
		if err != nil {
			return fmt.Errorf("grove %s, repo %s: %w", name, repo.Name, err)
		}

		dest := filepath.Join(g.Path, repo.Name)
		if _, err := os.Stat(dest); err == nil {
			current, err := git.CurrentBranch(dest)
			if err == nil && current != repo.Branch {
				fmt.Fprintf(out, "  fixing branch drift %s: %s → %s\n", repo.Name, current, repo.Branch)
				if err := git.SwitchBranch(dest, repo.Branch); err != nil {
					return fmt.Errorf("grove %s, repo %s: %w", name, repo.Name, err)
				}
			}
		} else {
			fmt.Fprintf(out, "  adding worktree %s → %s (%s)\n", repo.Name, dest, repo.Branch)
			if err := git.WorktreeAdd(effectiveSource, dest, repo.Branch); err != nil {
				return fmt.Errorf("grove %s, repo %s: %w", name, repo.Name, err)
			}
		}
		if err := syncCopyFiles(repo, effectiveSource, dest, out); err != nil {
			return fmt.Errorf("grove %s, repo %s: %w", name, repo.Name, err)
		}
	}

	for _, d := range g.Dirs {
		action, err := dirs.Ensure(d.Source, filepath.Join(g.Path, d.Name), d.EffectiveMode())
		if err != nil {
			return fmt.Errorf("grove %s, dir %s: %w", name, d.Name, err)
		}
		if action != "" {
			fmt.Fprintf(out, "  %s\n", action)
		}
	}
	return nil
}

// syncRemotes clones or fetches all remote repos in parallel (deduplicated by
// cache path so two entries sharing a remote URL never race on the same bare
// clone).
func syncRemotes(groveName string, repos []config.Repo, cacheDir string, out io.Writer) error {
	type remoteTask struct {
		repoName  string
		remoteURL string
		clonePath string
	}

	seen := make(map[string]bool)
	var tasks []remoteTask
	for _, repo := range repos {
		if !config.IsRemoteSource(repo.Source) {
			continue
		}
		clonePath, err := resolveSource(repo, cacheDir)
		if err != nil {
			return fmt.Errorf("grove %s, repo %s: %w", groveName, repo.Name, err)
		}
		if seen[clonePath] {
			continue
		}
		seen[clonePath] = true
		tasks = append(tasks, remoteTask{
			repoName:  repo.Name,
			remoteURL: repo.Source,
			clonePath: clonePath,
		})
	}
	if len(tasks) == 0 {
		return nil
	}

	const maxConcurrent = 4
	sem := make(chan struct{}, maxConcurrent)
	errs := make([]error, len(tasks))
	var outMu sync.Mutex
	var wg sync.WaitGroup

	for i, task := range tasks {
		wg.Add(1)
		go func(idx int, t remoteTask) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()

			if !git.IsGitRepo(t.clonePath) {
				if err := os.MkdirAll(filepath.Dir(t.clonePath), 0o755); err != nil {
					errs[idx] = fmt.Errorf("grove %s, repo %s: could not create cache directory: %w", groveName, t.repoName, err)
					return
				}
				outMu.Lock()
				fmt.Fprintf(out, "  cloning %s → %s\n", t.remoteURL, t.clonePath)
				outMu.Unlock()
				if err := git.Clone(t.remoteURL, t.clonePath); err != nil {
					errs[idx] = fmt.Errorf("grove %s, repo %s: %w", groveName, t.repoName, err)
				}
				return
			}

			outMu.Lock()
			fmt.Fprintf(out, "  fetching %s\n", t.repoName)
			outMu.Unlock()
			if err := git.Fetch(t.clonePath); err != nil {
				errs[idx] = fmt.Errorf("grove %s, repo %s: %w", groveName, t.repoName, err)
			}
		}(i, task)
	}
	wg.Wait()

	for _, err := range errs {
		if err != nil {
			return err
		}
	}
	return nil
}

// resolveSource returns the local repository path backing a repo entry. For a
// remote source that is the path it is (or will be) cloned to under cacheDir;
// for a local source it is the source itself.
func resolveSource(repo config.Repo, cacheDir string) (string, error) {
	if !config.IsRemoteSource(repo.Source) {
		return repo.Source, nil
	}
	return config.RemoteClonePath(cacheDir, repo.Source)
}

// Remove deletes all worktrees for the grove. Unless force is true, it checks
// every worktree up front and refuses if any has uncommitted changes or
// unpushed commits, so teardown never partially deletes a grove. Progress
// messages are written to out (or discarded if out is nil).
func Remove(name string, g *config.Grove, cacheDir string, force bool, out io.Writer) error {
	if out == nil {
		out = io.Discard
	}
	if !force {
		if err := checkCleanForRemoval(name, g); err != nil {
			return err
		}
	}
	for _, repo := range g.Repos {
		dest := filepath.Join(g.Path, repo.Name)
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			continue
		}
		// Worktree operations must run against the local repo that owns the
		// worktree — for a remote source that is the cached clone, never the
		// URL in the config.
		source, err := resolveSource(repo, cacheDir)
		if err != nil {
			return fmt.Errorf("grove %s, repo %s: %w", name, repo.Name, err)
		}
		if !git.IsGitRepo(source) {
			fmt.Fprintf(out, "  skipping %s: source repo %s is missing\n", repo.Name, source)
			continue
		}
		fmt.Fprintf(out, "  removing worktree %s\n", dest)
		if err := git.WorktreeRemove(source, dest, force); err != nil {
			return fmt.Errorf("grove %s, repo %s: %w", name, repo.Name, err)
		}
		_ = git.WorktreePrune(source)
	}

	for _, d := range g.Dirs {
		dest := filepath.Join(g.Path, d.Name)
		if _, err := os.Lstat(dest); os.IsNotExist(err) {
			continue
		}
		fmt.Fprintf(out, "  removing %s\n", dest)
		if err := dirs.Remove(dest, d.EffectiveMode(), force); err != nil {
			return fmt.Errorf("grove %s, dir %s: %w", name, d.Name, err)
		}
	}
	return nil
}

func checkCleanForRemoval(groveName string, g *config.Grove) error {
	var problems []string
	for _, repo := range g.Repos {
		dest := filepath.Join(g.Path, repo.Name)
		if _, err := os.Stat(dest); os.IsNotExist(err) {
			continue
		}
		var reasons []string
		if dirty, err := git.IsDirty(dest); err == nil && dirty {
			reasons = append(reasons, "uncommitted changes")
		}
		if n, err := git.UnpushedCount(dest); err == nil && n > 0 {
			noun := "commit"
			if n > 1 {
				noun = "commits"
			}
			reasons = append(reasons, fmt.Sprintf("%d unpushed %s", n, noun))
		}
		if len(reasons) > 0 {
			problems = append(problems, fmt.Sprintf("%s: %s", repo.Name, strings.Join(reasons, ", ")))
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("grove %s has unsaved work (%s) — pass --force to remove anyway", groveName, strings.Join(problems, "; "))
	}
	return nil
}

// GetStatus returns the sync status of a grove.
func GetStatus(name string, g *config.Grove) Status {
	s := Status{GroveName: name, GrovePath: g.Path}
	for _, repo := range g.Repos {
		dest := filepath.Join(g.Path, repo.Name)
		rs := RepoStatus{
			Name:         repo.Name,
			ConfigBranch: repo.Branch,
		}
		if _, err := os.Stat(dest); err == nil {
			rs.Present = true
			branch, err := git.CurrentBranch(dest)
			if err == nil {
				rs.ActualBranch = branch
				rs.BranchMatches = branch == repo.Branch
			}
		}
		s.Repos = append(s.Repos, rs)
	}
	for _, d := range g.Dirs {
		s.Dirs = append(s.Dirs, dirStatus(g.Path, d))
	}
	return s
}

func dirStatus(grovePath string, d config.Dir) DirStatus {
	ds := DirStatus{Name: d.Name, Source: d.Source, Mode: d.EffectiveMode()}
	st, err := dirs.Inspect(filepath.Join(grovePath, d.Name))
	switch {
	case err != nil || !st.Present:
		ds.State = DirMissing
	case ds.Mode == dirs.ModeCopy:
		// The copy is grove-owned, so a real directory there is exactly what
		// sync made. A symlink is left over from symlink mode.
		if st.IsSymlink {
			ds.State = DirDrifted
			ds.Actual = "symlink to " + st.Target
		} else {
			ds.State = DirOK
		}
	case !st.IsSymlink:
		ds.State = DirConflict
	case st.Target == filepath.Clean(d.Source):
		ds.State = DirOK
	default:
		ds.State = DirDrifted
		ds.Actual = st.Target
	}
	return ds
}
