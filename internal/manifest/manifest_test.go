package manifest_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/discover"
	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/gitfixture"
	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/manifest"
)

func TestApplyOverridesAndCustomSteps(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "go.mod", "module example.com/svc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "gonk.yaml", `
global_inputs:
  - "scripts/ci/**"
add_inputs:
  - "api/**"
steps:
  lint:
    command: "golangci-lint run --timeout=5m ./..."
    env:
      CGO_ENABLED: "0"
  test:
    agents:
      queue: "linux-arm64"
    artifact_paths:
      - "coverage.out"
  build:
    depends_on:
      - lint
      - test
    disable: false
  e2e:
    command: "go test -tags=e2e ./..."
    depends_on:
      - build
    add_inputs:
      - "fixtures/**"
`)

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.NoError(t, manifest.Apply(context.Background(), dir, g, nil))

	require.Contains(t, g.GlobalInputs, "gonk.yaml")
	require.Contains(t, g.GlobalInputs, "scripts/ci/**")
	require.Equal(t, "discovered+manifest", g.Apps[0].Source)

	byKey := map[string]*graph.Step{}
	for _, s := range g.Steps {
		byKey[s.Key] = s
	}

	require.Equal(t, "golangci-lint run --timeout=5m ./...", byKey["svc-lint"].Command)
	require.Equal(t, "0", byKey["svc-lint"].Env["CGO_ENABLED"])
	require.Contains(t, byKey["svc-lint"].Inputs.Include, "api/**")

	require.NotNil(t, byKey["svc-test"].CI)
	require.Equal(t, "linux-arm64", byKey["svc-test"].CI.Agents["queue"])
	require.Equal(t, []string{"coverage.out"}, byKey["svc-test"].CI.ArtifactPaths)

	// Short sibling names in depends_on resolved to full keys.
	require.Equal(t, []string{"svc-lint", "svc-test"}, byKey["svc-build"].DependsOn)

	// Custom step added with resolved depends_on and inputs.
	require.Contains(t, byKey, "svc-e2e")
	require.Equal(t, "custom", byKey["svc-e2e"].Source)
	require.Equal(t, []string{"svc-build"}, byKey["svc-e2e"].DependsOn)
	require.Contains(t, byKey["svc-e2e"].Inputs.Include, "fixtures/**")

	// Changing api/schema.yaml triggers all steps watching api/**.
	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"api/schema.yaml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, plan.SelectedSteps, 4)
}

func TestApplyCustomStepCombinesInputsAndAddInputs(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "specs/gonk.yaml", `
name: specs
add_inputs:
  - "api/**"
steps:
  model:
    command: ./check.sh
    inputs:
      - "specs/model/**"
    add_inputs:
      - "specs/check.sh"
`)

	g := &graph.Graph{}
	require.NoError(t, manifest.Apply(context.Background(), dir, g, nil))
	require.Len(t, g.Steps, 1)

	// Explicit step inputs still replace app-level add_inputs.
	require.Equal(t, []string{"specs/model/**", "specs/check.sh", "specs/gonk.yaml"}, g.Steps[0].Inputs.Include)
}

func TestApplyDisableAndStrictValidation(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "go.mod", "module example.com/svc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "gonk.yaml", `
steps:
  build:
    disable: true
`)

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.NoError(t, manifest.Apply(context.Background(), dir, g, nil))

	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:   gitdiff.ModeCI,
		Status: gitdiff.StatusFullRun,
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, plan.SelectedSteps, 2)
	require.Len(t, plan.OmittedSteps, 1)
	require.Equal(t, "svc-build", plan.OmittedSteps[0].Key)

	// Unknown field fails strictly.
	badDir := t.TempDir()
	gitfixture.WriteFile(t, badDir, "gonk.yaml", "unknown_field: true\n")
	err = manifest.Apply(context.Background(), badDir, &graph.Graph{}, nil)
	require.Error(t, err)

	// global_inputs in nested app manifest fails.
	nestedDir := t.TempDir()
	gitfixture.WriteFile(t, nestedDir, "apps/a/gonk.yaml", "global_inputs:\n  - foo/**\n")
	err = manifest.Apply(context.Background(), nestedDir, &graph.Graph{}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "global_inputs")

	// Custom step without command fails.
	noCmdDir := t.TempDir()
	gitfixture.WriteFile(t, noCmdDir, "gonk.yaml", "steps:\n  custom:\n    label: missing cmd\n")
	err = manifest.Apply(context.Background(), noCmdDir, &graph.Graph{}, nil)
	require.Error(t, err)
	require.Contains(t, err.Error(), "must define command")
}

func TestApplyMatrixAndSecretsForms(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "go.mod", "module example.com/svc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "gonk.yaml", `
steps:
  test:
    matrix:
      setup:
        go_version: ["1.26", "1.27"]
        arch: ["amd64", "arm64"]
      adjustments:
        - with:
            go_version: "1.26"
            arch: "arm64"
          skip: true
    secrets:
      - API_TOKEN
      - key: deploy_key
        environment_variable: DEPLOY_KEY
  build:
    matrix:
      - linux
      - darwin
    secrets:
      SIGNING_TOKEN: release_signing_token
      ARTIFACT_TOKEN: artifact_upload_token
`)

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.NoError(t, manifest.Apply(context.Background(), dir, g, nil))

	byKey := map[string]*graph.Step{}
	for _, s := range g.Steps {
		byKey[s.Key] = s
	}

	require.NotNil(t, byKey["svc-test"].CI)
	require.NotNil(t, byKey["svc-test"].CI.Matrix)
	require.Equal(t, []graph.Secret{
		{Key: "API_TOKEN"},
		{Key: "deploy_key", EnvironmentVariable: "DEPLOY_KEY"},
	}, byKey["svc-test"].CI.Secrets)

	require.NotNil(t, byKey["svc-build"].CI)
	require.Equal(t, []any{"linux", "darwin"}, byKey["svc-build"].CI.Matrix)
	// Mapping secrets are sorted deterministically by environment_variable.
	require.Equal(t, []graph.Secret{
		{Key: "artifact_upload_token", EnvironmentVariable: "ARTIFACT_TOKEN"},
		{Key: "release_signing_token", EnvironmentVariable: "SIGNING_TOKEN"},
	}, byKey["svc-build"].CI.Secrets)
}

func TestApplyNegatedGlobalInputsOverrideDiscoveredBuildkite(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, ".buildkite/pipeline.yml", "steps: []\n")
	gitfixture.WriteFile(t, dir, ".buildkite/deploy/mise.toml", "[tools]\n")
	gitfixture.WriteFile(t, dir, ".buildkite/release/mise.toml", "[tools]\n")
	gitfixture.WriteFile(t, dir, "go.mod", "module example.com/svc\n\ngo 1.27\n")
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

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.NoError(t, manifest.Apply(context.Background(), dir, g, nil))

	// Release tool bump does not trigger the CI graph.
	releasePlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".buildkite/release/mise.toml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.True(t, releasePlan.NoOp)

	// Deploy tool bump triggers only the dedicated deploy-check step.
	deployPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".buildkite/deploy/mise.toml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, deployPlan.SelectedSteps, 1)
	require.Equal(t, "svc-deploy-check", deployPlan.SelectedSteps[0].Key)

	// Core Buildkite pipeline change still triggers all steps.
	ciPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".buildkite/pipeline.yml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, ciPlan.SelectedSteps, 4)
}
