#!/usr/bin/env bash
set -euo pipefail

args=(emit --fetch-base --annotation-out gonk-annotation.md)
if [[ "${BUILDKITE_BRANCH:-}" == "${BUILDKITE_PIPELINE_DEFAULT_BRANCH:-main}" ]] || [[ -n "${BUILDKITE_TAG:-}" ]]; then
  args+=(--shadow --shadow-out gonk-shadow.json)
fi

go run ./cmd/gonk "${args[@]}" > gonk-pipeline.yml
buildkite-agent annotate --style info --context gonk-plan < gonk-annotation.md
buildkite-agent pipeline upload --no-interpolation gonk-pipeline.yml
