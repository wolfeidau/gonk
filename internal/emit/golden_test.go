package emit_test

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/buildkite/go-pipeline"
	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/emit"
	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/graph"
)

var updateGolden = flag.Bool("update", false, "update golden fixture files in testdata/")

type goldenCase struct {
	name             string
	graph            *graph.Graph
	diff             gitdiff.Result
	opts             graph.ResolveOptions
	checkAnnotation  bool
	checkShadowJSON  bool
	expectGroupCount int
}

func TestEmitGoldenFixtures(t *testing.T) {
	cases := []goldenCase{
		{
			name:             "full_multi_ecosystem",
			graph:            multiEcosystemGraph(),
			diff:             gitdiff.Result{Mode: gitdiff.ModeCI, Status: gitdiff.StatusFullRun, Reason: "default branch build (main)", BaseRef: "origin/main", BaseSHA: "1111111111aaaa", HeadSHA: "2222222222bbbb"},
			checkAnnotation:  true,
			expectGroupCount: 3,
		},
		{
			name:             "matrix_and_secrets",
			graph:            matrixAndSecretsGraph(),
			diff:             gitdiff.Result{Mode: gitdiff.ModeCI, Status: gitdiff.StatusDiff, BaseRef: "origin/main", BaseSHA: "1111111111aaaa", MergeBaseSHA: "1111111111aaaa", HeadSHA: "3333333333cccc", ChangedPaths: []string{"cmd/app/main.go"}},
			expectGroupCount: 1,
		},
		{
			name:            "selective_skip_pruned",
			graph:           transitivePruneGraph(),
			diff:            gitdiff.Result{Mode: gitdiff.ModeCI, Status: gitdiff.StatusDiff, BaseRef: "origin/main", BaseSHA: "1111111111aaaa", MergeBaseSHA: "1111111111aaaa", HeadSHA: "4444444444dddd", ChangedPaths: []string{"svc-a/main.go", "svc-c/main.go"}},
			checkAnnotation: true,
		},
		{
			name:            "docs_only_noop",
			graph:           multiEcosystemGraph(),
			diff:            gitdiff.Result{Mode: gitdiff.ModeCI, Status: gitdiff.StatusDiff, BaseRef: "origin/main", BaseSHA: "1111111111aaaa", MergeBaseSHA: "1111111111aaaa", HeadSHA: "5555555555eeee", ChangedPaths: []string{"README.md"}},
			checkAnnotation: true,
		},
		{
			name:             "shadow_mode",
			graph:            multiEcosystemGraph(),
			diff:             gitdiff.Result{Mode: gitdiff.ModeCI, Status: gitdiff.StatusFullRun, Reason: "default branch build (main)", BaseRef: "origin/main", HeadSHA: "6666666666ffff", ChangedPaths: []string{"examples/terraform-app/modules/label/main.tf"}},
			opts:             graph.ResolveOptions{Shadow: true},
			checkAnnotation:  true,
			checkShadowJSON:  true,
			expectGroupCount: 3,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			plan, err := graph.Resolve(tc.graph, tc.diff, tc.opts)
			require.NoError(t, err)

			yamlBytes, err := emit.Marshal(plan, emit.FormatYAML)
			require.NoError(t, err)

			// Every emitted YAML fixture must round-trip cleanly through github.com/buildkite/go-pipeline.
			parsed, err := pipeline.Parse(bytes.NewReader(yamlBytes))
			require.NoError(t, err)
			require.NotEmpty(t, parsed.Steps)
			if tc.expectGroupCount > 0 {
				require.Len(t, parsed.Steps, tc.expectGroupCount)
			}

			assertGolden(t, filepath.Join("testdata", tc.name+".golden.yml"), yamlBytes)

			if tc.checkAnnotation {
				md := emit.RenderAnnotation(plan)
				assertGolden(t, filepath.Join("testdata", tc.name+".golden.md"), []byte(md))
			}

			if tc.checkShadowJSON {
				require.NotNil(t, plan.Shadow)
				shadowJSON, err := json.MarshalIndent(plan.Shadow, "", "  ")
				require.NoError(t, err)
				assertGolden(t, filepath.Join("testdata", tc.name+".golden.json"), append(shadowJSON, '\n'))
			}
		})
	}
}

func assertGolden(t *testing.T, goldenPath string, got []byte) {
	t.Helper()
	if *updateGolden {
		require.NoError(t, os.MkdirAll(filepath.Dir(goldenPath), 0o750))
		require.NoError(t, os.WriteFile(goldenPath, got, 0o600))
		return
	}
	want, err := os.ReadFile(goldenPath)
	require.NoError(t, err, "missing golden file %s (run `go test ./internal/emit -update` to generate)", goldenPath)
	require.Equal(t, string(want), string(got))
}

func multiEcosystemGraph() *graph.Graph {
	miseRetry := map[string]any{
		"automatic": []map[string]any{
			{"exit_status": 75, "limit": 2},
		},
	}
	return &graph.Graph{
		GlobalInputs: []string{".buildkite/**", "gonk.yaml"},
		Groups: []*graph.Group{
			{Key: "go-app", Label: "go-app"},
			{Key: "terraform-app", Label: "terraform-app"},
			{Key: "web", Label: "web"},
		},
		Steps: []*graph.Step{
			{
				Key:     "go-app-test",
				Label:   ":go: go-app test",
				App:     "go-app",
				Group:   "go-app",
				Dir:     "examples/go-app",
				Command: "go test -race -count=1 -json ./... > tests.json",
				Env:     map[string]string{"GOFLAGS": "-race", "GORACE": "atexit_sleep_ms=0"},
				Inputs:  graph.Inputs{Include: []string{"examples/go-app/**/*.go", "examples/go-app/go.{mod,sum}"}},
				CI: &graph.CIMetadata{
					ArtifactPaths: []string{"tests.json"},
					Retry:         miseRetry,
					Plugins: []map[string]any{
						{"./.buildkite/plugins/mise-cache": map[string]any{"dir": "examples/go-app", "name": "mise_go_app"}},
						{"wolfeidau/go-test-annotate#4064140be6eb80883def24bfdbf079c2fe0b34a2": map[string]any{"file": "tests.json", "tparse-version": "v0.18.0"}},
						{"./.buildkite/plugins/go-cache": map[string]any{"name": "go_test"}},
					},
				},
			},
			{
				Key:     "terraform-app-validate",
				Label:   "terraform-app: validate",
				App:     "terraform-app",
				Group:   "terraform-app",
				Dir:     "examples/terraform-app",
				Command: "terraform init -backend=false -input=false && terraform validate",
				Inputs:  graph.Inputs{Include: []string{"examples/terraform-app/*.tf", "examples/terraform-app/modules/label/**/*.tf"}},
				CI: &graph.CIMetadata{
					Retry: miseRetry,
					Plugins: []map[string]any{
						{"./.buildkite/plugins/mise-cache": map[string]any{"dir": "examples/terraform-app", "name": "mise_terraform_app"}},
					},
				},
			},
			{
				Key:       "terraform-app-apply",
				Label:     "terraform-app: apply",
				App:       "terraform-app",
				Group:     "terraform-app",
				Dir:       "examples/terraform-app",
				Command:   "terraform init -backend=false -input=false && terraform apply -auto-approve -input=false -no-color",
				DependsOn: []string{"terraform-app-validate"},
				Inputs:    graph.Inputs{Include: []string{"examples/terraform-app/*.tf", "examples/terraform-app/modules/label/**/*.tf"}},
				CI: &graph.CIMetadata{
					Concurrency:      1,
					ConcurrencyGroup: "terraform-app/apply",
					If:               `build.branch == "main" && build.env("ENABLE_TERRAFORM_APPLY") == "true"`,
					Retry:            miseRetry,
					Plugins: []map[string]any{
						{"./.buildkite/plugins/mise-cache": map[string]any{"dir": "examples/terraform-app", "name": "mise_terraform_app"}},
					},
				},
			},
			{
				Key:     "web-test",
				Label:   "web: test",
				App:     "web",
				Group:   "web",
				Dir:     "examples/bun-app/apps/web",
				Command: "bun install --frozen-lockfile && bun run test",
				Inputs:  graph.Inputs{Include: []string{"examples/bun-app/apps/web/**", "examples/bun-app/bun.lock"}},
				CI: &graph.CIMetadata{
					Retry: miseRetry,
					Plugins: []map[string]any{
						{"./.buildkite/plugins/mise-cache": map[string]any{"dir": "examples/bun-app", "name": "mise_bun_app"}},
					},
				},
			},
		},
	}
}

func matrixAndSecretsGraph() *graph.Graph {
	return &graph.Graph{
		Groups: []*graph.Group{
			{Key: "release", Label: ":package: Release"},
		},
		Steps: []*graph.Step{
			{
				Key:     "matrix-test",
				Label:   ":go: test {{matrix.go_version}} ({{matrix.arch}})",
				App:     "release",
				Group:   "release",
				Command: "go test -race ./...",
				Inputs:  graph.Inputs{Include: []string{"**/*.go"}},
				CI: &graph.CIMetadata{
					Agents:           map[string]any{"queue": "linux-small"},
					TimeoutInMinutes: 15,
					Matrix: map[string]any{
						"setup": map[string]any{
							"go_version": []string{"1.26", "1.27"},
							"arch":       []string{"amd64", "arm64"},
						},
						"adjustments": []map[string]any{
							{
								"with": map[string]string{
									"go_version": "1.26",
									"arch":       "arm64",
								},
								"skip": true,
							},
						},
					},
					Secrets: []graph.Secret{
						{Key: "REGISTRY_READ_TOKEN"},
						{Key: "signing_key", EnvironmentVariable: "SIGNING_KEY"},
					},
				},
			},
			{
				Key:       "matrix-package",
				Label:     ":package: build {{matrix}}",
				App:       "release",
				Group:     "release",
				Command:   "go build ./...",
				DependsOn: []string{"matrix-test"},
				Inputs:    graph.Inputs{Include: []string{"**/*.go"}},
				CI: &graph.CIMetadata{
					Secrets:       []graph.Secret{{Key: "ARTIFACT_UPLOAD_TOKEN"}},
					Matrix:        []string{"linux", "darwin"},
					ArtifactPaths: []string{"dist/*"},
				},
			},
		},
	}
}

func transitivePruneGraph() *graph.Graph {
	return &graph.Graph{
		Groups: []*graph.Group{
			{Key: "svc-a", Label: "Service A"},
			{Key: "svc-b", Label: "Service B"},
			{Key: "svc-c", Label: "Service C"},
		},
		Steps: []*graph.Step{
			{
				Key:     "svc-a-test",
				Label:   "svc-a: test",
				App:     "svc-a",
				Group:   "svc-a",
				Command: "go test ./svc-a/...",
				Inputs:  graph.Inputs{Include: []string{"svc-a/**"}},
			},
			{
				Key:       "svc-b-test",
				Label:     "svc-b: test",
				App:       "svc-b",
				Group:     "svc-b",
				Command:   "go test ./svc-b/...",
				DependsOn: []string{"svc-a-test"},
				Inputs:    graph.Inputs{Include: []string{"svc-b/**"}},
			},
			{
				Key:       "svc-c-test",
				Label:     "svc-c: test",
				App:       "svc-c",
				Group:     "svc-c",
				Command:   "go test ./svc-c/...",
				DependsOn: []string{"svc-b-test", "missing-step"},
				Inputs:    graph.Inputs{Include: []string{"svc-c/**"}},
			},
		},
	}
}
