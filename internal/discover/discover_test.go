package discover_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/discover"
	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/gitfixture"
	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/manifest"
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

	require.Equal(t, []string{".buildkite/**"}, g.GlobalInputs)
	require.Len(t, g.Apps, 1)
	require.Equal(t, "mytool", g.Apps[0].Name)
	require.Equal(t, ".", g.Apps[0].Dir)
	require.Equal(t, "go", g.Apps[0].Kind)

	require.Len(t, g.Steps, 3)
	byKey := map[string]*graph.Step{}
	for _, s := range g.Steps {
		byKey[s.Key] = s
	}

	require.Contains(t, byKey["mytool-test"].Inputs.Include, "mise.toml")
	require.Contains(t, byKey["mytool-test"].Inputs.Include, "mise.lock")

	require.Equal(t, "golangci-lint run ./...", byKey["mytool-lint"].Command)
	require.Contains(t, byKey["mytool-lint"].Inputs.Include, ".golangci.{yml,yaml}")

	require.Equal(t, "go test -race -count=1 ./...", byKey["mytool-test"].Command)

	require.Equal(t, "goreleaser build --snapshot --clean --single-target", byKey["mytool-build"].Command)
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
	gitfixture.WriteFile(t, dir, "mise.toml", "[tools]\ngo = \"1.27.4\"\n")
	gitfixture.WriteFile(t, dir, "go.mod", "module example.com/rootapp\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "examples/go-app/go.mod", "module example.com/go-app\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "examples/go-app/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "examples/go-app/.goreleaser.yaml", "version: 2\n")
	gitfixture.WriteFile(t, dir, "examples/go-app/mise.toml", "[tools]\ngo = \"1.27.4\"\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.Len(t, g.Apps, 2)

	// Editing root mise.lock triggers rootapp ONLY because go-app owns its own mise.toml.
	rootMisePlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"mise.lock"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"rootapp"}, selectedApps(rootMisePlan))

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
	require.Equal(t, "goreleaser build --snapshot --clean --single-target", plan.SelectedSteps[2].Command)
}

func TestDiscoverGoListDepsTracesSharedInternalPackages(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "shared/go.mod", "module example.com/shared\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "shared/greet/greet.go", "package greet\n\nfunc Hello(name string) string { return \"hello \" + name }\n")

	gitfixture.WriteFile(t, dir, "services/api/go.mod", `module example.com/api

go 1.27

require example.com/shared v0.0.0

replace example.com/shared => ../../shared
`)
	gitfixture.WriteFile(t, dir, "services/api/main.go", `package main

import (
	"fmt"
	"example.com/shared/greet"
)

func main() {
	fmt.Println(greet.Hello("gonk"))
}
`)

	gitfixture.WriteFile(t, dir, "services/unrelated/go.mod", "module example.com/unrelated\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "services/unrelated/main.go", "package main\nfunc main() {}\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)

	apiApp := findApp(t, g, "api")
	require.Equal(t, []string{"shared/greet"}, apiApp.Dependencies)

	// Changing shared/greet/greet.go must trigger both shared and api, but NOT unrelated.
	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"shared/greet/greet.go"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)

	apps := selectedApps(plan)
	require.Equal(t, []string{"api", "shared"}, apps)
}

func TestDiscoverTerraformStacksModulesAndOptInApply(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "infra/modules/label/main.tf", `
variable "name" { type = string }
output "id" { value = "gonk-${var.name}" }
`)
	gitfixture.WriteFile(t, dir, "infra/modules/service/main.tf", `
# module "commented_out" {
#   source = "../nonexistent"
# }
module "label" {
  source = "../label"
  name   = "svc"
}
/*
module "block_comment" {
  source = "../ignored"
}
*/
output "id" { value = module.label.id }
`)
	gitfixture.WriteFile(t, dir, "infra/stacks/prod/main.tf", `
module "svc" {
  source = "../../modules/service"
}
module "remote_mod" {
  source = "terraform-aws-modules/vpc/aws"
}
`)
	gitfixture.WriteFile(t, dir, "infra/stacks/prod/.tflint.hcl", "config {}\n")
	gitfixture.WriteFile(t, dir, "infra/stacks/prod/gonk.yaml", `
steps:
  plan:
    command: "terraform init -backend=false && terraform plan -input=false"
    depends_on:
      - validate
  apply:
    command: "terraform apply -auto-approve"
    depends_on:
      - plan
    concurrency: 1
    concurrency_group: "prod/apply"
    if: 'build.branch == "main"'
`)
	gitfixture.WriteFile(t, dir, "infra/stacks/staging/main.tf", `
output "env" { value = "staging" }
`)

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)

	// Only root stacks are discovered as apps; modules/ directories are excluded from standalone apps.
	require.Len(t, g.Apps, 2)
	prodApp := findApp(t, g, "prod")
	require.Equal(t, "terraform", prodApp.Kind)
	require.Equal(t, []string{"infra/modules/label", "infra/modules/service"}, prodApp.Dependencies)

	// Default convention steps are strictly read-only: fmt, validate, tflint.
	var prodSteps []string
	var validateCmd string
	for _, s := range g.Steps {
		if s.App == "prod" {
			prodSteps = append(prodSteps, s.Key)
			if s.Key == "prod-validate" {
				validateCmd = s.Command
			}
		}
	}
	require.Equal(t, []string{"prod-fmt", "prod-validate", "prod-tflint"}, prodSteps)
	require.Contains(t, validateCmd, "TF_DATA_DIR=")
	require.Contains(t, validateCmd, "terraform init -backend=false -input=false")
	require.Contains(t, validateCmd, "terraform validate")

	// Apply manifest overrides to opt in to plan and gated apply.
	require.NoError(t, manifest.Apply(context.Background(), dir, g, nil))

	// Transitive module edit (infra/modules/label/main.tf) triggers prod (including plan/apply), not staging.
	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"infra/modules/label/main.tf"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"prod"}, selectedApps(plan))

	var applyStep *graph.Step
	for _, s := range plan.SelectedSteps {
		if s.Key == "prod-apply" {
			applyStep = s
		}
	}
	require.NotNil(t, applyStep)
	require.Equal(t, []string{"prod-plan"}, applyStep.DependsOn)
	require.NotNil(t, applyStep.CI)
	require.Equal(t, 1, applyStep.CI.Concurrency)
	require.Equal(t, "prod/apply", applyStep.CI.ConcurrencyGroup)
	require.Equal(t, `build.branch == "main"`, applyStep.CI.If)
}

func TestDiscoverBunWorkspaceAndCrossLanguageInputs(t *testing.T) {
	dir := t.TempDir()

	// Non-Bun npm package (no bun.lock) should be ignored.
	gitfixture.WriteFile(t, dir, "legacy-node/package.json", `{"name":"legacy","scripts":{"test":"echo legacy"}}`)

	// Bun workspace with packages/core -> packages/ui -> apps/web.
	gitfixture.WriteFile(t, dir, "frontend/package.json", `{
  "name": "frontend-workspace",
  "private": true,
  "workspaces": ["packages/*", "apps/*"]
}`)
	gitfixture.WriteFile(t, dir, "frontend/bun.lock", "{}\n")
	gitfixture.WriteFile(t, dir, "frontend/packages/core/package.json", `{
  "name": "@demo/core",
  "scripts": { "test": "bun test" }
}`)
	gitfixture.WriteFile(t, dir, "frontend/packages/core/index.ts", "export const version = '1';\n")
	gitfixture.WriteFile(t, dir, "frontend/packages/ui/package.json", `{
  "name": "@demo/ui",
  "dependencies": { "@demo/core": "workspace:*" },
  "scripts": { "typecheck": "bun run tsc", "test": "bun test" }
}`)
	gitfixture.WriteFile(t, dir, "frontend/apps/web/package.json", `{
  "name": "@demo/web",
  "dependencies": { "@demo/ui": "workspace:*" },
  "scripts": { "typecheck": "bun run tsc", "test": "bun test", "build": "bun build src/index.ts" }
}`)
	gitfixture.WriteFile(t, dir, "frontend/apps/web/gonk.yaml", "add_inputs:\n  - api/**\n")

	// Go backend also watching shared api/** contract.
	gitfixture.WriteFile(t, dir, "backend/go.mod", "module example.com/backend\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "backend/main.go", "package main\nfunc main() {}\n")
	gitfixture.WriteFile(t, dir, "backend/gonk.yaml", "add_inputs:\n  - api/**\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.NoError(t, manifest.Apply(context.Background(), dir, g, nil))

	// Legacy npm package ignored; workspace root with no scripts ignored; 3 Bun members + 1 Go app discovered.
	webApp := findApp(t, g, "web")
	require.Equal(t, "bun", webApp.Kind)
	require.Equal(t, []string{"frontend/packages/core", "frontend/packages/ui"}, webApp.Dependencies)

	// Verify only declared scripts become steps (core has test only; web has typecheck, test, build).
	var coreSteps, webSteps []string
	for _, s := range g.Steps {
		switch s.App {
		case "core":
			coreSteps = append(coreSteps, s.Key)
		case "web":
			webSteps = append(webSteps, s.Key)
		}
	}
	require.Equal(t, []string{"core-test"}, coreSteps)
	require.Equal(t, []string{"web-typecheck", "web-test", "web-build"}, webSteps)

	// Editing packages/core/index.ts triggers core, ui, and web transitively.
	corePlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"frontend/packages/core/index.ts"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"core", "ui", "web"}, selectedApps(corePlan))

	// Editing shared api/schema.yaml triggers both Go backend and Bun web app!
	apiPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"api/schema.yaml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"backend", "web"}, selectedApps(apiPlan))
}

func TestDiscoverTerraformValidateIsolatesTFDataDir(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "infra/main.tf", "output \"ok\" { value = true }\n")
	gitfixture.WriteFile(t, dir, "infra/.terraform/terraform.tfstate", "{\"backend\":{\"type\":\"s3\"}}\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)

	var validateStep *graph.Step
	for _, s := range g.Steps {
		if s.Key == "infra-validate" {
			validateStep = s
			break
		}
	}
	require.NotNil(t, validateStep)

	binDir := t.TempDir()
	logPath := filepath.Join(t.TempDir(), "tf.log")
	stub := `#!/bin/sh
set -eu
printf '%s|%s\n' "${TF_DATA_DIR:-}" "$*" >> "` + logPath + `"
if [ "${FAIL_VALIDATE:-}" = "1" ] && [ "$1" = "validate" ]; then
  exit 1
fi
`
	require.NoError(t, os.WriteFile(filepath.Join(binDir, "terraform"), []byte(stub), 0o755))

	runValidate := func(extraEnv ...string) error {
		cmd := exec.Command("sh", "-c", validateStep.Command)
		cmd.Dir = filepath.Join(dir, "infra")
		cmd.Env = append(append(os.Environ(), "PATH="+binDir+string(os.PathListSeparator)+os.Getenv("PATH")), extraEnv...)
		return cmd.Run()
	}

	// Passing run shares one isolated temp TF_DATA_DIR and removes it on exit.
	require.NoError(t, runValidate())
	lines := strings.Split(strings.TrimSpace(readFileString(t, logPath)), "\n")
	require.Len(t, lines, 2)
	initDir, initArgs, ok := strings.Cut(lines[0], "|")
	require.True(t, ok)
	valDir, valArgs, ok := strings.Cut(lines[1], "|")
	require.True(t, ok)
	require.NotEmpty(t, initDir)
	require.Equal(t, initDir, valDir)
	require.NotEqual(t, filepath.Join(dir, "infra", ".terraform"), initDir)
	require.Equal(t, "init -backend=false -input=false", initArgs)
	require.Equal(t, "validate", valArgs)
	_, statErr := os.Stat(initDir)
	require.ErrorIs(t, statErr, os.ErrNotExist)

	// Failing validate preserves non-zero exit and still removes its temp TF_DATA_DIR.
	require.NoError(t, os.Truncate(logPath, 0))
	require.Error(t, runValidate("FAIL_VALIDATE=1"))
	failLines := strings.Split(strings.TrimSpace(readFileString(t, logPath)), "\n")
	require.Len(t, failLines, 2)
	failDir, _, ok := strings.Cut(failLines[0], "|")
	require.True(t, ok)
	require.NotEmpty(t, failDir)
	_, statErr = os.Stat(failDir)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func readFileString(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(data)
}

func findApp(t *testing.T, g *graph.Graph, name string) *graph.App {
	t.Helper()
	for _, a := range g.Apps {
		if a.Name == name {
			return a
		}
	}
	t.Fatalf("app %q not found in %+v", name, g.Apps)
	return nil
}

func selectedApps(plan *graph.Plan) []string {
	seen := make(map[string]struct{})
	var apps []string
	for _, s := range plan.SelectedSteps {
		if _, ok := seen[s.App]; ok {
			continue
		}
		seen[s.App] = struct{}{}
		apps = append(apps, s.App)
	}
	slices.Sort(apps)
	return apps
}
