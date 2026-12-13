package emit_test

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/buildkite/go-pipeline"
	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/emit"
	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/graph"
)

func TestEmitYAMLAndRoundTripParse(t *testing.T) {
	g := &graph.Graph{
		Groups: []*graph.Group{
			{Key: "app-a", Label: "App A"},
			{Key: "app-b", Label: "App B"},
		},
		Steps: []*graph.Step{
			{
				Key:     "app-a-lint",
				Label:   "app-a: lint",
				App:     "app-a",
				Group:   "app-a",
				Dir:     "examples/app-a",
				Command: "golangci-lint run ./...",
				Inputs:  graph.Inputs{Include: []string{"examples/app-a/**"}},
			},
			{
				Key:       "app-b-test",
				Label:     "app-b: test",
				App:       "app-b",
				Group:     "app-b",
				Dir:       "examples/app-b",
				Command:   "go test ./...",
				DependsOn: []string{"app-a-lint"},
				Env:       map[string]string{"CGO_ENABLED": "0"},
				Inputs:    graph.Inputs{Include: []string{"examples/app-b/**"}},
				CI: &graph.CIMetadata{
					Agents:        map[string]any{"queue": "default"},
					ArtifactPaths: []string{"coverage.out"},
					Secrets:       []graph.Secret{{Key: "API_TOKEN"}},
					Plugins: []map[string]any{
						{"docker#v5.12.0": map[string]any{"image": "golang:1.27"}},
					},
					Concurrency:      1,
					ConcurrencyGroup: "app-b/test",
				},
			},
		},
	}

	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		BaseRef:      "origin/main",
		BaseSHA:      "1111111111111111",
		MergeBaseSHA: "1111111111111111",
		HeadSHA:      "2222222222222222",
		ChangedPaths: []string{"examples/app-b/main.go"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)

	yamlBytes, err := emit.Marshal(plan, emit.FormatYAML)
	require.NoError(t, err)
	yamlStr := string(yamlBytes)

	// Empty group app-a omitted, dangling depends_on pruned, subdir cd injected.
	require.NotContains(t, yamlStr, "app-a-lint")
	require.NotContains(t, yamlStr, "depends_on")
	require.Contains(t, yamlStr, "cd examples/app-b && go test ./...")
	require.Contains(t, yamlStr, "github.com/buildkite-plugins/docker-buildkite-plugin#v5.12.0")
	require.Contains(t, yamlStr, "API_TOKEN")

	// Emitted YAML must parse cleanly with github.com/buildkite/go-pipeline.
	parsed, err := pipeline.Parse(bytes.NewReader(yamlBytes))
	require.NoError(t, err)
	require.Len(t, parsed.Steps, 1)
	grp, ok := parsed.Steps[0].(*pipeline.GroupStep)
	require.True(t, ok)
	require.Equal(t, "app-b", grp.Key)
	require.Len(t, grp.Steps, 1)

	// JSON format also valid.
	jsonBytes, err := emit.Marshal(plan, emit.FormatJSON)
	require.NoError(t, err)
	var raw map[string]any
	require.NoError(t, json.Unmarshal(jsonBytes, &raw))
	require.Contains(t, raw, "steps")
}

func TestEmitNoOpFallbackStep(t *testing.T) {
	g := &graph.Graph{
		Steps: []*graph.Step{
			{
				Key:     "app-a-test",
				Command: "go test ./...",
				Inputs:  graph.Inputs{Include: []string{"app-a/**"}},
			},
		},
	}

	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		BaseRef:      "origin/main",
		ChangedPaths: []string{"docs/README.md"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.True(t, plan.NoOp)

	yamlBytes, err := emit.Marshal(plan, emit.FormatYAML)
	require.NoError(t, err)
	parsed, err := pipeline.Parse(bytes.NewReader(yamlBytes))
	require.NoError(t, err)
	require.Len(t, parsed.Steps, 1)

	cs, ok := parsed.Steps[0].(*pipeline.CommandStep)
	require.True(t, ok)
	require.Equal(t, graph.NoOpStepKey, cs.Key)
}

func TestRenderAnnotationCollapsibleDetailsAndShadow(t *testing.T) {
	g := &graph.Graph{
		Steps: []*graph.Step{
			{
				Key:     "app-a-test",
				App:     "app-a",
				Command: "go test ./app-a/...",
				Inputs:  graph.Inputs{Include: []string{"app-a/**"}},
			},
			{
				Key:     "app-b-test",
				App:     "app-b",
				Command: "go test ./app-b/...",
				Inputs:  graph.Inputs{Include: []string{"app-b/**"}},
			},
		},
	}

	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		BaseRef:      "origin/main",
		BaseSHA:      "aaaaaaaaaaaa",
		MergeBaseSHA: "aaaaaaaaaaaa",
		HeadSHA:      "bbbbbbbbbbbb",
		ChangedPaths: []string{"app-a/main.go"},
	}, graph.ResolveOptions{Shadow: true})
	require.NoError(t, err)

	md := emit.RenderAnnotation(plan)
	require.Contains(t, md, "<details>")
	require.Contains(t, md, "<summary>gonk: 2 selected (shadow would select 1, omit 1; mode: shadow, base: origin/main)</summary>")
	require.Contains(t, md, "</details>")
	require.Contains(t, md, "### Changed files (1)")
	require.Contains(t, md, "`app-a/main.go`")
	require.Contains(t, md, "### Shadow comparison")
	require.Contains(t, md, "| `app-a-test` | run |")
	require.Contains(t, md, "| `app-b-test` | omit |")
}
