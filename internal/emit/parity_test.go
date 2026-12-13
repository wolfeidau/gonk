package emit_test

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestBuildkiteAgentDryRunParity verifies that every emitted golden YAML fixture
// is accepted by the real `buildkite-agent pipeline upload --dry-run --no-interpolation --format json`
// binary when BUILDKITE_AGENT_BIN is set, or automatically on Buildkite CI agents.
func TestBuildkiteAgentDryRunParity(t *testing.T) {
	binPath := os.Getenv("BUILDKITE_AGENT_BIN")
	if binPath == "" && os.Getenv("BUILDKITE") == "true" {
		if found, err := exec.LookPath("buildkite-agent"); err == nil {
			binPath = found
		}
	}
	if binPath == "" {
		t.Skip("BUILDKITE_AGENT_BIN not set; skipping real buildkite-agent dry-run parity check")
	}

	fixtures, err := filepath.Glob(filepath.Join("testdata", "*.golden.yml"))
	require.NoError(t, err)
	require.NotEmpty(t, fixtures)

	for _, fixture := range fixtures {
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			absFixture, err := filepath.Abs(fixture)
			require.NoError(t, err)

			cmd := exec.Command(binPath,
				"pipeline", "upload",
				"--dry-run",
				"--no-interpolation",
				"--format", "json",
				"--agent-access-token", "dry-run-dummy",
				absFixture,
			)
			cmd.Dir = t.TempDir()

			var env []string
			for _, kv := range os.Environ() {
				if strings.HasPrefix(kv, "BUILDKITE_") || strings.HasPrefix(kv, "HOME=") {
					continue
				}
				env = append(env, kv)
			}
			env = append(env, "HOME="+t.TempDir())
			cmd.Env = env

			var stdout, stderr bytes.Buffer
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			require.NoError(t, cmd.Run(), "buildkite-agent dry-run failed for %s\nstdout: %s\nstderr: %s",
				fixture, stdout.String(), stderr.String())

			var uploaded struct {
				Steps []any `json:"steps"`
			}
			require.NoError(t, json.Unmarshal(stdout.Bytes(), &uploaded),
				"invalid JSON output from buildkite-agent: %s", stdout.String())
			require.NotEmpty(t, uploaded.Steps)
		})
	}
}
