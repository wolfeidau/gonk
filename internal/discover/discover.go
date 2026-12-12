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

	var goModDirs []string
	err = filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			name := d.Name()
			if p != absRoot {
				if _, skip := skippedDirs[name]; skip || strings.HasPrefix(name, ".") {
					return filepath.SkipDir
				}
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

	slices.SortFunc(goModDirs, func(a, b string) int {
		if a == "." && b != "." {
			return -1
		}
		if b == "." && a != "." {
			return 1
		}
		return strings.Compare(a, b)
	})

	g := &graph.Graph{
		RootDir: absRoot,
	}

	if dirExists(filepath.Join(absRoot, ".buildkite")) {
		g.GlobalInputs = append(g.GlobalInputs, ".buildkite/**")
	}
	if fileExists(filepath.Join(absRoot, "aqua.yaml")) {
		g.GlobalInputs = append(g.GlobalInputs, "aqua.yaml", "aqua-checksums.json")
	}

	hasRootGolangCI := fileExists(filepath.Join(absRoot, ".golangci.yml")) ||
		fileExists(filepath.Join(absRoot, ".golangci.yaml"))
	hasRootGoWork := fileExists(filepath.Join(absRoot, "go.work"))

	// Derive unique app names before creating steps.
	rawNames := make([]string, len(goModDirs))
	nameCounts := make(map[string]int, len(goModDirs))
	for i, dir := range goModDirs {
		name := deriveGoAppName(absRoot, dir)
		rawNames[i] = name
		nameCounts[name]++
	}

	for i, dir := range goModDirs {
		appName := rawNames[i]
		if nameCounts[appName] > 1 && dir != "." {
			appName = sanitizeKey(strings.ReplaceAll(dir, "/", "-"))
		}

		modAbsDir := absRoot
		if dir != "." {
			modAbsDir = filepath.Join(absRoot, filepath.FromSlash(dir))
		}

		hasLocalGolangCI := fileExists(filepath.Join(modAbsDir, ".golangci.yml")) ||
			fileExists(filepath.Join(modAbsDir, ".golangci.yaml"))
		hasGoreleaser := fileExists(filepath.Join(modAbsDir, ".goreleaser.yaml")) ||
			fileExists(filepath.Join(modAbsDir, ".goreleaser.yml"))
		hasLocalAqua := dir != "." && (fileExists(filepath.Join(modAbsDir, "aqua.yaml")) ||
			fileExists(filepath.Join(modAbsDir, "aqua-checksums.json")))

		baseInclude := []string{
			prefixGlob(dir, "**/*.go"),
			prefixGlob(dir, "go.{mod,sum}"),
		}
		if hasRootGoWork {
			baseInclude = append(baseInclude, "go.work", "go.work.sum")
		}
		if hasLocalAqua {
			baseInclude = append(baseInclude,
				prefixGlob(dir, "aqua.yaml"),
				prefixGlob(dir, "aqua-checksums.json"),
			)
		}

		baseExclude := []string{
			prefixGlob(dir, "**/*.md"),
		}
		// Exclude nested Go modules from a parent module's recursive glob so
		// edits in examples/go-app do not trigger the root module.
		for _, other := range goModDirs {
			if other == dir {
				continue
			}
			if dir == "." {
				baseExclude = append(baseExclude, other+"/**")
			} else if strings.HasPrefix(other, dir+"/") {
				baseExclude = append(baseExclude, other+"/**")
			}
		}

		lintCmd := "go vet ./..."
		lintInclude := slices.Clone(baseInclude)
		if hasLocalGolangCI || hasRootGolangCI {
			lintCmd = "golangci-lint run ./..."
			if hasLocalGolangCI {
				lintInclude = append(lintInclude, prefixGlob(dir, ".golangci.{yml,yaml}"))
			}
			if hasRootGolangCI && dir != "." {
				lintInclude = append(lintInclude, ".golangci.{yml,yaml}")
			}
		}

		buildCmd := "go build ./..."
		buildInclude := slices.Clone(baseInclude)
		if hasGoreleaser {
			buildCmd = "goreleaser release --snapshot --clean"
			buildInclude = append(buildInclude, prefixGlob(dir, ".goreleaser.{yml,yaml}"))
		}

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
			&graph.Step{
				Key:     appName + "-lint",
				Label:   appName + ": lint",
				App:     appName,
				Group:   appName,
				Dir:     dir,
				Command: lintCmd,
				Inputs: graph.Inputs{
					Include: lintInclude,
					Exclude: slices.Clone(baseExclude),
				},
				Source: "convention",
			},
			&graph.Step{
				Key:     appName + "-test",
				Label:   appName + ": test",
				App:     appName,
				Group:   appName,
				Dir:     dir,
				Command: "go test -race -count=1 ./...",
				Inputs: graph.Inputs{
					Include: slices.Clone(baseInclude),
					Exclude: slices.Clone(baseExclude),
				},
				Source: "convention",
			},
			&graph.Step{
				Key:     appName + "-build",
				Label:   appName + ": build",
				App:     appName,
				Group:   appName,
				Dir:     dir,
				Command: buildCmd,
				Inputs: graph.Inputs{
					Include: buildInclude,
					Exclude: slices.Clone(baseExclude),
				},
				Source: "convention",
			},
		)

		logger.Debug("discovered go module", "app", appName, "dir", dir, "goreleaser", hasGoreleaser, "golangci", hasLocalGolangCI || hasRootGolangCI)
	}

	return g, nil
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
	f, err := os.Open(goModFile)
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
