package manifest

import (
	"bytes"
	"context"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/wolfeidau/gonk/internal/graph"
)

// Filename is the per-app and repo-root override manifest filename.
const Filename = "gonk.yaml"

var skippedDirs = map[string]struct{}{
	".git":         {},
	"vendor":       {},
	"node_modules": {},
	"dist":         {},
	"testdata":     {},
}

// Manifest represents a gonk.yaml override file at the repo root or in an app directory.
type Manifest struct {
	Name           string                  `yaml:"name"`
	Group          string                  `yaml:"group"`
	GlobalInputs   []string                `yaml:"global_inputs"`
	GlobalExcludes []string                `yaml:"global_excludes"`
	AddInputs      []string                `yaml:"add_inputs"`
	ExcludeInputs  []string                `yaml:"exclude_inputs"`
	Steps          map[string]StepOverride `yaml:"steps"`
}

// StepOverride overrides a convention step or defines a custom step.
type StepOverride struct {
	Disable          bool              `yaml:"disable"`
	Label            string            `yaml:"label"`
	Command          string            `yaml:"command"`
	Dir              string            `yaml:"dir"`
	Env              map[string]string `yaml:"env"`
	DependsOn        []string          `yaml:"depends_on"`
	AlwaysRun        *bool             `yaml:"always_run"`
	Inputs           []string          `yaml:"inputs"`
	AddInputs        []string          `yaml:"add_inputs"`
	ExcludeInputs    []string          `yaml:"exclude_inputs"`
	Plugins          []map[string]any  `yaml:"plugins"`
	Agents           map[string]any    `yaml:"agents"`
	Matrix           any               `yaml:"matrix"`
	Secrets          SecretList        `yaml:"secrets"`
	ArtifactPaths    []string          `yaml:"artifact_paths"`
	Retry            any               `yaml:"retry"`
	Concurrency      int               `yaml:"concurrency"`
	ConcurrencyGroup string            `yaml:"concurrency_group"`
	If               string            `yaml:"if"`
	TimeoutInMinutes int               `yaml:"timeout_in_minutes"`
}

// SecretList decodes Buildkite secrets in either list form
// (["API_TOKEN"] or [{key: ..., environment_variable: ...}]) or mapping form ({ENV_VAR: SECRET_KEY}).
type SecretList []graph.Secret

// UnmarshalYAML implements yaml.Unmarshaler for Buildkite's flexible secrets syntax.
func (s *SecretList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.SequenceNode:
		return s.decodeSequence(node)
	case yaml.MappingNode:
		return s.decodeMapping(node)
	default:
		return fmt.Errorf("secrets must be a sequence or mapping")
	}
}

func (s *SecretList) decodeSequence(node *yaml.Node) error {
	out := make([]graph.Secret, 0, len(node.Content))
	for _, item := range node.Content {
		switch item.Kind {
		case yaml.ScalarNode:
			if item.Value == "" {
				return fmt.Errorf("secret key must not be empty")
			}
			out = append(out, graph.Secret{Key: item.Value})
		case yaml.MappingNode:
			var sec struct {
				Key                 string `yaml:"key"`
				EnvironmentVariable string `yaml:"environment_variable"`
			}
			if err := item.Decode(&sec); err != nil {
				return err
			}
			if sec.Key == "" {
				return fmt.Errorf("secret entry must define key")
			}
			out = append(out, graph.Secret{
				Key:                 sec.Key,
				EnvironmentVariable: sec.EnvironmentVariable,
			})
		default:
			return fmt.Errorf("unsupported secret entry type")
		}
	}
	*s = out
	return nil
}

func (s *SecretList) decodeMapping(node *yaml.Node) error {
	pairs := make([]graph.Secret, 0, len(node.Content)/2)
	for i := 0; i+1 < len(node.Content); i += 2 {
		envVar := node.Content[i].Value
		key := node.Content[i+1].Value
		if envVar == "" || key == "" {
			return fmt.Errorf("secret mapping entries must have non-empty env var and secret key")
		}
		pairs = append(pairs, graph.Secret{
			Key:                 key,
			EnvironmentVariable: envVar,
		})
	}
	slices.SortFunc(pairs, func(a, b graph.Secret) int {
		return strings.Compare(a.EnvironmentVariable, b.EnvironmentVariable)
	})
	*s = pairs
	return nil
}

// Loaded pairs a parsed gonk.yaml manifest with its repo-relative directory and path.
type Loaded struct {
	Dir      string
	RelPath  string
	Manifest *Manifest
}

// LoadAll finds and parses all gonk.yaml files under rootDir in deterministic order.
func LoadAll(ctx context.Context, rootDir string) ([]Loaded, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve root dir %q: %w", rootDir, err)
	}

	manifestDirs, err := findManifestDirs(ctx, absRoot)
	if err != nil {
		return nil, err
	}

	loaded := make([]Loaded, 0, len(manifestDirs))
	for _, dir := range manifestDirs {
		relPath := manifestRelPath(dir)
		fullPath := filepath.Join(absRoot, filepath.FromSlash(relPath))
		m, err := parseFile(fullPath)
		if err != nil {
			return nil, fmt.Errorf("failed to parse %s: %w", relPath, err)
		}
		loaded = append(loaded, Loaded{
			Dir:      dir,
			RelPath:  relPath,
			Manifest: m,
		})
	}
	return loaded, nil
}

// Apply finds all gonk.yaml files under rootDir and merges them onto g in deterministic order.
func Apply(ctx context.Context, rootDir string, g *graph.Graph, logger *slog.Logger) error {
	loaded, err := LoadAll(ctx, rootDir)
	if err != nil {
		return err
	}
	return ApplyLoaded(g, loaded, logger)
}

// ApplyLoaded merges previously loaded manifests onto g in order.
func ApplyLoaded(g *graph.Graph, loaded []Loaded, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	for _, lm := range loaded {
		if err := mergeManifest(g, lm.Dir, lm.RelPath, lm.Manifest); err != nil {
			return fmt.Errorf("failed to apply %s: %w", lm.RelPath, err)
		}
		logger.Debug("applied manifest", "path", lm.RelPath)
	}
	return nil
}

func findManifestDirs(ctx context.Context, absRoot string) ([]string, error) {
	var manifestDirs []string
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
		if d.Name() == Filename {
			rel, relErr := filepath.Rel(absRoot, filepath.Dir(p))
			if relErr != nil {
				return relErr
			}
			manifestDirs = append(manifestDirs, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("failed to scan manifests in %q: %w", absRoot, err)
	}

	slices.SortFunc(manifestDirs, compareRepoDirs)
	return manifestDirs, nil
}

func shouldSkipDir(fullPath, name string) bool {
	if _, skip := skippedDirs[name]; skip {
		return true
	}
	if name == "target" {
		if info, err := os.Stat(filepath.Join(filepath.Dir(fullPath), "Cargo.toml")); err == nil && !info.IsDir() {
			return true
		}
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

func manifestRelPath(dir string) string {
	if dir == "." {
		return Filename
	}
	return dir + "/" + Filename
}

func parseFile(fullPath string) (*Manifest, error) {
	data, err := os.ReadFile(fullPath) //nolint:gosec // manifest path is discovered inside the scanned repository root
	if err != nil {
		return nil, err
	}
	var m Manifest
	if len(bytes.TrimSpace(data)) == 0 {
		return &m, nil
	}
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return nil, err
	}
	return &m, nil
}

func mergeManifest(g *graph.Graph, dir, relPath string, m *Manifest) error {
	if err := mergeGlobalInputs(g, dir, relPath, m); err != nil {
		return err
	}

	app := resolveManifestApp(g, dir, relPath, m)
	applyAppInputs(g, app, dir, relPath, m)

	stepNames := sortedStepNames(m.Steps)
	siblingShort := buildSiblingShortMap(g, app, stepNames)
	resolveDependsOn := func(deps []string) []string {
		out := make([]string, 0, len(deps))
		for _, d := range deps {
			if full, ok := siblingShort[d]; ok {
				out = append(out, full)
			} else {
				out = append(out, d)
			}
		}
		return out
	}

	appBaseInc, appBaseExc := appConventionInputs(g, app)

	for _, name := range stepNames {
		ov := m.Steps[name]
		if existing := findStepForOverride(g, app, name); existing != nil {
			applyOverrideToStep(existing, ov, resolveDependsOn)
			if dir != "." {
				existing.Inputs.Include = appendUnique(existing.Inputs.Include, relPath)
			}
			continue
		}

		step, err := buildCustomStep(app, dir, relPath, name, m, ov, appBaseInc, appBaseExc, resolveDependsOn)
		if err != nil {
			return err
		}
		g.Steps = append(g.Steps, step)
	}

	return nil
}

func mergeGlobalInputs(g *graph.Graph, dir, relPath string, m *Manifest) error {
	if dir == "." {
		g.GlobalInputs = appendUnique(g.GlobalInputs, relPath)
		g.GlobalInputs = appendUnique(g.GlobalInputs, m.GlobalInputs...)
		g.GlobalExcludes = appendUnique(g.GlobalExcludes, m.GlobalExcludes...)
		return nil
	}
	if len(m.GlobalInputs) > 0 || len(m.GlobalExcludes) > 0 {
		return fmt.Errorf("global_inputs and global_excludes are only allowed in the root %s", Filename)
	}
	return nil
}

func resolveManifestApp(g *graph.Graph, dir, relPath string, m *Manifest) *graph.App {
	app := findAppByDir(g, dir)
	if app != nil {
		app.Source = "discovered+manifest"
		app.ManifestPath = relPath
		if m.Name != "" && m.Name != app.Name {
			renameApp(g, app, m.Name)
		}
		if m.Group != "" {
			if grp := findGroup(g, app.Name); grp != nil {
				grp.Label = m.Group
			}
		}
		return app
	}

	if dir == "." && m.Name == "" {
		return nil
	}

	appName := m.Name
	if appName == "" {
		appName = path.Base(dir)
	}
	app = &graph.App{
		Name:         appName,
		Dir:          dir,
		Kind:         "custom",
		Source:       "manifest",
		ManifestPath: relPath,
	}
	g.Apps = append(g.Apps, app)
	groupLabel := m.Group
	if groupLabel == "" {
		groupLabel = appName
	}
	g.Groups = append(g.Groups, &graph.Group{
		Key:   appName,
		Label: groupLabel,
	})
	return app
}

func applyAppInputs(g *graph.Graph, app *graph.App, dir, relPath string, m *Manifest) {
	if app != nil {
		for _, s := range g.Steps {
			if s.App != app.Name {
				continue
			}
			if dir != "." {
				s.Inputs.Include = appendUnique(s.Inputs.Include, relPath)
			}
			s.Inputs.Include = appendUnique(s.Inputs.Include, m.AddInputs...)
			s.Inputs.Exclude = appendUnique(s.Inputs.Exclude, m.ExcludeInputs...)
		}
		return
	}
	g.GlobalInputs = appendUnique(g.GlobalInputs, m.AddInputs...)
	g.GlobalExcludes = appendUnique(g.GlobalExcludes, m.ExcludeInputs...)
}

func sortedStepNames(steps map[string]StepOverride) []string {
	names := make([]string, 0, len(steps))
	for name := range steps {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func buildSiblingShortMap(g *graph.Graph, app *graph.App, stepNames []string) map[string]string {
	siblingShort := make(map[string]string)
	if app == nil {
		return siblingShort
	}
	prefix := app.Name + "-"
	for _, s := range g.Steps {
		if s.App == app.Name {
			if short, ok := strings.CutPrefix(s.Key, prefix); ok {
				siblingShort[short] = s.Key
			}
		}
	}
	for _, name := range stepNames {
		if short, ok := strings.CutPrefix(name, prefix); ok {
			siblingShort[short] = name
		} else if _, exists := findStep(g, name); !exists {
			siblingShort[name] = prefix + name
		}
	}
	return siblingShort
}

func appConventionInputs(g *graph.Graph, app *graph.App) ([]string, []string) {
	if app == nil {
		return nil, nil
	}
	for _, s := range g.Steps {
		if s.App == app.Name && len(s.Inputs.Include) > 0 {
			return slices.Clone(s.Inputs.Include), slices.Clone(s.Inputs.Exclude)
		}
	}
	return nil, nil
}

func buildCustomStep(app *graph.App, dir, relPath, name string, m *Manifest, ov StepOverride, appBaseInc, appBaseExc []string, resolveDeps func([]string) []string) (*graph.Step, error) {
	if !ov.Disable && strings.TrimSpace(ov.Command) == "" {
		return nil, fmt.Errorf("custom step %q must define command", name)
	}

	stepKey, stepApp, stepGroup, stepLabel := customStepIdentity(app, name, ov.Label)
	stepDir := ov.Dir
	if stepDir == "" {
		stepDir = dir
	}

	alwaysRun := ov.AlwaysRun != nil && *ov.AlwaysRun
	include := customStepIncludes(app, dir, relPath, m, ov, appBaseInc, alwaysRun)
	exclude := customStepExcludes(app, m, ov, appBaseExc)

	return &graph.Step{
		Key:       stepKey,
		Label:     stepLabel,
		App:       stepApp,
		Group:     stepGroup,
		Dir:       stepDir,
		Command:   ov.Command,
		Env:       maps.Clone(ov.Env),
		DependsOn: resolveDeps(ov.DependsOn),
		Inputs: graph.Inputs{
			Include: include,
			Exclude: exclude,
		},
		AlwaysRun: alwaysRun,
		Disabled:  ov.Disable,
		Source:    "custom",
		CI:        buildCIMetadata(nil, ov),
	}, nil
}

func customStepIdentity(app *graph.App, name, label string) (string, string, string, string) {
	if app == nil {
		if label == "" {
			label = name
		}
		return name, "", "", label
	}
	stepKey := name
	if !strings.HasPrefix(name, app.Name+"-") {
		stepKey = app.Name + "-" + name
	}
	if label == "" {
		label = app.Name + ": " + name
	}
	return stepKey, app.Name, app.Name, label
}

func customStepIncludes(app *graph.App, dir, relPath string, m *Manifest, ov StepOverride, appBaseInc []string, alwaysRun bool) []string {
	var include []string
	if len(ov.Inputs) > 0 {
		include = appendUnique(include, ov.Inputs...)
	} else {
		// Custom steps inside a discovered app inherit its watched inputs (including traced deps).
		include = appendUnique(include, appBaseInc...)
		include = appendUnique(include, ov.AddInputs...)
		if app != nil {
			include = appendUnique(include, m.AddInputs...)
		}
	}
	if !alwaysRun && len(include) == 0 && dir != "." {
		include = append(include, dir+"/**")
	}
	if !alwaysRun && len(include) > 0 && dir != "." {
		include = appendUnique(include, relPath)
	}
	return include
}

func customStepExcludes(app *graph.App, m *Manifest, ov StepOverride, appBaseExc []string) []string {
	var exclude []string
	exclude = appendUnique(exclude, appBaseExc...)
	if app != nil {
		exclude = appendUnique(exclude, m.ExcludeInputs...)
	}
	return appendUnique(exclude, ov.ExcludeInputs...)
}

func applyOverrideToStep(s *graph.Step, ov StepOverride, resolveDeps func([]string) []string) {
	s.Source = "override"
	if ov.Disable {
		s.Disabled = true
	}
	if ov.Label != "" {
		s.Label = ov.Label
	}
	if ov.Command != "" {
		s.Command = ov.Command
	}
	if ov.Dir != "" {
		s.Dir = ov.Dir
	}
	if len(ov.Env) > 0 {
		if s.Env == nil {
			s.Env = make(map[string]string, len(ov.Env))
		}
		maps.Copy(s.Env, ov.Env)
	}
	if ov.DependsOn != nil {
		s.DependsOn = resolveDeps(ov.DependsOn)
	}
	if ov.AlwaysRun != nil {
		s.AlwaysRun = *ov.AlwaysRun
	}
	if len(ov.Inputs) > 0 {
		s.Inputs.Include = slices.Clone(ov.Inputs)
	}
	s.Inputs.Include = appendUnique(s.Inputs.Include, ov.AddInputs...)
	s.Inputs.Exclude = appendUnique(s.Inputs.Exclude, ov.ExcludeInputs...)
	s.CI = buildCIMetadata(s.CI, ov)
}

func buildCIMetadata(existing *graph.CIMetadata, ov StepOverride) *graph.CIMetadata {
	hasAny := len(ov.Plugins) > 0 ||
		len(ov.Agents) > 0 ||
		ov.Matrix != nil ||
		len(ov.Secrets) > 0 ||
		len(ov.ArtifactPaths) > 0 ||
		ov.Retry != nil ||
		ov.Concurrency != 0 ||
		ov.ConcurrencyGroup != "" ||
		ov.If != "" ||
		ov.TimeoutInMinutes != 0

	if !hasAny {
		return existing
	}

	ci := &graph.CIMetadata{}
	if existing != nil {
		*ci = *existing
	}
	if len(ov.Plugins) > 0 {
		ci.Plugins = ov.Plugins
	}
	if len(ov.Agents) > 0 {
		if ci.Agents == nil {
			ci.Agents = make(map[string]any, len(ov.Agents))
		}
		maps.Copy(ci.Agents, ov.Agents)
	}
	if ov.Matrix != nil {
		ci.Matrix = ov.Matrix
	}
	if len(ov.Secrets) > 0 {
		ci.Secrets = appendUniqueSecrets(ci.Secrets, ov.Secrets...)
	}
	if len(ov.ArtifactPaths) > 0 {
		ci.ArtifactPaths = appendUnique(ci.ArtifactPaths, ov.ArtifactPaths...)
	}
	if ov.Retry != nil {
		ci.Retry = ov.Retry
	}
	if ov.Concurrency != 0 {
		ci.Concurrency = ov.Concurrency
	}
	if ov.ConcurrencyGroup != "" {
		ci.ConcurrencyGroup = ov.ConcurrencyGroup
	}
	if ov.If != "" {
		ci.If = ov.If
	}
	if ov.TimeoutInMinutes != 0 {
		ci.TimeoutInMinutes = ov.TimeoutInMinutes
	}
	return ci
}

func findAppByDir(g *graph.Graph, dir string) *graph.App {
	for _, a := range g.Apps {
		if a.Dir == dir {
			return a
		}
	}
	return nil
}

func findGroup(g *graph.Graph, key string) *graph.Group {
	for _, grp := range g.Groups {
		if grp.Key == key {
			return grp
		}
	}
	return nil
}

func findStep(g *graph.Graph, key string) (*graph.Step, bool) {
	for _, s := range g.Steps {
		if s.Key == key {
			return s, true
		}
	}
	return nil, false
}

func findStepForOverride(g *graph.Graph, app *graph.App, name string) *graph.Step {
	if s, ok := findStep(g, name); ok {
		return s
	}
	if app != nil {
		if s, ok := findStep(g, app.Name+"-"+name); ok {
			return s
		}
	}
	return nil
}

func renameApp(g *graph.Graph, app *graph.App, newName string) {
	oldName := app.Name
	oldPrefix := oldName + "-"
	newPrefix := newName + "-"

	app.Name = newName
	for _, grp := range g.Groups {
		if grp.Key == oldName {
			grp.Key = newName
			if grp.Label == oldName {
				grp.Label = newName
			}
		}
	}
	for _, s := range g.Steps {
		if s.App == oldName {
			s.App = newName
			if s.Group == oldName {
				s.Group = newName
			}
			if suffix, ok := strings.CutPrefix(s.Key, oldPrefix); ok {
				s.Key = newPrefix + suffix
			}
			if suffix, ok := strings.CutPrefix(s.Label, oldName+": "); ok {
				s.Label = newName + ": " + suffix
			}
		}
		for i, dep := range s.DependsOn {
			if dep == oldName {
				s.DependsOn[i] = newName
			} else if suffix, ok := strings.CutPrefix(dep, oldPrefix); ok {
				s.DependsOn[i] = newPrefix + suffix
			}
		}
	}
}

func appendUniqueSecrets(dst []graph.Secret, items ...graph.Secret) []graph.Secret {
	seen := make(map[graph.Secret]struct{}, len(dst))
	for _, x := range dst {
		seen[x] = struct{}{}
	}
	for _, x := range items {
		if x.Key == "" {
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
