# Iteration 0: `buildkite/agent` `if_changed` teardown

Target audited: `github.com/buildkite/agent` v4 at commit `347c4d17ec7a068c5961943cc876f1ca3a36cc67` (`clicommand/pipeline_upload.go`, lines 350 to 368 and 823 to 1180).

All 25 scenarios in `internal/agentdiff/scenarios_test.go` were executed against both our faithful Go extraction (`internal/agentdiff`) and a real compiled `buildkite-agent pipeline upload --dry-run --format json` binary. Every scenario achieved 100% behavioral parity (`parity_with_bin: true`). The raw machine-readable dataset is stored in `docs/iteration-0-dataset.json`.

## Summary verdict

Do not borrow `buildkite/agent`'s git-diff implementation (`computeGitDiff` / `gatherChangedPaths`) as the base for `gonk`.

Reuse two upstream building blocks instead:
- `github.com/buildkite/go-pipeline` for Buildkite pipeline AST, YAML/JSON parsing, and serialization.
- `drjosh.dev/zzglob` for glob matching (clean semantics, supports `**/*.go` matching root files, brace expansion `go.{mod,sum}`, dotfiles, and include/exclude lists).

Build our own small, well-tested git-diff layer in `gonk` so we fix the silent-skip defects below and support consistent local working-tree + CI committed-only modes.

## Upstream test coverage gap

`buildkite/agent`'s own unit tests (`clicommand/pipeline_upload_test.go`, lines 753 to 1292) set `gathered: true` with hardcoded `changedPaths` slices. There are zero git-backed tests exercising `computeGitDiff` or `gatherChangedPaths` in `buildkite/agent`. Every defect below passed upstream CI because real git invocations were never tested.

## Defects found (empirically reproduced)

1. Critical: silent skip of all `if_changed` steps on tag builds or rebuilds of non-tip `main` commits (`tag_or_rebuild_on_older_main_commit`)
   - Cause: `diffBase` resolves to `origin/main` (lines 358 to 365). When `HEAD` is an older commit on `main` (for example tagging `v1.0.0` on `HEAD~1` or rebuilding an earlier commit after `main` moved forward), `HEAD != origin/main`, so `computeGitDiff` enters the `else` branch (line 879). `git merge-base origin/main HEAD` returns `HEAD`, and `git diff --name-only HEAD` returns zero files.
   - Impact: every step with `if_changed` is silently skipped on release tags or historical rebuilds.
   - Fix for `gonk`: run all steps by default on `BUILDKITE_BRANCH == BUILDKITE_PIPELINE_DEFAULT_BRANCH`, tag builds (`BUILDKITE_TAG != ""`), and whenever `merge-base(diffBase, HEAD) == HEAD` (unless explicitly overridden in shadow/experiment mode).

2. High: cross-directory `git mv` silently drops the source directory (`pr_cross_app_rename_git_mv`)
   - Cause: `git diff --name-only <mergeBase>` (line 888) inherits Git's default `diff.renames=true`. When `app-a/util.go` is moved to `app-b/util.go`, Git outputs only `app-b/util.go`.
   - Impact: `app-a` loses a file (potentially breaking compilation) and its tests and lint are silently skipped.
   - Fix for `gonk`: pass `--no-renames` to `git diff` (and `git log`) so both the deleted source path and added destination path are emitted.

3. High: multi-commit pushes or fast-forward merges to `main` silently skip earlier commits (`main_multi_commit_push`)
   - Cause: when `HEAD == origin/main` (line 853), `computeGitDiff` falls back to `git log --first-parent -1 --name-only --pretty=format:` (line 874), inspecting only the single newest commit.
   - Impact: pushing 2 or more commits to `main` silently skips every step modified in commits before `HEAD`. (Buildkite logs a warning acknowledging this.)
   - Fix for `gonk`: default to running the full pipeline on `main` (with an optional shadow mode to record what the diff subset would have been).

4. Medium: non-ASCII / UTF-8 filenames fail glob matching (`pr_non_ascii_utf8_filename`)
   - Cause: Git defaults to `core.quotePath=true`. `git diff --name-only` emits `"app-a/caf\303\251.go"` with literal surrounding quotes and octal escapes, so neither `app-a/**` nor `**.go` matches in `zzglob`.
   - Impact: any step watching paths containing non-ASCII characters (or quotes/tabs) is silently skipped.
   - Fix for `gonk`: pass `-c core.quotePath=false` and `-z` (NUL-delimited output) to `git diff` and `git log`.

5. Medium: `--fetch-diff-base` fails in `--single-branch` clones (`checkout_single_branch_with_fetch_diff_base`)
   - Cause: `gatherChangedPaths` runs `git fetch -- origin main` (line 1099). In a `--single-branch` clone, `remote.origin.fetch` maps only the checked-out branch, so `git fetch -- origin main` updates `FETCH_HEAD` and never creates `refs/remotes/origin/main`. `git rev-parse origin/main` still fails and disables `if_changed`.
   - Impact: `--fetch-diff-base` does not rescue `--single-branch` checkouts (safe fail-open, but skipping never activates).
   - Fix for `gonk`: fetch with an explicit refspec (`git fetch --no-tags origin refs/heads/<base>:refs/remotes/origin/<base>`) or resolve against `FETCH_HEAD` directly.

6. Medium: `git diff --name-only <mergeBase>` omits `HEAD` (`working_tree_dirty_on_pr`)
   - Cause: passing only `<mergeBase>` (line 888) diffs `<mergeBase>` against the working tree instead of `<mergeBase> HEAD`.
   - Impact: in CI, any pre-command hook or bootstrap script that modifies a tracked file triggers unrelated steps; locally, untracked new files are still ignored, so it is neither clean committed-only CI behavior nor complete local working-tree behavior.
   - Fix for `gonk`: use explicit `git diff --no-renames -z --name-only <mergeBase> HEAD` in committed-only (CI) mode, and union with staged + unstaged + untracked non-ignored files (`git ls-files --others --exclude-standard -z`) in local mode.

7. Low: asymmetric working-tree behavior between PR branches and `main` (`working_tree_dirty_on_main`)
   - Cause: PR branches run `git diff --name-only <mergeBase>` (includes dirty tracked files), while `HEAD == origin/main` runs `git log --first-parent -1` (ignores dirty working tree completely).

8. Minor CLI friction: `buildkite-agent pipeline upload --dry-run` still rejects invocations lacking `--agent-access-token` during flag validation even though dry-run never contacts the API.

## Operational caveats verified

- Default Buildkite PR checkouts (`git fetch origin refs/pull/N/head`, `checkout_buildkite_pr_head_ref_without_fetch`) do not populate `refs/remotes/origin/main`. With default `--fetch-diff-base=false`, `if_changed` silently fails open on every PR unless `--fetch-diff-base` or agent `git-fetch-base-branch` is enabled.
- Shallow clones (`--depth=1`, `checkout_shallow_depth1_all_branches`) fail `git merge-base` and safely fail open. Blobless clones (`--filter=blob:none`, `checkout_blobless_filter`) work cleanly and preserve full merge-base resolution without downloading blobs.
- When `--fetch-diff-base` fails against an unreachable remote (`stale_origin_main_with_fetch_failure`), `buildkite/agent` logs an error and continues diffing against whatever stale `origin/main` already exists in a cached checkout instead of failing open.
- Pipeline signing runs before `ifChanged.apply` (`pipeline_upload.go:431` vs `452`), and `if_changed` unconditionally overwrites any existing `skip` value on a step (`line 1076`).

## What worked well

- PR branches with full or blobless clones, diverged `origin/main`, merges from `origin/main`, edit-then-revert commits, file deletions, initial root commits, and GitHub speculative PR merges (`refs/pull/N/merge` with `origin/main` fetched) all computed the right file list.
- `drjosh.dev/zzglob` handled every glob case cleanly: `**/*.go` matches both root-level `main.go` and nested `app-a/sub/main.go`, `go.{mod,sum}` brace expansion works, dotfiles (`.buildkite/**`, `.golangci.yml`) match by default, and `include` + `exclude` object rules work as expected.

## Complete scenario matrix (25 scenarios)

| Scenario | Category | Changed paths seen by agent | Agent ran | Ideal CI ran | Parity w/ real bin | Status |
| --- | --- | --- | --- | --- | --- | --- |
| `pr_single_commit_app_a` | pr | `app-a/main.go` | `always, app-a, go` | `always, app-a, go` | yes | pass |
| `pr_diverged_main_three_dot` | pr | `app-a/main.go` | `always, app-a, go` | `always, app-a, go` | yes | pass |
| `pr_merge_from_main` | pr | `app-a/main.go` | `always, app-a, go` | `always, app-a, go` | yes | pass |
| `pr_edit_then_revert_app_a` | pr | `docs/README.md` | `always, docs` | `always, docs` | yes | pass |
| `pr_exclude_markdown_under_app_a` | glob | `app-a/README.md` | `always` | `always` | yes | pass |
| `pr_file_deletion` | files | `app-a/helper.go` | `always, app-a, go` | `always, app-a, go` | yes | pass |
| `pr_cross_app_rename_git_mv` | files | `app-b/util.go` | `always, app-b, go` | `always, app-a, app-b, go` | yes | defect (high) |
| `pr_non_ascii_utf8_filename` | files | `"app-a/caf\303\251.go"` | `always` | `always, app-a, go` | yes | defect (medium) |
| `pr_dotfile_buildkite_change` | glob | `.buildkite/pipeline.yml` | `always, app-a, app-b` | `always, app-a, app-b` | yes | pass |
| `pr_docs_only` | pr | `docs/README.md` | `always, docs` | `always, docs` | yes | pass |
| `main_single_commit` | main | `app-a/main.go` | `always, app-a, go` | all 5 steps | yes | design diff |
| `main_multi_commit_push` | main | `app-b/main.go` | `always, app-b, go` | all 5 steps | yes | defect (high) |
| `main_merge_commit_two_apps` | main | `app-a/main.go, app-b/main.go` | `always, app-a, app-b, go` | all 5 steps | yes | design diff |
| `main_initial_root_commit` | main | all 7 files | all 5 steps | all 5 steps | yes | pass |
| `tag_or_rebuild_on_older_main_commit` | tag_rebuild | (empty) | `always` | all 5 steps | yes | defect (critical) |
| `checkout_shallow_depth1_all_branches` | checkout | (merge-base error) | all 5 steps | `always, app-a, go` | yes | caveat (fail-open) |
| `checkout_single_branch_without_fetch` | checkout | (rev-parse error) | all 5 steps | `always, app-a, go` | yes | caveat (fail-open) |
| `checkout_single_branch_with_fetch_diff_base` | checkout | (rev-parse error) | all 5 steps | `always, app-a, go` | yes | defect (medium) |
| `checkout_buildkite_pr_head_ref_with_fetch_diff_base` | checkout | `app-a/main.go` | `always, app-a, go` | `always, app-a, go` | yes | pass |
| `checkout_buildkite_pr_head_ref_without_fetch` | checkout | (rev-parse error) | all 5 steps | `always, app-a, go` | yes | caveat (fail-open) |
| `checkout_buildkite_pr_merge_ref` | checkout | `app-a/main.go` | `always, app-a, go` | `always, app-a, go` | yes | pass |
| `checkout_blobless_filter` | checkout | `app-a/main.go` | `always, app-a, go` | `always, app-a, go` | yes | pass |
| `working_tree_dirty_on_pr` | local_dirty | `app-a/main.go, app-b/main.go` | `always, app-a, app-b, go` | `always, app-a, go` (CI) | yes | defect (medium) |
| `working_tree_dirty_on_main` | local_dirty | `app-a/main.go` | `always, app-a, go` | all 5 steps | yes | defect (low) |
| `stale_origin_main_with_fetch_failure` | checkout | `app-a/main.go` (fetch error) | `always, app-a, go` | `always, app-a, go` | yes | caveat (stale base) |

(`go` in the table abbreviates the `go-root-and-nested` step.)

## Recommended design for Iteration 1

1. Keep `internal/gitfixture` as our permanent regression harness, and build `gonk`'s own `internal/gitdiff` package passing every one of these 25 scenarios against the **ideal** column.
2. Core `gitdiff` rules:
   - Always pass `-c core.quotePath=false`, `--no-renames`, and `-z` to `git diff`.
   - Separate CI committed mode (`git diff --no-renames -z --name-only <mergeBase> HEAD`) from local mode (committed diff plus staged, unstaged, and untracked non-ignored files).
   - Default to full run on `main`, tags, missing/unreachable base ref, fetch failure, or whenever `merge-base(base, HEAD) == HEAD` (while supporting shadow-mode reporting to record the computed subset as a datapoint).
   - Fetch base refs with an explicit destination refspec (`refs/heads/<base>:refs/remotes/origin/<base>`) so `--single-branch` clones work too.
3. Reuse `drjosh.dev/zzglob` for include/exclude matching and `github.com/buildkite/go-pipeline` for emitting Buildkite YAML (omitting unmatched steps, pruning `depends_on` and empty groups, adding a no-op fallback step if zero steps remain, and rendering a collapsible `<details>` debug annotation).
