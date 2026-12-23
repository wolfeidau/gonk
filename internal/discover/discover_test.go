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

func TestDiscoverRustVirtualWorkspaceNestedCratesAndDeps(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "Cargo.toml", `
[workspace]
resolver = "2"
members = [
  "common",
  "engine",
  "engine/bench",
  "engine/ffi",
  "crates/*",
]
exclude = ["fuzz"]

[workspace.dependencies]
common = { path = "./common", package = "demo-common" }
`)
	gitfixture.WriteFile(t, dir, "Cargo.lock", "# lock\n")
	gitfixture.WriteFile(t, dir, ".cargo/config.toml", "[build]\n")
	gitfixture.WriteFile(t, dir, "rust-toolchain.toml", "[toolchain]\nchannel = \"1.100.1\"\n")
	gitfixture.WriteFile(t, dir, "rustfmt.toml", "edition = \"2024\"\n")
	gitfixture.WriteFile(t, dir, "clippy.toml", "msrv = \"1.100.1\"\n")

	gitfixture.WriteFile(t, dir, "common/Cargo.toml", "[package]\nname = \"demo-common\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "common/src/lib.rs", "pub fn id() -> u32 { 1 }\n")

	gitfixture.WriteFile(t, dir, "engine/Cargo.toml", `
[package]
name = "demo-engine"
version = "0.1.0"

[dependencies]
common.workspace = true
`)
	gitfixture.WriteFile(t, dir, "engine/src/lib.rs", "pub fn run() -> u32 { 2 }\n")

	gitfixture.WriteFile(t, dir, "engine/bench/Cargo.toml", `
[package]
name = "engine-bench"
version = "0.1.0"

[dependencies]
engine = { path = "..", package = "demo-engine" }
`)
	gitfixture.WriteFile(t, dir, "engine/bench/src/main.rs", "fn main() {}\n")

	gitfixture.WriteFile(t, dir, "engine/ffi/Cargo.toml", `
[package]
name = "engine-ffi"
version = "0.1.0"

[target.'cfg(unix)'.dependencies]
engine = { path = "..", package = "demo-engine" }
`)
	gitfixture.WriteFile(t, dir, "engine/ffi/src/lib.rs", "pub fn c_api() {}\n")

	gitfixture.WriteFile(t, dir, "crates/cli/Cargo.toml", `
[package]
name = "demo-cli"
version = "0.1.0"

[dev-dependencies]
common = { workspace = true }
`)
	gitfixture.WriteFile(t, dir, "crates/cli/src/main.rs", "fn main() {}\n")

	// Excluded workspace member and build artifacts under target/ must be ignored.
	gitfixture.WriteFile(t, dir, "fuzz/Cargo.toml", "[package]\nname = \"demo-fuzz\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "target/package/generated/Cargo.toml", "[package]\nname = \"ignored-gen\"\nversion = \"0.1.0\"\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)

	// Virtual workspace root and excluded fuzz crate are not apps; 5 member crates discovered.
	require.Len(t, g.Apps, 5)
	benchApp := findApp(t, g, "engine-bench")
	require.Equal(t, "rust", benchApp.Kind)
	require.Equal(t, []string{"common", "engine"}, benchApp.Dependencies)

	ffiApp := findApp(t, g, "engine-ffi")
	require.Equal(t, []string{"common", "engine"}, ffiApp.Dependencies)

	cliApp := findApp(t, g, "demo-cli")
	require.Equal(t, []string{"common"}, cliApp.Dependencies)

	byKey := make(map[string]*graph.Step, len(g.Steps))
	for _, s := range g.Steps {
		byKey[s.Key] = s
	}
	require.Equal(t, "cargo fmt -p demo-engine --check", byKey["demo-engine-fmt"].Command)
	require.Equal(t, "cargo clippy -p demo-engine --all-targets -- -D warnings", byKey["demo-engine-lint"].Command)
	require.Equal(t, "cargo test -p demo-engine", byKey["demo-engine-test"].Command)

	// Editing nested engine/bench/src/main.rs triggers ONLY engine-bench (not parent demo-engine or sibling engine-ffi).
	benchPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"engine/bench/src/main.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"engine-bench"}, selectedApps(benchPlan))

	// Editing engine/src/lib.rs triggers demo-engine, engine-bench, and engine-ffi (not demo-common or demo-cli).
	enginePlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"engine/src/lib.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"demo-engine", "engine-bench", "engine-ffi"}, selectedApps(enginePlan))

	// Editing common/src/lib.rs triggers all 5 crates transitively.
	commonPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"common/src/lib.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, selectedApps(commonPlan), 5)

	// Editing rustfmt.toml triggers only *-fmt steps; editing clippy.toml triggers only *-lint steps.
	fmtPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"rustfmt.toml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, fmtPlan.SelectedSteps, 5)
	for _, s := range fmtPlan.SelectedSteps {
		require.True(t, strings.HasSuffix(s.Key, "-fmt"), "unexpected step %s", s.Key)
	}

	clippyPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"clippy.toml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, clippyPlan.SelectedSteps, 5)
	for _, s := range clippyPlan.SelectedSteps {
		require.True(t, strings.HasSuffix(s.Key, "-lint"), "unexpected step %s", s.Key)
	}

	// Editing Cargo.lock or .cargo/config.toml invalidates all workspace crates.
	for _, wsFile := range []string{"Cargo.lock", ".cargo/config.toml", "rust-toolchain.toml"} {
		wsPlan, err := graph.Resolve(g, gitdiff.Result{
			Mode:         gitdiff.ModeCI,
			Status:       gitdiff.StatusDiff,
			ChangedPaths: []string{wsFile},
		}, graph.ResolveOptions{})
		require.NoError(t, err)
		require.Len(t, selectedApps(wsPlan), 5, "file=%s", wsFile)
	}
}

func TestDiscoverRustStandaloneAndRootPackageWorkspace(t *testing.T) {
	// Standalone crate (no [workspace]) uses unscoped cargo commands.
	soloDir := t.TempDir()
	gitfixture.WriteFile(t, soloDir, "Cargo.toml", "[package]\nname = \"solo-tool\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, soloDir, "src/main.rs", "fn main() {}\n")

	soloGraph, err := discover.Discover(context.Background(), soloDir, nil)
	require.NoError(t, err)
	require.Len(t, soloGraph.Apps, 1)
	require.Equal(t, "solo-tool", soloGraph.Apps[0].Name)
	require.Equal(t, "cargo fmt --check", soloGraph.Steps[0].Command)
	require.Equal(t, "cargo clippy --all-targets -- -D warnings", soloGraph.Steps[1].Command)
	require.Equal(t, "cargo test", soloGraph.Steps[2].Command)

	// Root-package workspace ([package] + [workspace]) scopes commands with -p and excludes member dirs from root crate.
	wsDir := t.TempDir()
	gitfixture.WriteFile(t, wsDir, "Cargo.toml", `
[package]
name = "root-pkg"
version = "0.1.0"

[workspace]
members = ["sub"]
`)
	gitfixture.WriteFile(t, wsDir, "src/lib.rs", "pub fn root() {}\n")
	gitfixture.WriteFile(t, wsDir, "sub/Cargo.toml", "[package]\nname = \"sub-pkg\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, wsDir, "sub/src/lib.rs", "pub fn sub() {}\n")

	wsGraph, err := discover.Discover(context.Background(), wsDir, nil)
	require.NoError(t, err)
	require.Len(t, wsGraph.Apps, 2)
	require.Equal(t, "cargo test -p root-pkg", wsGraph.Steps[2].Command)

	// Editing sub/src/lib.rs must trigger sub-pkg only, not root-pkg.
	subPlan, err := graph.Resolve(wsGraph, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"sub/src/lib.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"sub-pkg"}, selectedApps(subPlan))
}

func TestDiscoverRustTargetModuleAndNonRustTargetDir(t *testing.T) {
	dir := t.TempDir()
	// Rust crate with a real source module named target (src/target/mod.rs) and a Cargo build output dir (target/).
	gitfixture.WriteFile(t, dir, "rust-svc/Cargo.toml", "[package]\nname = \"rust-svc\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "rust-svc/src/target/mod.rs", "pub fn build() {}\n")
	gitfixture.WriteFile(t, dir, "rust-svc/target/package/ignored/Cargo.toml", "[package]\nname = \"ignored\"\nversion = \"0.1.0\"\n")

	// Non-Rust directory named target (no sibling Cargo.toml) must still be discovered.
	gitfixture.WriteFile(t, dir, "services/target/go.mod", "module example.com/targetsvc\n\ngo 1.27\n")
	gitfixture.WriteFile(t, dir, "services/target/main.go", "package main\nfunc main() {}\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.Len(t, g.Apps, 2)
	findApp(t, g, "rust-svc")
	findApp(t, g, "target")

	// Editing src/target/mod.rs must trigger rust-svc.
	modPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"rust-svc/src/target/mod.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"rust-svc"}, selectedApps(modPlan))

	// Artifacts inside rust-svc/target/ are still excluded.
	targetPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"rust-svc/target/debug/out.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.True(t, targetPlan.NoOp)
}

func TestDiscoverRustMarkdownTriggersLintAndTestNotFmt(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "Cargo.toml", "[workspace]\nmembers = [\"lib\", \"app\"]\n")
	gitfixture.WriteFile(t, dir, "lib/Cargo.toml", "[package]\nname = \"doc-lib\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "lib/src/lib.rs", "#![doc = include_str!(\"../README.md\")]\n")
	gitfixture.WriteFile(t, dir, "lib/README.md", "# Docs\n")
	gitfixture.WriteFile(t, dir, "app/Cargo.toml", "[package]\nname = \"doc-app\"\nversion = \"0.1.0\"\n[dependencies]\ndoc-lib = { path = \"../lib\" }\n")
	gitfixture.WriteFile(t, dir, "app/src/main.rs", "fn main() {}\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)

	plan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"lib/README.md"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)

	var keys []string
	for _, s := range plan.SelectedSteps {
		keys = append(keys, s.Key)
	}
	slices.Sort(keys)
	require.Equal(t, []string{"doc-app-lint", "doc-app-test", "doc-lib-lint", "doc-lib-test"}, keys)
}

func TestDiscoverRustImplicitWorkspaceMembersExcludedTracingAndPatches(t *testing.T) {
	dir := t.TempDir()
	// Subdir workspace with root package, empty members (implicit path member sub),
	// literal member crates/x overriding exclude=["crates"], excluded crate b -> c,
	// and a local [patch.crates-io] entry.
	gitfixture.WriteFile(t, dir, "rs/Cargo.toml", `
[package]
name = "ws-root"
version = "0.1.0"

[workspace]
members = ["crates/x", "other"]
exclude = ["crates", "excluded-b"]

[workspace.dependencies]
other = { path = "other" }

[dependencies]
sub = { path = "sub" }

[patch.crates-io]
patched-dep = { path = "vendored/patched-dep" }
`)
	gitfixture.WriteFile(t, dir, "rs/src/lib.rs", "pub fn root() {}\n")
	gitfixture.WriteFile(t, dir, "rs/other/Cargo.toml", "[package]\nname = \"other\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "rs/other/src/lib.rs", "pub fn other() {}\n")
	gitfixture.WriteFile(t, dir, "rs/sub/Cargo.toml", "[package]\nname = \"sub\"\nversion = \"0.1.0\"\n[dependencies]\nother.workspace = true\n")
	gitfixture.WriteFile(t, dir, "rs/sub/src/lib.rs", "pub fn sub() {}\n")

	gitfixture.WriteFile(t, dir, "rs/crates/x/Cargo.toml", "[package]\nname = \"crate-x\"\nversion = \"0.1.0\"\n[dependencies]\nexcluded-b = { path = \"../../excluded-b\" }\n")
	gitfixture.WriteFile(t, dir, "rs/crates/x/src/lib.rs", "pub fn x() {}\n")
	gitfixture.WriteFile(t, dir, "rs/crates/y/Cargo.toml", "[package]\nname = \"crate-y\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "rs/crates/y/src/lib.rs", "pub fn y() {}\n")

	gitfixture.WriteFile(t, dir, "rs/excluded-b/Cargo.toml", "[package]\nname = \"excluded-b\"\nversion = \"0.1.0\"\n[dependencies]\ntransitive-c = { path = \"../transitive-c\" }\n")
	gitfixture.WriteFile(t, dir, "rs/excluded-b/src/lib.rs", "pub fn b() {}\n")
	gitfixture.WriteFile(t, dir, "rs/transitive-c/Cargo.toml", "[package]\nname = \"transitive-c\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "rs/transitive-c/src/lib.rs", "pub fn c() {}\n")

	gitfixture.WriteFile(t, dir, "rs/vendored/patched-dep/Cargo.toml", "[package]\nname = \"patched-dep\"\nversion = \"0.1.0\"\n")
	gitfixture.WriteFile(t, dir, "rs/vendored/patched-dep/src/lib.rs", "pub fn p() {}\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)

	// Literal member crate-x wins over exclude=["crates"], while crate-y and excluded-b are omitted and recorded.
	findApp(t, g, "crate-x")
	for _, a := range g.Apps {
		require.NotEqual(t, "crate-y", a.Name)
		require.NotEqual(t, "excluded-b", a.Name)
	}
	require.Equal(t, []graph.OmittedApp{
		{Name: "crate-y", Dir: "rs/crates/y", Kind: "rust", Reason: "excluded by Cargo workspace rs/Cargo.toml"},
		{Name: "excluded-b", Dir: "rs/excluded-b", Kind: "rust", Reason: "excluded by Cargo workspace rs/Cargo.toml"},
	}, g.OmittedApps)

	// Implicit member sub watches workspace root configs and traces other.workspace = true.
	subApp := findApp(t, g, "sub")
	require.Contains(t, subApp.Dependencies, "rs/other")
	require.Contains(t, subApp.Dependencies, "rs/vendored/patched-dep")

	otherPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"rs/other/src/lib.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Contains(t, selectedApps(otherPlan), "sub")

	// Deleting missing workspace config files (Cargo.lock, rust-toolchain.toml, .cargo/config.toml, clippy.toml)
	// still selects workspace members including implicit member sub.
	for _, deleted := range []string{"rs/Cargo.lock", "rs/rust-toolchain.toml", "rs/.cargo/config.toml", "rs/clippy.toml"} {
		delPlan, err := graph.Resolve(g, gitdiff.Result{
			Mode:         gitdiff.ModeCI,
			Status:       gitdiff.StatusDiff,
			ChangedPaths: []string{deleted},
		}, graph.ResolveOptions{})
		require.NoError(t, err)
		require.Contains(t, selectedApps(delPlan), "sub", "deleted=%s", deleted)
		require.Contains(t, selectedApps(delPlan), "crate-x", "deleted=%s", deleted)
	}

	// Dependency tracing traverses through excluded-b to transitive-c.
	transPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"rs/transitive-c/src/lib.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Contains(t, selectedApps(transPlan), "crate-x")

	// Editing local [patch.crates-io] crate triggers workspace members.
	patchPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"rs/vendored/patched-dep/src/lib.rs"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Contains(t, selectedApps(patchPlan), "crate-x")
	require.Contains(t, selectedApps(patchPlan), "sub")
}

func TestDiscoverRustUnparsableCargoTomlFailsOpen(t *testing.T) {
	dir := t.TempDir()
	gitfixture.WriteFile(t, dir, "Cargo.toml", "[workspace\nbroken toml\n")
	gitfixture.WriteFile(t, dir, "crates/bad/Cargo.toml", "[package\nname = \"bad\"\n")
	gitfixture.WriteFile(t, dir, "crates/bad/src/lib.rs", "pub fn bad() {}\n")

	g, err := discover.Discover(context.Background(), dir, nil)
	require.NoError(t, err)
	require.Len(t, g.Apps, 2)

	badApp := findApp(t, g, "bad")
	require.Equal(t, "crates/bad", badApp.Dir)

	// Changing broken member Cargo.toml selects the fallback crate with unscoped commands.
	memberPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"crates/bad/Cargo.toml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Equal(t, []string{"bad"}, selectedApps(memberPlan))
	require.Equal(t, "cargo test", memberPlan.SelectedSteps[2].Command)

	// Changing broken root Cargo.toml selects the fallback root target.
	rootPlan, err := graph.Resolve(g, gitdiff.Result{
		Mode:         gitdiff.ModeCI,
		Status:       gitdiff.StatusDiff,
		ChangedPaths: []string{"Cargo.toml"},
	}, graph.ResolveOptions{})
	require.NoError(t, err)
	require.Len(t, rootPlan.SelectedSteps, 3)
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
