package discover_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/discover"
	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/gitfixture"
	"github.com/wolfeidau/gonk/internal/graph"
)

func TestDiscoverGoModuleWithGoreleaserAndGolangCI(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "go.mod", "module github.com/example/mytool\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, ".goreleaser.yaml", "version: 2\n")
	gitfixture.WriteFile(t, dir, ".golangci.yml", "version: \"2\"\n")
	gitfixture.WriteFile(t, dir, ".buildkite/pipeline.yml", "steps: []\n")
	gitfixture.WriteFile(t, dir, "mise.toml", "[tools]\ngo = \"1.27.4\"\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)

	require.Equal(t, []string{".buildkite/**", "mise.toml", "mise.lock"}, g.GlobalInputs)
	require.Len(t, g.Apps, 1)
	require.Equal(t, "mytool", g.Apps[0].Name)
	require.Equal(t, ".", g.Apps[0].Dir)
	require.Equal(t, "go", g.Apps[0].Kind)

	require.Len(t, g.Steps, 3)
	byKey := map[string]*graph.Step{}
	for _, s := range g.Steps {
		byKey[s.Key] = s
	}

	require.Equal(t, "golangci-lint run ./...", byKey["mytool-lint"].Command)
	require.Contains(t, byKey["mytool-lint"].Inputs.Include, ".golangci.{yml,yaml}")

	require.Equal(t, "go test -race -count=1 ./...", byKey["mytool-test"].Command)

	require.Equal(t, "goreleaser release --snapshot --clean", byKey["mytool-build"].Command)
	require.Contains(t, byKey["mytool-build"].Inputs.Include, ".goreleaser.{yml,yaml}")

	// Verify editing .goreleaser.yaml triggers ONLY build, not lint/test.
	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".goreleaser.yaml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, plan.SelectedSteps, 1)
	require.Equal(t, "mytool-build", plan.SelectedSteps[0].Key)
}

func TestDiscoverGoModuleFallbackWithoutOptionalTools(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "go.mod", "module example.com/plain\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "main.go", "package main\nfunc main() {}\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.Len(t, g.Steps, 3)
	require.Equal(t, "go vet ./...", g.Steps[0].Command)
	require.Equal(t, "go test -race -count=1 ./...", g.Steps[1].Command)
	require.Equal(t, "go build ./...", g.Steps[2].Command)
}

func TestDiscoverNestedGoModulesIsolateInputs(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "go.mod", "module example.com/rootapp\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "examples/go-app/go.mod", "module example.com/go-app\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "examples/go-app/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "examples/go-app/.goreleaser.yaml", "version: 2\n")
	gitfixture.WriteFile(t, dir, "examples/go-app/mise.toml", "[tools]\ngo = \"1.27.4\"\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.Len(t, g.Apps, 2)

	// Editing examples/go-app/mise.lock invalidates go-app steps without triggering rootapp.
	lockPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"examples/go-app/mise.lock"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, lockPlan.SelectedSteps, 3)
	for _, s := range lockPlan.SelectedSteps {
		require.Equal(t, "go-app", s.App)
	}

	// Editing examples/go-app/main.go must ONLY select go-app steps, not rootapp steps.
	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"examples/go-app/main.go"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, plan.SelectedSteps, 3)
	for _, s := range plan.SelectedSteps {
		require.Equal(t, "go-app", s.App)
	}
	require.Equal(t, "goreleaser release --snapshot --clean", plan.SelectedSteps[2].Command)
}
