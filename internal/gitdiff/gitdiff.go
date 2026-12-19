package gitdiff

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"slices"
	"strings"
)

// Mode distinguishes CI committed-only diffing from local working-tree diffing.
type Mode string

const (
	ModeCI        Mode = "ci"
	ModeLocal     Mode = "local"
	ModeSimulated Mode = "simulated"
)

// Status describes how change detection resolved.
type Status string

const (
	StatusDiff     Status = "diff"
	StatusFullRun  Status = "full_run"
	StatusFailOpen Status = "fail_open"
)

// Options configures git change detection.
type Options struct {
	Dir           string
	Mode          Mode
	BaseRef       string
	FetchBase     bool
	DefaultBranch string
	Shadow        bool
	All           bool
	Env           map[string]string
	Logger        *slog.Logger
}

// Result captures the resolved refs, mode, status, and changed file paths.
type Result struct {
	Mode         Mode     `json:"mode"`
	Status       Status   `json:"status"`
	Reason       string   `json:"reason,omitempty"`
	BaseRef      string   `json:"base_ref,omitempty"`
	BaseSHA      string   `json:"base_sha,omitempty"`
	HeadSHA      string   `json:"head_sha,omitempty"`
	MergeBaseSHA string   `json:"merge_base_sha,omitempty"`
	ChangedPaths []string `json:"changed_paths"`
	FetchErr     error    `json:"-"`
	DiffErr      error    `json:"-"`
}

// RunAll reports whether every step should run instead of filtering by ChangedPaths.
func (r Result) RunAll() bool {
	return r.Status == StatusFullRun || r.Status == StatusFailOpen
}

// Simulate builds a synthetic diff Result from hypothetical repo-relative paths.
// Paths are normalized to POSIX form, deduplicated, and sorted. Empty slices,
// empty paths, absolute paths, "." and paths escaping the repository root are rejected.
func Simulate(paths []string) (Result, error) {
	if len(paths) == 0 {
		return Result{}, fmt.Errorf("at least one changed path is required")
	}
	normalized := make([]string, 0, len(paths))
	for _, raw := range paths {
		clean, err := normalizeSimulatedPath(raw)
		if err != nil {
			return Result{}, err
		}
		normalized = append(normalized, clean)
	}
	return Result{
		Mode:         ModeSimulated,
		Status:       StatusDiff,
		Reason:       "simulated changed paths",
		ChangedPaths: dedupeSort(normalized),
	}, nil
}

func normalizeSimulatedPath(raw string) (string, error) {
	if raw == "" {
		return "", fmt.Errorf("invalid changed path: empty path")
	}
	p := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(p, "/") || isWindowsAbsPath(p) {
		return "", fmt.Errorf("invalid changed path %q: must be relative to repository root", raw)
	}
	clean := path.Clean(p)
	if clean == "." || clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("invalid changed path %q: must point inside repository root", raw)
	}
	return clean, nil
}

func isWindowsAbsPath(p string) bool {
	if len(p) < 2 || p[1] != ':' {
		return false
	}
	c := p[0]
	return (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
}

// Detect resolves the diff base and changed paths for the repository in opts.Dir.
// It fails open (StatusFailOpen) on any git or fetch ambiguity rather than risking silent skips.
func Detect(ctx context.Context, opts Options) Result {
	mode := cmp.Or(opts.Mode, ModeCI)
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}

	r := runner{dir: opts.Dir, logger: logger}
	getEnv := envLookup(opts.Env)
	defaultBranch := cmp.Or(opts.DefaultBranch, getEnv("BUILDKITE_PIPELINE_DEFAULT_BRANCH"), "main")
	baseRef := resolveBaseRef(opts.BaseRef, defaultBranch, getEnv)

	res := Result{Mode: mode, BaseRef: baseRef}

	headSHA, err := r.revParse(ctx, "HEAD")
	if err != nil {
		return failOpen(res, "failed to resolve HEAD", fmt.Errorf("failed to resolve HEAD: %w", err))
	}
	res.HeadSHA = headSHA

	if opts.All {
		res.Status = StatusFullRun
		res.Reason = "full run requested (--all)"
		if opts.Shadow {
			res.ChangedPaths = r.bestEffortShadowPaths(ctx, opts, baseRef, headSHA)
		}
		return res
	}

	if mode == ModeCI {
		if reason, ok := ciFullRunReason(defaultBranch, getEnv); ok {
			res.Status = StatusFullRun
			res.Reason = reason
			if opts.Shadow {
				res.ChangedPaths = r.headCommitPaths(ctx)
			}
			return res
		}
	}

	if opts.FetchBase {
		if err := r.fetchBaseRef(ctx, baseRef); err != nil {
			res.FetchErr = err
			return failOpen(res, fmt.Sprintf("failed to fetch base ref %q", baseRef), err)
		}
	}

	resolvedRef, baseSHA, err := r.resolveBaseSHA(ctx, mode, opts.BaseRef, baseRef)
	if err != nil {
		return failOpen(res, fmt.Sprintf("failed to resolve base ref %q", resolvedRef), err)
	}
	res.BaseRef = resolvedRef
	res.BaseSHA = baseSHA

	mergeBaseSHA, err := r.mergeBase(ctx, baseSHA, headSHA)
	if err != nil {
		return failOpen(res, fmt.Sprintf("failed to compute merge-base between %q and HEAD", resolvedRef),
			fmt.Errorf("failed to compute merge-base %q HEAD: %w", resolvedRef, err))
	}
	res.MergeBaseSHA = mergeBaseSHA

	if mergeBaseSHA == headSHA {
		return r.handleMergeBaseIsHead(ctx, res, opts)
	}

	return r.collectDiff(ctx, res, mode, mergeBaseSHA, headSHA)
}

func failOpen(res Result, reason string, err error) Result {
	res.Status = StatusFailOpen
	res.Reason = reason
	res.DiffErr = err
	return res
}

func ciFullRunReason(defaultBranch string, getEnv func(string) string) (string, bool) {
	if tag := getEnv("BUILDKITE_TAG"); tag != "" {
		return fmt.Sprintf("tag build (%s)", tag), true
	}
	branch := getEnv("BUILDKITE_BRANCH")
	pr := getEnv("BUILDKITE_PULL_REQUEST")
	isPR := pr != "" && pr != "false"
	if branch != "" && branch == defaultBranch && !isPR {
		return fmt.Sprintf("default branch build (%s)", branch), true
	}
	return "", false
}

func (r runner) resolveBaseSHA(ctx context.Context, mode Mode, explicitBase, baseRef string) (string, string, error) {
	sha, err := r.revParse(ctx, baseRef)
	if err == nil {
		return baseRef, sha, nil
	}
	// In local repos without a configured origin remote, fall back to the local branch name.
	if mode == ModeLocal && explicitBase == "" {
		if localRef, ok := strings.CutPrefix(baseRef, "origin/"); ok {
			if localSHA, localErr := r.revParse(ctx, localRef); localErr == nil {
				return localRef, localSHA, nil
			}
		}
	}
	return baseRef, "", fmt.Errorf("failed to resolve base ref %q: %w", baseRef, err)
}

func (r runner) handleMergeBaseIsHead(ctx context.Context, res Result, opts Options) Result {
	if res.Mode == ModeLocal {
		wtPaths, wtErr := r.workingTreePaths(ctx)
		if wtErr != nil {
			return failOpen(res, "failed to inspect local working tree", wtErr)
		}
		if len(wtPaths) > 0 {
			res.Status = StatusDiff
			res.Reason = fmt.Sprintf("local working-tree changes on %s", res.BaseRef)
			res.ChangedPaths = wtPaths
			return res
		}
		res.Status = StatusFullRun
		res.Reason = fmt.Sprintf("HEAD (%s) is an ancestor of %s with clean working tree", shortSHA(res.HeadSHA), res.BaseRef)
		if opts.Shadow {
			res.ChangedPaths = r.headCommitPaths(ctx)
		}
		return res
	}

	res.Status = StatusFullRun
	res.Reason = fmt.Sprintf("merge-base(%s, HEAD) equals HEAD (%s)", res.BaseRef, shortSHA(res.HeadSHA))
	if opts.Shadow {
		res.ChangedPaths = r.headCommitPaths(ctx)
	}
	return res
}

func (r runner) collectDiff(ctx context.Context, res Result, mode Mode, mergeBaseSHA, headSHA string) Result {
	committed, err := r.committedDiff(ctx, mergeBaseSHA, headSHA)
	if err != nil {
		return failOpen(res, fmt.Sprintf("failed to diff %s..HEAD", shortSHA(mergeBaseSHA)), err)
	}
	if mode == ModeCI {
		res.Status = StatusDiff
		res.ChangedPaths = dedupeSort(committed)
		return res
	}

	wtPaths, err := r.workingTreePaths(ctx)
	if err != nil {
		return failOpen(res, "failed to inspect local working tree", err)
	}

	combined := make([]string, 0, len(committed)+len(wtPaths))
	combined = append(combined, committed...)
	combined = append(combined, wtPaths...)

	res.Status = StatusDiff
	res.ChangedPaths = dedupeSort(combined)
	return res
}

func resolveBaseRef(explicitBase, defaultBranch string, getEnv func(string) string) string {
	if explicitBase != "" {
		return explicitBase
	}
	if prBase := getEnv("BUILDKITE_PULL_REQUEST_BASE_BRANCH"); prBase != "" {
		return "origin/" + prBase
	}
	return "origin/" + defaultBranch
}

func envLookup(m map[string]string) func(string) string {
	if m != nil {
		return func(key string) string {
			return m[key]
		}
	}
	return os.Getenv
}

type runner struct {
	dir    string
	logger *slog.Logger
}

func (r runner) git(ctx context.Context, args ...string) ([]byte, error) {
	fullArgs := append([]string{"-c", "core.quotePath=false"}, args...)
	cmd := exec.CommandContext(ctx, "git", fullArgs...) //nolint:gosec // git binary is fixed and arguments are structured ref/diff flags
	cmd.Dir = r.dir
	cmd.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg != "" {
			return nil, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, msg)
		}
		return nil, fmt.Errorf("git %s: %w", strings.Join(args, " "), err)
	}
	return stdout.Bytes(), nil
}

func (r runner) revParse(ctx context.Context, ref string) (string, error) {
	out, err := r.git(ctx, "rev-parse", "--verify", "--quiet", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (r runner) fetchBaseRef(ctx context.Context, baseRef string) error {
	remote, branch, ok := strings.Cut(baseRef, "/")
	if !ok {
		remote = "origin"
		branch = baseRef
	}
	// Explicit destination refspec ensures --single-branch clones create refs/remotes/<remote>/<branch>.
	refspec := fmt.Sprintf("+refs/heads/%s:refs/remotes/%s/%s", branch, remote, branch)
	r.logger.Debug("fetching base ref", "remote", remote, "refspec", refspec)
	_, err := r.git(ctx, "fetch", "--no-tags", "--", remote, refspec)
	if err != nil {
		return fmt.Errorf("failed to fetch %s %s: %w", remote, refspec, err)
	}
	return nil
}

func (r runner) mergeBase(ctx context.Context, baseSHA, headSHA string) (string, error) {
	out, err := r.git(ctx, "merge-base", baseSHA, headSHA)
	if err != nil {
		return "", err
	}
	return strings.TrimSpace(string(out)), nil
}

func (r runner) committedDiff(ctx context.Context, mergeBaseSHA, headSHA string) ([]string, error) {
	// Always pass explicit HEAD so dirty tracked working-tree edits never pollute CI diffs.
	out, err := r.git(ctx, "diff", "--no-renames", "-z", "--name-only", mergeBaseSHA, headSHA)
	if err != nil {
		return nil, fmt.Errorf("failed to compute committed diff: %w", err)
	}
	return parseNULPaths(out), nil
}

func (r runner) workingTreePaths(ctx context.Context) ([]string, error) {
	staged, err := r.git(ctx, "diff", "--no-renames", "-z", "--name-only", "--cached", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("failed to read staged changes: %w", err)
	}
	unstaged, err := r.git(ctx, "diff", "--no-renames", "-z", "--name-only")
	if err != nil {
		return nil, fmt.Errorf("failed to read unstaged changes: %w", err)
	}
	untracked, err := r.git(ctx, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return nil, fmt.Errorf("failed to list untracked files: %w", err)
	}

	var paths []string
	paths = append(paths, parseNULPaths(staged)...)
	paths = append(paths, parseNULPaths(unstaged)...)
	paths = append(paths, parseNULPaths(untracked)...)
	return dedupeSort(paths), nil
}

func (r runner) headCommitPaths(ctx context.Context) []string {
	out, err := r.git(ctx, "diff-tree", "--no-commit-id", "--name-only", "-r", "--no-renames", "-z", "--root", "-m", "--first-parent", "HEAD")
	if err != nil {
		r.logger.Debug("best-effort head commit diff failed", "err", err)
		return nil
	}
	return dedupeSort(parseNULPaths(out))
}

func (r runner) bestEffortShadowPaths(ctx context.Context, opts Options, baseRef, headSHA string) []string {
	baseSHA, err := r.revParse(ctx, baseRef)
	if err == nil {
		if mb, mbErr := r.mergeBase(ctx, baseSHA, headSHA); mbErr == nil && mb != headSHA {
			if paths, diffErr := r.committedDiff(ctx, mb, headSHA); diffErr == nil {
				if opts.Mode == ModeLocal {
					if wt, wtErr := r.workingTreePaths(ctx); wtErr == nil {
						paths = append(paths, wt...)
					}
				}
				return dedupeSort(paths)
			}
		}
	}
	return r.headCommitPaths(ctx)
}

func parseNULPaths(data []byte) []string {
	if len(data) == 0 {
		return nil
	}
	parts := bytes.Split(data, []byte{0})
	paths := make([]string, 0, len(parts))
	for _, p := range parts {
		if len(p) == 0 {
			continue
		}
		paths = append(paths, string(p))
	}
	return paths
}

func dedupeSort(paths []string) []string {
	if len(paths) == 0 {
		return nil
	}
	cp := slices.Clone(paths)
	slices.Sort(cp)
	return slices.Compact(cp)
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}
