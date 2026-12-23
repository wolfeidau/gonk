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
	Package           *cargoPackage                      `toml:"package"`
	Workspace         *cargoWorkspace                    `toml:"workspace"`
	Dependencies      map[string]cargoDepSpec            `toml:"dependencies"`
	DevDependencies   map[string]cargoDepSpec            `toml:"dev-dependencies"`
	BuildDependencies map[string]cargoDepSpec            `toml:"build-dependencies"`
	Target            map[string]cargoTargetDeps         `toml:"target"`
	Patch             map[string]map[string]cargoDepSpec `toml:"patch"`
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
	excluded    bool
}

func discoverRust(g *graph.Graph, scan *repoScan, usedNames map[string]struct{}, logger *slog.Logger) {
	if len(scan.cargoTomlDirs) == 0 {
		return
	}

	parsed, failed := loadCargoManifests(scan, logger)
	allCrates := collectRustCrates(scan.absRoot, scan.cargoTomlDirs, parsed, failed, logger)
	if len(allCrates) == 0 {
		return
	}

	// Keep excluded crates in crateByDir so dependency tracing still traverses through them.
	crateByDir := make(map[string]*rustCrate, len(allCrates))
	allCrateDirs := make([]string, 0, len(allCrates))
	for _, rc := range allCrates {
		crateByDir[rc.dir] = rc
		allCrateDirs = append(allCrateDirs, rc.dir)
	}

	for _, rc := range allCrates {
		if rc.excluded {
			g.OmittedApps = append(g.OmittedApps, graph.OmittedApp{
				Name:   rc.pkgName,
				Dir:    rc.dir,
				Kind:   "rust",
				Reason: fmt.Sprintf("excluded by Cargo workspace %s", cargoManifestRelPath(rc.wsRoot)),
			})
			continue
		}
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

func loadCargoManifests(scan *repoScan, logger *slog.Logger) (map[string]cargoManifest, map[string]error) {
	parsed := make(map[string]cargoManifest, len(scan.cargoTomlDirs))
	failed := make(map[string]error)
	for _, dir := range scan.cargoTomlDirs {
		fullPath := filepath.Join(repoAbsDir(scan.absRoot, dir), "Cargo.toml")
		data, err := os.ReadFile(fullPath) //nolint:gosec // Cargo.toml path is discovered inside the scanned repository root
		if err != nil {
			logger.Warn("failed to read Cargo.toml; registering fallback rust target", "dir", dir, "err", err)
			failed[dir] = err
			continue
		}
		var m cargoManifest
		if _, err := toml.Decode(string(data), &m); err != nil {
			logger.Warn("failed to parse Cargo.toml; registering fallback rust target", "dir", dir, "err", err)
			failed[dir] = err
			continue
		}
		parsed[dir] = m
	}
	return parsed, failed
}

type workspaceMembership struct {
	members  map[string]struct{}
	excluded map[string]struct{}
}

func collectRustCrates(
	absRoot string,
	cargoDirs []string,
	parsed map[string]cargoManifest,
	failed map[string]error,
	logger *slog.Logger,
) []*rustCrate {
	workspaces := make(map[string]*cargoWorkspace)
	for _, dir := range cargoDirs {
		if m, ok := parsed[dir]; ok && m.Workspace != nil {
			workspaces[dir] = m.Workspace
		}
	}

	wsInfo := make(map[string]workspaceMembership, len(workspaces))
	for wsDir, ws := range workspaces {
		wsInfo[wsDir] = computeWorkspaceMembership(absRoot, wsDir, ws, cargoDirs, parsed)
	}

	var crates []*rustCrate
	for _, dir := range cargoDirs {
		if _, isFailed := failed[dir]; isFailed {
			crates = append(crates, &rustCrate{
				dir:    dir,
				wsRoot: dir,
			})
			continue
		}
		m, ok := parsed[dir]
		if !ok || m.Package == nil || strings.TrimSpace(m.Package.Name) == "" {
			continue
		}
		wsRoot, inWS, excluded := resolveRustWorkspace(dir, m, wsInfo)
		if excluded {
			logger.Info("omitting workspace-excluded rust crate",
				"dir", dir,
				"package", strings.TrimSpace(m.Package.Name),
				"workspace", wsRoot,
			)
		}
		crates = append(crates, &rustCrate{
			dir:         dir,
			pkgName:     strings.TrimSpace(m.Package.Name),
			manifest:    m,
			wsRoot:      wsRoot,
			inWorkspace: inWS,
			excluded:    excluded,
		})
	}
	return crates
}

func computeWorkspaceMembership(
	absRoot, wsDir string,
	ws *cargoWorkspace,
	cargoDirs []string,
	parsed map[string]cargoManifest,
) workspaceMembership {
	info := workspaceMembership{
		members:  make(map[string]struct{}),
		excluded: make(map[string]struct{}),
	}

	var queue []string
	enqueue := func(dir string) {
		if _, seen := info.members[dir]; seen {
			return
		}
		info.members[dir] = struct{}{}
		queue = append(queue, dir)
	}

	if rootM, ok := parsed[wsDir]; ok && rootM.Package != nil && strings.TrimSpace(rootM.Package.Name) != "" {
		enqueue(wsDir)
	}

	for _, dir := range cargoDirs {
		if dir == wsDir {
			continue
		}
		m, ok := parsed[dir]
		if !ok || m.Package == nil || strings.TrimSpace(m.Package.Name) == "" || m.Workspace != nil {
			continue
		}
		rel, ok := relativeToWorkspaceRoot(wsDir, dir)
		if !ok {
			continue
		}
		// Literal members entries take precedence over exclude, matching Cargo.
		if matchesLiteralCargoPath(rel, ws.Members) {
			enqueue(dir)
			continue
		}
		if matchesCargoExclude(rel, ws.Exclude) {
			info.excluded[dir] = struct{}{}
			continue
		}
		if matchesWorkspacePatterns(rel, ws.Members) {
			enqueue(dir)
		}
	}

	// Cargo automatically includes in-tree path dependencies reachable from the workspace
	// root package or explicit members unless excluded or owning their own [workspace].
	expandImplicitWorkspaceMembers(absRoot, wsDir, ws, parsed, &info, queue)
	return info
}

func expandImplicitWorkspaceMembers(
	absRoot, wsDir string,
	ws *cargoWorkspace,
	parsed map[string]cargoManifest,
	info *workspaceMembership,
	queue []string,
) {
	for len(queue) > 0 {
		currDir := queue[0]
		queue = queue[1:]
		currM, ok := parsed[currDir]
		if !ok {
			continue
		}
		probe := &rustCrate{dir: currDir, manifest: currM, wsRoot: wsDir, inWorkspace: true}
		for _, depDir := range directRustDepDirs(absRoot, probe, ws.Dependencies) {
			if !isImplicitWorkspaceMember(wsDir, depDir, ws, parsed, info) {
				continue
			}
			info.members[depDir] = struct{}{}
			queue = append(queue, depDir)
		}
	}
}

func isImplicitWorkspaceMember(
	wsDir, depDir string,
	ws *cargoWorkspace,
	parsed map[string]cargoManifest,
	info *workspaceMembership,
) bool {
	if _, seen := info.members[depDir]; seen {
		return false
	}
	if _, excl := info.excluded[depDir]; excl {
		return false
	}
	depM, ok := parsed[depDir]
	if !ok || depM.Package == nil || strings.TrimSpace(depM.Package.Name) == "" || depM.Workspace != nil {
		return false
	}
	rel, ok := relativeToWorkspaceRoot(wsDir, depDir)
	return ok && !matchesCargoExclude(rel, ws.Exclude)
}

func resolveRustWorkspace(dir string, m cargoManifest, wsInfo map[string]workspaceMembership) (wsRoot string, inWS, excluded bool) {
	if m.Workspace != nil {
		return dir, true, false
	}

	bestWS := ""
	bestDepth := -1
	bestExcluded := false
	for candidate, info := range wsInfo {
		if candidate == dir {
			continue
		}
		depth := repoDirDepth(candidate)
		if depth <= bestDepth {
			continue
		}
		if _, isMember := info.members[dir]; isMember {
			bestWS = candidate
			bestDepth = depth
			bestExcluded = false
			continue
		}
		if _, isExcl := info.excluded[dir]; isExcl {
			bestWS = candidate
			bestDepth = depth
			bestExcluded = true
		}
	}

	if bestExcluded {
		return bestWS, false, true
	}
	if bestWS != "" {
		return bestWS, true, false
	}
	return dir, false, false
}

func matchesLiteralCargoPath(rel string, patterns []string) bool {
	for _, pat := range patterns {
		clean := strings.TrimPrefix(strings.TrimSuffix(pat, "/"), "./")
		if clean == "" || strings.ContainsAny(clean, "*?[{") {
			continue
		}
		if rel == clean {
			return true
		}
	}
	return false
}

func repoDirDepth(dir string) int {
	if dir == "." {
		return 0
	}
	return strings.Count(dir, "/") + 1
}

func matchesCargoExclude(rel string, patterns []string) bool {
	for _, pat := range patterns {
		clean := strings.TrimPrefix(strings.TrimSuffix(pat, "/"), "./")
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
	baseExclude := rustExcludes(rc, depDirs, allCrateDirs)

	fmtInclude := slices.Clone(baseInclude)
	fmtInclude = appendUnique(fmtInclude, rustConfigInputs(rc, "rustfmt.toml", ".rustfmt.toml")...)

	// Keep Markdown watched for lint and test because crates commonly embed README doctests
	// via #![doc = include_str!("../README.md")]; only rustfmt skips Markdown.
	fmtExclude := appendUnique(slices.Clone(baseExclude), rustMarkdownExcludes(rc.dir, depDirs)...)

	lintInclude := slices.Clone(baseInclude)
	lintInclude = appendUnique(lintInclude, rustConfigInputs(rc, "clippy.toml", ".clippy.toml")...)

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
		newConventionStep(appName, "fmt", rc.dir, fmtCmd, fmtInclude, fmtExclude),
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
	if rc.inWorkspace && rc.pkgName != "" {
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

	recordDep := func(targetDir string) {
		if _, seen := visited[targetDir]; seen {
			return
		}
		visited[targetDir] = struct{}{}
		depDirs = append(depDirs, targetDir)
		if depCrate, ok := crateByDir[targetDir]; ok {
			queue = append(queue, depCrate)
		}
	}

	// Include local [patch.*] paths from the workspace root (or standalone crate root)
	// because patches can override transitive registry dependencies for any member.
	patchRootDir := start.dir
	if start.inWorkspace {
		patchRootDir = start.wsRoot
	}
	if rootM, ok := parsed[patchRootDir]; ok {
		for _, targetDir := range patchLocalDepDirs(absRoot, patchRootDir, rootM.Patch) {
			recordDep(targetDir)
		}
	}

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
			recordDep(targetDir)
		}
	}

	slices.Sort(depDirs)
	return depDirs
}

func patchLocalDepDirs(absRoot, baseDir string, patches map[string]map[string]cargoDepSpec) []string {
	if len(patches) == 0 {
		return nil
	}
	sources := make([]string, 0, len(patches))
	for src := range patches {
		sources = append(sources, src)
	}
	slices.Sort(sources)

	var deps []string
	seen := make(map[string]struct{})
	for _, src := range sources {
		entries := patches[src]
		names := make([]string, 0, len(entries))
		for name := range entries {
			names = append(names, name)
		}
		slices.Sort(names)
		for _, name := range names {
			spec := entries[name]
			if spec.Path == "" {
				continue
			}
			target, ok := resolveLocalRustDepDir(absRoot, baseDir, spec.Path)
			if !ok {
				continue
			}
			if _, dup := seen[target]; dup {
				continue
			}
			seen[target] = struct{}{}
			deps = append(deps, target)
		}
	}
	return deps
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
		inc = appendUnique(inc,
			prefixGlob(rc.wsRoot, "Cargo.toml"),
			prefixGlob(rc.wsRoot, "Cargo.lock"),
		)
	}

	// Watch Cargo and toolchain config globs unconditionally so deleting a config file
	// (such as rust-toolchain.toml or .cargo/config.toml) still triggers affected crates.
	inc = appendUnique(inc, rustConfigInputs(rc, ".cargo/**", "rust-toolchain", "rust-toolchain.toml")...)

	for _, depDir := range depDirs {
		inc = appendUnique(inc, prefixGlob(depDir, "**"))
	}
	return inc
}

func rustConfigInputs(rc *rustCrate, patterns ...string) []string {
	var inputs []string
	for _, cand := range rustScopeDirs(rc) {
		for _, pat := range patterns {
			inputs = appendUnique(inputs, prefixGlob(cand, pat))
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

func rustExcludes(rc *rustCrate, depDirs, allCrateDirs []string) []string {
	watched := make(map[string]struct{}, 1+len(depDirs))
	watched[rc.dir] = struct{}{}
	exc := []string{prefixGlob(rc.dir, "target/**")}
	if rc.inWorkspace && rc.wsRoot != rc.dir {
		exc = appendUnique(exc, prefixGlob(rc.wsRoot, "target/**"))
	}
	for _, depDir := range depDirs {
		watched[depDir] = struct{}{}
		exc = appendUnique(exc, prefixGlob(depDir, "target/**"))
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

func rustMarkdownExcludes(dir string, depDirs []string) []string {
	exc := []string{prefixGlob(dir, "**/*.md")}
	for _, depDir := range depDirs {
		exc = appendUnique(exc, prefixGlob(depDir, "**/*.md"))
	}
	return exc
}

func cargoManifestRelPath(dir string) string {
	if dir == "" || dir == "." {
		return "Cargo.toml"
	}
	return dir + "/Cargo.toml"
}
