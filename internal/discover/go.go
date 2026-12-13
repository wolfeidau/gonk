package discover

import (
	"bufio"
	"bytes"
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wolfeidau/gonk/internal/graph"
)

type goRootContext struct {
	absRoot         string
	hasRootGolangCI bool
	hasRootGoWork   bool
	allGoModDirs    []string
}

func discoverGo(ctx context.Context, g *graph.Graph, scan *repoScan, usedNames map[string]struct{}, logger *slog.Logger) {
	if len(scan.goModDirs) == 0 {
		return
	}

	rc := goRootContext{
		absRoot:         scan.absRoot,
		hasRootGolangCI: hasGolangCIConfig(scan.absRoot),
		hasRootGoWork:   fileExists(filepath.Join(scan.absRoot, "go.work")),
		allGoModDirs:    scan.goModDirs,
	}

	rawNames := countGoAppNames(scan.absRoot, scan.goModDirs)
	for i, dir := range scan.goModDirs {
		name := rawNames[i]
		appName := reserveUniqueName(name, dir, "go", usedNames)
		addGoModule(ctx, g, rc, dir, appName, logger)
	}
}

func countGoAppNames(absRoot string, dirs []string) []string {
	rawNames := make([]string, len(dirs))
	counts := make(map[string]int, len(dirs))
	for i, dir := range dirs {
		name := deriveGoAppName(absRoot, dir)
		rawNames[i] = name
		counts[name]++
	}
	for i, dir := range dirs {
		if counts[rawNames[i]] > 1 && dir != "." {
			rawNames[i] = sanitizeKey(strings.ReplaceAll(dir, "/", "-"))
		}
	}
	return rawNames
}

func addGoModule(ctx context.Context, g *graph.Graph, rc goRootContext, dir, appName string, logger *slog.Logger) {
	modAbsDir := repoAbsDir(rc.absRoot, dir)
	hasLocalGolangCI := hasGolangCIConfig(modAbsDir)
	hasGoreleaser := fileExists(filepath.Join(modAbsDir, ".goreleaser.yaml")) ||
		fileExists(filepath.Join(modAbsDir, ".goreleaser.yml"))

	depDirs := traceGoLocalDeps(ctx, rc.absRoot, modAbsDir, logger)
	baseInclude := goModuleBaseIncludes(rc, dir, modAbsDir, depDirs)
	baseExclude := goModuleExcludes(rc.allGoModDirs, dir)

	lintCmd, lintInclude := goLintConfig(dir, baseInclude, hasLocalGolangCI, rc.hasRootGolangCI)
	buildCmd, buildInclude := goBuildConfig(dir, baseInclude, hasGoreleaser)

	g.Apps = append(g.Apps, &graph.App{
		Name:         appName,
		Dir:          dir,
		Kind:         "go",
		Source:       "discovered",
		Dependencies: depDirs,
	})
	g.Groups = append(g.Groups, &graph.Group{
		Key:   appName,
		Label: appName,
	})
	g.Steps = append(g.Steps,
		newConventionStep(appName, "lint", dir, lintCmd, lintInclude, baseExclude),
		newConventionStep(appName, "test", dir, "go test -race -count=1 ./...", slices.Clone(baseInclude), baseExclude),
		newConventionStep(appName, "build", dir, buildCmd, buildInclude, baseExclude),
	)

	logger.Debug("discovered go module",
		"app", appName,
		"dir", dir,
		"goreleaser", hasGoreleaser,
		"golangci", hasLocalGolangCI || rc.hasRootGolangCI,
		"deps", len(depDirs),
	)
}

// traceGoLocalDeps uses `go list -e -deps` to discover packages outside modAbsDir
// that still reside inside absRoot (e.g. local replace directives or go.work modules).
func traceGoLocalDeps(ctx context.Context, absRoot, modAbsDir string, logger *slog.Logger) []string {
	cmd := exec.CommandContext(ctx, "go", "list", "-e", "-deps", "-f", "{{.Dir}}", "./...")
	cmd.Dir = modAbsDir
	cmd.Env = append(os.Environ(), "GOPROXY=off")

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		logger.Debug("go list -deps skipped", "dir", modAbsDir, "err", err, "stderr", strings.TrimSpace(stderr.String()))
		return nil
	}

	return extractLocalDepDirs(absRoot, modAbsDir, stdout.String())
}

func extractLocalDepDirs(absRoot, modAbsDir, output string) []string {
	cleanRoot := filepath.Clean(absRoot)
	cleanMod := filepath.Clean(modAbsDir)

	var deps []string
	seen := make(map[string]struct{})
	for line := range strings.SplitSeq(output, "\n") {
		depAbs := strings.TrimSpace(line)
		if depAbs == "" {
			continue
		}
		rel, ok := externalRepoRelDir(cleanRoot, cleanMod, depAbs)
		if !ok {
			continue
		}
		if _, dup := seen[rel]; dup {
			continue
		}
		seen[rel] = struct{}{}
		deps = append(deps, rel)
	}
	slices.Sort(deps)
	return deps
}

func externalRepoRelDir(cleanRoot, cleanMod, depAbs string) (string, bool) {
	cleanDep := filepath.Clean(depAbs)
	// Skip packages inside the module itself (already covered by module globs).
	if cleanDep == cleanMod || strings.HasPrefix(cleanDep, cleanMod+string(filepath.Separator)) {
		return "", false
	}
	rel, err := filepath.Rel(cleanRoot, cleanDep)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func goModuleBaseIncludes(rc goRootContext, dir, modAbsDir string, depDirs []string) []string {
	inc := []string{
		prefixGlob(dir, "**/*.go"),
		prefixGlob(dir, "go.{mod,sum}"),
	}
	if rc.hasRootGoWork {
		inc = appendUnique(inc, "go.work", "go.work.sum")
	}
	inc = appendUnique(inc, localToolInputs(dir, modAbsDir)...)

	for _, depDir := range depDirs {
		inc = appendUnique(inc, prefixGlob(depDir, "**/*.go"))
		if modRoot := owningGoModDir(rc.allGoModDirs, depDir); modRoot != "" {
			inc = appendUnique(inc, prefixGlob(modRoot, "go.{mod,sum}"))
		}
	}
	return inc
}

func owningGoModDir(allGoModDirs []string, relDir string) string {
	best := ""
	for _, modDir := range allGoModDirs {
		if modDir == relDir || (modDir != "." && strings.HasPrefix(relDir, modDir+"/")) || modDir == "." {
			if best == "" || len(modDir) > len(best) {
				best = modDir
			}
		}
	}
	return best
}

func goModuleExcludes(allDirs []string, dir string) []string {
	exc := []string{prefixGlob(dir, "**/*.md")}
	// Exclude nested Go modules from a parent module's recursive glob so
	// edits in examples/go-app do not trigger the root module.
	for _, other := range allDirs {
		if other == dir {
			continue
		}
		if dir == "." || strings.HasPrefix(other, dir+"/") {
			exc = append(exc, other+"/**")
		}
	}
	return exc
}

func goLintConfig(dir string, baseInclude []string, hasLocal, hasRoot bool) (string, []string) {
	inc := slices.Clone(baseInclude)
	if !hasLocal && !hasRoot {
		return "go vet ./...", inc
	}
	if hasLocal {
		inc = append(inc, prefixGlob(dir, ".golangci.{yml,yaml}"))
	}
	if hasRoot && dir != "." {
		inc = append(inc, ".golangci.{yml,yaml}")
	}
	return "golangci-lint run ./...", inc
}

func goBuildConfig(dir string, baseInclude []string, hasGoreleaser bool) (string, []string) {
	inc := slices.Clone(baseInclude)
	if !hasGoreleaser {
		return "go build ./...", inc
	}
	inc = append(inc, prefixGlob(dir, ".goreleaser.{yml,yaml}"))
	return "goreleaser release --snapshot --clean", inc
}

func newConventionStep(appName, action, dir, command string, include, exclude []string) *graph.Step {
	return &graph.Step{
		Key:     appName + "-" + action,
		Label:   appName + ": " + action,
		App:     appName,
		Group:   appName,
		Dir:     dir,
		Command: command,
		Inputs: graph.Inputs{
			Include: include,
			Exclude: slices.Clone(exclude),
		},
		Source: "convention",
	}
}

func hasGolangCIConfig(dir string) bool {
	return fileExists(filepath.Join(dir, ".golangci.yml")) ||
		fileExists(filepath.Join(dir, ".golangci.yaml"))
}

func deriveGoAppName(absRoot, relDir string) string {
	if relDir != "." {
		return sanitizeKey(path.Base(relDir))
	}
	if modPath := parseGoModPath(filepath.Join(absRoot, "go.mod")); modPath != "" {
		return sanitizeKey(path.Base(modPath))
	}
	return sanitizeKey(filepath.Base(absRoot))
}

func parseGoModPath(goModFile string) string {
	f, err := os.Open(goModFile) //nolint:gosec // goModFile is discovered inside the scanned repository root
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if after, ok := strings.CutPrefix(line, "module "); ok {
			fields := strings.Fields(after)
			if len(fields) > 0 {
				return strings.Trim(fields[0], `"`)
			}
		}
	}
	return ""
}
