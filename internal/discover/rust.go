package discover

import (
	"fmt"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"

	"github.com/wolfeidau/gonk/internal/graph"
)

type cargoManifest struct {
	Package           *cargoPackage              `toml:"package"`
	Workspace         *cargoWorkspace            `toml:"workspace"`
	Dependencies      map[string]cargoDepSpec    `toml:"dependencies"`
	DevDependencies   map[string]cargoDepSpec    `toml:"dev-dependencies"`
	BuildDependencies map[string]cargoDepSpec    `toml:"build-dependencies"`
	Target            map[string]cargoTargetDeps `toml:"target"`
}

type cargoPackage struct {
	Name string `toml:"name"`
}

type cargoWorkspace struct {
	Members      []string                `toml:"members"`
	Exclude      []string                `toml:"exclude"`
	Dependencies map[string]cargoDepSpec `toml:"dependencies"`
}

type cargoTargetDeps struct {
	Dependencies      map[string]cargoDepSpec `toml:"dependencies"`
	DevDependencies   map[string]cargoDepSpec `toml:"dev-dependencies"`
	BuildDependencies map[string]cargoDepSpec `toml:"build-dependencies"`
}

type cargoDepSpec struct {
	Path      string
	Package   string
	Workspace bool
}

func (d *cargoDepSpec) UnmarshalTOML(data any) error {
	m, ok := data.(map[string]any)
	if !ok {
		return nil
	}
	if v, ok := m["path"].(string); ok {
		d.Path = v
	}
	if v, ok := m["package"].(string); ok {
		d.Package = v
	}
	if v, ok := m["workspace"].(bool); ok {
		d.Workspace = v
	}
	return nil
}

type rustCrate struct {
	dir         string
	pkgName     string
	manifest    cargoManifest
	wsRoot      string
	inWorkspace bool
}

func discoverRust(g *graph.Graph, scan *repoScan, usedNames map[string]struct{}, logger *slog.Logger) {
	if len(scan.cargoTomlDirs) == 0 {
		return
	}

	parsed := loadCargoManifests(scan)
	if len(parsed) == 0 {
		return
	}

	crates := collectRustCrates(scan.cargoTomlDirs, parsed)
	if len(crates) == 0 {
		return
	}

	crateByDir := make(map[string]*rustCrate, len(crates))
	allCrateDirs := make([]string, 0, len(crates))
	for _, rc := range crates {
		crateByDir[rc.dir] = rc
		allCrateDirs = append(allCrateDirs, rc.dir)
	}

	for _, rc := range crates {
		baseName := rc.pkgName
		if baseName == "" {
			if rc.dir == "." {
				baseName = filepath.Base(scan.absRoot)
			} else {
				baseName = path.Base(rc.dir)
			}
		}
		appName := reserveUniqueName(baseName, rc.dir, "rust", usedNames)
		addRustCrate(g, scan.absRoot, rc, parsed, crateByDir, allCrateDirs, appName, logger)
	}
}

func loadCargoManifests(scan *repoScan) map[string]cargoManifest {
	parsed := make(map[string]cargoManifest, len(scan.cargoTomlDirs))
	for _, dir := range scan.cargoTomlDirs {
		fullPath := filepath.Join(repoAbsDir(scan.absRoot, dir), "Cargo.toml")
		data, err := os.ReadFile(fullPath) //nolint:gosec // Cargo.toml path is discovered inside the scanned repository root
		if err != nil {
			continue
		}
		var m cargoManifest
		if _, err := toml.Decode(string(data), &m); err != nil {
			continue
		}
		parsed[dir] = m
	}
	return parsed
}

func collectRustCrates(cargoDirs []string, parsed map[string]cargoManifest) []*rustCrate {
	workspaces := make(map[string]*cargoWorkspace)
	for _, dir := range cargoDirs {
		if m, ok := parsed[dir]; ok && m.Workspace != nil {
			workspaces[dir] = m.Workspace
		}
	}

	var crates []*rustCrate
	for _, dir := range cargoDirs {
		m, ok := parsed[dir]
		if !ok || m.Package == nil || strings.TrimSpace(m.Package.Name) == "" {
			continue
		}
		wsRoot, inWS, excluded := resolveRustWorkspace(dir, m, workspaces)
		if excluded {
			continue
		}
		crates = append(crates, &rustCrate{
			dir:         dir,
			pkgName:     strings.TrimSpace(m.Package.Name),
			manifest:    m,
			wsRoot:      wsRoot,
			inWorkspace: inWS,
		})
	}
	return crates
}

func resolveRustWorkspace(dir string, m cargoManifest, workspaces map[string]*cargoWorkspace) (wsRoot string, inWS, excluded bool) {
	if m.Workspace != nil {
		return dir, true, false
	}

	bestWS := ""
	bestDepth := -1
	bestExcluded := false
	for candidate, ws := range workspaces {
		if candidate == dir {
			continue
		}
		rel, ok := relativeToWorkspaceRoot(candidate, dir)
		if !ok {
			continue
		}
		depth := repoDirDepth(candidate)
		if depth <= bestDepth {
			continue
		}
		if matchesCargoExclude(rel, ws.Exclude) {
			bestWS = candidate
			bestDepth = depth
			bestExcluded = true
			continue
		}
		if matchesWorkspacePatterns(rel, ws.Members) {
			bestWS = candidate
			bestDepth = depth
			bestExcluded = false
		}
	}

	if bestExcluded {
		return "", false, true
	}
	if bestWS != "" {
		return bestWS, true, false
	}
	return dir, false, false
}

func repoDirDepth(dir string) int {
	if dir == "." {
		return 0
	}
	return strings.Count(dir, "/") + 1
}

func matchesCargoExclude(rel string, patterns []string) bool {
	for _, pat := range patterns {
		clean := strings.TrimSuffix(pat, "/")
		if clean == "" {
			continue
		}
		if matchesWorkspacePatterns(rel, []string{clean, clean + "/**"}) {
			return true
		}
	}
	return false
}

func addRustCrate(
	g *graph.Graph,
	absRoot string,
	rc *rustCrate,
	parsed map[string]cargoManifest,
	crateByDir map[string]*rustCrate,
	allCrateDirs []string,
	appName string,
	logger *slog.Logger,
) {
	depDirs := traceRustLocalDeps(absRoot, rc, parsed, crateByDir)
	baseInclude := rustBaseIncludes(absRoot, rc, depDirs)
	baseExclude := rustExcludes(rc.dir, depDirs, allCrateDirs)

	fmtInclude := slices.Clone(baseInclude)
	fmtInclude = appendUnique(fmtInclude, rustConfigInputs(absRoot, rc, "rustfmt.toml", ".rustfmt.toml")...)

	lintInclude := slices.Clone(baseInclude)
	lintInclude = appendUnique(lintInclude, rustConfigInputs(absRoot, rc, "clippy.toml", ".clippy.toml")...)

	fmtCmd, lintCmd, testCmd := rustStepCommands(rc)

	g.Apps = append(g.Apps, &graph.App{
		Name:         appName,
		Dir:          rc.dir,
		Kind:         "rust",
		Source:       "discovered",
		Dependencies: depDirs,
	})
	g.Groups = append(g.Groups, &graph.Group{
		Key:   appName,
		Label: appName,
	})
	g.Steps = append(g.Steps,
		newConventionStep(appName, "fmt", rc.dir, fmtCmd, fmtInclude, baseExclude),
		newConventionStep(appName, "lint", rc.dir, lintCmd, lintInclude, baseExclude),
		newConventionStep(appName, "test", rc.dir, testCmd, slices.Clone(baseInclude), baseExclude),
	)

	logger.Debug("discovered rust crate",
		"app", appName,
		"package", rc.pkgName,
		"dir", rc.dir,
		"workspace", rc.inWorkspace,
		"deps", len(depDirs),
	)
}

func rustStepCommands(rc *rustCrate) (fmtCmd, lintCmd, testCmd string) {
	if rc.inWorkspace {
		return fmt.Sprintf("cargo fmt -p %s --check", rc.pkgName),
			fmt.Sprintf("cargo clippy -p %s --all-targets -- -D warnings", rc.pkgName),
			fmt.Sprintf("cargo test -p %s", rc.pkgName)
	}
	return "cargo fmt --check",
		"cargo clippy --all-targets -- -D warnings",
		"cargo test"
}

func traceRustLocalDeps(
	absRoot string,
	start *rustCrate,
	parsed map[string]cargoManifest,
	crateByDir map[string]*rustCrate,
) []string {
	visited := map[string]struct{}{start.dir: {}}
	queue := []*rustCrate{start}
	var depDirs []string

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		var wsDeps map[string]cargoDepSpec
		if curr.inWorkspace {
			if wsManifest, ok := parsed[curr.wsRoot]; ok && wsManifest.Workspace != nil {
				wsDeps = wsManifest.Workspace.Dependencies
			}
		}

		for _, targetDir := range directRustDepDirs(absRoot, curr, wsDeps) {
			if _, seen := visited[targetDir]; seen {
				continue
			}
			visited[targetDir] = struct{}{}
			depDirs = append(depDirs, targetDir)
			if depCrate, ok := crateByDir[targetDir]; ok {
				queue = append(queue, depCrate)
			}
		}
	}

	slices.Sort(depDirs)
	return depDirs
}

func directRustDepDirs(absRoot string, rc *rustCrate, wsDeps map[string]cargoDepSpec) []string {
	var deps []string
	seen := make(map[string]struct{})
	addDep := func(baseDir, relPath string) {
		target, ok := resolveLocalRustDepDir(absRoot, baseDir, relPath)
		if !ok {
			return
		}
		if _, dup := seen[target]; dup {
			return
		}
		seen[target] = struct{}{}
		deps = append(deps, target)
	}

	for _, table := range allCargoDepTables(rc.manifest) {
		for depKey, spec := range table {
			if spec.Path != "" {
				addDep(rc.dir, spec.Path)
				continue
			}
			if spec.Workspace && len(wsDeps) > 0 {
				if wsSpec, ok := wsDeps[depKey]; ok && wsSpec.Path != "" {
					addDep(rc.wsRoot, wsSpec.Path)
				}
			}
		}
	}
	return deps
}

func allCargoDepTables(m cargoManifest) []map[string]cargoDepSpec {
	tables := []map[string]cargoDepSpec{
		m.Dependencies,
		m.DevDependencies,
		m.BuildDependencies,
	}
	targetKeys := make([]string, 0, len(m.Target))
	for k := range m.Target {
		targetKeys = append(targetKeys, k)
	}
	slices.Sort(targetKeys)
	for _, k := range targetKeys {
		t := m.Target[k]
		tables = append(tables, t.Dependencies, t.DevDependencies, t.BuildDependencies)
	}
	return tables
}

func resolveLocalRustDepDir(absRoot, baseRelDir, depPath string) (string, bool) {
	resolved := filepath.Clean(filepath.Join(repoAbsDir(absRoot, baseRelDir), filepath.FromSlash(depPath)))
	if !dirExists(resolved) {
		return "", false
	}
	rel, err := filepath.Rel(absRoot, resolved)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func rustBaseIncludes(absRoot string, rc *rustCrate, depDirs []string) []string {
	inc := []string{prefixGlob(rc.dir, "**")}

	wsToolRoot := ""
	if rc.inWorkspace {
		wsToolRoot = rc.wsRoot
	}
	inc = appendUnique(inc, appToolInputs(absRoot, rc.dir, wsToolRoot)...)

	if rc.inWorkspace && rc.wsRoot != rc.dir {
		inc = appendUnique(inc, prefixGlob(rc.wsRoot, "Cargo.toml"))
		if fileExists(filepath.Join(repoAbsDir(absRoot, rc.wsRoot), "Cargo.lock")) {
			inc = appendUnique(inc, prefixGlob(rc.wsRoot, "Cargo.lock"))
		}
	}

	inc = appendUnique(inc, rustCargoDirInputs(absRoot, rc)...)
	inc = appendUnique(inc, rustConfigInputs(absRoot, rc, "rust-toolchain", "rust-toolchain.toml")...)

	for _, depDir := range depDirs {
		inc = appendUnique(inc, prefixGlob(depDir, "**"))
	}
	return inc
}

func rustCargoDirInputs(absRoot string, rc *rustCrate) []string {
	var inputs []string
	for _, cand := range rustScopeDirs(rc) {
		if dirExists(filepath.Join(repoAbsDir(absRoot, cand), ".cargo")) {
			inputs = appendUnique(inputs, prefixGlob(cand, ".cargo/**"))
		}
	}
	return inputs
}

func rustConfigInputs(absRoot string, rc *rustCrate, filenames ...string) []string {
	var inputs []string
	for _, cand := range rustScopeDirs(rc) {
		absCand := repoAbsDir(absRoot, cand)
		for _, name := range filenames {
			if fileExists(filepath.Join(absCand, name)) {
				inputs = appendUnique(inputs, prefixGlob(cand, name))
			}
		}
	}
	return inputs
}

func rustScopeDirs(rc *rustCrate) []string {
	dirs := []string{rc.dir}
	if rc.inWorkspace && rc.wsRoot != rc.dir {
		dirs = append(dirs, rc.wsRoot)
	}
	if rc.dir != "." && (!rc.inWorkspace || rc.wsRoot != ".") {
		dirs = append(dirs, ".")
	}
	return dirs
}

func rustExcludes(dir string, depDirs, allCrateDirs []string) []string {
	watched := make(map[string]struct{}, 1+len(depDirs))
	watched[dir] = struct{}{}
	exc := []string{
		prefixGlob(dir, "**/*.md"),
		prefixGlob(dir, "**/target/**"),
	}
	for _, depDir := range depDirs {
		watched[depDir] = struct{}{}
		exc = appendUnique(exc,
			prefixGlob(depDir, "**/*.md"),
			prefixGlob(depDir, "**/target/**"),
		)
	}

	// Exclude nested sibling crates inside any watched crate directory unless
	// that nested crate is itself watched.
	for _, other := range allCrateDirs {
		if _, isWatched := watched[other]; isWatched {
			continue
		}
		for w := range watched {
			if w == "." || strings.HasPrefix(other, w+"/") {
				exc = appendUnique(exc, other+"/**")
				break
			}
		}
	}
	slices.Sort(exc)
	return exc
}
