package runner_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/runner"
)

func TestRunRespectsDependsOnOrderAndEnv(t *testing.T) {
	dir := t.TempDir()
	logFile := filepath.Join(dir, "order.log")

	steps := []*graph.Step{
		{
			Key:       "step-c",
			Command:   "echo c-$GREETING >> order.log",
			DependsOn: []string{"grp-ab"},
			Env:       map[string]string{"GREETING": "hi"},
		},
		{
			Key:       "step-b",
			Group:     "grp-ab",
			Command:   "echo b >> order.log",
			DependsOn: []string{"step-a"},
		},
		{
			Key:     "step-a",
			Group:   "grp-ab",
			Command: "echo a >> order.log",
		},
	}

	var stdout, stderr bytes.Buffer
	results, err := runner.Run(context.Background(), steps, runner.Options{
		RootDir:     dir,
		Concurrency: 2,
		Stdout:      &stdout,
		Stderr:      &stderr,
	})
	require.NoError(t, err)
	require.Len(t, results, 3)
	for _, r := range results {
		require.NoError(t, r.Err)
		require.False(t, r.Skipped)
	}

	data, err := os.ReadFile(logFile)
	require.NoError(t, err)
	require.Equal(t, "a\nb\nc-hi\n", string(data))
}

func TestRunFailureSkipsDependentsAndPrefixedOutput(t *testing.T) {
	dir := t.TempDir()
	steps := []*graph.Step{
		{
			Key:     "first",
			Command: "echo starting && echo boom >&2 && exit 1",
		},
		{
			Key:       "second",
			Command:   "echo should-not-run",
			DependsOn: []string{"first"},
		},
	}

	var stdout, stderr bytes.Buffer
	results, err := runner.Run(context.Background(), steps, runner.Options{
		RootDir:     dir,
		Concurrency: 2,
		Stdout:      &stdout,
		Stderr:      &stderr,
	})
	require.Error(t, err)
	require.Len(t, results, 2)
	require.Error(t, results[0].Err)
	require.True(t, results[1].Skipped)
	require.Contains(t, stdout.String(), "[first] starting\n")
	require.Contains(t, stderr.String(), "[first] boom\n")
	require.NotContains(t, stdout.String(), "should-not-run")
}

func TestRunSuppressesPassingOutputUnlessVerbose(t *testing.T) {
	dir := t.TempDir()
	steps := []*graph.Step{
		{
			Key:     "pass-step",
			Command: "echo noisy-pass && echo warn-pass >&2",
		},
		{
			Key:     "fail-step",
			Command: "echo fail-detail && exit 1",
		},
	}

	// Default (non-verbose) suppresses passing output and flushes only failed output.
	var quietOut, quietErr bytes.Buffer
	_, err := runner.Run(context.Background(), steps, runner.Options{
		RootDir:     dir,
		Concurrency: 1,
		KeepGoing:   true,
		Stdout:      &quietOut,
		Stderr:      &quietErr,
	})
	require.Error(t, err)
	require.NotContains(t, quietOut.String(), "noisy-pass")
	require.NotContains(t, quietErr.String(), "warn-pass")
	require.Equal(t, "[fail-step] fail-detail\n", quietOut.String())

	// Verbose streams both passing and failing step output.
	var verboseOut, verboseErr bytes.Buffer
	_, err = runner.Run(context.Background(), steps, runner.Options{
		RootDir:     dir,
		Concurrency: 1,
		KeepGoing:   true,
		Verbose:     true,
		Stdout:      &verboseOut,
		Stderr:      &verboseErr,
	})
	require.Error(t, err)
	require.Contains(t, verboseOut.String(), "[pass-step] noisy-pass\n")
	require.Contains(t, verboseErr.String(), "[pass-step] warn-pass\n")
	require.Contains(t, verboseOut.String(), "[fail-step] fail-detail\n")
}

func TestRunUsesStepSubdirectory(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "examples", "go-app")
	require.NoError(t, os.MkdirAll(sub, 0o755))

	var stdout bytes.Buffer
	_, err := runner.Run(context.Background(), []*graph.Step{
		{
			Key:     "pwd-check",
			Dir:     "examples/go-app",
			Command: "basename \"$PWD\"",
		},
	}, runner.Options{
		RootDir: dir,
		Stdout:  &stdout,
		Verbose: true,
	})
	require.NoError(t, err)
	require.Equal(t, "[pwd-check] go-app\n", stdout.String())
}
