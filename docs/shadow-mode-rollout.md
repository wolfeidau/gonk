# Shadow-Mode Rollout Guide

Before trusting selective skipping on a production repository, run `gonk` in shadow mode on `main` (and optionally on PRs) so every build still executes the full pipeline while recording what change filtering would have selected and omitted.

## How shadow mode works

When `--shadow` is passed to `gonk emit`:

1. Execution is unchanged: `gonk` emits every enabled step in the repository. No step is omitted and no `depends_on` edge is pruned.
2. Filtered subset is recorded in parallel: `gonk` computes the diff (`<mergeBase>..HEAD` on branches, or `HEAD` commit/merge diff on `main` and tags), evaluates all step globs, and records `would_select`, `would_omit`, `would_noop`, and per-step `decisions`.
3. Structured outputs are published:
   - Collapsible `<details>` Buildkite annotation (`--annotation-out gonk-annotation.md`) displays a `Shadow comparison` table directly on the build page.
   - Machine-readable JSON (`--shadow-out gonk-shadow.json`) uploads as a Buildkite artifact for automated false-skip auditing across builds.

If git diff fails (for example a broken fetch or shallow `--depth=1` clone), shadow mode records `"can_filter": false` with the fail-open reason and still runs the full pipeline.

## Recommended Buildkite wiring

In [.buildkite/emit.sh](../.buildkite/emit.sh), shadow mode is enabled on `main` and tags while PR branches run normal selective skipping:

```bash
#!/usr/bin/env bash
set -euo pipefail

args=(emit --fetch-base --annotation-out gonk-annotation.md)
if [[ "${BUILDKITE_BRANCH:-}" == "${BUILDKITE_PIPELINE_DEFAULT_BRANCH:-main}" ]] || [[ -n "${BUILDKITE_TAG:-}" ]]; then
  args+=(--shadow --shadow-out gonk-shadow.json)
fi

go run ./cmd/gonk "${args[@]}" > gonk-pipeline.yml
buildkite-agent annotate --style info --context gonk-plan < gonk-annotation.md
buildkite-agent pipeline upload --no-interpolation gonk-pipeline.yml
```

During initial rollout on a new repository, pass `--shadow --shadow-out gonk-shadow.json` unconditionally on both PRs and `main` until the graduation criteria below are met.

## Inspecting `gonk-shadow.json`

Each shadow build uploads `gonk-shadow.json` with this shape:

```json
{
  "can_filter": true,
  "reason": "default branch build (main)",
  "changed_paths": [
    "examples/terraform-app/modules/label/main.tf"
  ],
  "would_select": [
    "terraform-app-fmt",
    "terraform-app-validate",
    "terraform-app-tflint",
    "terraform-app-apply",
    "terraform-app-plan"
  ],
  "would_omit": [
    "gonk-lint",
    "gonk-test",
    "gonk-build"
  ],
  "would_noop": false,
  "decisions": [
    {
      "key": "terraform-app-validate",
      "selected": true,
      "reason": "matched \"examples/terraform-app/modules/label/**/*.tf\" (examples/terraform-app/modules/label/main.tf)"
    }
  ]
}
```

### Detecting false skips

A false skip occurs when a build on `main` (or a shadow PR build) has a failed job whose step key appears in `would_omit`:

1. Fetch failed jobs for a build and download `gonk-shadow.json` from the `gonk-emit` job's artifacts.
2. Intersect the failed step keys with `would_omit`:

```sh
jq -r --argjson failed '["go-app-test"]' '
  .would_omit as $omitted
  | ($failed | map(select(. as $k | $omitted | index($k))))
  | if length > 0 then "FALSE SKIP DETECTED: \(join(", "))" else "ok: no false skips" end
' gonk-shadow.json
```

3. For every false skip, inspect `changed_paths` in `gonk-shadow.json` to see which file caused the failure:
   - Shared cross-language contract or fixture: add it to `add_inputs` in the affected app's `gonk.yaml`.
   - Repo-wide tooling or CI script: add it to `global_inputs` in root `gonk.yaml`.
   - Missing local package/module link: verify `go list -deps`, Terraform `module source`, or Bun `workspaces` resolves the dependency in `gonk plan --explain`.

### Measuring skip rate

Track potential CI savings across collected `gonk-shadow.json` files:

```sh
jq -r '[.would_select | length, .would_omit | length] | "\(.[0]) run / \(.[1]) omitted (\((.[1] * 100 / (.[0] + .[1])) | floor)% saved)"' gonk-shadow.json
```

## Graduation checklist (enabling PR skipping)

Switch PR builds from `--shadow` to normal selective skipping once all four conditions hold:

1. Zero unexplained false skips over 1 to 2 weeks of shadow builds (at least 30 to 50 merges to `main`).
2. GitHub branch protection requires the top-level Buildkite pipeline check (`publish_commit_status: true`, `publish_commit_status_per_step: false`), not individual step checks that disappear when omitted.
3. Docs-only PRs are verified to upload `gonk-noop` and report green status back to GitHub.
4. Keep `--shadow` enabled permanently on `main` and release tags so full verification continues on every merge while generating ongoing false-skip telemetry.
