package mcp_test

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/gitfixture"
	"github.com/wolfeidau/gonk/internal/graph"
	gonkmcp "github.com/wolfeidau/gonk/internal/mcp"
	"github.com/wolfeidau/gonk/internal/validate"
)

func isolateGitEnv(t *testing.T) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	t.Setenv("GIT_CONFIG_GLOBAL", "/dev/null")
	t.Setenv("GIT_CONFIG_SYSTEM", "/dev/null")
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	t.Setenv("BUILDKITE", "")
	t.Setenv("BUILDKITE_BRANCH", "")
	t.Setenv("BUILDKITE_TAG", "")
	t.Setenv("BUILDKITE_PULL_REQUEST", "")
	t.Setenv("BUILDKITE_PULL_REQUEST_BASE_BRANCH", "")
	t.Setenv("BUILDKITE_PIPELINE_DEFAULT_BRANCH", "")
}

func setupTestRepo(t *testing.T) string {
	t.Helper()
	isolateGitEnv(t)

	r := gitfixture.NewEmpty(t)
	r.WriteFile("gonk.yaml", `
global_excludes:
  - "**/*.md"
`)
	r.WriteFile("apps/alpha/go.mod", "module example.com/alpha\n\ngo 1.27\n")
	r.WriteFile("apps/alpha/main.go", "package main\nfunc main() {}\n")
	r.WriteFile("apps/alpha/gonk.yaml", `
add_inputs:
  - "api/**"
steps:
  lint:
    command: "echo alpha-lint"
  test:
    command: "echo alpha-test"
    depends_on:
      - lint
  build:
    disable: true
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
	r.WriteFile("api/contract.yaml", "openapi: 3.1.0\n")
	r.WriteFile("docs/README.md", "# Docs\n")
	r.Commit("initial")
	r.Push("main")

	r.Branch("feat/alpha")
	r.WriteFile("apps/alpha/main.go", "package main\n// changed\nfunc main() {}\n")
	r.Commit("change alpha")
	r.Push("feat/alpha")

	return r.CloneFull("work", "feat/alpha")
}

func connectClient(t *testing.T, dir string) *sdkmcp.ClientSession {
	t.Helper()
	ctx := context.Background()

	server := gonkmcp.NewServer(gonkmcp.Options{
		Dir:     dir,
		Version: "test",
	})
	client := sdkmcp.NewClient(&sdkmcp.Implementation{
		Name:    "test-client",
		Version: "1.0.0",
	}, nil)

	serverTransport, clientTransport := sdkmcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = serverSession.Close() })

	clientSession, err := client.Connect(ctx, clientTransport, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = clientSession.Close() })

	return clientSession
}

func decodeStructured[T any](t *testing.T, res *sdkmcp.CallToolResult) T {
	t.Helper()
	require.False(t, res.IsError, "unexpected tool error: %+v", res.Content)
	raw, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	var out T
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func TestListToolsAreReadOnly(t *testing.T) {
	dir := setupTestRepo(t)
	session := connectClient(t, dir)

	res, err := session.ListTools(context.Background(), nil)
	require.NoError(t, err)

	byName := make(map[string]*sdkmcp.Tool, len(res.Tools))
	for _, tool := range res.Tools {
		byName[tool.Name] = tool
	}
	require.Len(t, byName, 4)

	for _, name := range []string{"gonk_graph", "gonk_plan", "gonk_simulate", "gonk_validate"} {
		tool, ok := byName[name]
		require.True(t, ok, "missing tool %s", name)
		require.NotNil(t, tool.Annotations)
		require.True(t, tool.Annotations.ReadOnlyHint, "%s must be read-only", name)
		require.NotNil(t, tool.Annotations.DestructiveHint)
		require.False(t, *tool.Annotations.DestructiveHint)
		require.True(t, tool.Annotations.IdempotentHint)
		require.NotNil(t, tool.Annotations.OpenWorldHint)
		require.False(t, *tool.Annotations.OpenWorldHint)
	}
}

func TestGonkGraphTool(t *testing.T) {
	dir := setupTestRepo(t)
	session := connectClient(t, dir)
	ctx := context.Background()

	res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "gonk_graph",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	out := decodeStructured[gonkmcp.GraphOutput](t, res)
	require.Len(t, out.Apps, 2)
	require.Equal(t, []string{"**/*.md"}, out.GlobalExcludes)

	var sawDisabled bool
	for _, s := range out.Steps {
		if s.Key == "alpha-build" {
			sawDisabled = s.Disabled
		}
	}
	require.True(t, sawDisabled, "disabled step should be included by default")

	res, err = session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_graph",
		Arguments: map[string]any{
			"app":              "alpha",
			"include_disabled": false,
		},
	})
	require.NoError(t, err)
	filtered := decodeStructured[gonkmcp.GraphOutput](t, res)
	require.Len(t, filtered.Apps, 1)
	require.Equal(t, "alpha", filtered.Apps[0].Name)
	require.Len(t, filtered.Steps, 2)
	for _, s := range filtered.Steps {
		require.Equal(t, "alpha", s.App)
		require.False(t, s.Disabled)
		require.Contains(t, s.EffectiveInputs.Include, "api/**")
	}

	errRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_graph",
		Arguments: map[string]any{
			"app": "nonexistent",
		},
	})
	require.NoError(t, err)
	require.True(t, errRes.IsError)
}

func TestGonkPlanTool(t *testing.T) {
	dir := setupTestRepo(t)
	session := connectClient(t, dir)
	ctx := context.Background()

	// Add an uncommitted edit in beta to verify local vs ci mode distinction.
	require.NoError(t, os.WriteFile(filepath.Join(dir, "apps/beta/main.go"), []byte("package main\n// dirty\nfunc main() {}\n"), 0o600))

	localRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name:      "gonk_plan",
		Arguments: map[string]any{},
	})
	require.NoError(t, err)
	localPlan := decodeStructured[graph.Plan](t, localRes)
	require.Equal(t, gitdiff.ModeLocal, localPlan.Diff.Mode)
	require.Contains(t, localPlan.Diff.ChangedPaths, "apps/alpha/main.go")
	require.Contains(t, localPlan.Diff.ChangedPaths, "apps/beta/main.go")

	ciRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_plan",
		Arguments: map[string]any{
			"mode": "ci",
		},
	})
	require.NoError(t, err)
	ciPlan := decodeStructured[graph.Plan](t, ciRes)
	require.Equal(t, gitdiff.ModeCI, ciPlan.Diff.Mode)
	require.Equal(t, []string{"apps/alpha/main.go"}, ciPlan.Diff.ChangedPaths)
	require.Len(t, ciPlan.SelectedSteps, 2)

	badModeRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_plan",
		Arguments: map[string]any{
			"mode": "bogus",
		},
	})
	require.NoError(t, err)
	require.True(t, badModeRes.IsError)
}

func TestGonkSimulateTool(t *testing.T) {
	dir := setupTestRepo(t)
	session := connectClient(t, dir)
	ctx := context.Background()

	// Cross-cutting api/** input triggers alpha without modifying files.
	res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_simulate",
		Arguments: map[string]any{
			"changed_paths": []string{"./api/contract.yaml"},
		},
	})
	require.NoError(t, err)
	plan := decodeStructured[graph.Plan](t, res)
	require.Equal(t, gitdiff.ModeSimulated, plan.Diff.Mode)
	require.Equal(t, []string{"api/contract.yaml"}, plan.Diff.ChangedPaths)
	require.False(t, plan.NoOp)
	require.Len(t, plan.SelectedSteps, 2)
	require.Equal(t, "alpha-lint", plan.SelectedSteps[0].Key)
	require.Equal(t, "alpha-test", plan.SelectedSteps[1].Key)

	// Globally excluded markdown yields noop with non-nil empty selected_steps.
	noopRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_simulate",
		Arguments: map[string]any{
			"changed_paths": []string{"docs/README.md"},
		},
	})
	require.NoError(t, err)
	noopPlan := decodeStructured[graph.Plan](t, noopRes)
	require.True(t, noopPlan.NoOp)
	require.Empty(t, noopPlan.SelectedSteps)

	// Empty changed_paths fails open as a tool error rather than a confident no-op.
	emptyRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_simulate",
		Arguments: map[string]any{
			"changed_paths": []string{},
		},
	})
	require.NoError(t, err)
	require.True(t, emptyRes.IsError)

	// Path escaping repo root returns a tool error.
	badRes, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_simulate",
		Arguments: map[string]any{
			"changed_paths": []string{"../outside.go"},
		},
	})
	require.NoError(t, err)
	require.True(t, badRes.IsError)
}

func TestGonkGraphRefreshesAfterManifestEdit(t *testing.T) {
	dir := setupTestRepo(t)
	session := connectClient(t, dir)
	ctx := context.Background()

	require.NoError(t, os.WriteFile(filepath.Join(dir, "apps/beta/gonk.yaml"), []byte(`
steps:
  lint:
    command: "echo beta-lint"
  test:
    command: "echo beta-test"
  build:
    command: "echo beta-build"
  smoke:
    command: "echo beta-smoke"
`), 0o600))

	res, err := session.CallTool(ctx, &sdkmcp.CallToolParams{
		Name: "gonk_graph",
		Arguments: map[string]any{
			"app": "beta",
		},
	})
	require.NoError(t, err)
	out := decodeStructured[gonkmcp.GraphOutput](t, res)
	var keys []string
	for _, s := range out.Steps {
		keys = append(keys, s.Key)
	}
	require.Contains(t, keys, "beta-smoke")
}

func TestGonkGraphKeepsStepAndGlobalInputsSeparate(t *testing.T) {
	isolateGitEnv(t)
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, ".buildkite/pipeline.yml", "steps: []\n")
	gitfixture.WriteFile(t, dir, ".buildkite/deploy/mise.toml", "[tools]\n")
	gitfixture.WriteFile(t, dir, "apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "apps/svc/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "gonk.yaml", `
global_inputs:
  - "!.buildkite/deploy/**"
`)
	gitfixture.WriteFile(t, dir, "apps/svc/gonk.yaml", `
steps:
  deploy:
    command: "echo deploy"
    inputs:
      - ".buildkite/deploy/**"
`)

	session := connectClient(t, dir)
	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "gonk_graph",
		Arguments: map[string]any{"app": "svc"},
	})
	require.NoError(t, err)
	out := decodeStructured[gonkmcp.GraphOutput](t, res)

	var deployStep *gonkmcp.GraphStep
	for i := range out.Steps {
		if out.Steps[i].Key == "svc-deploy" {
			deployStep = &out.Steps[i]
			break
		}
	}
	require.NotNil(t, deployStep)
	require.Equal(t, []string{".buildkite/deploy/**", "apps/svc/gonk.yaml"}, deployStep.EffectiveInputs.Include)
	require.Equal(t, []string{".buildkite/**", "gonk.yaml", "!.buildkite/deploy/**"}, deployStep.EffectiveInputs.GlobalInclude)
}

func TestGonkValidateTool(t *testing.T) {
	isolateGitEnv(t)
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, ".buildkite/plugins/mise-cache/plugin.yml", "name: mise-cache\n")
	gitfixture.WriteFile(t, dir, ".buildkite/cache.yml", "caches:\n  - name: mise\n")
	gitfixture.WriteFile(t, dir, "apps/svc/go.mod", "module example.com/svc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "apps/svc/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "apps/svc/gonk.yaml", `
add_inputs:
  - "missing-dir/**"
steps:
  test:
    plugins:
      - ./.buildkite/plugins/mise-cache:
          dir: apps/svc
          name: mise_missing
`)

	session := connectClient(t, dir)
	res, err := session.CallTool(context.Background(), &sdkmcp.CallToolParams{
		Name:      "gonk_validate",
		Arguments: map[string]any{"strict": true},
	})
	require.NoError(t, err)
	out := decodeStructured[validate.Result](t, res)
	require.False(t, out.OK)
	require.Equal(t, 1, out.Errors)
	require.Equal(t, 1, out.Warnings)
}
