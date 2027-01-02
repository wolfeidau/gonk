package runner_test

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/runner"
)

func resultKeys(results []runner.StepResult) []string {
	keys := make([]string, len(results))
	for i, r := range results {
		keys[i] = r.Key
	}
	return keys
}

func TestRunMatrixValuesContainingSeparators(t *testing.T) {
	steps := []*graph.Step{{
		Key:     "test",
		Command: "true",
		CI: &graph.CIMetadata{Matrix: map[string]any{"setup": map[string]any{
			"a": []any{"1", "1,b=2"},
			"b": []any{"2,b=3", "3"},
		}}},
	}}

	results, err := runner.Run(context.Background(), steps, runner.Options{RootDir: t.TempDir()})
	require.NoError(t, err)
	require.Len(t, results, 4)
}

func TestRunMatrixDependentsWaitForAllPermutations(t *testing.T) {
	root := t.TempDir()
	steps := []*graph.Step{
		{Key: "deploy", DependsOn: []string{"build"}, Command: "test -f slow && test -f fast"},
		{
			Key:     "build",
			Command: `if [ {{matrix}} = slow ]; then sleep 0.2; fi; touch {{matrix}}`,
			CI:      &graph.CIMetadata{Matrix: []any{"slow", "fast"}},
		},
	}

	results, err := runner.Run(context.Background(), steps, runner.Options{RootDir: root, Concurrency: 4})
	require.NoError(t, err)
	require.Equal(t, []string{"deploy", "build[slow]", "build[fast]"}, resultKeys(results))

	require.Equal(t, []string{"build"}, steps[0].DependsOn)
	require.Equal(t, "build", steps[1].Key)
	require.Contains(t, steps[1].Command, "{{matrix}}")
	require.NotNil(t, steps[1].CI.Matrix)
}

func TestRunMatrixPermutationFailureSkipsDependents(t *testing.T) {
	root := t.TempDir()
	matrixMeta := &graph.CIMetadata{Matrix: []any{"bad", "good"}}
	for name, dep := range map[string]string{"step key": "build", "group key": "svc"} {
		t.Run(name, func(t *testing.T) {
			steps := []*graph.Step{
				{Key: "build", Group: "svc", Command: "test {{matrix}} = good", CI: matrixMeta},
				{Key: "deploy", DependsOn: []string{dep}, Command: "true"},
			}
			results, err := runner.Run(context.Background(), steps, runner.Options{
				RootDir: root, Concurrency: 1, KeepGoing: true,
			})
			require.ErrorContains(t, err, `step "build[bad]" failed`)
			require.Equal(t, []string{"build[bad]", "build[good]", "deploy"}, resultKeys(results))
			require.NoError(t, results[1].Err)
			require.False(t, results[1].Skipped)
			require.True(t, results[2].Skipped)
		})
	}
}

func TestRunInvalidMatrixExecutesNothing(t *testing.T) {
	root := t.TempDir()
	steps := []*graph.Step{
		{Key: "first", Command: "touch ran"},
		{Key: "build", Command: "echo {{matrix.os}}", CI: &graph.CIMetadata{Matrix: []any{"linux"}}},
	}

	results, err := runner.Run(context.Background(), steps, runner.Options{RootDir: root})
	require.ErrorContains(t, err, `step "build"`)
	require.ErrorContains(t, err, "matrix.os")
	require.Nil(t, results)
	_, statErr := os.Stat(filepath.Join(root, "ran"))
	require.ErrorIs(t, statErr, os.ErrNotExist)
}
