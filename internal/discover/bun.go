package discover

import (
	"encoding/json"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"drjosh.dev/zzglob"

	"github.com/wolfeidau/gonk/internal/graph"
)

type packageJSON struct {
	Name            string            `json:"name"`
	Scripts         map[string]string `json:"scripts"`
	Workspaces      json.RawMessage   `json:"workspaces"`
	Dependencies    map[string]string `json:"dependencies"`
	DevDependencies map[string]string `json:"devDependencies"`
	PeerDeps        map[string]string `json:"peerDependencies"`
}

type bunPackage struct {
	dir     string
	pkg     packageJSON
	wsRoot  string
	isWS    bool
	members []string
}

func discoverBun(g *graph.Graph, scan *repoScan, usedNames map[string]struct{}, logger *slog.Logger) {
	if len(scan.packageJSONDirs) == 0 {
		return
	}

	pkgs := loadBunPackages(scan)
	if len(pkgs) == 0 {
		return
	}

	wsByRoot := indexBunWorkspaces(pkgs)
	dirs := make([]string, 0, len(pkgs))
	for dir := range pkgs {
		dirs = append(dirs, dir)
	}
	slices.SortFunc(dirs, compareRepoDirs)

	for _, dir := range dirs {
		bp := pkgs[dir]
		actions := bunScriptActions(bp.pkg.Scripts)
		if len(actions) == 0 {
			continue
		}
		baseName := deriveBunAppName(scan.absRoot, dir, bp.pkg.Name)
		appName := reserveUniqueName(baseName, dir, "bun", usedNames)
		addBunPackage(g, scan.absRoot, bp, wsByRoot[bp.wsRoot], actions, appName, logger)
	}
}

func loadBunPackages(scan *repoScan) map[string]*bunPackage {
	parsed := make(map[string]packageJSON, len(scan.packageJSONDirs))
	for _, dir := range scan.packageJSONDirs {
		pkg, ok := readPackageJSON(filepath.Join(repoAbsDir(scan.absRoot, dir), "package.json"))
		if ok {
			parsed[dir] = pkg
		}
	}

	// Identify Bun lock roots (dirs containing bun.lock or bun.lockb).
	bunRoots := make(map[string][]string)
	for _, dir := range scan.packageJSONDirs {
		if _, ok := parsed[dir]; !ok {
			continue
		}
		if hasBunLock(repoAbsDir(scan.absRoot, dir)) {
			bunRoots[dir] = parseWorkspacePatterns(parsed[dir].Workspaces)
		}
	}

	result := make(map[string]*bunPackage)
	for _, dir := range scan.packageJSONDirs {
		pkg, ok := parsed[dir]
		if !ok {
			continue
		}
		if patterns, isRoot := bunRoots[dir]; isRoot {
			result[dir] = &bunPackage{
				dir:    dir,
				pkg:    pkg,
				wsRoot: dir,
				isWS:   len(patterns) > 0,
			}
			continue
		}
		if wsRoot, matched := matchingWorkspaceRoot(dir, bunRoots); matched {
			result[dir] = &bunPackage{
				dir:    dir,
				pkg:    pkg,
				wsRoot: wsRoot,
			}
		}
	}

	for _, bp := range result {
		if bp.wsRoot != bp.dir {
			if rootPkg, ok := result[bp.wsRoot]; ok {
				rootPkg.members = append(rootPkg.members, bp.dir)
			}
		}
	}
	return result
}

func indexBunWorkspaces(pkgs map[string]*bunPackage) map[string]map[string]*bunPackage {
	byRoot := make(map[string]map[string]*bunPackage)
	for _, bp := range pkgs {
		if bp.pkg.Name == "" {
			continue
		}
		if byRoot[bp.wsRoot] == nil {
			byRoot[bp.wsRoot] = make(map[string]*bunPackage)
		}
		byRoot[bp.wsRoot][bp.pkg.Name] = bp
	}
	return byRoot
}

func addBunPackage(g *graph.Graph, absRoot string, bp *bunPackage, wsMembers map[string]*bunPackage, actions []string, appName string, logger *slog.Logger) {
	depDirs := traceBunWorkspaceDeps(bp, wsMembers)
	pkgAbsDir := repoAbsDir(absRoot, bp.dir)

	baseInclude := bunBaseIncludes(absRoot, bp, pkgAbsDir, depDirs)
	baseExclude := bunExcludes(bp)

	g.Apps = append(g.Apps, &graph.App{
		Name:         appName,
		Dir:          bp.dir,
		Kind:         "bun",
		Source:       "discovered",
		Dependencies: depDirs,
	})
	g.Groups = append(g.Groups, &graph.Group{
		Key:   appName,
		Label: appName,
	})

	for _, action := range actions {
		cmd := "bun run " + action
		g.Steps = append(g.Steps,
			newConventionStep(appName, action, bp.dir, cmd, slices.Clone(baseInclude), baseExclude),
		)
	}

	logger.Debug("discovered bun package", "app", appName, "dir", bp.dir, "actions", actions, "deps", len(depDirs))
}

func bunScriptActions(scripts map[string]string) []string {
	var actions []string
	for _, name := range []string{"typecheck", "test", "build"} {
		if strings.TrimSpace(scripts[name]) != "" {
			actions = append(actions, name)
		}
	}
	return actions
}

func traceBunWorkspaceDeps(bp *bunPackage, wsMembers map[string]*bunPackage) []string {
	if len(wsMembers) == 0 {
		return nil
	}
	visited := map[string]struct{}{bp.dir: {}}
	queue := []*bunPackage{bp}
	var depDirs []string

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		for _, depName := range allDeclaredDeps(curr.pkg) {
			target, ok := wsMembers[depName]
			if !ok {
				continue
			}
			if _, seen := visited[target.dir]; seen {
				continue
			}
			visited[target.dir] = struct{}{}
			depDirs = append(depDirs, target.dir)
			queue = append(queue, target)
		}
	}

	slices.Sort(depDirs)
	return depDirs
}

func allDeclaredDeps(pkg packageJSON) []string {
	var names []string
	for name := range pkg.Dependencies {
		names = append(names, name)
	}
	for name := range pkg.DevDependencies {
		names = append(names, name)
	}
	for name := range pkg.PeerDeps {
		names = append(names, name)
	}
	slices.Sort(names)
	return slices.Compact(names)
}

func bunBaseIncludes(absRoot string, bp *bunPackage, pkgAbsDir string, depDirs []string) []string {
	inc := []string{prefixGlob(bp.dir, "**")}
	inc = appendUnique(inc, localToolInputs(bp.dir, pkgAbsDir)...)

	if bp.wsRoot != bp.dir {
		inc = appendUnique(inc, prefixGlob(bp.wsRoot, "package.json"))
		wsAbsDir := repoAbsDir(absRoot, bp.wsRoot)
		if fileExists(filepath.Join(wsAbsDir, "bun.lock")) {
			inc = appendUnique(inc, prefixGlob(bp.wsRoot, "bun.lock"))
		}
		if fileExists(filepath.Join(wsAbsDir, "bun.lockb")) {
			inc = appendUnique(inc, prefixGlob(bp.wsRoot, "bun.lockb"))
		}
		inc = appendUnique(inc, localToolInputs(bp.wsRoot, wsAbsDir)...)
	}

	for _, depDir := range depDirs {
		inc = appendUnique(inc, prefixGlob(depDir, "**"))
	}
	return inc
}

func bunExcludes(bp *bunPackage) []string {
	exc := []string{
		prefixGlob(bp.dir, "**/*.md"),
		prefixGlob(bp.dir, "**/node_modules/**"),
		prefixGlob(bp.dir, "dist/**"),
	}
	for _, memberDir := range bp.members {
		exc = appendUnique(exc, memberDir+"/**")
	}
	return exc
}

func matchingWorkspaceRoot(pkgDir string, bunRoots map[string][]string) (string, bool) {
	bestRoot := ""
	for rootDir, patterns := range bunRoots {
		if len(patterns) == 0 || rootDir == pkgDir {
			continue
		}
		rel, ok := relativeToWorkspaceRoot(rootDir, pkgDir)
		if !ok {
			continue
		}
		if matchesWorkspacePatterns(rel, patterns) && (bestRoot == "" || len(rootDir) > len(bestRoot)) {
			bestRoot = rootDir
		}
	}
	return bestRoot, bestRoot != ""
}

func relativeToWorkspaceRoot(rootDir, pkgDir string) (string, bool) {
	if rootDir == "." {
		return pkgDir, true
	}
	return strings.CutPrefix(pkgDir, rootDir+"/")
}

func matchesWorkspacePatterns(rel string, patterns []string) bool {
	for _, pat := range patterns {
		g, err := zzglob.Parse(strings.TrimSuffix(pat, "/"))
		if err != nil {
			continue
		}
		if g.Match(rel) {
			return true
		}
	}
	return false
}

func parseWorkspacePatterns(raw json.RawMessage) []string {
	if len(raw) == 0 {
		return nil
	}
	var list []string
	if err := json.Unmarshal(raw, &list); err == nil {
		return list
	}
	var obj struct {
		Packages []string `json:"packages"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil {
		return obj.Packages
	}
	return nil
}

func readPackageJSON(fullPath string) (packageJSON, bool) {
	data, err := os.ReadFile(fullPath) //nolint:gosec // package.json path is discovered inside the scanned repository root
	if err != nil {
		return packageJSON{}, false
	}
	var pkg packageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return packageJSON{}, false
	}
	return pkg, true
}

func hasBunLock(absDir string) bool {
	return fileExists(filepath.Join(absDir, "bun.lock")) ||
		fileExists(filepath.Join(absDir, "bun.lockb"))
}

func deriveBunAppName(absRoot, relDir, pkgName string) string {
	if relDir != "." {
		return sanitizeKey(path.Base(relDir))
	}
	if pkgName != "" {
		// Strip npm @scope/ prefix if present.
		if _, after, ok := strings.Cut(pkgName, "/"); ok && after != "" {
			return sanitizeKey(after)
		}
		return sanitizeKey(pkgName)
	}
	return sanitizeKey(filepath.Base(absRoot))
}
