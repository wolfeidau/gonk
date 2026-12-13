// Package agentdiff is a faithful standalone extraction of buildkite/agent's
// `if_changed` implementation from clicommand/pipeline_upload.go (commit
// 347c4d17ec7a068c5961943cc876f1ca3a36cc67, MIT License, Copyright Buildkite).
//
// It exists for Iteration 0 empirical testing so we can evaluate buildkite/agent's
// exact git-diff, ref-resolution, fetch, and glob-matching behavior across
// reproducible git scenarios and cross-check it against the real buildkite-agent binary.
package agentdiff

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os/exec"
	"slices"
	"strings"

	"drjosh.dev/zzglob"
	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/ordered"
)

const (
	// SkippedMsg matches buildkite/agent's ifChangedSkippedMsg.
	SkippedMsg = "No changed files matched if_changed."

	defaultGitDiffBase = "origin/main"
)

// Options configures an isolated evaluation of buildkite/agent's if_changed logic.
type Options struct {
	Dir              string
	Env              map[string]string
	ApplyIfChanged   bool
	GitDiffBase      string
	FetchDiffBase    bool
	ChangedFilesPath string
}

// Result captures the outcome and diagnostics of applying if_changed.
type Result struct {
	DiffBase      string
	ChangedPaths  []string
	DiffErr       error
	FetchErr      error
	DisabledOnErr bool
	Logs          []string
}

// ResolveDiffBase replicates buildkite/agent's diffBase precedence from pipeline_upload.go:350-366.
func ResolveDiffBase(opts Options) string {
	prependOriginIfNonempty := func(key string) string {
		s := opts.Env[key]
		if s == "" {
			return ""
		}
		return "origin/" + s
	}
	return cmp.Or(
		opts.GitDiffBase,
		prependOriginIfNonempty("BUILDKITE_PULL_REQUEST_BASE_BRANCH"),
		prependOriginIfNonempty("BUILDKITE_PIPELINE_DEFAULT_BRANCH"),
		defaultGitDiffBase,
	)
}

// Apply evaluates and mutates steps identically to buildkite/agent's ifChangedApplicator.apply.
func Apply(opts Options, steps pipeline.Steps) Result {
	ica := &applicator{
		dir:              opts.Dir,
		enabled:          opts.ApplyIfChanged,
		diffBase:         ResolveDiffBase(opts),
		fetch:            opts.FetchDiffBase,
		changedFilesPath: opts.ChangedFilesPath,
	}
	ica.apply(steps)
	return Result{
		DiffBase:      ica.diffBase,
		ChangedPaths:  ica.changedPaths,
		DiffErr:       ica.diffErr,
		FetchErr:      ica.fetchErr,
		DisabledOnErr: ica.disabledOnErr,
		Logs:          ica.logs,
	}
}

type applicator struct {
	dir              string
	enabled          bool
	gathered         bool
	diffBase         string
	fetch            bool
	changedFilesPath string
	changedPaths     []string
	diffErr          error
	fetchErr         error
	disabledOnErr    bool
	logs             []string
}

func (a *applicator) logf(format string, args ...any) {
	a.logs = append(a.logs, fmt.Sprintf(format, args...))
}

func (a *applicator) git(args ...string) ([]byte, error) {
	cmd := exec.CommandContext(context.Background(), "git", args...) //nolint:gosec // Iteration 0 upstream baseline intentionally runs git with controlled args
	cmd.Dir = a.dir
	return cmd.Output()
}

func (a *applicator) apply(steps pipeline.Steps) {
	for _, step := range steps {
		content := a.stepContent(step)
		if content == nil {
			continue
		}
		a.applyToStep(content)
	}
}

func (a *applicator) stepContent(step pipeline.Step) map[string]any {
	switch st := step.(type) {
	case *pipeline.GroupStep:
		a.apply(st.Steps)
		return st.RemainingFields
	case *pipeline.CommandStep:
		return st.RemainingFields
	case *pipeline.TriggerStep:
		return st.Contents
	default:
		return nil
	}
}

func (a *applicator) applyToStep(content map[string]any) {
	ifChangedValue := content["if_changed"]
	delete(content, "if_changed")

	if ifChangedValue == nil || !a.enabled {
		return
	}

	if !a.ensureGathered() {
		return
	}

	include, exclude, ok := a.parseIfChanged(ifChangedValue)
	if !ok {
		return
	}

	if !matchesAnyPath(a.changedPaths, include, exclude) {
		content["skip"] = SkippedMsg
	}
}

func (a *applicator) ensureGathered() bool {
	if a.gathered {
		return true
	}
	cps, err := a.gatherChangedPaths()
	if err != nil {
		a.enabled = false
		a.disabledOnErr = true
		a.diffErr = err
		return false
	}
	a.gathered = true
	a.changedPaths = cps
	return true
}

func (a *applicator) parseIfChanged(value any) ([]*zzglob.Pattern, []*zzglob.Pattern, bool) {
	x, isMap := value.(*ordered.MapSA)
	if !isMap {
		inc, err := parsePatterns(value)
		if err != nil {
			a.logf("WARN: parse patterns: %v", err)
			return nil, nil, false
		}
		return inc, nil, true
	}

	inclVal, has := x.Get("include")
	if !has {
		a.logf("WARN: if_changed mapping missing include key")
		return nil, nil, false
	}
	include, err := parsePatterns(inclVal)
	if err != nil {
		a.logf("WARN: parse include patterns: %v", err)
		return nil, nil, false
	}
	exclVal, has := x.Get("exclude")
	if !has {
		return include, nil, true
	}
	exclude, err := parsePatterns(exclVal)
	if err != nil {
		a.logf("WARN: parse exclude patterns: %v", err)
		return nil, nil, false
	}
	return include, exclude, true
}

func matchesAnyPath(changedPaths []string, include, exclude []*zzglob.Pattern) bool {
pathsLoop:
	for _, cp := range changedPaths {
		for _, g := range exclude {
			if g.Match(cp) {
				continue pathsLoop
			}
		}
		for _, g := range include {
			if g.Match(cp) {
				return true
			}
		}
	}
	return false
}

func (a *applicator) gatherChangedPaths() ([]string, error) {
	if a.fetch {
		remote, refspec, slash := strings.Cut(a.diffBase, "/")
		if !slash {
			a.logf("WARN: diff-base %q not in remote/refspec form; using origin", a.diffBase)
			remote = "origin"
			refspec = a.diffBase
		}
		cmd := exec.CommandContext(context.Background(), "git", "fetch", "--", remote, refspec) //nolint:gosec // Iteration 0 upstream baseline intentionally runs git fetch
		cmd.Dir = a.dir
		if out, err := cmd.CombinedOutput(); err != nil {
			a.fetchErr = fmt.Errorf("git fetch -- %s %s: %w (%s)", remote, refspec, err, strings.TrimSpace(string(out)))
			a.logf("ERROR: %v", a.fetchErr)
			a.logf("INFO: if_changed will continue processing, but the diff may fail, or produce more paths than expected.")
		}
	}

	return a.computeGitDiff(a.diffBase)
}

// computeGitDiff mirrors buildkite/agent's computeGitDiff line for line.
func (a *applicator) computeGitDiff(diffBase string) ([]string, error) {
	diffBaseCommit, err := a.git("rev-parse", diffBase)
	if err != nil {
		return nil, fmt.Errorf("git rev-parse %q: %w", diffBase, err)
	}
	headCommit, err := a.git("rev-parse", "HEAD")
	if err != nil {
		return nil, fmt.Errorf("git rev-parse HEAD: %w", err)
	}

	var changedPaths []string
	if strings.TrimSpace(string(diffBaseCommit)) == strings.TrimSpace(string(headCommit)) {
		a.logf("WARN: HEAD == %q; falling back to git log --first-parent -1", diffBase)
		gitLog, err := a.git("log", "--first-parent", "-1", "--name-only", "--pretty=format:")
		if err != nil {
			return nil, fmt.Errorf("git log --first-parent -1: %w", err)
		}
		changedPaths = strings.Split(string(gitLog), "\n")
	} else {
		mergeBaseOut, err := a.git("merge-base", diffBase, "HEAD")
		if err != nil {
			return nil, fmt.Errorf("git merge-base %q HEAD: %w", diffBase, err)
		}
		mergeBase := strings.TrimSpace(string(mergeBaseOut))
		a.logf("INFO: merge-base(%q, HEAD) = %s", diffBase, mergeBase)

		gitDiff, err := a.git("diff", "--name-only", mergeBase)
		if err != nil {
			return nil, fmt.Errorf("git diff --name-only %q: %w", mergeBase, err)
		}
		changedPaths = strings.Split(string(gitDiff), "\n")
	}

	changedPaths = slices.DeleteFunc(changedPaths, func(s string) bool {
		return strings.TrimSpace(s) == ""
	})
	return changedPaths, nil
}

func parsePatterns(value any) ([]*zzglob.Pattern, error) {
	if value == nil {
		return nil, nil
	}

	var patterns []string
	switch x := value.(type) {
	case string:
		patterns = []string{x}
	case []any:
		for i, item := range x {
			patt, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("at index %d, unsupported type %T", i, item)
			}
			patterns = append(patterns, patt)
		}
	default:
		return nil, fmt.Errorf("unsupported type %T", x)
	}

	globs := make([]*zzglob.Pattern, 0, len(patterns))
	for _, patt := range patterns {
		g, err := zzglob.Parse(patt)
		if err != nil {
			return nil, fmt.Errorf("parsing glob %q: %w", patt, err)
		}
		globs = append(globs, g)
	}
	return globs, nil
}

// StepStatuses extracts a map of step key/label -> skipped bool from a pipeline.
func StepStatuses(steps pipeline.Steps) map[string]bool {
	out := make(map[string]bool)
	var walk func(pipeline.Steps)
	walk = func(ss pipeline.Steps) {
		for _, s := range ss {
			switch st := s.(type) {
			case *pipeline.CommandStep:
				name := st.Key
				if name == "" {
					name = st.Label
				}
				_, skipped := st.RemainingFields["skip"]
				out[name] = skipped
			case *pipeline.GroupStep:
				name := st.Key
				if name == "" && st.Group != nil {
					name = *st.Group
				}
				_, skipped := st.RemainingFields["skip"]
				out[name] = skipped
				walk(st.Steps)
			}
		}
	}
	walk(steps)
	return out
}

// Unused import guard for errors (kept for future error classification).
var _ = errors.Is
