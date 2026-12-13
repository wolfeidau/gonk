package agentdiff_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/buildkite/go-pipeline"
	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/agentdiff"
	"github.com/wolfeidau/gonk/internal/gitfixture"
)

const modelPipelineYAML = `steps:
  - label: app-a
    key: app-a
    command: go test ./app-a/...
    if_changed:
      include:
        - "app-a/**"
        - "go.mod"
        - ".buildkite/**"
      exclude:
        - "app-a/**/*.md"

  - label: app-b
    key: app-b
    command: go test ./app-b/...
    if_changed:
      - "app-b/**"
      - "go.mod"
      - ".buildkite/**"

  - label: docs
    key: docs
    command: echo check docs
    if_changed: "docs/**"

  - label: go-root-and-nested
    key: go-root-and-nested
    command: echo go files
    if_changed: "**.go"

  - label: always
    key: always
    command: echo always
`

type scenarioSetup struct {
	dirForAgentDiff string
	dirForRealBin   string
	opts            agentdiff.Options
}

type scenarioRecord struct {
	Name          string   `json:"name"`
	Category      string   `json:"category"`
	DiffBase      string   `json:"diff_base"`
	ChangedPaths  []string `json:"changed_paths"`
	DisabledOnErr bool     `json:"disabled_on_err"`
	DiffErr       string   `json:"diff_err,omitempty"`
	FetchErr      string   `json:"fetch_err,omitempty"`
	AgentRan      []string `json:"agent_ran"`
	IdealRan      []string `json:"ideal_ran"`
	MatchesIdeal  bool     `json:"matches_ideal"`
	ParityWithBin *bool    `json:"parity_with_bin,omitempty"`
	Finding       string   `json:"finding,omitempty"`
}

func TestBuildkiteIfChangedScenarios(t *testing.T) {
	realBin := os.Getenv("BUILDKITE_AGENT_BIN")
	allSteps := []string{"always", "app-a", "app-b", "docs", "go-root-and-nested"}

	scenarios := []struct {
		name      string
		category  string
		setup     func(t *testing.T) scenarioSetup
		wantAgent []string // what buildkite/agent actually runs
		wantIdeal []string // what a correct CI change detector should run
		finding   string
	}{
		{
			name:     "pr_single_commit_app_a",
			category: "pr",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/a")
				r.WriteFile("app-a/main.go", "package main\n// changed\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/a")
				return twoClones(r, "feat/a", func(name string) string {
					return r.CloneFull(name, "feat/a")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env: map[string]string{
						"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
						"BUILDKITE_PIPELINE_DEFAULT_BRANCH":  "main",
					},
				})
			},
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
		},
		{
			name:     "pr_diverged_main_three_dot",
			category: "pr",
			setup: func(t *testing.T) scenarioSetup {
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

				return twoClones(r, "feat/a", func(name string) string {
					return r.CloneFull(name, "feat/a")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
		},
		{
			name:     "pr_merge_from_main",
			category: "pr",
			setup: func(t *testing.T) scenarioSetup {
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

				return twoClones(r, "feat/a", func(name string) string {
					return r.CloneFull(name, "feat/a")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
		},
		{
			name:     "pr_edit_then_revert_app_a",
			category: "pr",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/revert")
				r.WriteFile("app-a/main.go", "package main\n// temp\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.WriteFile("app-a/main.go", "package main\n\nfunc main() {}\n")
				r.WriteFile("docs/README.md", "# Updated\n")
				r.Commit("revert app-a and edit docs")
				r.Push("feat/revert")

				return twoClones(r, "feat/revert", func(name string) string {
					return r.CloneFull(name, "feat/revert")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "docs"},
			wantIdeal: []string{"always", "docs"},
		},
		{
			name:     "pr_exclude_markdown_under_app_a",
			category: "glob",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/app-a-md")
				r.WriteFile("app-a/README.md", "# App A notes\n")
				r.Commit("add app-a markdown")
				r.Push("feat/app-a-md")

				return twoClones(r, "feat/app-a-md", func(name string) string {
					return r.CloneFull(name, "feat/app-a-md")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always"},
			wantIdeal: []string{"always"},
		},
		{
			name:     "pr_file_deletion",
			category: "files",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/delete")
				r.Remove("app-a/helper.go")
				r.Commit("delete app-a helper")
				r.Push("feat/delete")

				return twoClones(r, "feat/delete", func(name string) string {
					return r.CloneFull(name, "feat/delete")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
		},
		{
			name:     "pr_cross_app_rename_git_mv",
			category: "files",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/rename")
				r.Move("app-a/util.go", "app-b/util.go")
				r.Commit("move util from app-a to app-b")
				r.Push("feat/rename")

				return twoClones(r, "feat/rename", func(name string) string {
					return r.CloneFull(name, "feat/rename")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			// BUG: git diff --name-only uses default diff.renames=true and omits source path app-a/util.go!
			wantAgent: []string{"always", "app-b", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "app-b", "go-root-and-nested"},
			finding:   "DEFECT (high): git diff --name-only with default diff.renames=true outputs only destination app-b/util.go and drops deleted source app-a/util.go, silently skipping app-a tests after code is moved out of app-a. Fix: pass --no-renames.",
		},
		{
			name:     "pr_non_ascii_utf8_filename",
			category: "files",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/utf8")
				r.WriteFile("app-a/café.go", "package main\nfunc cafe() {}\n")
				r.Commit("add utf-8 filename in app-a")
				r.Push("feat/utf8")

				return twoClones(r, "feat/utf8", func(name string) string {
					return r.CloneFull(name, "feat/utf8")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			// BUG: git's default core.quotePath=true emits `"app-a/caf\303\251.go"` (with surrounding quotes!),
			// so neither "app-a/**" nor "**.go" matches!
			wantAgent: []string{"always"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
			finding:   "DEFECT (medium): git defaults to core.quotePath=true, emitting C-quoted path `\"app-a/caf\\303\\251.go\"`. Leading/trailing quotes break zzglob matching on both `app-a/**` and `**.go`. Fix: pass `-c core.quotePath=false` (or `-z`).",
		},
		{
			name:     "pr_dotfile_buildkite_change",
			category: "glob",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/ci")
				r.WriteFile(".buildkite/pipeline.yml", "steps:\n  - command: echo changed\n")
				r.Commit("edit buildkite pipeline")
				r.Push("feat/ci")

				return twoClones(r, "feat/ci", func(name string) string {
					return r.CloneFull(name, "feat/ci")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "app-a", "app-b"},
			wantIdeal: []string{"always", "app-a", "app-b"},
		},
		{
			name:     "pr_docs_only",
			category: "pr",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/docs")
				r.WriteFile("docs/README.md", "# Docs only\n")
				r.Commit("update readme")
				r.Push("feat/docs")

				return twoClones(r, "feat/docs", func(name string) string {
					return r.CloneFull(name, "feat/docs")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "docs"},
			wantIdeal: []string{"always", "docs"},
		},
		{
			name:     "main_single_commit",
			category: "main",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.WriteFile("app-a/main.go", "package main\n// main edit\nfunc main() {}\n")
				r.Commit("direct commit to main")
				r.Push("main")

				return twoClones(r, "main", func(name string) string {
					return r.CloneFull(name, "main")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: allSteps,
			finding:   "DESIGN NOTE: On main (HEAD == origin/main), buildkite/agent still skips unchanged steps via `git log --first-parent -1` instead of running the full suite by default.",
		},
		{
			name:     "main_multi_commit_push",
			category: "main",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.WriteFile("app-a/main.go", "package main\n// commit 1\nfunc main() {}\n")
				r.Commit("commit 1: app-a")
				r.WriteFile("app-b/main.go", "package main\n// commit 2\nfunc main() {}\n")
				r.Commit("commit 2: app-b")
				r.Push("main")

				return twoClones(r, "main", func(name string) string {
					return r.CloneFull(name, "main")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				})
			},
			// BUG: HEAD == origin/main only checks git log --first-parent -1 (commit 2), silently dropping commit 1 (app-a)!
			wantAgent: []string{"always", "app-b", "go-root-and-nested"},
			wantIdeal: allSteps,
			finding:   "DEFECT (high): When multiple commits are pushed to main (or fast-forward merged), `git log --first-parent -1` inspects only HEAD and silently skips app-a changed in HEAD~1.",
		},
		{
			name:     "main_merge_commit_two_apps",
			category: "main",
			setup: func(t *testing.T) scenarioSetup {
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

				return twoClones(r, "main", func(name string) string {
					return r.CloneFull(name, "main")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "app-a", "app-b", "go-root-and-nested"},
			wantIdeal: allSteps,
		},
		{
			name:     "main_initial_root_commit",
			category: "main",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t) // only 1 commit (root commit), pushed to main
				return twoClones(r, "main", func(name string) string {
					return r.CloneFull(name, "main")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				})
			},
			// Let's verify empirically whether git log --first-parent -1 --name-only --pretty=format:
			// includes files on a root commit or returns empty!
			wantAgent: []string{"always", "app-a", "app-b", "docs", "go-root-and-nested"},
			wantIdeal: allSteps,
		},
		{
			name:     "tag_or_rebuild_on_older_main_commit",
			category: "tag_rebuild",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.WriteFile("app-a/main.go", "package main\n// release commit\nfunc main() {}\n")
				releaseSHA := r.Commit("release commit")
				r.Tag("v1.0.0", releaseSHA)

				r.WriteFile("docs/README.md", "# newer commit on main\n")
				r.Commit("subsequent commit on main")
				r.Push("main")

				return twoClones(r, "tag-v1", func(name string) string {
					return r.CloneDetached(name, releaseSHA)
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env: map[string]string{
						"BUILDKITE_BRANCH":                  "v1.0.0",
						"BUILDKITE_TAG":                     "v1.0.0",
						"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main",
					},
				})
			},
			// CRITICAL BUG: HEAD (releaseSHA) != origin/main (newer commit), so merge-base(origin/main, HEAD) == HEAD!
			// git diff --name-only HEAD returns EMPTY, skipping EVERY if_changed step on a tag build or rebuild of an older commit!
			wantAgent: []string{"always"},
			wantIdeal: allSteps,
			finding:   "DEFECT (critical): Tagging or rebuilding any non-tip commit on main yields HEAD != origin/main and merge-base(origin/main, HEAD) == HEAD. `git diff --name-only HEAD` returns 0 files and silently skips EVERY if_changed step.",
		},
		{
			name:     "checkout_shallow_depth1_all_branches",
			category: "checkout",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/shallow")
				r.WriteFile("app-a/main.go", "package main\n// c1\nfunc main() {}\n")
				r.Commit("c1")
				r.WriteFile("app-a/helper.go", "package main\n// c2\nfunc helper() string { return \"c2\" }\n")
				r.Commit("c2")
				r.Push("feat/shallow")

				return twoClones(r, "shallow", func(name string) string {
					return r.CloneShallowAllBranches(name, "feat/shallow", 1)
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			// merge-base fails on --depth=1; agent fails open and runs all steps.
			wantAgent: allSteps,
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
			finding:   "CAVEAT (safe fail-open): On --depth=1 clones where merge-base is truncated, `git merge-base` fails and buildkite/agent fails open (runs all steps).",
		},
		{
			name:     "checkout_single_branch_without_fetch",
			category: "checkout",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/single")
				r.WriteFile("app-a/main.go", "package main\n// single\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/single")

				return twoClones(r, "single", func(name string) string {
					return r.CloneSingleBranch(name, "feat/single")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					FetchDiffBase:  false,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: allSteps,
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
			finding:   "CAVEAT (safe fail-open): Single-branch clone lacks refs/remotes/origin/main; with default --fetch-diff-base=false, rev-parse fails and agent fails open (runs all steps).",
		},
		{
			name:     "checkout_single_branch_with_fetch_diff_base",
			category: "checkout",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/single-fetch")
				r.WriteFile("app-a/main.go", "package main\n// single\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/single-fetch")

				return twoClones(r, "single-fetch", func(name string) string {
					return r.CloneSingleBranch(name, "feat/single-fetch")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					FetchDiffBase:  true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			// BUG: In a --single-branch clone, remote.origin.fetch only maps feat/single-fetch, so
			// `git fetch -- origin main` writes FETCH_HEAD and NEVER creates refs/remotes/origin/main!
			// `git rev-parse origin/main` STILL fails!
			wantAgent: allSteps,
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
			finding:   "DEFECT (medium): Even with --fetch-diff-base=true, `git fetch -- origin main` in a --single-branch clone only updates FETCH_HEAD (never creates refs/remotes/origin/main because remote.origin.fetch is restricted), so `git rev-parse origin/main` still fails and if_changed disables itself.",
		},
		{
			name:     "checkout_buildkite_pr_head_ref_with_fetch_diff_base",
			category: "checkout",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/pr1")
				r.WriteFile("app-a/main.go", "package main\n// pr1\nfunc main() {}\n")
				r.Commit("pr1 edit app-a")
				r.PushRef("HEAD", "refs/pull/1/head")

				return twoClones(r, "bk-pr-head", func(name string) string {
					return r.CloneBuildkiteRef(name, "refs/pull/1/head")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					FetchDiffBase:  true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			// Wait: in `git init` + `git remote add origin` (standard default refspec +refs/heads/*:refs/remotes/origin/*),
			// `git fetch -- origin main` DOES update refs/remotes/origin/main! Let's verify empirically!
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
		},
		{
			name:     "checkout_buildkite_pr_head_ref_without_fetch",
			category: "checkout",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/pr1")
				r.WriteFile("app-a/main.go", "package main\n// pr1\nfunc main() {}\n")
				r.Commit("pr1 edit app-a")
				r.PushRef("HEAD", "refs/pull/1/head")

				return twoClones(r, "bk-pr-head-nofetch", func(name string) string {
					return r.CloneBuildkiteRef(name, "refs/pull/1/head")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					FetchDiffBase:  false,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: allSteps,
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
			finding:   "CAVEAT (operational): Default Buildkite PR checkout (`git fetch origin refs/pull/N/head`) does not create refs/remotes/origin/main; with default --fetch-diff-base=false, if_changed silently fails open unless you enable --fetch-diff-base or git-fetch-base-branch.",
		},
		{
			name:     "checkout_buildkite_pr_merge_ref",
			category: "checkout",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/pr2")
				r.WriteFile("app-a/main.go", "package main\n// pr2\nfunc main() {}\n")
				r.Commit("pr2 edit app-a")

				r.Checkout("main")
				r.WriteFile("app-b/main.go", "package main\n// main advance\nfunc main() {}\n")
				r.Commit("main advances app-b")
				r.Push("main")

				// Simulate GitHub speculative refs/pull/2/merge (merge commit of main + feat/pr2).
				r.Branch("tmp-pr-merge")
				r.Merge("feat/pr2", "Merge pull request #2 into main")
				r.PushRef("HEAD", "refs/pull/2/merge")

				return twoClones(r, "bk-pr-merge", func(name string) string {
					return r.CloneBuildkiteRef(name, "refs/pull/2/merge")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					FetchDiffBase:  true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
		},
		{
			name:     "checkout_blobless_filter",
			category: "checkout",
			setup: func(t *testing.T) scenarioSetup {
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

				return twoClones(r, "blobless", func(name string) string {
					return r.CloneBlobless(name, "feat/blobless")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
		},
		{
			name:     "working_tree_dirty_on_pr",
			category: "local_dirty",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/dirty")
				r.WriteFile("app-a/main.go", "package main\n// committed\nfunc main() {}\n")
				r.Commit("commit app-a")
				r.Push("feat/dirty")

				return twoClones(r, "dirty-pr", func(name string) string {
					d := r.CloneFull(name, "feat/dirty")
					// Unstaged tracked edit to app-b AND untracked new file in docs/.
					gitfixture.WriteFile(t, d, "app-b/main.go", "package main\n// dirty tracked\nfunc main() {}\n")
					gitfixture.WriteFile(t, d, "docs/untracked.md", "# untracked\n")
					return d
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})
			},
			// BUG / ASYMMETRY: `git diff --name-only <mergeBase>` omits `HEAD`, so it diffs against the WORKING TREE!
			// It picks up dirty tracked app-b/main.go (polluting CI if a pre-command hook touches a tracked file),
			// while ignoring untracked docs/untracked.md (incomplete for local dev)!
			wantAgent: []string{"always", "app-a", "app-b", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"}, // ideal in CI (committed-only); ideal locally would also include docs!
			finding:   "DEFECT (medium): `git diff --name-only <mergeBase>` omits HEAD, so it diffs against the working tree: dirty tracked edits pollute CI (app-b triggered), while untracked files (docs/untracked.md) are missed for local runs.",
		},
		{
			name:     "working_tree_dirty_on_main",
			category: "local_dirty",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.WriteFile("app-a/main.go", "package main\n// committed\nfunc main() {}\n")
				r.Commit("commit app-a on main")
				r.Push("main")

				return twoClones(r, "dirty-main", func(name string) string {
					d := r.CloneFull(name, "main")
					gitfixture.WriteFile(t, d, "app-b/main.go", "package main\n// dirty tracked\nfunc main() {}\n")
					return d
				}, agentdiff.Options{
					ApplyIfChanged: true,
					Env:            map[string]string{"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main"},
				})
			},
			// ASYMMETRY: On main, `git log --first-parent -1` ignores the working tree completely (unlike the PR branch!).
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: allSteps,
			finding:   "DEFECT (low): Asymmetric working-tree handling: on PR branches `git diff <mergeBase>` reads dirty tracked files, whereas on main `git log -1` ignores them completely.",
		},
		{
			name:     "stale_origin_main_with_fetch_failure",
			category: "checkout",
			setup: func(t *testing.T) scenarioSetup {
				t.Helper()
				r := gitfixture.New(t)
				r.Branch("feat/stale")
				r.WriteFile("app-a/main.go", "package main\n// a\nfunc main() {}\n")
				r.Commit("edit app-a")
				r.Push("feat/stale")

				// Clone BEFORE main advances.
				setup := twoClones(r, "stale", func(name string) string {
					return r.CloneFull(name, "feat/stale")
				}, agentdiff.Options{
					ApplyIfChanged: true,
					FetchDiffBase:  true,
					Env:            map[string]string{"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main"},
				})

				// Advance main, merge main into feat/stale locally? Better: break origin URL so fetch fails
				// while stale origin/main still resolves.
				r.RunGit(setup.dirForAgentDiff, "remote", "set-url", "origin", "file:///nonexistent/repo.git")
				if setup.dirForRealBin != "" {
					r.RunGit(setup.dirForRealBin, "remote", "set-url", "origin", "file:///nonexistent/repo.git")
				}
				return setup
			},
			wantAgent: []string{"always", "app-a", "go-root-and-nested"},
			wantIdeal: []string{"always", "app-a", "go-root-and-nested"},
			finding:   "CAVEAT (operational): When --fetch-diff-base fails (network/auth error), buildkite/agent logs an error and continues diffing against whatever stale origin/main already exists locally instead of failing open.",
		},
	}

	var records []scenarioRecord

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			setup := sc.setup(t)
			opts := setup.opts
			opts.Dir = setup.dirForAgentDiff

			p, err := pipeline.Parse(strings.NewReader(modelPipelineYAML))
			require.NoError(t, err)

			res := agentdiff.Apply(opts, p.Steps)
			agentRan := ranSteps(agentdiff.StepStatuses(p.Steps))

			rec := scenarioRecord{
				Name:          sc.name,
				Category:      sc.category,
				DiffBase:      res.DiffBase,
				ChangedPaths:  res.ChangedPaths,
				DisabledOnErr: res.DisabledOnErr,
				AgentRan:      agentRan,
				IdealRan:      sc.wantIdeal,
				MatchesIdeal:  slices.Equal(agentRan, sc.wantIdeal),
				Finding:       sc.finding,
			}
			if res.DiffErr != nil {
				rec.DiffErr = res.DiffErr.Error()
			}
			if res.FetchErr != nil {
				rec.FetchErr = res.FetchErr.Error()
			}

			// Cross-check against the real unmodified buildkite-agent binary when available.
			if realBin != "" {
				realRan := runRealBuildkiteAgent(t, realBin, setup.dirForRealBin, opts)
				parity := slices.Equal(agentRan, realRan)
				rec.ParityWithBin = &parity
				require.Equal(t, realRan, agentRan,
					"extracted agentdiff diverged from real buildkite-agent binary!\nreal=%v\nextracted=%v\nchanged=%v\nlogs=%v",
					realRan, agentRan, res.ChangedPaths, res.Logs)
			}

			t.Logf("changed=%v disabledOnErr=%v agentRan=%v idealRan=%v",
				res.ChangedPaths, res.DisabledOnErr, agentRan, sc.wantIdeal)
			if sc.finding != "" {
				t.Logf("finding: %s", sc.finding)
			}

			require.Equal(t, sc.wantAgent, agentRan,
				"unexpected buildkite/agent behavior (changed=%v, diffErr=%v, logs=%v)",
				res.ChangedPaths, res.DiffErr, res.Logs)

			records = append(records, rec)
		})
	}

	if outPath := os.Getenv("GONK_DATASET_OUT"); outPath != "" {
		require.NoError(t, os.MkdirAll(filepath.Dir(outPath), 0o755))
		data, err := json.MarshalIndent(records, "", "  ")
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(outPath, append(data, '\n'), 0o644))
	}
}

func twoClones(_ *gitfixture.Repo, label string, cloneFn func(name string) string, opts agentdiff.Options) scenarioSetup {
	s := scenarioSetup{
		dirForAgentDiff: cloneFn(label + "-extracted"),
		opts:            opts,
	}
	if os.Getenv("BUILDKITE_AGENT_BIN") != "" {
		s.dirForRealBin = cloneFn(label + "-realbin")
	}
	return s
}

func ranSteps(statuses map[string]bool) []string {
	var ran []string
	for k, skipped := range statuses {
		if !skipped {
			ran = append(ran, k)
		}
	}
	slices.Sort(ran)
	return ran
}

func runRealBuildkiteAgent(t *testing.T, binPath, dir string, opts agentdiff.Options) []string {
	t.Helper()
	pFile := filepath.Join(t.TempDir(), "pipeline.yml")
	require.NoError(t, os.WriteFile(pFile, []byte(modelPipelineYAML), 0o600))

	args := []string{
		"pipeline", "upload",
		"--dry-run",
		"--format", "json",
		"--no-interpolation",
		"--agent-access-token", "dry-run-dummy",
	}
	if !opts.ApplyIfChanged {
		args = append(args, "--apply-if-changed=false")
	}
	if opts.GitDiffBase != "" {
		args = append(args, "--git-diff-base", opts.GitDiffBase)
	}
	if opts.FetchDiffBase {
		args = append(args, "--fetch-diff-base")
	}
	args = append(args, pFile)

	cmd := exec.Command(binPath, args...)
	cmd.Dir = dir
	// Strip host BUILDKITE_* env vars so tests are completely isolated.
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "BUILDKITE_") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	for k, v := range opts.Env {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	require.NoError(t, err, "real buildkite-agent failed:\nstdout: %s\nstderr: %s", stdout.String(), stderr.String())

	var parsed struct {
		Steps []map[string]any `json:"steps"`
	}
	require.NoError(t, json.Unmarshal(stdout.Bytes(), &parsed), "stdout: %s", stdout.String())

	var ran []string
	for _, s := range parsed.Steps {
		key, _ := s["key"].(string)
		if _, skipped := s["skip"]; !skipped {
			ran = append(ran, key)
		}
	}
	slices.Sort(ran)
	return ran
}
