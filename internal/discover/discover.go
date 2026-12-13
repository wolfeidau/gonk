package discover

import (
	"bufio"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wolfeidau/gonk/internal/graph"
)

var skippedDirs = map[string]struct{}{
	".git":         {},
	"vendor":       {},
	"node_modules": {},
	"dist":         {},
	"testdata":     {},
}

type rootContext struct {
	absRoot         string
	hasRootGolangCI bool
	hasRootGoWork   bool
	allGoModDirs    []string
}

// Discover scans rootDir for supported project conventions (Go modules in Iteration 1)
// and returns a plain Graph of apps, groups, steps, and watched input globs.
func Discover(ctx context.Context, rootDir string, logger *slog.Logger) (*graph.Graph, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve root dir %q: %w", rootDir, err)
	}

	goModDirs, err := findGoModDirs(ctx, absRoot)
	if err != nil {
		return nil, err
	}

	g := &graph.Graph{
		RootDir:      absRoot,
		GlobalInputs: discoverGlobalInputs(absRoot),
	}

	rc := rootContext{
		absRoot:         absRoot,
		hasRootGolangCI: hasGolangCIConfig(absRoot),
		hasRootGoWork:   fileExists(filepath.Join(absRoot, "go.work")),
		allGoModDirs:    goModDirs,
	}

	appNames := assignAppNames(absRoot, goModDirs)
	for i, dir := range goModDirs {
		addGoModule(g, rc, dir, appNames[i], logger)
	}

	return g, nil
}

func findGoModDirs(ctx context.Context, absRoot string) ([]string, error) {
	var goModDirs []string
	err := filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if p != absRoot && shouldSkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if d.Name() == "go.mod" {
			rel, relErr := filepath.Rel(absRoot, filepath.Dir(p))
			if relErr != nil {
				return relErr
			}
			goModDirs = append(goModDirs, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan repository %q: %w", absRoot, err)
	}

	slices.SortFunc(goModDirs, compareRepoDirs)
	return goModDirs, nil
}

func shouldSkipDir(name string) bool {
	if _, skip := skippedDirs[name]; skip {
		return true
	}
	return strings.HasPrefix(name, ".")
}

func compareRepoDirs(a, b string) int {
	if a == "." && b != "." {
		return -1
	}
	if b == "." && a != "." {
		return 1
	}
	return strings.Compare(a, b)
}

func discoverGlobalInputs(absRoot string) []string {
	var inputs []string
	if dirExists(filepath.Join(absRoot, ".buildkite")) {
		inputs = append(inputs, ".buildkite/**")
	}
	if fileExists(filepath.Join(absRoot, "mise.toml")) {
		inputs = append(inputs, "mise.toml", "mise.lock")
	}
	if fileExists(filepath.Join(absRoot, "aqua.yaml")) {
		inputs = append(inputs, "aqua.yaml", "aqua-checksums.json")
	}
	return inputs
}

func assignAppNames(absRoot string, dirs []string) []string {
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

func addGoModule(g *graph.Graph, rc rootContext, dir, appName string, logger *slog.Logger) {
	modAbsDir := rc.absRoot
	if dir != "." {
		modAbsDir = filepath.Join(rc.absRoot, filepath.FromSlash(dir))
	}

	hasLocalGolangCI := hasGolangCIConfig(modAbsDir)
	hasGoreleaser := fileExists(filepath.Join(modAbsDir, ".goreleaser.yaml")) ||
		fileExists(filepath.Join(modAbsDir, ".goreleaser.yml"))

	baseInclude := goModuleBaseIncludes(rc, dir, modAbsDir)
	baseExclude := goModuleExcludes(rc.allGoModDirs, dir)

	lintCmd, lintInclude := goLintConfig(dir, baseInclude, hasLocalGolangCI, rc.hasRootGolangCI)
	buildCmd, buildInclude := goBuildConfig(dir, baseInclude, hasGoreleaser)

	g.Apps = append(g.Apps, &graph.App{
		Name:   appName,
		Dir:    dir,
		Kind:   "go",
		Source: "discovered",
	})
	g.Groups = append(g.Groups, &graph.Group{
		Key:   appName,
		Label: appName,
	})
	g.Steps = append(g.Steps,
		newGoStep(appName, "lint", dir, lintCmd, lintInclude, baseExclude),
		newGoStep(appName, "test", dir, "go test -race -count=1 ./...", slices.Clone(baseInclude), baseExclude),
		newGoStep(appName, "build", dir, buildCmd, buildInclude, baseExclude),
	)

	logger.Debug("discovered go module", "app", appName, "dir", dir, "goreleaser", hasGoreleaser, "golangci", hasLocalGolangCI || rc.hasRootGolangCI)
}

func goModuleBaseIncludes(rc rootContext, dir, modAbsDir string) []string {
	inc := []string{
		prefixGlob(dir, "**/*.go"),
		prefixGlob(dir, "go.{mod,sum}"),
	}
	if rc.hasRootGoWork {
		inc = append(inc, "go.work", "go.work.sum")
	}
	if dir != "." {
		if fileExists(filepath.Join(modAbsDir, "mise.toml")) || fileExists(filepath.Join(modAbsDir, "mise.lock")) {
			inc = append(inc, prefixGlob(dir, "mise.toml"), prefixGlob(dir, "mise.lock"))
		}
		if fileExists(filepath.Join(modAbsDir, "aqua.yaml")) || fileExists(filepath.Join(modAbsDir, "aqua-checksums.json")) {
			inc = append(inc, prefixGlob(dir, "aqua.yaml"), prefixGlob(dir, "aqua-checksums.json"))
		}
	}
	return inc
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

func newGoStep(appName, action, dir, command string, include, exclude []string) *graph.Step {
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

func prefixGlob(dir, pattern string) string {
	if dir == "" || dir == "." {
		return pattern
	}
	return dir + "/" + pattern
}

func sanitizeKey(s string) string {
	var b strings.Builder
	for _, r := range strings.ToLower(s) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '-', r == '_':
			b.WriteRune(r)
		default:
			b.WriteByte('-')
		}
	}
	out := strings.Trim(b.String(), "-")
	if out == "" {
		return "app"
	}
	return out
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
