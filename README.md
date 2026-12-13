# gonk

`gonk` is a local-first build runner and dynamic Buildkite pipeline generator. One binary discovers build, lint, and test targets from repository conventions plus small per-app `gonk.yaml` overrides, detects changed files safely via Git, and runs the same task graph locally (`gonk run`) or on Buildkite (`gonk emit | buildkite-agent pipeline upload`).

## Why gonk

- Local and CI parity: `gonk plan`, `gonk run`, and `gonk emit` evaluate the exact same discovery, manifest merge, and git change-detection engine.
- Safe skipping without silent misses: fixes all seven `buildkite/agent` `if_changed` defects documented in [docs/iteration-0-if-changed-teardown.md](docs/iteration-0-if-changed-teardown.md), including cross-directory `git mv` (`--no-renames`), non-ASCII filenames (`-c core.quotePath=false -z`), `--single-branch` base fetches (`+refs/heads/<base>:refs/remotes/origin/<base>`), explicit `HEAD` diffs in CI, and full runs on `main`, tags, and historical rebuilds (`merge-base == HEAD`).
- Fail open on ambiguity: if git diff, base-ref resolution, fetch, or glob parsing fails, `gonk` runs all affected steps and records why.
- Transparent decisions: every discovered app, traced dependency, watched glob, and run/omit decision is inspectable via `gonk plan --explain` and posted in a collapsible `<details>` Buildkite annotation.
- Decentralized tool pins: each app can own its own `mise.toml` and `mise.lock` with SHA256 checksum enforcement and isolated Buildkite caches.

## Quick start

Install pinned tools with `mise` (each app under `examples/` also carries its own `mise.toml` and `mise.lock`):

```sh
mise install
```

Inspect what `gonk` discovers and plans for your current changes:

```sh
go run ./cmd/gonk plan --explain
```

Run selected steps locally in `depends_on` order (CI-only metadata such as plugins, queues, secrets, and concurrency groups is ignored locally):

```sh
go run ./cmd/gonk run
go run ./cmd/gonk run --only go-app --all
go run ./cmd/gonk run --only terraform-app-fmt,terraform-app-validate --all
```

Emit Buildkite YAML and a collapsible `<details>` Markdown annotation:

```sh
go run ./cmd/gonk emit --all
go run ./cmd/gonk emit --shadow --annotation-only
```

## Convention discovery

`gonk` auto-enables only read-only, local-safe checks by default. Side-effecting steps (`terraform apply`, live e2e, publishing releases) require explicit opt-in in an app's `gonk.yaml`.

| Ecosystem | Marker files | Dependency tracing | Default steps |
| --- | --- | --- | --- |
| Go | `go.mod` | `GOPROXY=off go list -e -deps` for local repo modules (`replace` / `go.work`) | `lint` (`golangci-lint` if `.golangci.{yml,yaml}` exists, else `go vet`), `test` (`go test -race -count=1 ./...`), `build` (`goreleaser release --snapshot --clean` if `.goreleaser.{yml,yaml}` exists, else `go build ./...`) |
| Terraform | `*.tf` (excluding `modules/` directories as standalone stacks) | Recursive local HCL `module { source = "..." }` resolution | `fmt`, `validate`, `tflint` |
| Bun | `package.json` with `bun.lock` or `bun.lockb` (including `workspaces`) | Transitive `workspace:*` package graph | `typecheck`, `test`, `build` (only for scripts declared in `package.json`) |

### Per-app `gonk.yaml` overrides

Place a `gonk.yaml` in any app directory (or repo root for `global_inputs` / `global_excludes`) to layer overrides onto discovered steps:

```yaml
add_inputs:
  - "examples/api/**"

steps:
  plan:
    command: "terraform init -backend=false -input=false && terraform plan -input=false -no-color"
    depends_on:
      - validate
  apply:
    command: "terraform init -backend=false -input=false && terraform apply -auto-approve -input=false -no-color"
    depends_on:
      - plan
    concurrency: 1
    concurrency_group: "terraform-app/apply"
    if: 'build.branch == "main" && build.env("ENABLE_TERRAFORM_APPLY") == "true"'
```

Supported override features:
- `disable: true`, `label`, `command`, `dir`, `env`, `depends_on` (short sibling names like `validate` resolve to `<app>-validate`), `always_run`, `inputs`, `add_inputs`, `exclude_inputs`.
- CI metadata: `plugins`, `agents`, `matrix` (list or `setup`/`adjustments`), `secrets` (string list, `{key, environment_variable}` list, or `ENV_VAR: SECRET_KEY` mapping), `artifact_paths`, `retry`, `concurrency`, `concurrency_group`, `if`, `timeout_in_minutes`.
- Custom steps: any key not matching a convention step creates a new step that automatically inherits the owning app's discovered inputs and traced dependencies unless `inputs` or `always_run: true` is set.

### Per-app `mise.toml` and `mise.lock`

Each app resolves tool pins from its own directory first, falling back to its workspace root (for Bun) and finally the repository root only if no local `mise.toml` exists. Editing `examples/terraform-app/mise.lock` invalidates only `terraform-app`; editing root `mise.toml` does not trigger apps that pin their own toolchains.

## Monorepo examples

This repository hosts six runnable targets exercising every supported pattern:

- Root `gonk` ([gonk.yaml](gonk.yaml), [mise.toml](mise.toml)): Go CLI with `golangci-lint`, `shellcheck`, `go test -race -json`, and `wolfeidau/go-test-annotate`.
- `examples/shared-go` + `examples/go-app` ([examples/go-app/gonk.yaml](examples/go-app/gonk.yaml)): Go app importing `examples/shared-go/greeting` via local `replace` (traced by `go list -deps`), snapshot releases via [.goreleaser.yaml](examples/go-app/.goreleaser.yaml), and cross-language trigger `examples/api/**`.
- `examples/terraform-app` ([examples/terraform-app/gonk.yaml](examples/terraform-app/gonk.yaml)): Root stack sourcing reusable [examples/terraform-app/modules/label/main.tf](examples/terraform-app/modules/label/main.tf), read-only defaults (`fmt`, `validate`, `tflint`), plus opt-in `plan` and gated `apply` with `concurrency: 1`.
- `examples/bun-app` ([examples/bun-app/package.json](examples/bun-app/package.json)): Bun workspace linking `packages/shared` into `apps/web` (`typecheck`, `test`, `build`), plus shared `examples/api/**` trigger matching `examples/go-app`.

Try selective change detection locally:

```sh
# Confirm editing a Terraform module selects only terraform-app
go run ./cmd/gonk plan --explain --all --only terraform-app

# Run Go, Terraform, and Bun example steps locally
go run ./cmd/gonk run --all --only shared-go,go-app,terraform-app-fmt,terraform-app-validate,terraform-app-tflint,terraform-app-plan,shared,web
```

## Buildkite CI setup

This repo dogfoods `gonk` on Buildkite using four small pieces:

1. [.buildkite/pipeline.yml](.buildkite/pipeline.yml): runs [.buildkite/emit.sh](.buildkite/emit.sh) with `mise-cache` and `go-cache`.
2. [.buildkite/emit.sh](.buildkite/emit.sh): invokes `gonk emit --fetch-base --annotation-out gonk-annotation.md` (adding `--shadow --shadow-out gonk-shadow.json` on `main` and tags), posts the collapsible `<details>` annotation via `buildkite-agent annotate`, and uploads the generated pipeline with `buildkite-agent pipeline upload --no-interpolation`.
3. [.buildkite/plugins/mise-cache](.buildkite/plugins/mise-cache/plugin.yml) and [.buildkite/plugins/go-cache](.buildkite/plugins/go-cache/plugin.yml): restore/save isolated per-app caches defined in [.buildkite/cache.yml](.buildkite/cache.yml), enforce `MISE_LOCKED=1` checksums, isolate from host/parent configs via `MISE_CONFIG_DIR` and `MISE_CEILING_PATHS`, and save caches only on `main`.
4. GitHub branch protection: require the top-level Buildkite pipeline check (`publish_commit_status: true`, `publish_commit_status_per_step: false`) rather than individual step checks, because unmatched steps are omitted and docs-only PRs emit the single lightweight `gonk-noop` step.

## Verification

```sh
go vet ./... && go test -race -count=1 ./...
golangci-lint run ./...
shellcheck .buildkite/emit.sh .buildkite/plugins/*/hooks/*
go mod tidy -diff
```

When `BUILDKITE_AGENT_BIN` is set (or automatically on Buildkite CI agents), `internal/emit` also verifies every golden YAML fixture in `internal/emit/testdata/` against `buildkite-agent pipeline upload --dry-run --no-interpolation --format json`, and `internal/agentdiff` verifies Iteration 0 parity across all 25 git scenarios.

## Documentation

- [DESIGN.md](DESIGN.md): architecture, invariants, and phased roadmap.
- [docs/iteration-0-if-changed-teardown.md](docs/iteration-0-if-changed-teardown.md): empirical audit of `buildkite/agent` `if_changed` across 25 scenarios.
- [docs/shadow-mode-rollout.md](docs/shadow-mode-rollout.md): step-by-step guide to measuring skip accuracy on `main` before enabling selective skipping in production pipelines.

## Built with AI

This project is built with AI-assisted development workflows using tools including [Claude Code](https://claude.ai/code), and [Gemini](https://gemini.google.com).

## License

MIT. See [LICENSE](LICENSE).
