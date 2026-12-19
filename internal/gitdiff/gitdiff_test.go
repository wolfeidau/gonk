package gitdiff_test

import (
	"context"
	"slices"
	"testing"

	"drjosh.dev/zzglob"
	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/gitfixture"
)

type stepRule struct {
	key     string
	include []string
	exclude []string
	always  bool
}

var modelRules = []stepRule{
	{
		key:     "app-a",
		include: []string{"app-a/**", "go.mod", ".buildkite/**"},
		exclude: []string{"app-a/**/*.md"},
	},
	{
		key:     "app-b",
		include: []string{"app-b/**", "go.mod", ".buildkite/**"},
	},
	{
		key:     "docs",
		include: []string{"docs/**"},
	},
	{
		key:     "go-root-and-nested",
		include: []string{"**.go"},
	},
	{
		key:    "always",
		always: true,
	},
}

func evaluateModel(t *testing.T, res gitdiff.Result) []string {
	t.Helper()
	var ran []string
	for _, r := range modelRules {
		if r.always || res.RunAll() {
			ran = append(ran, r.key)
			continue
		}
		if matchesRule(t, r, res.ChangedPaths) {
			ran = append(ran, r.key)
		}
	}
	slices.Sort(ran)
	return ran
}

func matchesRule(t *testing.T, r stepRule, paths []string) bool {
	t.Helper()
	var inc, exc []*zzglob.Pattern
	for _, p := range r.include {
		g, err := zzglob.Parse(p)
		require.NoError(t, err)
		inc = append(inc, g)
	}
	for _, p := range r.exclude {
		g, err := zzglob.Parse(p)
		require.NoError(t, err)
		exc = append(exc, g)
	}
pathLoop:
	for _, cp := range paths {
		for _, g := range exc {
			if g.Match(cp) {
				continue pathLoop
			}
		}
		for _, g := range inc {
			if g.Match(cp) {
				return true
			}
		}
	}
	return false
}

func isolateGitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

// TestUpstreamAgentAuditScenarios verifies all 25 git scenarios from the upstream
// buildkite/agent audit against gonk's ideal CI outcomes (fixing every defect
// documented in docs/buildkite-if-changed-audit.md).
func TestUpstreamAgentAuditScenarios(t *testing.T) {
	isolateGitEnv(t)
	allSteps := []string{"always", "app-a", "app-b", "docs", "go-root-and-nested"}

	scenarios := []struct {
		name       string
		setup      func(t *testing.T) (string, gitdiff.Options)
		wantStatus gitdiff.Status
		wantRan    []string
		wantPaths  []string // checked when non-nil
	}{
		{
			name: "pr_single_commit_app_a",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/a")
				r.WriteFile("app-a/main.go", "package main\n// changed\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/a")
				return r.CloneFull("feat-a", "feat/a"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env: map[string]string{
						"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
						"BUILDKITE_PIPELINE_DEFAULT_BRANCH":  "main",
					},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/main.go"},
		},
		{
			name: "pr_diverged_main_three_dot",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/a")
				r.WriteFile("app-a/main.go", "package main\n// pr edit\nfunc main() {}\n")
				r.Commit("pr edits app-a")
				r.Push("feat/a")

				r.Checkout("main")
				r.WriteFile("app-b/main.go", "package main\n// main edit\nfunc main() {}\n")
				r.Commit("main edits app-b")
				r.Push("main")

				return r.CloneFull("feat-a", "feat/a"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/main.go"},
		},
		{
			name: "pr_merge_from_main",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/a")
				r.WriteFile("app-a/main.go", "package main\n// pr edit\nfunc main() {}\n")
				r.Commit("pr edits app-a")

				r.Checkout("main")
				r.WriteFile("app-b/main.go", "package main\n// main edit\nfunc main() {}\n")
				r.Commit("main edits app-b")
				r.Push("main")

				r.Checkout("feat/a")
				r.Merge("main", "merge main into feat/a")
				r.Push("feat/a")

				return r.CloneFull("feat-a", "feat/a"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/main.go"},
		},
		{
			name: "pr_edit_then_revert_app_a",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/revert")
				r.WriteFile("app-a/main.go", "package main\n// temp\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.WriteFile("app-a/main.go", "package main\n\nfunc main() {}\n")
				r.WriteFile("docs/README.md", "# Updated\n")
				r.Commit("revert app-a and edit docs")
				r.Push("feat/revert")

				return r.CloneFull("feat-revert", "feat/revert"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "docs"},
			wantPaths:  []string{"docs/README.md"},
		},
		{
			name: "pr_exclude_markdown_under_app_a",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/app-a-md")
				r.WriteFile("app-a/README.md", "# App A notes\n")
				r.Commit("add app-a markdown")
				r.Push("feat/app-a-md")

				return r.CloneFull("feat-app-a-md", "feat/app-a-md"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always"},
			wantPaths:  []string{"app-a/README.md"},
		},
		{
			name: "pr_file_deletion",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/delete")
				r.Remove("app-a/helper.go")
				r.Commit("delete app-a helper")
				r.Push("feat/delete")

				return r.CloneFull("feat-delete", "feat/delete"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/helper.go"},
		},
		{
			name: "pr_cross_app_rename_git_mv",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/rename")
				r.Move("app-a/util.go", "app-b/util.go")
				r.Commit("move util from app-a to app-b")
				r.Push("feat/rename")

				return r.CloneFull("feat-rename", "feat/rename"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "app-b", "go-root-and-nested"},
			wantPaths:  []string{"app-a/util.go", "app-b/util.go"},
		},
		{
			name: "pr_non_ascii_utf8_filename",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/utf8")
				r.WriteFile("app-a/café.go", "package main\nfunc cafe() {}\n")
				r.Commit("add utf-8 filename in app-a")
				r.Push("feat/utf8")

				return r.CloneFull("feat-utf8", "feat/utf8"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/café.go"},
		},
		{
			name: "pr_dotfile_buildkite_change",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/ci")
				r.WriteFile(".buildkite/pipeline.yml", "steps:\n  - command: echo changed\n")
				r.Commit("edit buildkite pipeline")
				r.Push("feat/ci")

				return r.CloneFull("feat-ci", "feat/ci"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "app-b"},
			wantPaths:  []string{".buildkite/pipeline.yml"},
		},
		{
			name: "pr_docs_only",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/docs")
				r.WriteFile("docs/README.md", "# Docs only\n")
				r.Commit("update readme")
				r.Push("feat/docs")

				return r.CloneFull("feat-docs", "feat/docs"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "docs"},
			wantPaths:  []string{"docs/README.md"},
		},
		{
			name: "main_single_commit",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.WriteFile("app-a/main.go", "package main\n// main edit\nfunc main() {}\n")
				r.Commit("direct commit to main")
				r.Push("main")

				return r.CloneFull("main", "main"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFullRun,
			wantRan:    allSteps,
		},
		{
			name: "main_multi_commit_push",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.WriteFile("app-a/main.go", "package main\n// commit 1\nfunc main() {}\n")
				r.Commit("commit 1: app-a")
				r.WriteFile("app-b/main.go", "package main\n// commit 2\nfunc main() {}\n")
				r.Commit("commit 2: app-b")
				r.Push("main")

				return r.CloneFull("main", "main"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFullRun,
			wantRan:    allSteps,
		},
		{
			name: "main_merge_commit_two_apps",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/both")
				r.WriteFile("app-a/main.go", "package main\n// a\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.WriteFile("app-b/main.go", "package main\n// b\nfunc main() {}\n")
				r.Commit("edit app-b")

				r.Checkout("main")
				r.Merge("feat/both", "Merge PR #42")
				r.Push("main")

				return r.CloneFull("main", "main"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFullRun,
			wantRan:    allSteps,
		},
		{
			name: "main_initial_root_commit",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				return r.CloneFull("main", "main"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFullRun,
			wantRan:    allSteps,
		},
		{
			name: "tag_or_rebuild_on_older_main_commit",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.WriteFile("app-a/main.go", "package main\n// release commit\nfunc main() {}\n")
				releaseSHA := r.Commit("release commit")
				r.Tag("v1.0.0", releaseSHA)

				r.WriteFile("docs/README.md", "# newer commit on main\n")
				r.Commit("subsequent commit on main")
				r.Push("main")

				return r.CloneDetached("tag-v1", releaseSHA), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env: map[string]string{
						"BUILDKITE_BRANCH":                  "v1.0.0",
						"BUILDKITE_TAG":                     "v1.0.0",
						"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main",
					},
				}
			},
			wantStatus: gitdiff.StatusFullRun,
			wantRan:    allSteps,
		},
		{
			name: "checkout_shallow_depth1_all_branches",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/shallow")
				r.WriteFile("app-a/main.go", "package main\n// c1\nfunc main() {}\n")
				r.Commit("c1")
				r.WriteFile("app-a/helper.go", "package main\n// c2\nfunc helper() string { return \"c2\" }\n")
				r.Commit("c2")
				r.Push("feat/shallow")

				return r.CloneShallowAllBranches("shallow", "feat/shallow", 1), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFailOpen,
			wantRan:    allSteps,
		},
		{
			name: "checkout_single_branch_without_fetch",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/single")
				r.WriteFile("app-a/main.go", "package main\n// single\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/single")

				return r.CloneSingleBranch("single", "feat/single"), gitdiff.Options{
					Mode:      gitdiff.ModeCI,
					FetchBase: false,
					Env:       map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFailOpen,
			wantRan:    allSteps,
		},
		{
			name: "checkout_single_branch_with_fetch_diff_base",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/single-fetch")
				r.WriteFile("app-a/main.go", "package main\n// single\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/single-fetch")

				return r.CloneSingleBranch("single-fetch", "feat/single-fetch"), gitdiff.Options{
					Mode:      gitdiff.ModeCI,
					FetchBase: true,
					Env:       map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/main.go"},
		},
		{
			name: "checkout_buildkite_pr_head_ref_with_fetch_diff_base",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/pr1")
				r.WriteFile("app-a/main.go", "package main\n// pr1\nfunc main() {}\n")
				r.Commit("pr1 edit app-a")
				r.PushRef("HEAD", "refs/pull/1/head")

				return r.CloneBuildkiteRef("bk-pr-head", "refs/pull/1/head"), gitdiff.Options{
					Mode:      gitdiff.ModeCI,
					FetchBase: true,
					Env:       map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/main.go"},
		},
		{
			name: "checkout_buildkite_pr_head_ref_without_fetch",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/pr1")
				r.WriteFile("app-a/main.go", "package main\n// pr1\nfunc main() {}\n")
				r.Commit("pr1 edit app-a")
				r.PushRef("HEAD", "refs/pull/1/head")

				return r.CloneBuildkiteRef("bk-pr-head-nofetch", "refs/pull/1/head"), gitdiff.Options{
					Mode:      gitdiff.ModeCI,
					FetchBase: false,
					Env:       map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFailOpen,
			wantRan:    allSteps,
		},
		{
			name: "checkout_buildkite_pr_merge_ref",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/pr2")
				r.WriteFile("app-a/main.go", "package main\n// pr2\nfunc main() {}\n")
				r.Commit("pr2 edit app-a")

				r.Checkout("main")
				r.WriteFile("app-b/main.go", "package main\n// main advance\nfunc main() {}\n")
				r.Commit("main advances app-b")
				r.Push("main")

				r.Branch("tmp-pr-merge")
				r.Merge("feat/pr2", "Merge pull request #2 into main")
				r.PushRef("HEAD", "refs/pull/2/merge")

				return r.CloneBuildkiteRef("bk-pr-merge", "refs/pull/2/merge"), gitdiff.Options{
					Mode:      gitdiff.ModeCI,
					FetchBase: true,
					Env:       map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/main.go"},
		},
		{
			name: "checkout_blobless_filter",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/blobless")
				r.WriteFile("app-a/main.go", "package main\n// blobless\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/blobless")

				r.Checkout("main")
				r.WriteFile("app-b/main.go", "package main\n// main\nfunc main() {}\n")
				r.Commit("main edit app-b")
				r.Push("main")

				return r.CloneBlobless("blobless", "feat/blobless"), gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/main.go"},
		},
		{
			name: "working_tree_dirty_on_pr",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/dirty")
				r.WriteFile("app-a/main.go", "package main\n// committed\nfunc main() {}\n")
				r.Commit("commit app-a")
				r.Push("feat/dirty")

				d := r.CloneFull("dirty-pr", "feat/dirty")
				gitfixture.WriteFile(t, d, "app-b/main.go", "package main\n// dirty tracked\nfunc main() {}\n")
				gitfixture.WriteFile(t, d, "docs/untracked.md", "# untracked\n")

				return d, gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusDiff,
			wantRan:    []string{"always", "app-a", "go-root-and-nested"},
			wantPaths:  []string{"app-a/main.go"},
		},
		{
			name: "working_tree_dirty_on_main",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.WriteFile("app-a/main.go", "package main\n// committed\nfunc main() {}\n")
				r.Commit("commit app-a on main")
				r.Push("main")

				d := r.CloneFull("dirty-main", "main")
				gitfixture.WriteFile(t, d, "app-b/main.go", "package main\n// dirty tracked\nfunc main() {}\n")

				return d, gitdiff.Options{
					Mode: gitdiff.ModeCI,
					Env:  map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFullRun,
			wantRan:    allSteps,
		},
		{
			name: "stale_origin_main_with_fetch_failure",
			setup: func(t *testing.T) (string, gitdiff.Options) {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/stale")
				r.WriteFile("app-a/main.go", "package main\n// a\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/stale")

				d := r.CloneFull("stale", "feat/stale")
				r.RunGit(d, "remote", "set-url", "origin", "file:///nonexistent/repo.git")

				return d, gitdiff.Options{
					Mode:      gitdiff.ModeCI,
					FetchBase: true,
					Env:       map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				}
			},
			wantStatus: gitdiff.StatusFailOpen,
			wantRan:    allSteps,
		},
	}

	require.Len(t, scenarios, 25)

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			dir, opts := sc.setup(t)
			opts.Dir = dir

			res := gitdiff.Detect(context.Background(), opts)
			require.Equal(t, sc.wantStatus, res.Status, "reason=%q diffErr=%v fetchErr=%v", res.Reason, res.DiffErr, res.FetchErr)
			if sc.wantPaths != nil {
				require.Equal(t, sc.wantPaths, res.ChangedPaths)
			}
			gotRan := evaluateModel(t, res)
			require.Equal(t, sc.wantRan, gotRan, "changed=%v status=%s reason=%s", res.ChangedPaths, res.Status, res.Reason)
		})
	}
}

func TestRebuildOlderMainWithoutTagEnvFailsOpenToFullRun(t *testing.T) {
	isolateGitEnv(t)
	r := gitfixture.New(t)
	r.WriteFile("app-a/main.go", "package main\n// older\nfunc main() {}\n")
	olderSHA := r.Commit("older main commit")
	r.WriteFile("docs/README.md", "# newer\n")
	r.Commit("newer main commit")
	r.Push("main")

	dir := r.CloneDetached("rebuild", olderSHA)
	res := gitdiff.Detect(context.Background(), gitdiff.Options{
		Dir:  dir,
		Mode: gitdiff.ModeCI,
		Env:  map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
	})
	require.Equal(t, gitdiff.StatusFullRun, res.Status)
	require.True(t, res.RunAll())
	require.Contains(t, res.Reason, "merge-base")
}

func TestLocalModeWorkingTreeAndGitignore(t *testing.T) {
	isolateGitEnv(t)
	r := gitfixture.New(t)
	r.WriteFile(".gitignore", "ignored.txt\n")
	r.Commit("add gitignore")
	r.Push("main")

	r.Branch("feat/local")
	r.WriteFile("app-a/main.go", "package main\n// committed\nfunc main() {}\n")
	r.Commit("commit app-a")
	r.Push("feat/local")

	d := r.CloneFull("local-pr", "feat/local")
	// Staged edit
	gitfixture.WriteFile(t, d, "app-b/main.go", "package main\n// staged\nfunc main() {}\n")
	r.RunGit(d, "add", "app-b/main.go")
	// Unstaged edit
	gitfixture.WriteFile(t, d, "app-a/helper.go", "package main\n// unstaged\nfunc helper() string { return \"b\" }\n")
	// Untracked non-ignored file
	gitfixture.WriteFile(t, d, "docs/untracked.md", "# local draft\n")
	// Untracked gitignored file (must NOT be included)
	gitfixture.WriteFile(t, d, "ignored.txt", "should be ignored\n")

	res := gitdiff.Detect(context.Background(), gitdiff.Options{
		Dir:  d,
		Mode: gitdiff.ModeLocal,
		Env:  map[string]string{},
	})
	require.Equal(t, gitdiff.StatusDiff, res.Status)
	require.Equal(t, []string{
		"app-a/helper.go",
		"app-a/main.go",
		"app-b/main.go",
		"docs/untracked.md",
	}, res.ChangedPaths)
}

func TestLocalModeDirtyOnMainAndFallbackWithoutOrigin(t *testing.T) {
	isolateGitEnv(t)
	r := gitfixture.New(t)
	d := r.CloneFull("local-main", "main")
	// Remove origin remote so local mode falls back to local "main" branch.
	r.RunGit(d, "remote", "remove", "origin")

	// Clean working tree on main -> full run.
	cleanRes := gitdiff.Detect(context.Background(), gitdiff.Options{
		Dir:  d,
		Mode: gitdiff.ModeLocal,
		Env:  map[string]string{},
	})
	require.Equal(t, gitdiff.StatusFullRun, cleanRes.Status)
	require.Equal(t, "main", cleanRes.BaseRef)

	// Dirty tracked edit on main -> local diff picks up only that file.
	gitfixture.WriteFile(t, d, "app-b/main.go", "package main\n// local edit\nfunc main() {}\n")
	dirtyRes := gitdiff.Detect(context.Background(), gitdiff.Options{
		Dir:  d,
		Mode: gitdiff.ModeLocal,
		Env:  map[string]string{},
	})
	require.Equal(t, gitdiff.StatusDiff, dirtyRes.Status)
	require.Equal(t, []string{"app-b/main.go"}, dirtyRes.ChangedPaths)
}

func TestShadowModePopulatesHeadCommitPathsOnMain(t *testing.T) {
	isolateGitEnv(t)
	r := gitfixture.New(t)
	r.Branch("feat/both")
	r.WriteFile("app-a/main.go", "package main\n// a\nfunc main() {}\n")
	r.Commit("edit app-a")
	r.WriteFile("app-b/main.go", "package main\n// b\nfunc main() {}\n")
	r.Commit("edit app-b")

	r.Checkout("main")
	r.Merge("feat/both", "Merge PR #99")
	r.Push("main")

	d := r.CloneFull("main-shadow", "main")
	res := gitdiff.Detect(context.Background(), gitdiff.Options{
		Dir:    d,
		Mode:   gitdiff.ModeCI,
		Shadow: true,
		Env: map[string]string{
			"BUILDKITE_BRANCH":                  "main",
			"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main",
		},
	})
	require.Equal(t, gitdiff.StatusFullRun, res.Status)
	require.True(t, res.RunAll())
	require.Equal(t, []string{"app-a/main.go", "app-b/main.go"}, res.ChangedPaths)
}

func TestNotAGitRepoFailsOpen(t *testing.T) {
	isolateGitEnv(t)
	res := gitdiff.Detect(context.Background(), gitdiff.Options{
		Dir:  t.TempDir(),
		Mode: gitdiff.ModeCI,
		Env:  map[string]string{},
	})
	require.Equal(t, gitdiff.StatusFailOpen, res.Status)
	require.True(t, res.RunAll())
	require.Error(t, res.DiffErr)
}

func TestSimulateNormalizesAndSorts(t *testing.T) {
	res, err := gitdiff.Simulate([]string{
		"./app-b/main.go",
		`app-a\sub\file.go`,
		"app-a/sub/./file.go",
		"docs/café/guide.md",
		"file,with,commas.go",
	})
	require.NoError(t, err)
	require.Equal(t, gitdiff.ModeSimulated, res.Mode)
	require.Equal(t, gitdiff.StatusDiff, res.Status)
	require.False(t, res.RunAll())
	require.Equal(t, "simulated changed paths", res.Reason)
	require.Equal(t, []string{
		"app-a/sub/file.go",
		"app-b/main.go",
		"docs/café/guide.md",
		"file,with,commas.go",
	}, res.ChangedPaths)
}

func TestSimulateRejectsEmptySlice(t *testing.T) {
	_, err := gitdiff.Simulate(nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "at least one changed path is required")

	_, err = gitdiff.Simulate([]string{})
	require.Error(t, err)
	require.Contains(t, err.Error(), "at least one changed path is required")
}

func TestSimulateRejectsInvalidPaths(t *testing.T) {
	invalid := []string{
		"",
		".",
		"./",
		"..",
		"../outside.go",
		"a/../../outside.go",
		"/abs/path.go",
		`C:\abs\path.go`,
	}
	for _, p := range invalid {
		_, err := gitdiff.Simulate([]string{p})
		require.Error(t, err, "expected error for %q", p)
	}
}
