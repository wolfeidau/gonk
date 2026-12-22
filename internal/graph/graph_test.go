package graph_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/graph"
)

func sampleGraph() *graph.Graph {
	return &graph.Graph{
		GlobalInputs: []string{".buildkite/**", "gonk.yaml"},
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
				Command: "golangci-lint run ./...",
				Inputs: graph.Inputs{
					Include: []string{"app-a/**/*.go", "app-a/go.{mod,sum}"},
					Exclude: []string{"app-a/**/*.md"},
				},
			},
			{
				Key:       "app-a-test",
				Label:     "app-a: test",
				App:       "app-a",
				Group:     "app-a",
				Command:   "go test ./...",
				DependsOn: []string{"app-a-lint"},
				Inputs: graph.Inputs{
					Include: []string{"app-a/**/*.go", "app-a/go.{mod,sum}"},
					Exclude: []string{"app-a/**/*.md"},
				},
			},
			{
				Key:       "app-b-test",
				Label:     "app-b: test",
				App:       "app-b",
				Group:     "app-b",
				Command:   "go test ./...",
				DependsOn: []string{"app-a-test"},
				Inputs: graph.Inputs{
					Include: []string{"app-b/**/*.go", "app-b/go.{mod,sum}"},
				},
			},
		},
	}
}

func TestResolveGlobMatchingAndPruning(t *testing.T) {
	g := sampleGraph()
	diff := gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"app-b/main.go"},
	}

	plan, err := graph.Resolve(g, diff, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, graph.PlanModeNormal, plan.Mode)
	require.False(t, plan.NoOp)

	// Only app-b-test matches; app-a group is dropped; dangling depends_on [app-a-test] is pruned.
	require.Len(t, plan.SelectedSteps, 1)
	require.Equal(t, "app-b-test", plan.SelectedSteps[0].Key)
	require.Empty(t, plan.SelectedSteps[0].DependsOn)

	require.Len(t, plan.SelectedGroups, 1)
	require.Equal(t, "app-b", plan.SelectedGroups[0].Key)

	require.Len(t, plan.OmittedSteps, 2)

	// Ensure source graph was not mutated.
	require.Equal(t, []string{"app-a-test"}, g.Steps[2].DependsOn)
}

func TestResolveTransitiveDependencyPreservation(t *testing.T) {
	g := &graph.Graph{
		Steps: []*graph.Step{
			{
				Key:     "step-a",
				Command: "echo a",
				Inputs:  graph.Inputs{Include: []string{"a/**"}},
			},
			{
				Key:       "step-b",
				Command:   "echo b",
				DependsOn: []string{"step-a"},
				Inputs:    graph.Inputs{Include: []string{"b/**"}},
			},
			{
				Key:       "step-c",
				Command:   "echo c",
				DependsOn: []string{"step-b", "nonexistent"},
				Inputs:    graph.Inputs{Include: []string{"c/**"}},
			},
		},
	}

	// a and c match, middle step b is omitted -> c inherits dependency on a, nonexistent pruned.
	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"a/file.go", "c/file.go"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, plan.SelectedSteps, 2)
	require.Equal(t, "step-a", plan.SelectedSteps[0].Key)
	require.Equal(t, "step-c", plan.SelectedSteps[1].Key)
	require.Equal(t, []string{"step-a"}, plan.SelectedSteps[1].DependsOn)
}

func TestResolveGlobalInputAndExclude(t *testing.T) {
	g := sampleGraph()

	// Markdown under app-a is excluded -> zero steps match -> NoOp fallback!
	noopPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"app-a/README.md"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.True(t, noopPlan.NoOp)
	require.NotNil(t, noopPlan.NoOpStep)
	require.Equal(t, graph.NoOpStepKey, noopPlan.NoOpStep.Key)
	require.Empty(t, noopPlan.SelectedSteps)
	require.Empty(t, noopPlan.SelectedGroups)

	// Global input (.buildkite/pipeline.yml) invalidates all steps.
	globalPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".buildkite/pipeline.yml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.False(t, globalPlan.NoOp)
	require.Len(t, globalPlan.SelectedSteps, 3)
	require.Len(t, globalPlan.SelectedGroups, 2)
}

func TestResolveNegatedGlobalInputs(t *testing.T) {
	g := sampleGraph()
	g.GlobalInputs = []string{
		".buildkite/**",
		"gonk.yaml",
		"!.buildkite/deploy/**",
		"!.buildkite/release/**",
		".buildkite/deploy/shared.yml",
	}
	g.Steps = append(g.Steps, &graph.Step{
		Key:     "deploy-lint",
		Label:   "deploy: lint",
		App:     "deploy",
		Group:   "deploy",
		Command: "echo deploy-lint",
		Inputs:  graph.Inputs{Include: []string{".buildkite/deploy/**"}},
	})
	g.Groups = append(g.Groups, &graph.Group{Key: "deploy", Label: "Deploy"})

	// Non-negated .buildkite file still triggers all steps globally.
	ciPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".buildkite/pipeline.yml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, ciPlan.SelectedSteps, 4)

	// Negated .buildkite/release/** does not trigger global invalidation -> NoOp.
	releasePlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".buildkite/release/mise.toml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.True(t, releasePlan.NoOp)
	require.Empty(t, releasePlan.SelectedSteps)

	// Negated .buildkite/deploy/** skips global invalidation, while still matching a step watching it.
	deployPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".buildkite/deploy/mise.toml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.False(t, deployPlan.NoOp)
	require.Len(t, deployPlan.SelectedSteps, 1)
	require.Equal(t, "deploy-lint", deployPlan.SelectedSteps[0].Key)

	// Re-included path after negation triggers all steps globally again.
	reIncludePlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{".buildkite/deploy/shared.yml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, reIncludePlan.SelectedSteps, 4)
	require.Contains(t, reIncludePlan.Decisions[0].Reason, `.buildkite/deploy/shared.yml`)

	// EffectiveInputs keeps step includes separate from ordered global_inputs (including ! negations and re-includes).
	deployStep := g.Steps[len(g.Steps)-1]
	deployStep.Inputs.Include = append(deployStep.Inputs.Include, ".buildkite/deploy/shared.yml")
	eff := g.EffectiveInputs(deployStep)
	require.Equal(t, []string{".buildkite/deploy/**", ".buildkite/deploy/shared.yml"}, eff.Include)
	require.Equal(t, g.GlobalInputs, eff.GlobalInclude)
}

func TestResolveInvalidNegatedGlobalInputFailsOpen(t *testing.T) {
	for _, bad := range []string{"!", "![unclosed"} {
		t.Run(bad, func(t *testing.T) {
			g := sampleGraph()
			g.GlobalInputs = []string{".buildkite/**", bad}

			plan, err := graph.Resolve(g, gitdiff.Result{
				Mode:         gitdiff.ModeCI,
				Status:       gitdiff.StatusDiff,
				ChangedPaths: []string{"docs/README.md"},
			}, graph.ResolveOptions{})
			require.NoError(t, err)
			require.Len(t, plan.SelectedSteps, 3)
			require.NotEmpty(t, plan.Warnings)
			require.Contains(t, plan.Warnings[0], "fail-open on global_inputs")
		})
	}
}

func TestResolveInvalidGlobFailsOpen(t *testing.T) {
	g := &graph.Graph{
		Steps: []*graph.Step{
			{
				Key:     "bad-glob",
				Command: "echo bad",
				Inputs:  graph.Inputs{Include: []string{"[unclosed"}},
			},
			{
				Key:     "good-glob",
				Command: "echo good",
				Inputs:  graph.Inputs{Include: []string{"other/**"}},
			},
		},
	}

	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"docs/README.md"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, plan.SelectedSteps, 1)
	require.Equal(t, "bad-glob", plan.SelectedSteps[0].Key)
	require.NotEmpty(t, plan.Warnings)
	require.Contains(t, plan.Decisions[0].Reason, "fail-open")
}

func TestResolveShadowModeNeverAltersExecutedPipeline(t *testing.T) {
	g := sampleGraph()
	diff := gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"app-a/main.go"},
	}

	plan, err := graph.Resolve(g, diff, graph.ResolveOptions{Shadow: true})
	require.NoError(t, err)
	require.Equal(t, graph.PlanModeShadow, plan.Mode)

	// Executed pipeline must include ALL 3 enabled steps and both groups.
	require.Len(t, plan.SelectedSteps, 3)
	require.Len(t, plan.SelectedGroups, 2)
	require.Empty(t, plan.OmittedSteps)

	// Shadow report captures what would have been filtered.
	require.NotNil(t, plan.Shadow)
	require.True(t, plan.Shadow.CanFilter)
	require.Equal(t, []string{"app-a-lint", "app-a-test"}, plan.Shadow.WouldSelect)
	require.Equal(t, []string{"app-b-test"}, plan.Shadow.WouldOmit)
	require.False(t, plan.Shadow.WouldNoOp)
}

func TestResolveShadowModeFailOpen(t *testing.T) {
	g := sampleGraph()
	diff := gitdiff.Result{
		Mode:   gitdiff.ModeCI,
		Status: gitdiff.StatusFailOpen,
		Reason: "failed to resolve base ref",
	}

	plan, err := graph.Resolve(g, diff, graph.ResolveOptions{Shadow: true})
	require.NoError(t, err)
	require.Equal(t, graph.PlanModeShadow, plan.Mode)
	require.Len(t, plan.SelectedSteps, 3)
	require.NotNil(t, plan.Shadow)
	require.False(t, plan.Shadow.CanFilter)
	require.Contains(t, plan.Shadow.Reason, "failed to resolve base ref")
}

func TestResolveOnlyFilterAndDisabledSteps(t *testing.T) {
	g := sampleGraph()
	g.Steps[0].Disabled = true

	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:   gitdiff.ModeLocal,
		Status: gitdiff.StatusFullRun,
		Reason: "full run",
	}, graph.ResolveOptions{Only: []string{"app-a"}})
	require.NoError(t, err)
	require.Len(t, plan.SelectedSteps, 1)
	require.Equal(t, "app-a-test", plan.SelectedSteps[0].Key)
	// Disabled app-a-lint was pruned from app-a-test's depends_on.
	require.Empty(t, plan.SelectedSteps[0].DependsOn)

	// Unknown --only target returns error.
	_, err = graph.Resolve(g, gitdiff.Result{Status: gitdiff.StatusFullRun}, graph.ResolveOptions{Only: []string{"does-not-exist"}})
	require.Error(t, err)
}

func TestTopoOrder(t *testing.T) {
	steps := []*graph.Step{
		{Key: "c", DependsOn: []string{"g1"}},
		{Key: "b", Group: "g1", DependsOn: []string{"a"}},
		{Key: "a", Group: "g1"},
	}
	ordered, err := graph.TopoOrder(steps)
	require.NoError(t, err)
	require.Equal(t, []string{"a", "b", "c"}, []string{ordered[0].Key, ordered[1].Key, ordered[2].Key})

	// Cycle detection
	cyclic := []*graph.Step{
		{Key: "a", DependsOn: []string{"b"}},
		{Key: "b", DependsOn: []string{"a"}},
	}
	_, err = graph.TopoOrder(cyclic)
	require.Error(t, err)
	require.Contains(t, err.Error(), "cycle")
}
