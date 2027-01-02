# gonk Design and Plan

`gonk` is a local-first build runner and dynamic Buildkite pipeline generator. It discovers build, lint, and test targets from repository conventions plus small per-app override manifests, skips unchanged targets reliably using git change detection, and runs the same plan locally on a laptop or distributed across Buildkite agents.

## Goals

- Local and CI parity: one binary decides what changed and runs the exact same commands locally (`gonk run`, `gonk plan`) and in Buildkite (`gonk emit | buildkite-agent pipeline upload`).
- Low boilerplate with explicit escape hatches: default to conventions for Go, Terraform, Bun, and Rust apps, layered with small per-app override manifests rather than one central mega-config.
- Safe skipping without silent misses: fail open on any git or config ambiguity, default to full runs on `main` and tags, and support shadow-mode telemetry to measure skip accuracy before trusting it.
- Transparent decisions: every run (and Buildkite annotation) explains the resolved base ref, changed files, and why each step ran or was omitted.
- Self-contained monorepo: host the `gonk` CLI alongside realistic sample apps (Go, Terraform, Bun), each owning its own local config and `mise` tool pins (`mise.toml` + `mise.lock`).

## Non-goals

- Emulating Buildkite locally: `gonk run` executes `command` steps, `group` steps, and `depends_on` locally while ignoring CI-only attributes (Buildkite plugins, agent queues, retries, remote artifacts, and CI-only secrets).
- Timestamp (mtime) caching across ephemeral CI agents: skipping is driven by git diffs (and dependency graphs), never cached mtime stamp files.
- Re-implementing Buildkite's pipeline parser or glob engine: reuse `github.com/buildkite/go-pipeline` and `drjosh.dev/zzglob`.

## Lessons from auditing `buildkite/agent` `if_changed`

Before building `internal/gitdiff`, we audited `buildkite/agent` v4 (`347c4d1`, `clicommand/pipeline_upload.go`) across 25 deterministic git scenarios with 100% parity against a compiled `buildkite-agent` binary. Full findings are in [docs/buildkite-if-changed-audit.md](docs/buildkite-if-changed-audit.md) and [docs/buildkite-if-changed-dataset.json](docs/buildkite-if-changed-dataset.json).

Summary of architectural takeaways:
- Reuse `github.com/buildkite/go-pipeline` (pipeline AST, YAML/JSON marshaling) and `drjosh.dev/zzglob` (globbing with `**/*.go` matching root files, brace expansion, dotfiles, and `include`/`exclude`).
- Do not borrow `buildkite/agent`'s `computeGitDiff` or `gatherChangedPaths`. Build `gonk`'s own `internal/gitdiff` to fix all seven defects found in the upstream audit:
  1. Tag or rebuild on a non-tip `main` commit (`merge-base(base, HEAD) == HEAD`) silently skipped every `if_changed` step.
  2. Cross-directory `git mv` dropped the deleted source path because `diff.renames=true` is the Git default.
  3. Multi-commit pushes to `main` checked only `git log --first-parent -1`, silently skipping earlier commits.
  4. Non-ASCII filenames broke glob matching due to Git's default `core.quotePath=true`.
  5. `--fetch-diff-base` failed in `--single-branch` clones because `git fetch -- origin main` did not create `refs/remotes/origin/main`.
  6. `git diff --name-only <mergeBase>` omitted `HEAD`, mixing dirty tracked working-tree edits into CI while still missing untracked files locally.
  7. Working-tree handling was asymmetric between PR branches (`git diff`) and `main` (`git log -1`).

## Architecture

`gonk` splits pipeline resolution into four isolated layers around one plain intermediate representation (`Graph`):

```
discover (conventions) ──▶ manifest (per-app overrides) ──▶ gitdiff + affected ──▶ run (local)
                                                                               └──▶ emit (Buildkite YAML + annotation)
```

### 1. Discovery (`internal/discover`)

Scans the repository for apps by marker files and builds a plain `Graph` of apps, steps, watched input globs, and cross-app dependency edges:
- Go (`go.mod`, `go.work`): discovers Go modules and internal/shared package dependencies via `go list -deps`. Default steps: `lint`, `test`, and `build` (using `goreleaser build --snapshot --clean --single-target` when `.goreleaser.yaml` is present, otherwise `go build`).
- Terraform (`*.tf`): distinguishes root modules from reusable `modules/`, parses `module` `source` paths to link shared modules to affected root stacks. Default steps: read-only `fmt`, `validate`, and `tflint`. Credentialed `plan` and gated `apply` (with `concurrency: 1` and per-stack `concurrency_group`) are opt-in via the app's override manifest.
- Bun (`package.json` + `bun.lock`): discovers packages and workspace links. Default steps: `typecheck`, `test`, and `build` when matching scripts exist in `package.json`.
- Rust (`Cargo.toml`): parses standalone crates and Cargo workspaces in pure Go (`github.com/BurntSushi/toml`), tracing transitive local `path` and `[workspace.dependencies]` edges while isolating nested sibling crates. Default steps: `fmt`, `lint` (`clippy`), and `test` (scoped with `-p <package>` in workspaces).

Conventions only auto-enable read-only, local-safe checks. Anything that mutates cloud infrastructure, spends paid API keys, or publishes releases requires explicit opt-in in the override manifest.

### 2. Override manifest (`internal/manifest`)

Each app (and optionally the repo root) may contain a small override manifest (for example `gonk.yaml`) that merges onto the discovered `Graph`:
- `global_inputs`: paths that invalidate all steps in scope (for example `mise.toml`, `mise.lock`, `.buildkite/**`, and the `gonk` CLI source itself).
- `add_inputs` / `exclude_inputs`: cross-cutting triggers (such as `api/**` triggering both Go and Bun apps) or exclusions (such as `**/*.md`).
- Per-step overrides: `disable: true`, `command`, `env`, `depends_on`, `matrix` (expanded by `gonk run` as well as emitted to Buildkite), and CI-only metadata (`plugins`, `agents`, `secrets`, `artifact_paths`, `retry`, `concurrency`, `if`).
- Custom steps: steps with no convention detector (for example Docker image builds or e2e suites).

`gonk plan --explain` prints the resolved effective `Graph`, merged overrides, watched inputs, and run/omit reasons so convention behavior is always transparent.

### 3. Git diff and matching (`internal/gitdiff`, `internal/graph`)

- Git invocation rules: always pass `-c core.quotePath=false`, `--no-renames`, and `-z` (NUL-delimited output).
- CI mode (committed-only): compute merge-base against the resolved base ref and run `git diff -c core.quotePath=false --no-renames -z --name-only <mergeBase> HEAD`. If the base ref is missing and fetching is enabled, fetch with an explicit refspec (`git fetch --no-tags origin refs/heads/<base>:refs/remotes/origin/<base>`) so `--single-branch` clones work.
- Local mode: union the committed diff against base with staged changes (`git diff --cached`), unstaged tracked changes (`git diff`), and untracked non-ignored files (`git ls-files --others --exclude-standard -z`).
- Fail-open policy: run all steps whenever git diff fails, fetch fails, merge-base cannot be computed, or `merge-base(base, HEAD) == HEAD`.
- Default branch and tag policy: run all steps by default when `BUILDKITE_BRANCH == BUILDKITE_PIPELINE_DEFAULT_BRANCH` or `BUILDKITE_TAG != ""`.
- Shadow mode: on `main` and tags (or when `--shadow` is set), emit and run the full pipeline while also computing the change-filtered subset and recording it as structured data (in the Buildkite annotation fold and an optional JSON artifact) so false skips can be measured side by side before enabling skipping more broadly.

### 4. Local runner and Buildkite emitter (`internal/runner`, `internal/emit`)

- Local runner (`gonk run`): executes selected steps in `depends_on` topological order with bounded parallelism, streaming output cleanly. Expands `matrix` steps into one run per permutation. Supports `--only <step>`, `--all`, and `--base <ref>`.
- Buildkite emitter (`gonk emit`):
  - Emits standard Buildkite YAML/JSON via `github.com/buildkite/go-pipeline`.
  - Omits unmatched steps instead of cluttering the build with skipped jobs, pruning dangling `depends_on` references and dropping empty `group` blocks.
  - Emits a single lightweight no-op step when zero steps remain (for example docs-only PRs) because Buildkite rejects empty `steps: []` uploads.
  - Generates a Buildkite Markdown annotation containing a collapsible `<details><summary>` fold listing the mode (normal, fail-open, or shadow), base ref/SHA, changed files, selected steps, and omitted steps with reasons.
  - Note: GitHub branch protection should require the top-level Buildkite pipeline check rather than individual step statuses when steps are omitted.

## Repository layout

```text
gonk/
├── .buildkite/               # CI pipeline, release pipeline, local cache plugins
├── .goreleaser.yaml          # Static multi-arch release archives, SBOMs, split checksums
├── AGENTS.md
├── DESIGN.md
├── LICENSE
├── README.md
├── go.mod
├── gonk.yaml                 # Root overrides for gonk itself
├── install.sh                # Verified release binary installer
├── mise.toml / mise.lock     # Pinned root toolchain
├── cmd/gonk/                 # CLI entrypoint (plan, run, emit, mcp, version)
├── internal/
│   ├── agentdiff/            # Upstream buildkite/agent baseline extraction and parity tests
│   ├── gitfixture/           # Deterministic git repository fixture builder
│   ├── gitdiff/              # Fixed git change detector (CI + local + shadow + simulated)
│   ├── graph/                # Plain Graph IR, glob matching, pruning
│   ├── discover/             # Go, Terraform, and Bun convention detectors
│   ├── manifest/             # Per-app override manifest parser and merger
│   ├── mcp/                  # Read-only MCP stdio server (gonk_graph, gonk_plan, gonk_simulate)
│   ├── runner/               # Local DAG step executor
│   └── emit/                 # Buildkite YAML + <details> annotation generator + golden fixtures
├── examples/
│   ├── api/                  # Shared cross-language contract trigger fixture
│   ├── shared-go/            # Shared Go library imported via local replace
│   ├── go-app/               # Go sample (lint, test, goreleaser snapshot, mise.toml)
│   ├── bun-app/              # Bun/TS workspace sample (typecheck, test, build, mise.toml)
│   ├── rust-app/             # Cargo workspace sample (fmt, clippy, test, mise.toml)
│   └── terraform-app/        # Terraform sample (fmt, validate, tflint, plan/apply, mise.toml)
└── docs/
    ├── buildkite-if-changed-audit.md
    ├── buildkite-if-changed-dataset.json
    └── shadow-mode-rollout.md
```

## Delivery status

### Phase 1: Local-first runner, dynamic Buildkite emitter, and release pipeline (Complete)

- [x] Upstream `buildkite/agent` `if_changed` audit (`347c4d1`): built `internal/gitfixture`, verified 25 git scenarios and 10 `zzglob` cases with 100% parity against a compiled `buildkite-agent` binary, and documented 7 defects and 4 caveats in [docs/buildkite-if-changed-audit.md](docs/buildkite-if-changed-audit.md).
- [x] Core diff engine, graph resolver, and CLI: built `internal/gitdiff` passing all 25 scenarios against ideal CI outcomes, `internal/graph` (`zzglob` matching, dependency pruning, no-op fallback, shadow-mode reporting), `internal/manifest` (`gonk.yaml` overrides), `internal/runner`, `internal/emit` (`<details>` debug annotation), and `cmd/gonk` (`plan`, `run`, `emit`, `version`) with real-binary CLI tests.
- [x] Multi-ecosystem discovery and examples: implemented Go (`go list -deps` for local `replace`/`go.work`, `goreleaser` snapshot detection), Terraform (recursive HCL `module` `source` tracing, read-only defaults plus opt-in `plan`/`apply` with `concurrency: 1`), and Bun (`workspace:*` tracing and declared scripts) with runnable samples under `examples/`.
- [x] Decentralized `mise` lockfiles and CI caching: added per-app `mise.toml`/`mise.lock` scoping with `MISE_LOCKED=1` checksum enforcement, `MISE_CEILING_PATHS`/`MISE_CONFIG_DIR` isolation, and isolated per-app Buildkite cache entries.
- [x] Buildkite YAML fidelity and parity verification: added golden YAML/annotation/shadow fixtures under `internal/emit/testdata/`, canonical `matrix` and `secrets` emission, live `buildkite-agent pipeline upload --dry-run` parity tests, and `shellcheck` verification on scripts and plugin hooks.
- [x] Documentation and release pipeline: shipped user-focused [README.md](README.md), [docs/shadow-mode-rollout.md](docs/shadow-mode-rollout.md), [install.sh](install.sh), `.goreleaser.yaml`, and tag-only Buildkite release pipeline (`release_build` -> `slsa_attest` -> `publish_release`) verified with `v0.1.0`.

### Path simulation and read-only MCP server (Complete)

- [x] Synthetic changed-path simulation (`--changed-path` on `gonk plan`): added `gitdiff.Simulate(paths)` (normalizing repo-relative POSIX paths, rejecting empty/absolute/`..` escapes, and deduplicating/sorting) and wired a repeatable `--changed-path` flag so users can test `gonk.yaml` input globs and dependency tracing without editing files or creating commits. Rejects conflicting git flags (`--all`, `--base`, `--fetch-base`, `--shadow`) when simulating.
- [x] Read-only MCP stdio server (`gonk mcp`): added `internal/mcp` using the official pinned Go MCP SDK (`github.com/modelcontextprotocol/go-sdk/mcp`) over stdio with banner suppressed and all logs directed to stderr. Exposes three strictly read-only tools (`ReadOnlyHint: true`, bound to `--dir`, fresh discovery per call, no `git fetch` or step execution):
  - `gonk_graph`: inspect discovered apps, traced local dependencies, global inputs/excludes, groups, and steps with effective inputs.
  - `gonk_plan`: evaluate the current working-tree or CI diff against the task graph (same `graph.Plan` shape as `gonk plan --json`).
  - `gonk_simulate`: evaluate hypothetical repo-relative `changed_paths` via `gitdiff.Simulate` and return the pruned plan and per-step decisions.

## Future TODOs

### Phase 2: Private S3-backed release proxy

- [ ] Stateless AWS Lambda + API Gateway + private S3 bucket returning `302` redirects to short-lived (30 to 60 second) S3 presigned GET URLs (avoiding Lambda 6 MB and API Gateway 10 MB payload limits for large binaries like `go` and `bun`).
- [ ] JWT authentication: Buildkite OIDC JWTs (`buildkite-agent oidc request-token`) in CI, and local developer OIDC JWTs on laptops, eliminating static S3 credentials on clients.
- [ ] Emulate a custom-host release API compatible with `mise` / `aqua` backends (verifying `Authorization` header stripping on cross-host redirects) or serve a minimal custom HTTP endpoint.
- [ ] Deploy the proxy itself using `examples/terraform-app` so the Terraform sample exercises real infrastructure.

### Evaluate S3-backed action caching

- [ ] Evaluate whether S3-backed action caching belongs in `gonk` at all, or whether the Phase 2 private S3 release proxy combined with native toolchain caches (`GOCACHE`, Bun cache, Buildkite cache plugins) already delivers most of the benefit without requiring hermetic output declarations.
- [ ] Assess tradeoffs if pursued: step output/env/fingerprint declaration requirements, cache invalidation safety versus fail-open git diffing, and how non-hermetic steps (such as Terraform remote state or live integration tests) would opt out.

## Open items deferred to later phases

- Local developer IdP choice for minting Phase 2 proxy JWTs.
- Whether the Phase 2 S3 bucket hosts internal binaries only or also acts as a pull-through mirror for public GitHub releases.
- Whether `mise` talks directly to the Phase 2 proxy via a custom backend URL or through a thin Go downloader wrapper.
