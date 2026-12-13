## Public repository

This repository is public. Keep secrets and private details out of commits, code, tests, issues, and pull requests, including API keys, AWS account IDs, 1Password references (vault, item, or field names), Buildkite tokens, and private paths. Use placeholders such as `op://<vault>/<item>/<field>`.

When running something that needs a credential, keep it out of command output and logs: pass it to the one command that needs it, and never print, write, or commit it.

## Verification

Fast test loop:

```sh
go test ./...
```

Before finishing, after your last edit:

```sh
go vet ./... && go test -race -count=1 ./...
golangci-lint run ./...
go mod tidy -diff
```

When a compiled `buildkite-agent` binary is available, verify upstream `buildkite/agent` parity against the real agent:

```sh
BUILDKITE_AGENT_BIN=/path/to/buildkite-agent go test -v -count=1 ./internal/agentdiff
```

Also run `shellcheck` on repository shell scripts and local Buildkite plugin hooks:

```sh
shellcheck install.sh .buildkite/emit.sh .buildkite/plugins/*/hooks/*
```

## Guiding principles

- Local-first parity: `gonk` must run the same change detection and task graph locally and in CI. Never put build, lint, or test logic exclusively in Buildkite YAML or shell wrappers.
- Fail open on ambiguity: if git diff, base-ref resolution, fetch, or glob parsing fails, run all affected steps and report why rather than risking a silent skip.
- Make conventions inspectable: every discovered project, watched input, and skip/omit decision must be explainable via `gonk plan --explain` and surfaced in the CI annotation fold.
- Safe convention defaults: conventions only auto-enable read-only, local-safe checks (`lint`, `test`, `typecheck`, `fmt`, `validate`, snapshot `build`). Side-effecting steps (`terraform apply`, live e2e, publishing releases) must be opt-in via an app's override manifest.
- Pin tool versions, CI actions, container images, and registry refs to explicit numeric versions, tags, or digests, never `latest`.

## Change-detection and pipeline invariants

- Always invoke Git with `-c core.quotePath=false`, `--no-renames`, and `-z` so non-ASCII paths are never C-quoted and cross-directory `git mv` emits both the deleted source and added destination paths.
- Keep CI committed-only mode (`git diff ... <mergeBase> HEAD`) strictly separate from local mode (committed diff plus staged, unstaged, and untracked non-ignored files). Never omit `HEAD` from `git diff` in CI mode.
- Always fetch missing base branches with an explicit destination refspec (`refs/heads/<base>:refs/remotes/origin/<base>`) so `--single-branch` clones resolve `origin/<base>`.
- Never silently skip steps when `merge-base(base, HEAD) == HEAD` (tags or rebuilds of non-tip `main` commits) or on default-branch/tag builds unless explicitly overridden.
- Shadow mode must never alter the executed pipeline; it only computes and records the would-be filtered subset alongside the full run.
- When omitting unmatched steps from emitted Buildkite YAML, always prune dangling `depends_on` references, drop empty `group` blocks, and emit a lightweight no-op step if zero steps remain so Buildkite never rejects an empty upload.
- Keep `internal/agentdiff` faithful to upstream `buildkite/agent` (`347c4d1`) as the baseline reference; implement `gonk`'s fixed behavior in `internal/gitdiff`.

## Code conventions

### Errors

Return errors up the stack; log only at the top level (the CLI command `Run` function or HTTP handler boundary). Never log an error and then return it.

Wrap errors from other packages with context using `%w`. Errors from the same package may be returned as they are when wrapping adds nothing:

```go
return fmt.Errorf("failed to resolve merge-base %q: %w", base, err)
```

Do not add error handling for impossible cases. Trust the compiler and internal invariants.

### Logging

Use `slog` throughout. Inject the logger rather than calling `slog.Default()` in business logic. Write structured logs to stderr so stdout stays clean for piping `gonk emit | buildkite-agent pipeline upload`.

### Contexts

Pass `context.Context` as the first argument to every function that runs external commands (`git`, `go list`, local steps), does network I/O, or should respect cancellation. Do not store contexts in structs.

### Package names

Lowercase, single word, descriptive of the domain, not the layer. Examples: `gitdiff`, `gitfixture`, `graph`, `discover`, `manifest`, `runner`, `emit`. Avoid generic names like `util`, `helpers`, `common`.

### Comments

Only comment the why, never the what. No docstrings for obvious functions. Keep comments concise (one line where possible).

## Testing

Use `github.com/stretchr/testify/require` for assertions so tests fail fast on the first unmet condition.

```go
require.NoError(t, err)
require.Equal(t, want, got)
```

- Build git test fixtures programmatically via `internal/gitfixture` in `t.TempDir()` with deterministic timestamps and isolated git config (`GIT_CONFIG_GLOBAL=/dev/null`, `GIT_CONFIG_SYSTEM=/dev/null`, `GIT_CONFIG_NOSYSTEM=1`). Do not commit binary zip archives of `.git` directories.
- Strip host `BUILDKITE_*` environment variables and use a temporary `HOME` in tests that run git or CLI binaries.
- Every new CLI flag or subcommand needs a real-binary test in `cmd/gonk`. Share one compiled binary per package via `TestMain` rather than rebuilding per test.
- When a test fails, fix the code. Change test expectations only if the test itself is wrong.
