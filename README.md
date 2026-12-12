# gonk

Local-first build runner and dynamic Buildkite pipeline generator with git-based change detection.

## Iteration 0

Iteration 0 is an empirical teardown of `buildkite/agent`'s `if_changed` implementation (`clicommand/pipeline_upload.go`) against a reproducible suite of real git repository scenarios.

- `internal/gitfixture`: deterministic git repository builder covering PR branches, diverged main, merge commits, GitHub speculative PR merges, shallow and blobless clones, detached HEAD, renames, deletions, UTF-8 paths, root commits, tag builds, and dirty working trees.
- `internal/agentdiff`: faithful extraction of `buildkite/agent` v4's `if_changed` logic plus an integration harness that runs the real `buildkite-agent pipeline upload --dry-run --format json` binary when `BUILDKITE_AGENT_BIN` is set.
- `docs/iteration-0-if-changed-teardown.md`: findings, scenario matrix, and go/no-go decision for Iteration 1.
