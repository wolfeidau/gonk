package discover

import (
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wolfeidau/gonk/internal/graph"
)

var skippedDirs = map[string]struct{}{
	".git":         {},
	".terraform":   {},
	"vendor":       {},
	"node_modules": {},
	"dist":         {},
	"testdata":     {},
}

type repoScan struct {
	absRoot         string
	goModDirs       []string
	terraformDirs   []string
	packageJSONDirs []string
	cargoTomlDirs   []string
}

// Discover scans rootDir for supported project conventions (Go, Terraform, and Bun)
// and returns a plain Graph of apps, groups, steps, and watched input globs.
func Discover(ctx context.Context, rootDir string, logger *slog.Logger) (*graph.Graph, error) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve root dir %q: %w", rootDir, err)
	}
	if resolved, symErr := filepath.EvalSymlinks(absRoot); symErr == nil {
		absRoot = resolved
	}

	scan, err := scanRepo(ctx, absRoot)
	if err != nil {
		return nil, err
	}

	g := &graph.Graph{
		RootDir:      absRoot,
		GlobalInputs: discoverGlobalInputs(absRoot),
	}

	usedNames := make(map[string]struct{})
	discoverGo(ctx, g, scan, usedNames, logger)
	discoverTerraform(g, scan, usedNames, logger)
	discoverBun(g, scan, usedNames, logger)
	discoverRust(g, scan, usedNames, logger)

	return g, nil
}

func scanRepo(ctx context.Context, absRoot string) (*repoScan, error) {
	scan := &repoScan{absRoot: absRoot}
	tfSeen := make(map[string]struct{})

	err := filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if p != absRoot && shouldSkipDir(p, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		return recordMarkerFile(absRoot, p, d.Name(), scan, tfSeen)
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan repository %q: %w", absRoot, err)
	}

	slices.SortFunc(scan.goModDirs, compareRepoDirs)
	slices.SortFunc(scan.terraformDirs, compareRepoDirs)
	slices.SortFunc(scan.packageJSONDirs, compareRepoDirs)
	slices.SortFunc(scan.cargoTomlDirs, compareRepoDirs)
	return scan, nil
}

func recordMarkerFile(absRoot, fullPath, name string, scan *repoScan, tfSeen map[string]struct{}) error {
	rel, err := filepath.Rel(absRoot, filepath.Dir(fullPath))
	if err != nil {
		return err
	}
	dir := filepath.ToSlash(rel)

	switch {
	case name == "go.mod":
		scan.goModDirs = append(scan.goModDirs, dir)
	case name == "package.json":
		scan.packageJSONDirs = append(scan.packageJSONDirs, dir)
	case name == "Cargo.toml":
		scan.cargoTomlDirs = append(scan.cargoTomlDirs, dir)
	case strings.HasSuffix(name, ".tf") || strings.HasSuffix(name, ".tf.json"):
		if _, ok := tfSeen[dir]; !ok {
			tfSeen[dir] = struct{}{}
			scan.terraformDirs = append(scan.terraformDirs, dir)
		}
	}
	return nil
}

func shouldSkipDir(fullPath, name string) bool {
	if _, skip := skippedDirs[name]; skip {
		return true
	}
	if name == "target" && fileExists(filepath.Join(filepath.Dir(fullPath), "Cargo.toml")) {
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
	return inputs
}

func reserveUniqueName(baseName, relDir, kind string, used map[string]struct{}) string {
	candidate := sanitizeKey(baseName)
	if _, exists := used[candidate]; !exists {
		used[candidate] = struct{}{}
		return candidate
	}
	if relDir != "." {
		candidate = sanitizeKey(strings.ReplaceAll(relDir, "/", "-"))
		if _, exists := used[candidate]; !exists {
			used[candidate] = struct{}{}
			return candidate
		}
	}
	candidate = sanitizeKey(candidate + "-" + kind)
	used[candidate] = struct{}{}
	return candidate
}

// appToolInputs resolves tool-pin files (mise.toml/mise.lock and aqua.yaml/aqua-checksums.json)
// scoped to the app itself, falling back to wsRoot (if non-empty) and finally repo root.
// An app with its own mise.toml is isolated from root mise.toml edits.
func appToolInputs(absRoot, dir, wsRoot string) []string {
	var inputs []string
	inputs = appendUnique(inputs, scopedToolPair(absRoot, dir, wsRoot, "mise.toml", "mise.lock")...)
	inputs = appendUnique(inputs, scopedToolPair(absRoot, dir, wsRoot, "aqua.yaml", "aqua-checksums.json")...)
	return inputs
}

func scopedToolPair(absRoot, dir, wsRoot, primary, lockfile string) []string {
	candidates := []string{dir}
	if wsRoot != "" && wsRoot != dir {
		candidates = append(candidates, wsRoot)
	}
	if dir != "." && wsRoot != "." {
		candidates = append(candidates, ".")
	}
	for _, cand := range candidates {
		absDir := repoAbsDir(absRoot, cand)
		if fileExists(filepath.Join(absDir, primary)) || fileExists(filepath.Join(absDir, lockfile)) {
			return []string{prefixGlob(cand, primary), prefixGlob(cand, lockfile)}
		}
	}
	return nil
}

func repoAbsDir(absRoot, relDir string) string {
	if relDir == "" || relDir == "." {
		return absRoot
	}
	return filepath.Join(absRoot, filepath.FromSlash(relDir))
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

func appendUnique(dst []string, items ...string) []string {
	seen := make(map[string]struct{}, len(dst))
	for _, x := range dst {
		seen[x] = struct{}{}
	}
	for _, x := range items {
		if x == "" {
			continue
		}
		if _, ok := seen[x]; ok {
			continue
		}
		seen[x] = struct{}{}
		dst = append(dst, x)
	}
	return dst
}

func fileExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && !info.IsDir()
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
