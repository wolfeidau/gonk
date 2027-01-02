package main_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/buildkite/go-pipeline"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/gitfixture"
	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/validate"
)

var gonkBin string

func TestMain(m *testing.M) {
	tmpDir, err := os.MkdirTemp("", "gonk-bin-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to create temp dir: %v\n", err)
		os.Exit(1)
	}

	binPath := filepath.Join(tmpDir, "gonk")
	cmd := exec.Command("go", "build", "-o", binPath, ".")
	if out, err := cmd.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to build gonk binary: %v\n%s\n", err, string(out))
		_ = os.RemoveAll(tmpDir)
		os.Exit(1)
	}
	gonkBin = binPath

	code := m.Run()
	_ = os.RemoveAll(tmpDir)
	os.Exit(code)
}

func runGonk(t *testing.T, dir string, extraEnv map[string]string, args ...string) (string, string, error) {
	t.Helper()
	cmd := exec.Command(gonkBin, args...)
	cmd.Dir = dir

	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "BUILDKITE_") ||
			kv == "BUILDKITE=true" ||
			strings.HasPrefix(kv, "GONK_") ||
			strings.HasPrefix(kv, "HOME=") ||
			strings.HasPrefix(kv, "NO_COLOR=") ||
			strings.HasPrefix(kv, "FORCE_COLOR=") ||
			strings.HasPrefix(kv, "CLICOLOR_FORCE=") ||
			strings.HasPrefix(kv, "TERM=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+t.TempDir(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	for k, v := range extraEnv {
		env = append(env, k+"="+v)
	}
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

func setupTwoGoAppsRepo(t *testing.T) (*gitfixture.Repo, string) {
	t.Helper()
	r := gitfixture.NewEmpty(t)
	r.WriteFile("apps/alpha/go.mod", "module example.com/alpha\n\ngo 1.27\n")
	r.WriteFile("apps/alpha/main.go", "package main\nfunc main() {}\n")
	r.WriteFile("apps/alpha/.goreleaser.yaml", "version: 2\n")
	r.WriteFile("apps/alpha/gonk.yaml", `
steps:
  lint:
    command: "echo alpha-lint"
  test:
    command: "echo alpha-test"
    depends_on:
      - lint
  build:
    depends_on:
      - test
`)
	r.WriteFile("apps/beta/go.mod", "module example.com/beta\n\ngo 1.27\n")
	r.WriteFile("apps/beta/main.go", "package main\nfunc main() {}\n")
	r.WriteFile("apps/beta/gonk.yaml", `
steps:
  lint:
    command: "echo beta-lint"
  test:
    command: "echo beta-test"
  build:
    command: "echo beta-build"
`)
	r.WriteFile("docs/README.md", "# Docs\n")
	r.Commit("initial two go apps")
	r.Push("main")

	r.Branch("feat/alpha-change")
	r.WriteFile("apps/alpha/main.go", "package main\n// updated\nfunc main() {}\n")
	r.Commit("edit alpha")
	r.Push("feat/alpha-change")

	checkout := r.CloneFull("pr-alpha", "feat/alpha-change")
	return r, checkout
}

func TestCLIPlanExplainAndJSON(t *testing.T) {
	_, checkout := setupTwoGoAppsRepo(t)

	// Text plan --explain in CI mode
	stdout, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "plan", "--mode", "ci", "--explain")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, stdout, "Mode: normal (git diff: ci / diff)")
	require.Contains(t, stdout, "Discovered apps:")
	require.Contains(t, stdout, "alpha (kind=go, dir=apps/alpha, source=discovered+manifest, manifest=apps/alpha/gonk.yaml)")
	require.Contains(t, stdout, "beta (kind=go, dir=apps/beta, source=discovered+manifest, manifest=apps/beta/gonk.yaml)")
	require.Contains(t, stdout, "[RUN ] alpha-build:")
	require.Contains(t, stdout, "goreleaser build --snapshot --clean --single-target")
	require.Contains(t, stdout, "[OMIT] beta-test:")

	// JSON output via --dir and --only
	jsonOut, stderr, err := runGonk(t, t.TempDir(), map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "plan", "--dir", checkout, "--mode", "ci", "--only", "alpha-lint,alpha-test", "--json")
	require.NoError(t, err, "stderr=%s", stderr)

	var plan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &plan))
	require.Len(t, plan.SelectedSteps, 2)
	require.Equal(t, "alpha-lint", plan.SelectedSteps[0].Key)
	require.Equal(t, "alpha-test", plan.SelectedSteps[1].Key)
}

func TestCLIRunExecutesSelectedStepsLocally(t *testing.T) {
	_, checkout := setupTwoGoAppsRepo(t)

	// Run only alpha-lint and alpha-test (avoiding requiring goreleaser binary in test env).
	stdout, stderr, err := runGonk(t, checkout, nil,
		"run", "--base", "origin/main", "--only", "alpha-lint,alpha-test", "--concurrency", "2", "--verbose")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
	require.Contains(t, stdout, "[alpha-lint] alpha-lint\n")
	require.Contains(t, stdout, "[alpha-test] alpha-test\n")
	require.Contains(t, stderr, "gonk: PASS alpha-lint")
	require.Contains(t, stderr, "gonk: PASS alpha-test")
	require.NotContains(t, stdout, "beta-")

	// Local mode picks up dirty working-tree change in beta; default run suppresses passing stdout.
	gitfixture.WriteFile(t, checkout, "apps/beta/main.go", "package main\n// local dirty\nfunc main() {}\n")
	stdout, stderr, err = runGonk(t, checkout, nil, "run", "--only", "beta")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "gonk: PASS beta-lint")
	require.Contains(t, stderr, "gonk: PASS beta-test")
	require.Contains(t, stderr, "gonk: PASS beta-build")
}

func TestCLIRunNoOpAndKeepGoing(t *testing.T) {
	r := gitfixture.NewEmpty(t)
	r.WriteFile("apps/beta/go.mod", "module example.com/beta\n\ngo 1.27\n")
	r.WriteFile("apps/beta/main.go", "package main\nfunc main() {}\n")
	r.WriteFile("apps/beta/gonk.yaml", `
steps:
  lint:
    command: "echo fail-lint && exit 1"
  test:
    command: "echo pass-test"
  build:
    disable: true
`)
	r.WriteFile("docs/README.md", "# Docs\n")
	r.Commit("init")
	r.Push("main")

	r.Branch("feat/docs")
	r.WriteFile("docs/README.md", "# Updated\n")
	r.Commit("docs only")
	r.Push("feat/docs")

	checkout := r.CloneFull("docs-only", "feat/docs")
	// Docs-only PR -> no-op exits 0 cleanly.
	stdout, stderr, err := runGonk(t, checkout, nil, "run", "--mode", "ci", "--base", "origin/main")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
	require.Empty(t, stdout)
	require.Contains(t, stderr, "no steps matched changed files")

	// --all + --keep-going runs both lint (fails) and independent test (passes).
	// Default output flushes only the failed step and suppresses the passing step.
	stdout, stderr, err = runGonk(t, checkout, nil, "run", "--all", "--keep-going", "--concurrency", "1")
	require.Error(t, err)
	require.Contains(t, stdout, "[beta-lint] fail-lint\n")
	require.NotContains(t, stdout, "pass-test")
	require.Contains(t, stderr, "gonk: FAIL beta-lint")
	require.Contains(t, stderr, "gonk: PASS beta-test")

	// With --verbose, passing step output is also streamed.
	stdout, stderr, err = runGonk(t, checkout, nil, "run", "--all", "--keep-going", "--concurrency", "1", "--verbose")
	require.Error(t, err)
	require.Contains(t, stdout, "[beta-lint] fail-lint\n")
	require.Contains(t, stdout, "[beta-test] pass-test\n")
	require.Contains(t, stderr, "gonk: FAIL beta-lint")
	require.Contains(t, stderr, "gonk: PASS beta-test")
}

func TestCLIEmitYAMLJSONAnnotationAndShadow(t *testing.T) {
	r, checkout := setupTwoGoAppsRepo(t)
	tmpOut := t.TempDir()
	annotationPath := filepath.Join(tmpOut, "annotation.md")
	shadowPath := filepath.Join(tmpOut, "shadow.json")

	// Emit YAML + annotation file (normal filtered PR mode).
	yamlOut, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit", "--annotation-out", annotationPath)
	require.NoError(t, err, "stderr=%s", stderr)
	// Stdout must be clean Buildkite YAML parseable by go-pipeline.
	parsed, err := pipeline.Parse(strings.NewReader(yamlOut))
	require.NoError(t, err)
	require.Len(t, parsed.Steps, 1)
	grp, ok := parsed.Steps[0].(*pipeline.GroupStep)
	require.True(t, ok)
	require.Equal(t, "alpha", grp.Key)
	require.Len(t, grp.Steps, 3)

	annBytes, err := os.ReadFile(annotationPath)
	require.NoError(t, err)
	require.Contains(t, string(annBytes), "<details>")
	require.Contains(t, string(annBytes), "<summary>gonk: 3 selected, 3 omitted (mode: normal, base: origin/main)</summary>")
	require.Contains(t, string(annBytes), "</details>")

	// Emit with --shadow + --shadow-out + --format json: executes ALL 6 steps while recording shadow subset.
	jsonOut, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit", "--format", "json", "--shadow", "--shadow-out", shadowPath)
	require.NoError(t, err, "stderr=%s", stderr)
	var rawPipe map[string]any
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &rawPipe))
	stepsSlice, ok := rawPipe["steps"].([]any)
	require.True(t, ok)
	require.Len(t, stepsSlice, 2) // both alpha and beta groups emitted in shadow mode!

	shadowBytes, err := os.ReadFile(shadowPath)
	require.NoError(t, err)
	var shadowRep graph.ShadowReport
	require.NoError(t, json.Unmarshal(shadowBytes, &shadowRep))
	require.True(t, shadowRep.CanFilter)
	require.Equal(t, []string{"alpha-lint", "alpha-test", "alpha-build"}, shadowRep.WouldSelect)
	require.Equal(t, []string{"beta-lint", "beta-test", "beta-build"}, shadowRep.WouldOmit)

	// --annotation-only outputs Markdown annotation directly to stdout.
	annOnly, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit", "--shadow", "--annotation-only")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, annOnly, "### Shadow comparison")

	// --fetch-base rescues --single-branch clone!
	singleClone := r.CloneSingleBranch("single-emit", "feat/alpha-change")
	singleYAML, stderr, err := runGonk(t, singleClone, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit", "--fetch-base")
	require.NoError(t, err, "stderr=%s", stderr)
	singleParsed, err := pipeline.Parse(strings.NewReader(singleYAML))
	require.NoError(t, err)
	require.Len(t, singleParsed.Steps, 1)
	require.Equal(t, "alpha", singleParsed.Steps[0].(*pipeline.GroupStep).Key)
}

func TestCLIEmitDocsOnlyNoOp(t *testing.T) {
	r := gitfixture.NewEmpty(t)
	r.WriteFile("go.mod", "module example.com/root\n\ngo 1.27\n")
	r.WriteFile("main.go", "package main\nfunc main() {}\n")
	r.WriteFile("docs/README.md", "# Docs\n")
	r.Commit("init")
	r.Push("main")

	r.Branch("feat/docs")
	r.WriteFile("docs/README.md", "# Updated\n")
	r.Commit("docs only")
	r.Push("feat/docs")

	checkout := r.CloneFull("docs-emit", "feat/docs")
	yamlOut, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit")
	require.NoError(t, err, "stderr=%s", stderr)

	parsed, err := pipeline.Parse(strings.NewReader(yamlOut))
	require.NoError(t, err)
	require.Len(t, parsed.Steps, 1)
	cs, ok := parsed.Steps[0].(*pipeline.CommandStep)
	require.True(t, ok)
	require.Equal(t, graph.NoOpStepKey, cs.Key)
}

func TestCLIErrorCasesAndHelp(t *testing.T) {
	dir := t.TempDir()

	// Help and version exit 0.
	stdout, _, err := runGonk(t, dir, nil, "help")
	require.NoError(t, err)
	require.Contains(t, stdout, "Usage: gonk <command> [flags]")

	verOut, _, err := runGonk(t, dir, nil, "version")
	require.NoError(t, err)
	require.Contains(t, verOut, "gonk dev")

	// Missing subcommand exits non-zero.
	_, _, err = runGonk(t, dir, nil)
	require.Error(t, err)

	// Unknown subcommand exits non-zero.
	_, _, err = runGonk(t, dir, nil, "bogus")
	require.Error(t, err)

	// Invalid --mode exits non-zero.
	_, _, err = runGonk(t, dir, nil, "plan", "--mode", "invalid")
	require.Error(t, err)

	// --shadow-out without --shadow exits non-zero.
	_, _, err = runGonk(t, dir, nil, "emit", "--shadow-out", filepath.Join(dir, "s.json"))
	require.Error(t, err)
}

func TestCLIEmitMatrixSecretsAndShadowConsistency(t *testing.T) {
	r := gitfixture.NewEmpty(t)
	r.WriteFile("apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	r.WriteFile("apps/svc/main.go", "package main\nfunc main() {}\n")
	r.WriteFile("apps/svc/gonk.yaml", `
steps:
  lint:
    disable: true
  test:
    matrix:
      setup:
        go_version: ["1.26", "1.27"]
      adjustments:
        - with:
            go_version: "1.26"
          skip: false
    secrets:
      SIGNING_KEY: signing_key_secret
  build:
    matrix:
      - linux
      - darwin
    secrets:
      - ARTIFACT_TOKEN
`)
	r.WriteFile("apps/other/go.mod", "module example.com/other\n\ngo 1.27\n")
	r.WriteFile("apps/other/main.go", "package main\nfunc main() {}\n")
	r.Commit("initial")
	r.Push("main")

	r.Branch("feat/svc-only")
	r.WriteFile("apps/svc/main.go", "package main\n// changed\nfunc main() {}\n")
	r.Commit("edit svc")
	r.Push("feat/svc-only")

	checkout := r.CloneFull("matrix-secrets", "feat/svc-only")
	tmpOut := t.TempDir()
	annPath := filepath.Join(tmpOut, "annotation.md")
	shadowPath := filepath.Join(tmpOut, "shadow.json")

	yamlOut, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit", "--shadow", "--annotation-out", annPath, "--shadow-out", shadowPath)
	require.NoError(t, err, "stderr=%s", stderr)

	// Canonical Buildkite secrets and matrix YAML emitted cleanly and parsed by go-pipeline.
	require.Contains(t, yamlOut, "SIGNING_KEY: signing_key_secret")
	require.Contains(t, yamlOut, "- ARTIFACT_TOKEN")
	parsed, err := pipeline.Parse(strings.NewReader(yamlOut))
	require.NoError(t, err)
	require.Len(t, parsed.Steps, 2)

	// Verify shadow JSON and annotation report matching counts (would select 2 svc steps, omit 3 other + 1 disabled).
	shadowBytes, err := os.ReadFile(shadowPath)
	require.NoError(t, err)
	var shadow graph.ShadowReport
	require.NoError(t, json.Unmarshal(shadowBytes, &shadow))
	require.True(t, shadow.CanFilter)
	require.Equal(t, []string{"svc-test", "svc-build"}, shadow.WouldSelect)
	require.Equal(t, []string{"other-lint", "other-test", "other-build", "svc-lint"}, shadow.WouldOmit)

	annBytes, err := os.ReadFile(annPath)
	require.NoError(t, err)
	require.Contains(t, string(annBytes), "shadow would select 2, omit 4")
}

func TestCLIEmitEnvVarsAnnotateAndDefaultBranchShadow(t *testing.T) {
	r, checkout := setupTwoGoAppsRepo(t)
	singleClone := r.CloneSingleBranch("single-env-emit", "feat/alpha-change")
	tmpOut := t.TempDir()

	argsLog := filepath.Join(tmpOut, "agent-args.txt")
	stdinLog := filepath.Join(tmpOut, "agent-stdin.md")
	fakeAgent := filepath.Join(tmpOut, "fake-buildkite-agent")
	script := fmt.Sprintf("#!/bin/sh\nset -eu\nprintf '%%s\\n' \"$@\" > %q\ncat > %q\necho 'agent-annotate-ok'\n", argsLog, stdinLog)
	require.NoError(t, os.WriteFile(fakeAgent, []byte(script), 0o755))

	pipePath := filepath.Join(tmpOut, "gonk-pipeline.yml")
	shadowPath := filepath.Join(tmpOut, "gonk-shadow.json")

	// 1. PR branch with GONK_SHADOW=default-branch: skips shadow mode without error,
	//    fetches base via GONK_FETCH_BASE, pipes annotation via GONK_ANNOTATE, and keeps stdout pure YAML.
	yamlOut, stderr, err := runGonk(t, singleClone, map[string]string{
		"BUILDKITE_BRANCH":                   "feat/alpha-change",
		"BUILDKITE_PIPELINE_DEFAULT_BRANCH":  "main",
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
		"BUILDKITE_AGENT_BIN":                fakeAgent,
		"GONK_FETCH_BASE":                    "true",
		"GONK_SHADOW":                        "default-branch",
		"GONK_ANNOTATE":                      "true",
		"GONK_ANNOTATION_STYLE":              "warning",
		"GONK_ANNOTATION_CONTEXT":            "custom-gonk",
		"GONK_PIPELINE_OUT":                  pipePath,
		"GONK_SHADOW_OUT":                    shadowPath,
	}, "emit")
	require.NoError(t, err, "stderr=%s", stderr)

	// Fake agent stdout must go to stderr, never polluting pipeline YAML on stdout.
	require.Contains(t, stderr, "agent-annotate-ok")
	require.NotContains(t, yamlOut, "agent-annotate-ok")

	parsed, err := pipeline.Parse(strings.NewReader(yamlOut))
	require.NoError(t, err)
	require.Len(t, parsed.Steps, 1)
	require.Equal(t, "alpha", parsed.Steps[0].(*pipeline.GroupStep).Key)

	pipeBytes, err := os.ReadFile(pipePath)
	require.NoError(t, err)
	require.YAMLEq(t, yamlOut, string(pipeBytes))

	argsBytes, err := os.ReadFile(argsLog)
	require.NoError(t, err)
	require.Equal(t, "annotate\n--style\nwarning\n--context\ncustom-gonk\n", string(argsBytes))

	stdinBytes, err := os.ReadFile(stdinLog)
	require.NoError(t, err)
	require.Contains(t, string(stdinBytes), "<details>")
	require.Contains(t, string(stdinBytes), "3 selected, 3 omitted")

	// Shadow file must not be written when default-branch shadow is inactive on a PR.
	_, err = os.Stat(shadowPath)
	require.ErrorIs(t, err, os.ErrNotExist)

	// 2. Default branch (main) with GONK_SHADOW=default-branch: activates shadow mode and writes shadow JSON.
	mainYAML, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_BRANCH":                  "main",
		"BUILDKITE_PIPELINE_DEFAULT_BRANCH": "main",
		"GONK_SHADOW":                       "default-branch",
		"GONK_SHADOW_OUT":                   shadowPath,
	}, "emit")
	require.NoError(t, err, "stderr=%s", stderr)
	mainParsed, err := pipeline.Parse(strings.NewReader(mainYAML))
	require.NoError(t, err)
	require.Len(t, mainParsed.Steps, 2)

	shadowBytes, err := os.ReadFile(shadowPath)
	require.NoError(t, err)
	var shadowRep graph.ShadowReport
	require.NoError(t, json.Unmarshal(shadowBytes, &shadowRep))
	require.True(t, shadowRep.CanFilter)

	// 3. Tag build with GONK_SHADOW=default-branch also activates shadow mode.
	tagShadowPath := filepath.Join(tmpOut, "tag-shadow.json")
	_, stderr, err = runGonk(t, checkout, map[string]string{
		"BUILDKITE_BRANCH": "v0.1.0",
		"BUILDKITE_TAG":    "v0.1.0",
		"GONK_SHADOW":      "default-branch",
		"GONK_SHADOW_OUT":  tagShadowPath,
	}, "emit")
	require.NoError(t, err, "stderr=%s", stderr)
	_, err = os.Stat(tagShadowPath)
	require.NoError(t, err)

	// 4. CLI flags override GONK_* env vars.
	overrideJSON, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
		"GONK_ONLY":                          "beta",
		"GONK_SHADOW":                        "true",
	}, "plan", "--mode", "ci", "--only", "alpha-lint", "--shadow=false", "--json")
	require.NoError(t, err, "stderr=%s", stderr)
	var overridePlan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(overrideJSON), &overridePlan))
	require.Nil(t, overridePlan.Shadow)
	require.Len(t, overridePlan.SelectedSteps, 1)
	require.Equal(t, "alpha-lint", overridePlan.SelectedSteps[0].Key)

	// 5. Invalid GONK_* env vars fail fast with descriptive errors.
	_, stderr, err = runGonk(t, checkout, map[string]string{"GONK_FETCH_BASE": "notabool"}, "emit")
	require.Error(t, err)
	require.Contains(t, stderr, "GONK_FETCH_BASE")

	_, stderr, err = runGonk(t, checkout, map[string]string{"GONK_SHADOW": "sometimes"}, "emit")
	require.Error(t, err)
	require.Contains(t, stderr, "GONK_SHADOW")

	_, stderr, err = runGonk(t, checkout, map[string]string{"GONK_ANNOTATE": "maybe"}, "emit")
	require.Error(t, err)
	require.Contains(t, stderr, "GONK_ANNOTATE")
}

func TestCLIBannerOutputAndSuppression(t *testing.T) {
	_, checkout := setupTwoGoAppsRepo(t)
	bannerMarker := "local-first build runner & pipeline generator"

	// emit writes plain banner (no ANSI escapes when piped/non-TTY) to stderr while keeping stdout pure Buildkite YAML.
	yamlOut, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, stderr, bannerMarker)
	require.Contains(t, stderr, "[>_]")
	require.Contains(t, stderr, "o--o--o>")
	require.NotContains(t, stderr, "\x1b[")
	require.NotContains(t, yamlOut, bannerMarker)
	parsed, err := pipeline.Parse(strings.NewReader(yamlOut))
	require.NoError(t, err)
	require.Len(t, parsed.Steps, 1)

	// Under BUILDKITE=true, banner uses ANSI color on stderr while stdout remains pure YAML.
	bkYAML, bkStderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE":                          "true",
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit")
	require.NoError(t, err, "stderr=%s", bkStderr)
	require.Contains(t, bkStderr, bannerMarker)
	require.Contains(t, bkStderr, "\x1b[")
	require.NotContains(t, bkYAML, "\x1b[")
	_, err = pipeline.Parse(strings.NewReader(bkYAML))
	require.NoError(t, err)

	// NO_COLOR disables ANSI escapes even under BUILDKITE=true.
	_, noColorStderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE":                          "true",
		"NO_COLOR":                           "1",
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit")
	require.NoError(t, err, "stderr=%s", noColorStderr)
	require.Contains(t, noColorStderr, bannerMarker)
	require.NotContains(t, noColorStderr, "\x1b[")

	// plan --json writes banner to stderr while keeping stdout pure JSON.
	jsonOut, stderr, err := runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "plan", "--mode", "ci", "--json")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, stderr, bannerMarker)
	require.NotContains(t, jsonOut, bannerMarker)
	var plan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &plan))

	// run writes banner to stderr.
	_, stderr, err = runGonk(t, checkout, nil, "run", "--base", "origin/main", "--only", "alpha-lint")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, stderr, bannerMarker)

	// --no-banner suppresses banner on stderr.
	_, stderr, err = runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
	}, "emit", "--no-banner")
	require.NoError(t, err, "stderr=%s", stderr)
	require.NotContains(t, stderr, bannerMarker)

	// GONK_NO_BANNER=true suppresses banner, and --no-banner=false overrides it.
	_, stderr, err = runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
		"GONK_NO_BANNER":                     "true",
	}, "emit")
	require.NoError(t, err, "stderr=%s", stderr)
	require.NotContains(t, stderr, bannerMarker)

	_, stderr, err = runGonk(t, checkout, map[string]string{
		"BUILDKITE_PULL_REQUEST_BASE_BRANCH": "main",
		"GONK_NO_BANNER":                     "true",
	}, "emit", "--no-banner=false")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, stderr, bannerMarker)

	// help prints banner unless GONK_NO_BANNER=true; version never prints banner.
	helpOut, _, err := runGonk(t, checkout, nil, "help")
	require.NoError(t, err)
	require.Contains(t, helpOut, bannerMarker)

	helpQuiet, _, err := runGonk(t, checkout, map[string]string{"GONK_NO_BANNER": "true"}, "help")
	require.NoError(t, err)
	require.NotContains(t, helpQuiet, bannerMarker)

	verOut, verErr, err := runGonk(t, checkout, nil, "version")
	require.NoError(t, err)
	require.NotContains(t, verOut, bannerMarker)
	require.NotContains(t, verErr, bannerMarker)

	// Invalid GONK_NO_BANNER fails fast with a descriptive error.
	_, stderr, err = runGonk(t, checkout, map[string]string{"GONK_NO_BANNER": "maybe"}, "emit")
	require.Error(t, err)
	require.Contains(t, stderr, "GONK_NO_BANNER")
}

func TestPlanChangedPathSimulation(t *testing.T) {
	r, _ := setupTwoGoAppsRepo(t)
	mainCheckout := r.CloneFull("clean-main", "main")

	// Clean main checkout normally runs all steps, but --changed-path simulates a targeted diff.
	stdout, stderr, err := runGonk(t, mainCheckout, nil, "plan", "--changed-path", "apps/beta/main.go", "--json")
	require.NoError(t, err, "stderr=%s", stderr)

	var plan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(stdout), &plan))
	require.Equal(t, graph.PlanModeNormal, plan.Mode)
	require.Equal(t, gitdiff.ModeSimulated, plan.Diff.Mode)
	require.Equal(t, gitdiff.StatusDiff, plan.Diff.Status)
	require.Empty(t, plan.Diff.BaseRef)
	require.Equal(t, []string{"apps/beta/main.go"}, plan.Diff.ChangedPaths)
	require.False(t, plan.NoOp)

	var betaKeys []string
	for _, s := range plan.SelectedSteps {
		betaKeys = append(betaKeys, s.Key)
	}
	require.Equal(t, []string{"beta-lint", "beta-test", "beta-build"}, betaKeys)

	// Repeatable --changed-path with --explain renders simulated header cleanly.
	explainOut, stderr, err := runGonk(t, mainCheckout, nil,
		"plan", "--explain",
		"--changed-path", "./apps/alpha/main.go",
		"--changed-path", "apps/beta/main.go",
	)
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, explainOut, "Mode: normal (git diff: simulated / diff)")
	require.Contains(t, explainOut, "Reason: simulated changed paths")
	require.NotContains(t, explainOut, "Base:")
	require.NotContains(t, explainOut, "HEAD:")
	require.Contains(t, explainOut, "alpha-lint")
	require.Contains(t, explainOut, "beta-lint")

	// Unmatched path resolves to noop.
	noopOut, stderr, err := runGonk(t, mainCheckout, nil, "plan", "--changed-path", "docs/README.md", "--json")
	require.NoError(t, err, "stderr=%s", stderr)
	var noopPlan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(noopOut), &noopPlan))
	require.True(t, noopPlan.NoOp)
	require.Empty(t, noopPlan.SelectedSteps)

	// Simulation works even outside a git repository.
	nonGitDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(nonGitDir, "go.mod"), []byte("module example.com/solo\n\ngo 1.27\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(nonGitDir, "main.go"), []byte("package main\nfunc main() {}\n"), 0o600))
	nonGitOut, stderr, err := runGonk(t, nonGitDir, nil, "plan", "--changed-path", "main.go", "--json")
	require.NoError(t, err, "stderr=%s", stderr)
	var nonGitPlan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(nonGitOut), &nonGitPlan))
	require.Equal(t, gitdiff.ModeSimulated, nonGitPlan.Diff.Mode)
	require.False(t, nonGitPlan.NoOp)

	// Invalid paths fail fast.
	_, stderr, err = runGonk(t, mainCheckout, nil, "plan", "--changed-path", "../outside.go")
	require.Error(t, err)
	require.Contains(t, stderr, "invalid changed path")

	// Conflicting flags and env vars fail fast.
	conflicts := []struct {
		name string
		env  map[string]string
		args []string
		want string
	}{
		{name: "all", args: []string{"plan", "--changed-path", "apps/alpha/main.go", "--all"}, want: "--all"},
		{name: "base", args: []string{"plan", "--changed-path", "apps/alpha/main.go", "--base", "origin/main"}, want: "--base"},
		{name: "fetch-base", args: []string{"plan", "--changed-path", "apps/alpha/main.go", "--fetch-base"}, want: "--fetch-base"},
		{name: "shadow", args: []string{"plan", "--changed-path", "apps/alpha/main.go", "--shadow"}, want: "--shadow"},
		{name: "env-all", env: map[string]string{"GONK_ALL": "true"}, args: []string{"plan", "--changed-path", "apps/alpha/main.go"}, want: "--all"},
	}
	for _, tc := range conflicts {
		t.Run(tc.name, func(t *testing.T) {
			_, conflictErr, runErr := runGonk(t, mainCheckout, tc.env, tc.args...)
			require.Error(t, runErr)
			require.Contains(t, conflictErr, tc.want)
		})
	}
}

func TestPlanNegatedGlobalInputsRealBinary(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, ".buildkite/pipeline.yml", "steps: []\n")
	gitfixture.WriteFile(t, dir, ".buildkite/deploy/mise.toml", "[tools]\n")
	gitfixture.WriteFile(t, dir, ".buildkite/release/mise.toml", "[tools]\n")
	gitfixture.WriteFile(t, dir, "go.mod", "module example.com/app\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "gonk.yaml", `
global_inputs:
  - "!.buildkite/deploy/**"
  - "!.buildkite/release/**"
steps:
  deploy-check:
    command: "echo deploy-check"
    inputs:
      - ".buildkite/deploy/**"
`)

	// Negated path with no step watching it -> noop.
	noopOut, stderr, err := runGonk(t, dir, nil, "plan", "--changed-path", ".buildkite/release/mise.toml", "--json")
	require.NoError(t, err, "stderr=%s", stderr)
	var noopPlan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(noopOut), &noopPlan))
	require.True(t, noopPlan.NoOp)
	require.Contains(t, noopPlan.GlobalInputs, "!.buildkite/release/**")

	// Negated path matched by step inputs reports step include and global include separately in --explain and --json.
	explainOut, stderr, err := runGonk(t, dir, nil, "plan", "--explain", "--changed-path", ".buildkite/deploy/mise.toml")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, explainOut, `[RUN ] app-deploy-check: matched ".buildkite/deploy/**" (.buildkite/deploy/mise.toml)`)
	require.Contains(t, explainOut, "         include: .buildkite/deploy/**\n")
	require.Contains(t, explainOut, "         global include: .buildkite/**, gonk.yaml, !.buildkite/deploy/**, !.buildkite/release/**\n")
	require.Contains(t, explainOut, "[OMIT] app-test: no changed files matched inputs")

	deployJSON, stderr, err := runGonk(t, dir, nil, "plan", "--changed-path", ".buildkite/deploy/mise.toml", "--json")
	require.NoError(t, err, "stderr=%s", stderr)
	var deployPlan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(deployJSON), &deployPlan))
	require.Len(t, deployPlan.SelectedSteps, 1)
	require.Equal(t, "app-deploy-check", deployPlan.SelectedSteps[0].Key)
	for _, d := range deployPlan.Decisions {
		if d.Key == "app-deploy-check" {
			require.Equal(t, []string{".buildkite/deploy/**"}, d.EffectiveInputs.Include)
			require.Equal(t, []string{".buildkite/**", "gonk.yaml", "!.buildkite/deploy/**", "!.buildkite/release/**"}, d.EffectiveInputs.GlobalInclude)
		}
	}

	// Other .buildkite path still triggers all steps.
	ciOut, stderr, err := runGonk(t, dir, nil, "plan", "--changed-path", ".buildkite/pipeline.yml", "--json")
	require.NoError(t, err, "stderr=%s", stderr)
	var ciPlan graph.Plan
	require.NoError(t, json.Unmarshal([]byte(ciOut), &ciPlan))
	require.False(t, ciPlan.NoOp)
	require.Len(t, ciPlan.SelectedSteps, 4)
}

func TestMCPStdioRealBinary(t *testing.T) {
	_, checkout := setupTwoGoAppsRepo(t)
	ctx := context.Background()

	cmd := exec.Command(gonkBin, "mcp", "--dir", checkout)
	var env []string
	for _, kv := range os.Environ() {
		if strings.HasPrefix(kv, "BUILDKITE_") ||
			kv == "BUILDKITE=true" ||
			strings.HasPrefix(kv, "GONK_") ||
			strings.HasPrefix(kv, "HOME=") {
			continue
		}
		env = append(env, kv)
	}
	env = append(env,
		"HOME="+t.TempDir(),
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_TERMINAL_PROMPT=0",
	)
	cmd.Env = env

	var stderr syncBuffer
	cmd.Stderr = &stderr

	client := sdkmcp.NewClient(&sdkmcp.Implementation{
		Name:    "gonk-cli-test",
		Version: "1.0.0",
	}, nil)

	session, err := client.Connect(ctx, &sdkmcp.CommandTransport{Command: cmd}, nil)
	require.NoError(t, err, "stderr=%s", stderr.String())

	listRes, err := session.ListTools(ctx, nil)
	require.NoError(t, err)
	require.Len(t, listRes.Tools, 4)

	simRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_simulate",
		Arguments: map[string]any{
			"changed_paths": []string{"apps/beta/main.go"},
		},
	})
	require.NoError(t, err)
	require.False(t, simRes.IsError)

	raw, err := json.Marshal(simRes.StructuredContent)
	require.NoError(t, err)
	var plan graph.Plan
	require.NoError(t, json.Unmarshal(raw, &plan))
	require.Equal(t, gitdiff.ModeSimulated, plan.Diff.Mode)
	require.Len(t, plan.SelectedSteps, 3)
	require.Equal(t, "beta-lint", plan.SelectedSteps[0].Key)

	require.NoError(t, session.Close())
	require.NotContains(t, stderr.String(), "____", "banner must not be written during gonk mcp")
}

func TestCLIValidateRealBinary(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, ".buildkite/plugins/mise-cache/plugin.yml", "name: mise-cache\n")
	gitfixture.WriteFile(t, dir, ".buildkite/cache.yml", "caches:\n  - name: mise_app\n")
	gitfixture.WriteFile(t, dir, "apps/app/go.mod", "module example.com/app\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "apps/app/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "apps/app/gonk.yaml", `
add_inputs:
  - "typo-dir/**"
steps:
  test:
    plugins:
      - ./.buildkite/plugins/mise-cache:
          dir: apps/app
          name: mise_app
`)

	// Unmatched glob is a warning by default -> exits 0 and prints summary.
	stdout, stderr, err := runGonk(t, dir, nil, "validate")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
	require.Contains(t, stdout, "[WARN ] unmatched_glob")
	require.Contains(t, stdout, "gonk validate: OK (0 errors, 1 warning)")

	// --strict fails on warnings and keeps stdout pure JSON under --json.
	jsonOut, stderr, err := runGonk(t, dir, nil, "validate", "--strict", "--json")
	require.Error(t, err)
	require.Contains(t, stderr, "validation failed")
	var strictRes validate.Result
	require.NoError(t, json.Unmarshal([]byte(jsonOut), &strictRes))
	require.False(t, strictRes.OK)
	require.Equal(t, 0, strictRes.Errors)
	require.Equal(t, 1, strictRes.Warnings)

	// GONK_STRICT=true also enforces strict mode.
	_, _, err = runGonk(t, dir, map[string]string{"GONK_STRICT": "true"}, "validate")
	require.Error(t, err)

	// Missing Buildkite cache reference fails even without --strict.
	gitfixture.WriteFile(t, dir, "apps/app/gonk.yaml", `
steps:
  test:
    plugins:
      - ./.buildkite/plugins/mise-cache:
          dir: apps/app
          name: mise_missing
`)
	errOut, _, err := runGonk(t, dir, nil, "validate")
	require.Error(t, err)
	require.Contains(t, errOut, "[ERROR] unknown_cache")
	require.Contains(t, errOut, "gonk validate: FAILED (1 error, 0 warnings)")
}

func TestCLIRunMiseIsolationFlagAndEnv(t *testing.T) {
	dir := t.TempDir()
	canonicalDir, err := filepath.EvalSymlinks(dir)
	require.NoError(t, err)

	gitfixture.WriteFile(t, dir, "mise.toml", "[tools]\ngo = \"1.27.5\"\n")
	gitfixture.WriteFile(t, dir, "apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "apps/svc/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "apps/svc/mise.toml", "[tools]\ngo = \"1.27.4\"\n")
	gitfixture.WriteFile(t, dir, "apps/svc/gonk.yaml", `
steps:
  lint:
    command: "printf 'ceiling=%s locked=%s marker=%s\n' \"$MISE_CEILING_PATHS\" \"$MISE_LOCKED\" \"$FROM_MISE\""
  test:
    disable: true
  build:
    disable: true
`)

	stubDir := t.TempDir()
	miseStub := filepath.Join(stubDir, "mise")
	require.NoError(t, os.WriteFile(miseStub, []byte(`#!/bin/sh
set -eu
shift 2
case "$1" in
  ls) printf '{}\n' ;;
  env) printf '{"PATH":"%s","FROM_MISE":"isolated"}\n' "$PATH" ;;
  *) exit 1 ;;
esac
`), 0o755))

	pathEnv := stubDir + string(os.PathListSeparator) + "/usr/bin:/bin"

	// --mise enables scoped ceiling isolation.
	stdout, stderr, err := runGonk(t, dir, map[string]string{"PATH": pathEnv}, "run", "--all", "--mise", "--verbose")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
	require.Contains(t, stdout, "[svc-lint] ceiling="+canonicalDir+" locked=1 marker=isolated\n")

	// GONK_MISE=true also enables isolation.
	stdout, stderr, err = runGonk(t, dir, map[string]string{"PATH": pathEnv, "GONK_MISE": "true"}, "run", "--all", "--verbose")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
	require.Contains(t, stdout, "[svc-lint] ceiling="+canonicalDir+" locked=1 marker=isolated\n")

	// Invalid GONK_MISE fails fast.
	_, stderr, err = runGonk(t, dir, map[string]string{"GONK_MISE": "maybe"}, "run", "--all")
	require.Error(t, err)
	require.Contains(t, stderr, "GONK_MISE")
}

func TestCLIEmitValidateFlagAndEnv(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, ".buildkite/plugins/mise-cache/plugin.yml", "name: mise-cache\n")
	gitfixture.WriteFile(t, dir, ".buildkite/cache.yml", "caches:\n  - name: mise_app\n")
	gitfixture.WriteFile(t, dir, "apps/app/go.mod", "module example.com/app\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "apps/app/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "apps/app/gonk.yaml", `
add_inputs:
  - "typo-dir/**"
steps:
  test:
    plugins:
      - ./.buildkite/plugins/mise-cache:
          dir: apps/app
          name: mise_app
`)

	tmpOut := t.TempDir()
	annPath := filepath.Join(tmpOut, "annotation.md")
	pipePath := filepath.Join(tmpOut, "pipeline.yml")

	// 1. --validate (non-strict) emits pure YAML, logs warning to stderr, and includes warning in annotation.
	yamlOut, stderr, err := runGonk(t, dir, nil, "emit", "--all", "--validate", "--annotation-out", annPath)
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, stderr, "[WARN ] unmatched_glob")
	require.NotContains(t, yamlOut, "unmatched_glob")
	parsed, err := pipeline.Parse(strings.NewReader(yamlOut))
	require.NoError(t, err)
	require.NotEmpty(t, parsed.Steps)

	annBytes, err := os.ReadFile(annPath)
	require.NoError(t, err)
	require.Contains(t, string(annBytes), "### Warnings")
	require.Contains(t, string(annBytes), "unmatched_glob")

	// 2. --validate=strict fails on warning before emitting YAML or writing output files.
	strictOut, strictErr, err := runGonk(t, dir, nil, "emit", "--all", "--validate=strict", "--pipeline-out", pipePath)
	require.Error(t, err)
	require.Empty(t, strictOut)
	require.Contains(t, strictErr, "[WARN ] unmatched_glob")
	require.Contains(t, strictErr, "validation failed")
	_, statErr := os.Stat(pipePath)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	// 3. GONK_VALIDATE=strict fails on warning, and --validate=false overrides it.
	envOut, _, err := runGonk(t, dir, map[string]string{"GONK_VALIDATE": "strict"}, "emit", "--all")
	require.Error(t, err)
	require.Empty(t, envOut)

	overrideOut, overrideErr, err := runGonk(t, dir, map[string]string{"GONK_VALIDATE": "strict"}, "emit", "--all", "--validate=false")
	require.NoError(t, err, "stderr=%s", overrideErr)
	require.NotContains(t, overrideErr, "unmatched_glob")
	_, err = pipeline.Parse(strings.NewReader(overrideOut))
	require.NoError(t, err)

	// 4. Hard error (unknown_cache) fails even under non-strict --validate=true with empty stdout.
	gitfixture.WriteFile(t, dir, "apps/app/gonk.yaml", `
steps:
  test:
    plugins:
      - ./.buildkite/plugins/mise-cache:
          dir: apps/app
          name: mise_missing
`)
	errOut, errStderr, err := runGonk(t, dir, nil, "emit", "--all", "--validate=true")
	require.Error(t, err)
	require.Empty(t, errOut)
	require.Contains(t, errStderr, "[ERROR] unknown_cache")

	// 5. Clean manifest passes --validate=strict with no validation noise on stderr.
	gitfixture.WriteFile(t, dir, "apps/app/gonk.yaml", `
steps:
  test:
    plugins:
      - ./.buildkite/plugins/mise-cache:
          dir: apps/app
          name: mise_app
`)
	cleanOut, cleanErr, err := runGonk(t, dir, nil, "emit", "--all", "--validate=strict", "--no-banner")
	require.NoError(t, err, "stderr=%s", cleanErr)
	require.Empty(t, cleanErr)
	_, err = pipeline.Parse(strings.NewReader(cleanOut))
	require.NoError(t, err)

	// 6. Invalid GONK_VALIDATE fails fast.
	_, badEnvErr, err := runGonk(t, dir, map[string]string{"GONK_VALIDATE": "maybe"}, "emit", "--all")
	require.Error(t, err)
	require.Contains(t, badEnvErr, "GONK_VALIDATE")

	// 7. Space-separated --validate strict or --shadow default-branch is rejected instead of silently dropping flags.
	spaceOut, spaceErr, err := runGonk(t, dir, nil, "emit", "--all", "--validate", "strict", "--annotation-out", annPath)
	require.Error(t, err)
	require.Empty(t, spaceOut)
	require.Contains(t, spaceErr, "unexpected positional arguments")
	require.Contains(t, spaceErr, "--flag=value")

	_, shadowSpaceErr, err := runGonk(t, dir, nil, "plan", "--shadow", "default-branch")
	require.Error(t, err)
	require.Contains(t, shadowSpaceErr, "unexpected positional arguments")
}

func TestCLIOmittedRustWorkspaceCratesInExplainAndAnnotation(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "Cargo.toml", "[workspace]\nmembers = [\"a\"]\nexclude = [\"b\"]\n")
	gitfixture.WriteFile(t, dir, "a/Cargo.toml", "[package]\nname = \"crate-a\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "a/src/lib.rs", "pub fn a() {}\n")
	gitfixture.WriteFile(t, dir, "b/Cargo.toml", "[package]\nname = \"crate-b\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "b/src/lib.rs", "pub fn b() {}\n")

	explainOut, stderr, err := runGonk(t, dir, nil, "plan", "--explain", "--all")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, explainOut, "Omitted apps:")
	require.Contains(t, explainOut, "crate-b (kind=rust, dir=b): excluded by Cargo workspace Cargo.toml")

	annOut, stderr, err := runGonk(t, dir, nil, "emit", "--all", "--annotation-only")
	require.NoError(t, err, "stderr=%s", stderr)
	require.Contains(t, annOut, "### Omitted apps")
	require.Contains(t, annOut, "| `crate-b` | `rust` | `b` | excluded by Cargo workspace Cargo.toml |")
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestCLIRunExpandsMatrixAndValidateRejectsUnknownToken(t *testing.T) {
	r := gitfixture.NewEmpty(t)
	r.WriteFile("apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	r.WriteFile("apps/svc/main.go", "package main\nfunc main() {}\n")
	r.WriteFile("apps/svc/gonk.yaml", `
steps:
  lint:
    disable: true
  test:
    command: "echo value-{{matrix}}"
    matrix: [linux, darwin]
  build:
    disable: true
`)
	r.Commit("initial")

	stdout, stderr, err := runGonk(t, r.SeedDir, nil, "run", "--all", "--only", "svc-test", "--verbose")
	require.NoError(t, err, "stdout=%s stderr=%s", stdout, stderr)
	require.Contains(t, stdout, "[svc-test[linux]] value-linux\n")
	require.Contains(t, stdout, "[svc-test[darwin]] value-darwin\n")
	require.NotContains(t, stdout+stderr, "{{matrix}}")

	r.WriteFile("apps/svc/gonk.yaml", `
steps:
  test:
    command: "echo {{matrix.os}}"
    matrix: [linux]
`)
	stdout, stderr, err = runGonk(t, r.SeedDir, nil, "validate")
	require.Error(t, err, "stderr=%s", stderr)
	require.Contains(t, stdout, "[ERROR] invalid_matrix")
}
