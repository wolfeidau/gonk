![gonk: local-first build runner and dynamic Buildkite pipeline generator](docs/images/gonk-header.jpg)

# gonk

`gonk` is a local-first build runner and dynamic Buildkite pipeline generator for Go, Terraform, Bun, and Rust repositories.

- Discovers targets and builds a `depends_on` task graph: scans `go.mod`, `*.tf`, `package.json` (`bun.lock`), and `Cargo.toml`, traces local module/workspace/crate dependencies and per-app `mise.toml` tool pins, and merges small per-app `gonk.yaml` overrides.
- Runs conditional execution without silent skips: applies `if_changed`-style glob matching (`zzglob`) over a fixed Git diff engine (`--no-renames`, `-c core.quotePath=false -z`, explicit base-ref fetch, full runs on `main`/tags/rebuilds, fail-open on ambiguity, and shadow mode).
- Executes the same graph locally and on Buildkite: `gonk run` runs selected steps locally in `depends_on` order (ignoring CI-only plugins, queues, and secrets), while `gonk emit` omits unmatched steps, prunes dangling `depends_on` edges, posts a collapsible `<details>` annotation, and pipes valid Buildkite YAML into `buildkite-agent pipeline upload --no-interpolation`.

```sh
gonk plan --explain
gonk validate --strict
gonk run --mise
set -euo pipefail && gonk emit --fetch-base --validate=strict | buildkite-agent pipeline upload --no-interpolation
```

## Install

Install a prebuilt release binary (macOS arm64/amd64, Linux amd64/arm64) with [install.sh](install.sh). The script verifies SHA-256 checksums, plus GitHub Release attestations when `gh` is available and keyless SLSA v1 provenance when `cosign` is available:

```sh
curl -fsSL https://raw.githubusercontent.com/wolfeidau/gonk/main/install.sh | sh
```

Or install a tagged release with Go 1.27+:

```sh
go install github.com/wolfeidau/gonk/cmd/gonk@v0.7.0
```

<details>
<summary>Pin a release, build from source, or verify release assets manually</summary>

Pin a specific version or install prefix:

```sh
curl -fsSL https://raw.githubusercontent.com/wolfeidau/gonk/main/install.sh | sh -s -- --version v0.7.0 --prefix ~/.local
```

Build from source:

```sh
git clone https://github.com/wolfeidau/gonk.git
cd gonk
go build -o gonk ./cmd/gonk
```

Verify a downloaded release archive manually (each release publishes `.tar.gz`, `.sha256`, `.sbom.json`, and `.sigstore.json` signed by `https://buildkite.com/wolfeidauci/gonk-release`):

```sh
# 1. Verify SHA-256 checksum (use shasum -a 256 on macOS)
diff -u <(sha256sum gonk_linux_amd64.tar.gz | cut -d' ' -f1) gonk_linux_amd64.tar.gz.sha256

# 2. Verify immutable GitHub Release asset attestation
gh release verify-asset v0.7.0 gonk_linux_amd64.tar.gz --repo wolfeidau/gonk

# 3. Verify keyless SLSA v1 provenance via Sigstore/Cosign
cosign verify-blob-attestation \
  --bundle gonk_linux_amd64.tar.gz.sigstore.json \
  --type slsaprovenance1 \
  --certificate-oidc-issuer https://agent.buildkite.com \
  --certificate-identity https://buildkite.com/wolfeidauci/gonk-release \
  gonk_linux_amd64.tar.gz
```

</details>

## Quickstart

You can adopt `gonk` in an existing or brand-new repository without writing any configuration first.

### 1. Preview what gonk discovers

Run `gonk plan --explain` from the root of your repository:

```sh
gonk plan --explain
```

`gonk` scans for `go.mod`, `*.tf`, `package.json` (with `bun.lock` or `bun.lockb`), and `Cargo.toml`, traces local dependencies across modules, workspaces, and crates, and explains which steps match your current Git changes (committed branch diff plus staged, unstaged, and untracked files locally).

To inspect every discovered target regardless of your current diff, or simulate which steps would run for hypothetical file changes without editing files:

```sh
gonk plan --explain --all
gonk plan --explain --changed-path examples/api/contract.yaml
```

### 2. Run checks locally

Run only the steps affected by your current changes in `depends_on` order:

```sh
gonk run
```

Run everything, isolate per-app `mise` toolchains to match CI, or target specific apps or step keys:

```sh
gonk run --all
gonk run --mise --all
gonk run --only api,web --all
gonk run --only api-test --verbose --all
```

By default, `gonk run` buffers step output and prints logs only for failed steps (pass `--verbose` to stream passing steps). Adding `--mise` enforces each directory's scoped `mise.toml`/`mise.lock` with `MISE_CEILING_PATHS` and `MISE_LOCKED=1` so root tools cannot leak into subdirectory steps. CI-only step fields (`plugins`, `agents`, `secrets`, `concurrency`, `if`) are ignored during `gonk run`, so the same build, lint, and test commands run locally and in CI.

`matrix` is the exception: `gonk run` expands it and runs the step once per permutation (for example `api-test[linux]`), substituting `{{matrix}}` tokens in `command`, `label`, and `env`. `--only api-test` selects every permutation. Adjustments with `skip` are omitted; adjustment `soft_fail` is not honoured locally, so a failing permutation fails the run.

### 3. Add `gonk.yaml` only where you need overrides

Conventions enable only read-only, local-safe checks by default. Drop a `gonk.yaml` into an app directory when you want to add queues, plugins, secrets, cross-directory triggers, or opt-in steps like `terraform plan` and `apply`:

```yaml
add_inputs:
  - "proto/**"

steps:
  test:
    agents:
      queue: linux-small
  plan:
    command: "terraform init -backend=false -input=false && terraform plan -input=false -no-color"
    depends_on:
      - validate
  apply:
    command: "terraform init -backend=false -input=false && terraform apply -auto-approve -input=false -no-color"
    depends_on:
      - plan
    concurrency: 1
    concurrency_group: "infra/apply"
    if: 'build.branch == "main"'
```

You can also place a `gonk.yaml` at the repository root to declare repository-wide `global_inputs` (including `!` negations to carve out subdirectories of auto-discovered `.buildkite/**` without blocking per-step `inputs`) or `global_excludes` (or overrides for a root Go/Terraform/Bun project):

```yaml
global_inputs:
  - ".buildkite/**"
  - "!.buildkite/deploy/**"
  - "!.buildkite/release/**"

global_excludes:
  - "**/*.md"
```

Validate your manifests, globs, dependencies, and `.buildkite/cache.yml` references, then preview the generated Buildkite pipeline locally before pushing:

```sh
gonk validate --strict
gonk emit --all
```

#### Splitting a slow step

To run independent parts of a slow step as separate jobs, define several custom steps in one `gonk.yaml`, each with its own command and `inputs`. YAML anchors remove the repetition. `inputs` paths are relative to the repository root.

```yaml
steps:
  model-queue: &model
    command: "make model-check SPEC=queue"
    inputs:
      - "specs/common/**"
      - "specs/queue/**"
    timeout_in_minutes: 30
  model-lease:
    <<: *model
    command: "make model-check SPEC=lease"
    inputs:
      - "specs/common/**"
      - "specs/lease/**"
```

Work that is not assigned to any step never runs, and nothing reports it. Add a coverage check, such as an `always_run: true` step that fails when a spec is not named by any step.

If the jobs differ only by a value, use `matrix` instead. A matrix step has one set of `inputs`, so all its permutations run or skip together.

### 4. Wire up Buildkite

Add `.buildkite/pipeline.yml` to your repository (assuming `gonk` is installed on your agent):

```yaml
steps:
  - label: ":pipeline: gonk emit"
    key: gonk-emit
    env:
      GONK_FETCH_BASE: "true"
      GONK_SHADOW: "default-branch"
      GONK_VALIDATE: "strict"
      GONK_ANNOTATE: "true"
    command: |
      set -euo pipefail
      gonk emit | buildkite-agent pipeline upload --no-interpolation
```

If `gonk` is not preinstalled on your agent, install a pinned release right before piping:

```yaml
steps:
  - label: ":pipeline: gonk emit"
    key: gonk-emit
    env:
      GONK_FETCH_BASE: "true"
      GONK_SHADOW: "default-branch"
      GONK_VALIDATE: "strict"
      GONK_ANNOTATE: "true"
    command: |
      set -euo pipefail
      curl -fsSL https://raw.githubusercontent.com/wolfeidau/gonk/main/install.sh | sh -s -- --version v0.7.0 --prefix "$$PWD/.gonk"
      "$$PWD/.gonk/bin/gonk" emit | buildkite-agent pipeline upload --no-interpolation
```

With `GONK_ANNOTATE: "true"`, `gonk emit` pipes the collapsible `<details>` annotation straight to `buildkite-agent annotate` over stdin (no temp file needed) while keeping stdout pure YAML for `buildkite-agent pipeline upload --no-interpolation`. Add `GONK_PIPELINE_OUT`, `GONK_ANNOTATION_OUT`, and `GONK_SHADOW_OUT` plus `artifact_paths` only if you want those files archived on the build.

Always enable `set -euo pipefail` when piping `gonk emit` into `buildkite-agent pipeline upload` so a failure from `gonk emit` (such as `--validate=strict` or a manifest error) fails the step instead of exiting 0 on empty stdin. Always pass `--no-interpolation` to `buildkite-agent pipeline upload` so Buildkite does not evaluate `$VAR` expressions inside emitted commands before the step runs.

### 5. Roll out safely on GitHub and Buildkite

- Start with shadow mode if you are migrating an existing pipeline: set `GONK_SHADOW: "true"` (plus `GONK_SHADOW_OUT: gonk-shadow.json` in `artifact_paths`) on all builds so `gonk` runs the full pipeline while recording what selective skipping would have omitted. Once verified, switch to `GONK_SHADOW: "default-branch"` so PRs skip selectively while `main` and tags keep collecting shadow telemetry. See [docs/shadow-mode-rollout.md](docs/shadow-mode-rollout.md) for the rollout checklist.
- Configure GitHub branch protection to require the top-level Buildkite pipeline check (`publish_commit_status: true`, `publish_commit_status_per_step: false`) rather than individual step checks. When a PR matches no steps (such as a docs-only edit), `gonk` omits unmatched steps and emits a lightweight `gonk-noop` step so the pipeline passes cleanly.

## Why gonk

- Local and CI parity: `gonk plan`, `gonk run`, and `gonk emit` evaluate the exact same discovery, manifest merge, and Git change-detection engine.
- Safe skipping without silent misses: fixes all seven `buildkite/agent` `if_changed` defects documented in [docs/buildkite-if-changed-audit.md](docs/buildkite-if-changed-audit.md), including cross-directory `git mv` (`--no-renames`), non-ASCII filenames (`-c core.quotePath=false -z`), `--single-branch` base fetches (`+refs/heads/<base>:refs/remotes/origin/<base>`), explicit `HEAD` diffs in CI, and full runs on `main`, tags, and historical rebuilds (`merge-base == HEAD`).
- Fail open on ambiguity: if Git diff, base-ref resolution, fetch, or glob parsing fails, `gonk` runs all affected steps and records why in the plan and CI annotation.
- Inspectable decisions: every discovered app, traced dependency, watched glob, and run/omit decision is visible via `gonk plan --explain` and posted in a collapsible `<details>` Buildkite annotation.
- Decentralized tool pins: each app can own its own `mise.toml`/`mise.lock` (or `aqua.yaml`/`aqua-checksums.json`) without invalidating unrelated apps.

## Commands

| Command | Description |
| :--- | :--- |
| `gonk plan` | Inspect discovered projects, changed files, and selected or omitted steps (`--explain`, `--json`, `--changed-path`) |
| `gonk run` | Execute selected steps locally in `depends_on` order (`--concurrency`, `--keep-going`, `--mise`) |
| `gonk emit` | Emit Buildkite pipeline YAML or JSON and a collapsible `<details>` annotation (`--format`, `--validate`, `--annotation-out`, `--annotation-only`, `--shadow-out`) |
| `gonk validate` | Statically check manifests, dependencies, input globs against repo files, and `.buildkite/cache.yml` plugin references (`--strict`, `--json`) |
| `gonk mcp` | Run a read-only MCP stdio server exposing `gonk_graph`, `gonk_plan`, `gonk_simulate`, and `gonk_validate` |
| `gonk version` | Print build version, commit, and timestamp |

Common flags and environment variables (CLI flags override `GONK_*` env vars; optional-value flags such as `--shadow=default-branch` and `--validate=strict` require `=` syntax):

- `--dir <path>` / `GONK_DIR`: repository root directory (default `.`)
- `--base <ref>` / `GONK_BASE`: explicit Git base ref to diff against (for example `origin/main`)
- `--mode local|ci` / `GONK_MODE`: working-tree diff (`local`, default for `plan` and `run`) vs committed-only diff (`ci`, default for `emit` and when `BUILDKITE=true`)
- `--fetch-base` / `GONK_FETCH_BASE`: fetch a missing base branch with an explicit refspec (recommended in CI)
- `--all` / `GONK_ALL`: run all enabled steps regardless of Git diff
- `--shadow[=false|true|default-branch]` / `GONK_SHADOW`: run the full pipeline while recording the would-be change-filtered subset (`default-branch` activates on `BUILDKITE_PIPELINE_DEFAULT_BRANCH` and tags)
- `--only <keys>` / `GONK_ONLY`: limit execution to specific app names or step keys (comma-separated or repeatable)
- `--verbose` / `GONK_VERBOSE`: enable debug logs on stderr and stream passing step output in `gonk run` (by default `gonk run` buffers step output and prints logs only on failure)
- `--no-banner` / `GONK_NO_BANNER`: disable the ASCII banner on stderr (color is auto-enabled on TTYs and Buildkite, and respects `NO_COLOR`)

Additional `gonk plan` options:

- `--changed-path <path>`: simulate a changed repo-relative file path instead of running Git diff (repeatable; incompatible with `--all`, `--base`, `--fetch-base`, and `--shadow`)

Additional `gonk run` options:

- `--concurrency <n>` / `GONK_CONCURRENCY`: maximum number of parallel steps (`0` = auto)
- `--keep-going` / `GONK_KEEP_GOING`: continue running independent steps after a failure
- `--mise` / `GONK_MISE`: isolate each step's `PATH` and environment using its scoped `mise.toml` with `MISE_CEILING_PATHS`, `MISE_LOCKED=1`, and an isolated `MISE_CONFIG_DIR` (mirroring CI `mise-cache` isolation and scrubbing inherited mise shims/installs from `PATH`)

Additional `gonk emit` options:

- `--validate[=false|true|strict]` / `GONK_VALIDATE`: statically validate the already-loaded graph and manifests before emitting (`true` aborts on errors and attaches warnings to stderr and the `<details>` annotation; `strict` aborts on errors or warnings before writing YAML)
- `--annotate` / `GONK_ANNOTATE`: send the `<details>` annotation directly to `buildkite-agent annotate` via stdin (`--annotation-style` / `GONK_ANNOTATION_STYLE`, `--annotation-context` / `GONK_ANNOTATION_CONTEXT`)
- `--pipeline-out` / `GONK_PIPELINE_OUT`, `--annotation-out` / `GONK_ANNOTATION_OUT`, `--shadow-out` / `GONK_SHADOW_OUT`: optional file outputs for Buildkite `artifact_paths`

Additional `gonk validate` options:

- `--strict` / `GONK_STRICT`: treat warnings (such as unmatched manifest globs or `depends_on` references to disabled steps) as validation failures
- `--json`: output structured validation results as JSON

Read-only MCP server for coding agents (`gonk mcp`):

All tools run offline with `ReadOnlyHint: true` (never fetching remotes or executing commands) and re-run discovery on each call:

- `gonk_graph`: inspect discovered apps, traced dependencies, global inputs/excludes, groups, and effective watched inputs
- `gonk_plan`: evaluate the current local or CI diff against the task graph
- `gonk_simulate`: test hypothetical `changed_paths` without modifying files or invoking Git
- `gonk_validate`: statically validate manifests, dependencies, input globs, and `.buildkite/cache.yml` references

```json
{
  "mcpServers": {
    "gonk": {
      "command": "gonk",
      "args": ["mcp", "--dir", "/path/to/repo"]
    }
  }
}
```

Run `gonk <command> --help` for the full flag list.

## Convention discovery

`gonk` auto-enables only read-only, local-safe checks by default. Side-effecting steps (`terraform apply`, live e2e, publishing releases) must be opted into via `gonk.yaml`.

| Ecosystem | Marker files | Dependency tracing | Default steps |
| :--- | :--- | :--- | :--- |
| Go | `go.mod` | `GOPROXY=off go list -e -deps` for local repo modules (`replace` / `go.work`) | `lint` (`golangci-lint` if `.golangci.{yml,yaml}` exists, else `go vet`), `test` (`go test -race -count=1 ./...`), `build` (`goreleaser build --snapshot --clean --single-target` if `.goreleaser.{yml,yaml}` exists, else `go build ./...`) |
| Terraform | `*.tf` (excluding `modules/` directories as standalone stacks) | Recursive local HCL `module { source = "..." }` resolution | `fmt` (`terraform fmt -check -recursive -diff`), `validate` (`terraform init -backend=false -input=false && terraform validate` in an isolated temporary `TF_DATA_DIR`), `tflint` |
| Bun | `package.json` with `bun.lock` or `bun.lockb` (including `workspaces`) | Transitive `workspace:*` package graph | `typecheck`, `test`, `build` (only for scripts declared in `package.json`) |
| Rust | `Cargo.toml` (standalone crates, virtual workspaces, and root-package workspaces) | Transitive local `path` and `[workspace.dependencies]` crate graph across dependencies, dev-dependencies, build-dependencies, and target tables | `fmt` (`cargo fmt --check`), `lint` (`cargo clippy --all-targets -- -D warnings`), `test` (`cargo test`), scoped with `-p <package>` inside workspaces |

Supported `gonk.yaml` fields:

- Top-level fields: `name` (override app name), `group` (override Buildkite group label), `add_inputs`, `exclude_inputs`, plus root-only `global_inputs` (supports ordered `!` negations) and `global_excludes`.
- Step overrides: `disable: true`, `label`, `command`, `dir`, `env`, `depends_on` (short sibling names like `validate` resolve to `<app>-validate`), `always_run`, `inputs`, `add_inputs`, `exclude_inputs`.
- CI metadata: `plugins`, `agents`, `matrix` (list or `setup`/`adjustments`), `secrets` (string list, `{key, environment_variable}` list, or `ENV_VAR: SECRET_KEY` mapping), `artifact_paths`, `retry`, `concurrency`, `concurrency_group`, `if`, `timeout_in_minutes`.
- Custom steps: any key not matching a convention step creates a new step that inherits the owning app's discovered inputs and traced dependencies unless `inputs` or `always_run: true` is set.
- Scoped toolchains: each app watches its own `mise.toml`/`mise.lock` (or `aqua.yaml`/`aqua-checksums.json`) first, falling back to its workspace root (for Bun) and then the repository root only if no local pin file exists.

## Examples and developing gonk

This repository dogfoods `gonk` on Buildkite ([.buildkite/pipeline.yml](.buildkite/pipeline.yml), [gonk.yaml](gonk.yaml)) and includes runnable multi-ecosystem examples under `examples/`:

- `examples/shared-go` + `examples/go-app` ([examples/go-app/gonk.yaml](examples/go-app/gonk.yaml)): local `replace` dependency traced by `go list -deps`, snapshot builds via [.goreleaser.yaml](examples/go-app/.goreleaser.yaml), and cross-language trigger `examples/api/**`.
- `examples/terraform-app` ([examples/terraform-app/gonk.yaml](examples/terraform-app/gonk.yaml)): root stack sourcing [examples/terraform-app/modules/label/main.tf](examples/terraform-app/modules/label/main.tf), read-only defaults (`fmt`, `validate`, `tflint`), plus opt-in `plan` and gated `apply`.
- `examples/bun-app` ([examples/bun-app/package.json](examples/bun-app/package.json)): Bun workspace linking `packages/shared` into `apps/web`, sharing the `examples/api/**` trigger with `examples/go-app` and `examples/rust-app`.
- `examples/rust-app` ([examples/rust-app/Cargo.toml](examples/rust-app/Cargo.toml)): Cargo virtual workspace linking `crates/greeter` into `crates/cli` via `[workspace.dependencies]`, sharing the `examples/api/**` trigger with `examples/go-app` and `examples/bun-app`.

To work on `gonk` itself, install the pinned toolchain with `mise` and run the verification suite:

```sh
mise install
go vet ./... && go test -race -count=1 ./...
golangci-lint run ./...
shellcheck install.sh .buildkite/plugins/*/hooks/*
go mod tidy -diff
go run ./cmd/gonk validate --strict
```

When `BUILDKITE_AGENT_BIN` is set (or automatically on Buildkite CI agents), `internal/emit` also validates every golden YAML fixture in `internal/emit/testdata/` against `buildkite-agent pipeline upload --dry-run --no-interpolation --format json`, and `internal/agentdiff` verifies upstream `buildkite/agent` parity across all 25 Git scenarios.

## Documentation

- [DESIGN.md](DESIGN.md): architecture, invariants, and phased roadmap.
- [docs/buildkite-if-changed-audit.md](docs/buildkite-if-changed-audit.md): empirical audit of `buildkite/agent` `if_changed` across 25 scenarios.
- [docs/shadow-mode-rollout.md](docs/shadow-mode-rollout.md): step-by-step guide to measuring skip accuracy on `main` before enabling selective skipping in production pipelines.

## Built with AI

This project is built with AI-assisted development workflows using tools including [Claude Code](https://claude.ai/code), and [Gemini](https://gemini.google.com).

## License

MIT. See [LICENSE](LICENSE).
