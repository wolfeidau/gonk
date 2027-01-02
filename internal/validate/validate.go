package validate

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"drjosh.dev/zzglob"
	"gopkg.in/yaml.v3"

	"github.com/wolfeidau/gonk/internal/discover"
	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/manifest"
	"github.com/wolfeidau/gonk/internal/matrix"
)

const buildkiteCacheRelPath = ".buildkite/cache.yml"

// Severity classifies a validation finding.
type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Options configures static repository validation.
type Options struct {
	Dir    string
	Strict bool
	Logger *slog.Logger
}

// Issue describes a single static validation finding.
type Issue struct {
	Severity Severity `json:"severity"`
	Code     string   `json:"code"`
	Source   string   `json:"source,omitempty"`
	Step     string   `json:"step,omitempty"`
	Pattern  string   `json:"pattern,omitempty"`
	Message  string   `json:"message"`
}

// Result summarizes static validation across a repository.
type Result struct {
	OK       bool    `json:"ok"`
	Errors   int     `json:"errors"`
	Warnings int     `json:"warnings"`
	Issues   []Issue `json:"issues"`
}

var walkSkippedDirs = map[string]struct{}{
	".git":         {},
	".terraform":   {},
	"vendor":       {},
	"node_modules": {},
	"dist":         {},
}

// Check validates gonk manifests, task graph dependencies, glob patterns, and
// Buildkite cache plugin references without executing commands or network I/O.
func Check(ctx context.Context, opts Options) (*Result, error) {
	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	dir := cmp.Or(opts.Dir, ".")
	absRoot, err := filepath.Abs(dir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve directory %q: %w", dir, err)
	}
	info, err := os.Stat(absRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to inspect directory %q: %w", dir, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("path %q is not a directory", dir)
	}
	if resolved, symErr := filepath.EvalSymlinks(absRoot); symErr == nil {
		absRoot = resolved
	}

	res := &Result{Issues: []Issue{}}

	g, err := discover.Discover(ctx, absRoot, logger)
	if err != nil {
		res.add(SeverityError, "discovery_error", "", "", "", err.Error())
		return res.finalize(opts.Strict), nil
	}

	loaded, err := manifest.LoadAll(ctx, absRoot)
	if err != nil {
		res.add(SeverityError, "manifest_error", "", "", "", err.Error())
		return res.finalize(opts.Strict), nil
	}

	if err := manifest.ApplyLoaded(g, loaded, logger); err != nil {
		res.add(SeverityError, "manifest_error", "", "", "", err.Error())
		return res.finalize(opts.Strict), nil
	}

	return CheckGraph(ctx, absRoot, g, loaded, opts.Strict)
}

// CheckGraph validates an already-discovered Graph and its loaded manifests without
// re-running discovery or re-parsing gonk.yaml files.
func CheckGraph(ctx context.Context, rootDir string, g *graph.Graph, loaded []manifest.Loaded, strict bool) (*Result, error) {
	absRoot := rootDir
	if absRoot == "" && g != nil {
		absRoot = g.RootDir
	}
	if absRoot == "" {
		absRoot = "."
	}
	absRoot, err := filepath.Abs(absRoot)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve directory %q: %w", rootDir, err)
	}
	if resolved, symErr := filepath.EvalSymlinks(absRoot); symErr == nil {
		absRoot = resolved
	}

	res := &Result{Issues: []Issue{}}
	stepSources := buildStepSources(g, loaded)
	checkStepKeysAndDirs(absRoot, g, stepSources, res)
	checkDependencies(g, stepSources, res)
	checkMatrices(g, stepSources, res)
	if err := checkGlobsAndMatches(ctx, absRoot, g, loaded, stepSources, res); err != nil {
		return nil, err
	}
	checkBuildkitePluginsAndCaches(absRoot, g, stepSources, res)

	return res.finalize(strict), nil
}

func (r *Result) add(sev Severity, code, source, step, pattern, msg string) {
	r.Issues = append(r.Issues, Issue{
		Severity: sev,
		Code:     code,
		Source:   source,
		Step:     step,
		Pattern:  pattern,
		Message:  msg,
	})
}

func (r *Result) finalize(strict bool) *Result {
	r.Errors = 0
	r.Warnings = 0
	for _, iss := range r.Issues {
		switch iss.Severity {
		case SeverityError:
			r.Errors++
		case SeverityWarning:
			r.Warnings++
		}
	}
	r.OK = r.Errors == 0 && (!strict || r.Warnings == 0)
	return r
}

func buildStepSources(g *graph.Graph, loaded []manifest.Loaded) map[string]string {
	hasRootManifest := false
	for _, lm := range loaded {
		if lm.Dir == "." {
			hasRootManifest = true
			break
		}
	}

	appManifest := make(map[string]string, len(g.Apps))
	for _, a := range g.Apps {
		if a.ManifestPath != "" {
			appManifest[a.Name] = a.ManifestPath
		}
	}

	sources := make(map[string]string, len(g.Steps))
	for _, s := range g.Steps {
		if src, ok := appManifest[s.App]; ok {
			sources[s.Key] = src
		} else if s.App == "" && hasRootManifest {
			sources[s.Key] = manifest.Filename
		}
	}
	return sources
}

func checkStepKeysAndDirs(absRoot string, g *graph.Graph, stepSources map[string]string, res *Result) {
	seen := make(map[string]struct{}, len(g.Steps))
	for _, s := range g.Steps {
		src := stepSources[s.Key]
		if s.Key == "" {
			res.add(SeverityError, "invalid_step_key", src, "", "", "step has an empty key")
			continue
		}
		if _, dup := seen[s.Key]; dup {
			res.add(SeverityError, "duplicate_step_key", src, s.Key, "", fmt.Sprintf("duplicate step key %q", s.Key))
			continue
		}
		seen[s.Key] = struct{}{}

		if s.Disabled || s.Dir == "" || s.Dir == "." {
			continue
		}
		stepDir := filepath.Join(absRoot, filepath.FromSlash(s.Dir))
		if !dirExists(stepDir) {
			res.add(SeverityError, "missing_step_dir", src, s.Key, s.Dir,
				fmt.Sprintf("step %q working directory %q does not exist", s.Key, s.Dir))
		}
	}
}

func checkMatrices(g *graph.Graph, stepSources map[string]string, res *Result) {
	for _, s := range g.Steps {
		if s.Disabled {
			continue
		}
		if _, err := matrix.Expand(s); err != nil {
			res.add(SeverityError, "invalid_matrix", stepSources[s.Key], s.Key, "",
				fmt.Sprintf("step %q has an invalid matrix: %v", s.Key, err))
		}
	}
}

func checkDependencies(g *graph.Graph, stepSources map[string]string, res *Result) {
	enabledSteps := make(map[string]struct{}, len(g.Steps))
	disabledSteps := make(map[string]struct{})
	enabledGroups := make(map[string]struct{}, len(g.Groups))
	allGroups := make(map[string]struct{}, len(g.Groups))

	for _, grp := range g.Groups {
		allGroups[grp.Key] = struct{}{}
	}
	for _, s := range g.Steps {
		if s.Key == "" {
			continue
		}
		if s.Disabled {
			disabledSteps[s.Key] = struct{}{}
			continue
		}
		enabledSteps[s.Key] = struct{}{}
		if s.Group != "" {
			enabledGroups[s.Group] = struct{}{}
		}
	}

	enabledList := make([]*graph.Step, 0, len(enabledSteps))
	seenEnabled := make(map[string]struct{}, len(enabledSteps))

	for _, s := range g.Steps {
		if s.Disabled || s.Key == "" {
			continue
		}
		validateStepDependsOn(s, stepSources[s.Key], enabledSteps, disabledSteps, enabledGroups, allGroups, res)
		if _, dup := seenEnabled[s.Key]; dup {
			continue
		}
		seenEnabled[s.Key] = struct{}{}
		enabledList = append(enabledList, s)
	}

	for _, grp := range g.Groups {
		for _, dep := range grp.DependsOn {
			if _, ok := enabledSteps[dep]; ok {
				continue
			}
			if _, ok := enabledGroups[dep]; ok {
				continue
			}
			res.add(SeverityError, "unknown_depends_on", "", grp.Key, dep,
				fmt.Sprintf("group %q depends on unknown step or group %q", grp.Key, dep))
		}
	}

	// Reuse plan's transitive pruning so cycles through disabled steps match run/emit behavior.
	pruned := g.PruneDependencies(enabledList)
	if _, err := graph.TopoOrder(pruned); err != nil {
		res.add(SeverityError, "dependency_cycle", "", "", "", err.Error())
	}
}

func validateStepDependsOn(
	s *graph.Step,
	src string,
	enabledSteps, disabledSteps, enabledGroups, allGroups map[string]struct{},
	res *Result,
) {
	for _, dep := range s.DependsOn {
		if dep == s.Key {
			res.add(SeverityError, "dependency_cycle", src, s.Key, dep,
				fmt.Sprintf("step %q depends on itself", s.Key))
			continue
		}
		if _, ok := enabledSteps[dep]; ok {
			continue
		}
		if _, ok := enabledGroups[dep]; ok {
			continue
		}
		if _, ok := disabledSteps[dep]; ok {
			res.add(SeverityWarning, "disabled_depends_on", src, s.Key, dep,
				fmt.Sprintf("step %q depends on disabled step %q (omitted at plan time; transitive dependencies are preserved)", s.Key, dep))
			continue
		}
		if _, ok := allGroups[dep]; ok {
			res.add(SeverityWarning, "disabled_depends_on", src, s.Key, dep,
				fmt.Sprintf("step %q depends on group %q with no enabled steps (omitted at plan time; transitive dependencies are preserved)", s.Key, dep))
			continue
		}
		res.add(SeverityError, "unknown_depends_on", src, s.Key, dep,
			fmt.Sprintf("step %q depends on unknown step or group %q", s.Key, dep))
	}
}

func checkGlobsAndMatches(
	ctx context.Context,
	absRoot string,
	g *graph.Graph,
	loaded []manifest.Loaded,
	stepSources map[string]string,
	res *Result,
) error {
	invalidSeen := make(map[string]struct{})
	recordInvalid := func(source, step, pattern string, err error) {
		key := source + "\x00" + step + "\x00" + pattern
		if _, dup := invalidSeen[key]; dup {
			return
		}
		invalidSeen[key] = struct{}{}
		res.add(SeverityError, "invalid_glob", source, step, pattern,
			fmt.Sprintf("invalid glob %q: %v", pattern, err))
	}

	checkGraphGlobSyntax(g, loaded, stepSources, recordInvalid)
	if len(loaded) == 0 {
		return nil
	}

	repoFiles, err := collectRepoFiles(ctx, absRoot)
	if err != nil {
		return err
	}

	for _, lm := range loaded {
		checkManifestGlobs(g, lm, repoFiles, recordInvalid, res)
	}
	return nil
}

func checkGraphGlobSyntax(
	g *graph.Graph,
	loaded []manifest.Loaded,
	stepSources map[string]string,
	recordInvalid func(source, step, pattern string, err error),
) {
	rootSrc := ""
	for _, lm := range loaded {
		if lm.Dir == "." {
			rootSrc = lm.RelPath
			break
		}
	}

	for _, pat := range g.GlobalInputs {
		if _, _, err := graph.ParseGlobalInputPattern(pat); err != nil {
			recordInvalid(rootSrc, "", pat, err)
		}
	}
	for _, pat := range g.GlobalExcludes {
		if _, err := zzglob.Parse(pat); err != nil {
			recordInvalid(rootSrc, "", pat, err)
		}
	}
	for _, s := range g.Steps {
		if s.Disabled {
			continue
		}
		src := stepSources[s.Key]
		for _, pat := range s.Inputs.Include {
			if _, err := zzglob.Parse(pat); err != nil {
				recordInvalid(src, s.Key, pat, err)
			}
		}
		for _, pat := range s.Inputs.Exclude {
			if _, err := zzglob.Parse(pat); err != nil {
				recordInvalid(src, s.Key, pat, err)
			}
		}
	}
}

func checkManifestGlobs(
	g *graph.Graph,
	lm manifest.Loaded,
	repoFiles []string,
	recordInvalid func(source, step, pattern string, err error),
	res *Result,
) {
	m := lm.Manifest

	for _, raw := range m.GlobalInputs {
		p, negated, err := graph.ParseGlobalInputPattern(raw)
		if err != nil {
			recordInvalid(lm.RelPath, "", raw, err)
			continue
		}
		if !matchesAnyFile(p, repoFiles) {
			kind := "global_inputs"
			if negated {
				kind = "negated global_inputs"
			}
			res.add(SeverityWarning, "unmatched_glob", lm.RelPath, "", raw,
				fmt.Sprintf("%s pattern %q matched no repository files", kind, raw))
		}
	}

	for _, raw := range m.GlobalExcludes {
		if _, err := zzglob.Parse(raw); err != nil {
			recordInvalid(lm.RelPath, "", raw, err)
		}
	}

	for _, raw := range m.AddInputs {
		checkTriggerGlob(lm.RelPath, "", "add_inputs", raw, repoFiles, recordInvalid, res)
	}
	for _, raw := range m.ExcludeInputs {
		if _, err := zzglob.Parse(raw); err != nil {
			recordInvalid(lm.RelPath, "", raw, err)
		}
	}

	checkManifestStepGlobs(g, lm, repoFiles, recordInvalid, res)
}

func checkManifestStepGlobs(
	g *graph.Graph,
	lm manifest.Loaded,
	repoFiles []string,
	recordInvalid func(source, step, pattern string, err error),
	res *Result,
) {
	stepNames := make([]string, 0, len(lm.Manifest.Steps))
	for name := range lm.Manifest.Steps {
		stepNames = append(stepNames, name)
	}
	slices.Sort(stepNames)

	app := findAppByDir(g, lm.Dir)
	for _, name := range stepNames {
		ov := lm.Manifest.Steps[name]
		if ov.Disable {
			continue
		}
		stepKey := resolveManifestStepKey(g, app, name)
		for _, raw := range ov.Inputs {
			checkTriggerGlob(lm.RelPath, stepKey, "inputs", raw, repoFiles, recordInvalid, res)
		}
		for _, raw := range ov.AddInputs {
			checkTriggerGlob(lm.RelPath, stepKey, "add_inputs", raw, repoFiles, recordInvalid, res)
		}
		for _, raw := range ov.ExcludeInputs {
			if _, err := zzglob.Parse(raw); err != nil {
				recordInvalid(lm.RelPath, stepKey, raw, err)
			}
		}
	}
}

func checkTriggerGlob(
	source, stepKey, field, raw string,
	repoFiles []string,
	recordInvalid func(source, step, pattern string, err error),
	res *Result,
) {
	p, err := zzglob.Parse(raw)
	if err != nil {
		recordInvalid(source, stepKey, raw, err)
		return
	}
	if !matchesAnyFile(p, repoFiles) {
		res.add(SeverityWarning, "unmatched_glob", source, stepKey, raw,
			fmt.Sprintf("%s pattern %q matched no repository files", field, raw))
	}
}

func matchesAnyFile(p *zzglob.Pattern, files []string) bool {
	return slices.ContainsFunc(files, p.Match)
}

func findAppByDir(g *graph.Graph, dir string) *graph.App {
	for _, a := range g.Apps {
		if a.Dir == dir {
			return a
		}
	}
	return nil
}

func resolveManifestStepKey(g *graph.Graph, app *graph.App, name string) string {
	for _, s := range g.Steps {
		if s.Key == name {
			return s.Key
		}
	}
	if app != nil {
		prefixed := app.Name + "-" + name
		for _, s := range g.Steps {
			if s.Key == prefixed {
				return s.Key
			}
		}
		return prefixed
	}
	return name
}

func collectRepoFiles(ctx context.Context, absRoot string) ([]string, error) {
	if files, ok := collectGitFiles(ctx, absRoot); ok {
		return files, nil
	}
	return walkRepoFiles(ctx, absRoot)
}

func collectGitFiles(ctx context.Context, absRoot string) ([]string, bool) {
	cmd := exec.CommandContext(ctx, "git", "-C", absRoot, "-c", "core.quotePath=false", "ls-files", "-c", "-o", "--exclude-standard", "-z") //nolint:gosec // invokes git on validated repository directory with fixed flags
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := cmd.Run(); err != nil {
		return nil, false
	}

	var files []string
	for part := range bytes.SplitSeq(stdout.Bytes(), []byte{0}) {
		if len(part) == 0 {
			continue
		}
		files = append(files, string(part))
	}
	slices.Sort(files)
	return slices.Compact(files), true
}

func walkRepoFiles(ctx context.Context, absRoot string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(absRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			if p != absRoot && shouldSkipWalkDir(p, d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		rel, relErr := filepath.Rel(absRoot, p)
		if relErr != nil {
			return relErr
		}
		files = append(files, filepath.ToSlash(rel))
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to list files in %q: %w", absRoot, err)
	}
	slices.Sort(files)
	return files, nil
}

func shouldSkipWalkDir(fullPath, name string) bool {
	if _, skip := walkSkippedDirs[name]; skip {
		return true
	}
	if name == "target" {
		if info, err := os.Stat(filepath.Join(filepath.Dir(fullPath), "Cargo.toml")); err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

type buildkiteCacheFile struct {
	Caches []struct {
		Name string `yaml:"name"`
	} `yaml:"caches"`
}

func checkBuildkitePluginsAndCaches(absRoot string, g *graph.Graph, stepSources map[string]string, res *Result) {
	definedCaches, hasCacheFile := loadBuildkiteCaches(absRoot, res)

	for _, s := range g.Steps {
		if s.Disabled || s.CI == nil || len(s.CI.Plugins) == 0 {
			continue
		}
		src := stepSources[s.Key]
		for _, pluginMap := range s.CI.Plugins {
			keys := make([]string, 0, len(pluginMap))
			for k := range pluginMap {
				keys = append(keys, k)
			}
			slices.Sort(keys)
			for _, pluginSource := range keys {
				checkStepPlugin(absRoot, s.Key, src, pluginSource, pluginMap[pluginSource], definedCaches, hasCacheFile, res)
			}
		}
	}
}

func loadBuildkiteCaches(absRoot string, res *Result) (map[string]struct{}, bool) {
	cachePath := filepath.Join(absRoot, filepath.FromSlash(buildkiteCacheRelPath))
	data, err := os.ReadFile(cachePath) //nolint:gosec // cache.yml path is fixed inside the validated repository root
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false
		}
		res.add(SeverityError, "invalid_cache_config", buildkiteCacheRelPath, "", "",
			fmt.Sprintf("failed to read %s: %v", buildkiteCacheRelPath, err))
		return nil, false
	}

	var cfg buildkiteCacheFile
	if err := yaml.Unmarshal(data, &cfg); err != nil {
		res.add(SeverityError, "invalid_cache_config", buildkiteCacheRelPath, "", "",
			fmt.Sprintf("failed to parse %s: %v", buildkiteCacheRelPath, err))
		return nil, false
	}

	names := make(map[string]struct{}, len(cfg.Caches))
	for _, entry := range cfg.Caches {
		if strings.TrimSpace(entry.Name) == "" {
			res.add(SeverityError, "invalid_cache_config", buildkiteCacheRelPath, "", "",
				fmt.Sprintf("%s contains a cache entry with an empty name", buildkiteCacheRelPath))
			continue
		}
		if _, dup := names[entry.Name]; dup {
			res.add(SeverityWarning, "duplicate_cache_name", buildkiteCacheRelPath, "", entry.Name,
				fmt.Sprintf("duplicate cache name %q in %s", entry.Name, buildkiteCacheRelPath))
			continue
		}
		names[entry.Name] = struct{}{}
	}
	return names, true
}

func checkStepPlugin(
	absRoot, stepKey, src, pluginSource string,
	rawCfg any,
	definedCaches map[string]struct{},
	hasCacheFile bool,
	res *Result,
) {
	cfgMap, _ := rawCfg.(map[string]any)
	baseSource, _, _ := strings.Cut(pluginSource, "#")

	if strings.HasPrefix(baseSource, "./") {
		pluginPath := filepath.Join(absRoot, filepath.FromSlash(baseSource))
		if !dirExists(pluginPath) {
			res.add(SeverityError, "missing_local_plugin", src, stepKey, pluginSource,
				fmt.Sprintf("local plugin directory %q does not exist", baseSource))
		}
		if dirVal, ok := cfgMap["dir"].(string); ok && dirVal != "" && !strings.Contains(dirVal, "$") {
			targetDir := filepath.Join(absRoot, filepath.FromSlash(dirVal))
			if !dirExists(targetDir) {
				res.add(SeverityError, "missing_plugin_dir", src, stepKey, dirVal,
					fmt.Sprintf("plugin %q dir %q does not exist", pluginSource, dirVal))
			}
		}
	}

	if !hasCacheFile || !isCachePlugin(baseSource) {
		return
	}

	cacheName, _ := cfgMap["name"].(string)
	if cacheName == "" && path.Base(baseSource) == "mise-cache" {
		cacheName = "mise"
	}
	if cacheName == "" || strings.Contains(cacheName, "$") {
		return
	}
	if _, ok := definedCaches[cacheName]; !ok {
		res.add(SeverityError, "unknown_cache", src, stepKey, cacheName,
			fmt.Sprintf("cache %q referenced by plugin %q is not defined in %s", cacheName, pluginSource, buildkiteCacheRelPath))
	}
}

func isCachePlugin(baseSource string) bool {
	base := path.Base(strings.TrimSuffix(baseSource, "/"))
	return base == "cache" || strings.HasSuffix(base, "-cache")
}

func dirExists(p string) bool {
	info, err := os.Stat(p)
	return err == nil && info.IsDir()
}
