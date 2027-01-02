package validate_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/gitfixture"
	"github.com/wolfeidau/gonk/internal/validate"
)

func isolateGitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
}

func TestCheckValidRepoPassesStrictWithoutFalsePositives(t *testing.T) {
	isolateGitEnv(t)
	r := gitfixture.NewEmpty(t)
	r.WriteFile(".buildkite/pipeline.yml", "steps: []\n")
	r.WriteFile(".buildkite/deploy/mise.toml", "[tools]\n")
	r.WriteFile(".buildkite/plugins/mise-cache/plugin.yml", "name: mise-cache\n")
	r.WriteFile(".buildkite/plugins/go-cache/plugin.yml", "name: go-cache\n")
	r.WriteFile(".buildkite/cache.yml", `
caches:
  - name: mise
  - name: mise_svc
  - name: go_test
`)
	// Only mise.toml (no mise.lock) to verify auto-discovered optional lockfile inputs never warn.
	r.WriteFile("mise.toml", "[tools]\ngo = \"1.27.4\"\n")
	r.WriteFile("api/schema.yaml", "openapi: 3.1.0\n")
	r.WriteFile("apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	r.WriteFile("apps/svc/main.go", "package main\nfunc main() {}\n")
	r.WriteFile("gonk.yaml", `
global_inputs:
  - "!.buildkite/deploy/**"
global_excludes:
  - "**/*.md"
  - "nonexistent-generated/**"
`)
	r.WriteFile("apps/svc/gonk.yaml", `
add_inputs:
  - "api/**"
exclude_inputs:
  - "apps/svc/coverage/**"
steps:
  test:
    plugins:
      - ./.buildkite/plugins/mise-cache: ~
      - ./.buildkite/plugins/go-cache:
          name: go_test
      - example/third-party#v1.0.0:
          name: not_a_cache_name
  deploy-check:
    command: "echo deploy"
    inputs:
      - ".buildkite/deploy/**"
    plugins:
      - ./.buildkite/plugins/mise-cache:
          dir: apps/svc
          name: mise_svc
`)
	r.Commit("initial valid repo")

	res, err := validate.Check(context.Background(), validate.Options{
		Dir:    r.SeedDir,
		Strict: true,
	})
	require.NoError(t, err)
	require.True(t, res.OK, "unexpected issues: %+v", res.Issues)
	require.Equal(t, 0, res.Errors)
	require.Equal(t, 0, res.Warnings)
	require.Empty(t, res.Issues)
}

func TestCheckDetectsUnmatchedGlobsRespectingGitignore(t *testing.T) {
	isolateGitEnv(t)
	r := gitfixture.NewEmpty(t)
	r.WriteFile(".gitignore", "ignored-dir/\n")
	r.WriteFile("ignored-dir/file.txt", "ignored\n")
	r.WriteFile(".buildkite/pipeline.yml", "steps: []\n")
	r.WriteFile("apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	r.WriteFile("apps/svc/main.go", "package main\nfunc main() {}\n")
	r.WriteFile("gonk.yaml", `
global_inputs:
  - "!.buildkite/deplpy/**"
  - "scripts/missing/**"
`)
	r.WriteFile("apps/svc/gonk.yaml", `
add_inputs:
  - "ignored-dir/**"
steps:
  custom:
    command: "echo hi"
    inputs:
      - "proto/typo/**"
`)
	r.Commit("unmatched globs")

	// Non-strict mode: warnings only -> OK is true.
	res, err := validate.Check(context.Background(), validate.Options{Dir: r.SeedDir})
	require.NoError(t, err)
	require.True(t, res.OK)
	require.Equal(t, 0, res.Errors)
	require.Equal(t, 4, res.Warnings)

	var patterns []string
	for _, iss := range res.Issues {
		require.Equal(t, validate.SeverityWarning, iss.Severity)
		require.Equal(t, "unmatched_glob", iss.Code)
		patterns = append(patterns, iss.Pattern)
	}
	require.ElementsMatch(t, []string{
		"!.buildkite/deplpy/**",
		"scripts/missing/**",
		"ignored-dir/**",
		"proto/typo/**",
	}, patterns)

	// Strict mode: warnings make OK false.
	strictRes, err := validate.Check(context.Background(), validate.Options{
		Dir:    r.SeedDir,
		Strict: true,
	})
	require.NoError(t, err)
	require.False(t, strictRes.OK)
	require.Equal(t, 4, strictRes.Warnings)
}

func TestCheckDetectsInvalidGlobsDependenciesAndDirs(t *testing.T) {
	isolateGitEnv(t)
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "apps/svc/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "gonk.yaml", `
global_inputs:
  - "!"
global_excludes:
  - "[bad-exclude"
`)
	gitfixture.WriteFile(t, dir, "apps/svc/gonk.yaml", `
steps:
  lint:
    disable: true
  test:
    depends_on:
      - lint
      - typo-step
      - build
    add_inputs:
      - "[bad-step-glob"
  build:
    depends_on:
      - test
    dir: apps/does-not-exist
`)

	res, err := validate.Check(context.Background(), validate.Options{Dir: dir})
	require.NoError(t, err)
	require.False(t, res.OK)

	codes := issueCodes(res.Issues)
	require.Contains(t, codes, "invalid_glob")
	require.Contains(t, codes, "unknown_depends_on")
	require.Contains(t, codes, "disabled_depends_on")
	require.Contains(t, codes, "dependency_cycle")
	require.Contains(t, codes, "missing_step_dir")
	// Invalid globs must not also be reported as unmatched_glob.
	require.NotContains(t, codes, "unmatched_glob")
}

func TestCheckDetectsCycleThroughDisabledStepAndSelfDependency(t *testing.T) {
	isolateGitEnv(t)

	// Cycle passing through a disabled step: a -> b (disabled) -> c -> a.
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "gonk.yaml", `
steps:
  a:
    command: "echo a"
    depends_on: [b]
  b:
    command: "echo b"
    disable: true
    depends_on: [c]
  c:
    command: "echo c"
    depends_on: [a]
`)
	res, err := validate.Check(context.Background(), validate.Options{Dir: dir})
	require.NoError(t, err)
	require.False(t, res.OK)
	require.Equal(t, 1, res.Errors)
	require.Equal(t, 1, res.Warnings)
	require.Contains(t, issueCodes(res.Issues), "dependency_cycle")
	require.Contains(t, issueCodes(res.Issues), "disabled_depends_on")

	// Direct self-dependency: a -> a.
	selfDir := t.TempDir()
	gitfixture.WriteFile(t, selfDir, "gonk.yaml", `
steps:
  a:
    command: "echo a"
    depends_on: [a]
`)
	selfRes, err := validate.Check(context.Background(), validate.Options{Dir: selfDir})
	require.NoError(t, err)
	require.False(t, selfRes.OK)
	require.Equal(t, 1, selfRes.Errors)
	require.Contains(t, issueCodes(selfRes.Issues), "dependency_cycle")
}

func TestCheckBuildkiteCacheAndLocalPlugins(t *testing.T) {
	isolateGitEnv(t)
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, ".buildkite/plugins/mise-cache/plugin.yml", "name: mise-cache\n")
	gitfixture.WriteFile(t, dir, ".buildkite/cache.yml", `
caches:
  - name: mise_go
  - name: mise_go
`)
	gitfixture.WriteFile(t, dir, "apps/web/go.mod", "module example.com/web\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "apps/web/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "apps/web/gonk.yaml", `
steps:
  lint:
    plugins:
      - ./.buildkite/plugins/mise-cache: ~
  test:
    plugins:
      - ./.buildkite/plugins/mise-cache:
          dir: apps/missing-dir
          name: mise_web
      - ./.buildkite/plugins/missing-cache:
          name: go_test
`)

	res, err := validate.Check(context.Background(), validate.Options{Dir: dir})
	require.NoError(t, err)
	require.False(t, res.OK)

	codes := issueCodes(res.Issues)
	require.Contains(t, codes, "duplicate_cache_name")
	require.Contains(t, codes, "missing_plugin_dir")
	require.Contains(t, codes, "missing_local_plugin")

	var unknownCaches []string
	for _, iss := range res.Issues {
		if iss.Code == "unknown_cache" {
			unknownCaches = append(unknownCaches, iss.Pattern)
		}
	}
	// Default "mise" (from mise-cache: ~), explicit "mise_web", and "go_test" are all missing from cache.yml.
	require.ElementsMatch(t, []string{"mise", "mise_web", "go_test"}, unknownCaches)
}

func TestCheckMalformedManifestAndCacheFileReturnStructuredIssues(t *testing.T) {
	isolateGitEnv(t)

	badManifestDir := t.TempDir()
	gitfixture.WriteFile(t, badManifestDir, "gonk.yaml", "unknown_key: true\n")
	res, err := validate.Check(context.Background(), validate.Options{Dir: badManifestDir})
	require.NoError(t, err)
	require.False(t, res.OK)
	require.Equal(t, 1, res.Errors)
	require.Equal(t, "manifest_error", res.Issues[0].Code)

	badCacheDir := t.TempDir()
	gitfixture.WriteFile(t, badCacheDir, ".buildkite/cache.yml", "caches: [invalid\n")
	res, err = validate.Check(context.Background(), validate.Options{Dir: badCacheDir})
	require.NoError(t, err)
	require.False(t, res.OK)
	require.Contains(t, issueCodes(res.Issues), "invalid_cache_config")

	// Non-existent root dir returns an error directly.
	_, err = validate.Check(context.Background(), validate.Options{Dir: badManifestDir + "/nope"})
	require.Error(t, err)
}

func TestCheckReportsInvalidMatrix(t *testing.T) {
	isolateGitEnv(t)
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "apps/svc/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "apps/svc/gonk.yaml", `
steps:
  lint:
    disable: true
    matrix: []
  test:
    command: "echo {{matrix.os}}"
    matrix: [linux]
  build:
    command: "echo {{matrix}}"
    matrix: [linux]
`)

	res, err := validate.Check(context.Background(), validate.Options{Dir: dir})
	require.NoError(t, err)
	require.False(t, res.OK)
	require.Len(t, res.Issues, 1)
	require.Equal(t, "invalid_matrix", res.Issues[0].Code)
	require.Equal(t, "svc-test", res.Issues[0].Step)
	require.Equal(t, "apps/svc/gonk.yaml", res.Issues[0].Source)
}

func issueCodes(issues []validate.Issue) []string {
	out := make([]string, 0, len(issues))
	for _, iss := range issues {
		out = append(out, iss.Code)
	}
	return out
}
