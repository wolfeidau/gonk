package matrix_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/matrix"
)

func matrixStep(t *testing.T, command, config string) *graph.Step {
	t.Helper()
	var raw any
	require.NoError(t, yaml.Unmarshal([]byte(config), &raw))
	return &graph.Step{Key: "svc-test", Command: command, CI: &graph.CIMetadata{Matrix: raw}}
}

func expand(t *testing.T, command, config string) (keys, commands []string) {
	t.Helper()
	steps, err := matrix.Expand(matrixStep(t, command, config))
	require.NoError(t, err)
	for _, s := range steps {
		keys = append(keys, s.Key)
		commands = append(commands, s.Command)
	}
	return keys, commands
}

func TestExpandList(t *testing.T) {
	keys, commands := expand(t, "echo {{matrix}}", `[linux, darwin, linux]`)
	require.Equal(t, []string{"svc-test[linux]", "svc-test[darwin]"}, keys)
	require.Equal(t, []string{"echo linux", "echo darwin"}, commands)
}

func TestExpandQuotesSeparatorsInKeys(t *testing.T) {
	keys, _ := expand(t, "echo {{matrix.a}} {{matrix.b}}", `
setup:
  a: ["1", "1,b=2"]
  b: ["2,b=3", "3"]
`)
	require.Equal(t, []string{
		`svc-test[a=1,b="2,b=3"]`,
		`svc-test[a=1,b=3]`,
		`svc-test[a="1,b=2",b="2,b=3"]`,
		`svc-test[a="1,b=2",b=3]`,
	}, keys)

	// A value that looks already quoted stays distinct from the value it would quote.
	keys, _ = expand(t, "echo {{matrix}}", `["a,b", '"a,b"']`)
	require.Equal(t, []string{`svc-test["a,b"]`, `svc-test["\"a,b\""]`}, keys)
}

func TestExpandInterpolatesLabelAndEnvWithoutMutatingInput(t *testing.T) {
	s := matrixStep(t, "echo {{ matrix }}", `[linux]`)
	s.Label = "test {{matrix}}"
	s.Env = map[string]string{"GOOS": "{{matrix}}"}

	steps, err := matrix.Expand(s)
	require.NoError(t, err)
	require.Len(t, steps, 1)
	require.Equal(t, "test linux", steps[0].Label)
	require.Equal(t, map[string]string{"GOOS": "linux"}, steps[0].Env)
	require.Nil(t, steps[0].CI.Matrix)

	require.Equal(t, "svc-test", s.Key)
	require.Equal(t, "echo {{ matrix }}", s.Command)
	require.Equal(t, "test {{matrix}}", s.Label)
	require.Equal(t, "{{matrix}}", s.Env["GOOS"])
	require.NotNil(t, s.CI.Matrix)
}

func TestExpandWithoutMatrixKeepsLiteralToken(t *testing.T) {
	s := &graph.Step{Key: "svc-lint", Command: "echo '{{matrix}}'"}
	steps, err := matrix.Expand(s)
	require.NoError(t, err)
	require.Equal(t, []*graph.Step{s}, steps)
}

func TestExpandDimensionsAndAdjustmentsInStableOrder(t *testing.T) {
	config := `
setup:
  os: [linux, darwin]
  arch: [arm64, amd64]
adjustments:
  - with: {os: windows, arch: amd64}
  - with: {os: darwin, arch: amd64}
    skip: true
  - with: {os: linux, arch: arm64}
    soft_fail: true
`
	want := []string{
		"svc-test[arch=arm64,os=linux]",
		"svc-test[arch=arm64,os=darwin]",
		"svc-test[arch=amd64,os=linux]",
		"svc-test[arch=amd64,os=windows]",
	}
	for range 20 {
		keys, commands := expand(t, "echo {{matrix.os}}/{{matrix.arch}}", config)
		require.Equal(t, want, keys)
		require.Equal(t, []string{"echo linux/arm64", "echo darwin/arm64", "echo linux/amd64", "echo windows/amd64"}, commands)
	}
}

func TestExpandEmptyDimensionFilledByAdjustments(t *testing.T) {
	keys, _ := expand(t, "echo {{matrix.os}}", `
setup:
  os: []
adjustments:
  - with: {os: plan9}
`)
	require.Equal(t, []string{"svc-test[os=plan9]"}, keys)
}

func TestExpandErrors(t *testing.T) {
	tests := []struct {
		name    string
		command string
		config  string
		wantErr string
	}{
		{name: "scalar", command: "true", config: `linux`, wantErr: "invalid matrix configuration"},
		{name: "empty list", command: "true", config: `[]`, wantErr: "no permutations"},
		{name: "no setup", command: "true", config: `{os: [linux]}`, wantErr: "no permutations"},
		{
			name: "all skipped", command: "true", wantErr: "no permutations",
			config: `{setup: [linux], adjustments: [{with: linux, skip: true}]}`,
		},
		{
			name: "wrong adjustment length", command: "true", wantErr: "wrong length",
			config: `{setup: {os: [linux], arch: [arm64]}, adjustments: [{with: {os: linux}}]}`,
		},
		{
			name: "unknown adjustment dimension", command: "true", wantErr: `unknown dimension "cpu"`,
			config: `{setup: {os: [linux]}, adjustments: [{with: {os: linux}, skip: true}, {with: {cpu: arm64}}]}`,
		},
		{name: "unknown token", command: "echo {{matrix.cpu}}", config: `[linux]`, wantErr: "matrix.cpu"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := matrix.Expand(matrixStep(t, tt.command, tt.config))
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}
