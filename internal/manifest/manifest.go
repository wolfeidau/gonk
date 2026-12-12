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
	Secrets          []string          `yaml:"secrets"`
	ArtifactPaths    []string          `yaml:"artifact_paths"`
	Retry            any               `yaml:"retry"`
	Concurrency      int               `yaml:"concurrency"`
	ConcurrencyGroup string            `yaml:"concurrency_group"`
	If               string            `yaml:"if"`
	TimeoutInMinutes int               `yaml:"timeout_in_minutes"`
}

// Apply finds all gonk.yaml files under rootDir and merges them onto g in deterministic order.
func Apply(ctx context.Context, rootDir string, g *graph.Graph, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return fmt.Errorf("failed to resolve root dir %q: %w", rootDir, err)
	}

	var manifestDirs []string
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
		return fmt.Errorf("failed to scan manifests in %q: %w", absRoot, err)
	}

	slices.SortFunc(manifestDirs, func(a, b string) int {
		if a == "." && b != "." {
			return -1
		}
		if b == "." && a != "." {
			return 1
		}
		return strings.Compare(a, b)
	})

	for _, dir := range manifestDirs {
		relPath := Filename
		if dir != "." {
			relPath = dir + "/" + Filename
		}
		fullPath := filepath.Join(absRoot, filepath.FromSlash(relPath))
		m, err := parseFile(fullPath)
		if err != nil {
			return fmt.Errorf("failed to parse %s: %w", relPath, err)
		}
		if err := mergeManifest(g, dir, relPath, m); err != nil {
			return fmt.Errorf("failed to apply %s: %w", relPath, err)
		}
		logger.Debug("applied manifest", "path", relPath)
	}

	return nil
}

func parseFile(fullPath string) (*Manifest, error) {
	data, err := os.ReadFile(fullPath)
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
	if dir == "." {
		g.GlobalInputs = appendUnique(g.GlobalInputs, relPath)
		g.GlobalInputs = appendUnique(g.GlobalInputs, m.GlobalInputs...)
		g.GlobalExcludes = appendUnique(g.GlobalExcludes, m.GlobalExcludes...)
	} else if len(m.GlobalInputs) > 0 || len(m.GlobalExcludes) > 0 {
		return fmt.Errorf("global_inputs and global_excludes are only allowed in the root %s", Filename)
	}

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
	} else if dir != "." || m.Name != "" {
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
	}

	// Apply app-scoped inputs/excludes and manifest invalidation to existing steps in this app.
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
	} else if len(m.AddInputs) > 0 || len(m.ExcludeInputs) > 0 {
		// Root manifest without a root app: apply add/exclude inputs to root-level custom steps later,
		// or to all steps if present.
		g.GlobalInputs = appendUnique(g.GlobalInputs, m.AddInputs...)
		g.GlobalExcludes = appendUnique(g.GlobalExcludes, m.ExcludeInputs...)
	}

	stepNames := make([]string, 0, len(m.Steps))
	for name := range m.Steps {
		stepNames = append(stepNames, name)
	}
	slices.Sort(stepNames)

	// Build a set of known sibling step names so short depends_on entries (e.g. "lint") resolve cleanly.
	siblingShort := make(map[string]string)
	if app != nil {
		prefix := app.Name + "-"
		for _, s := range g.Steps {
			if s.App == app.Name && strings.HasPrefix(s.Key, prefix) {
				siblingShort[strings.TrimPrefix(s.Key, prefix)] = s.Key
			}
		}
		for _, name := range stepNames {
			if strings.HasPrefix(name, prefix) {
				siblingShort[strings.TrimPrefix(name, prefix)] = name
			} else if _, exists := findStep(g, name); !exists {
				siblingShort[name] = prefix + name
			}
		}
	}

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

	for _, name := range stepNames {
		ov := m.Steps[name]
		existing := findStepForOverride(g, app, name)
		if existing != nil {
			applyOverrideToStep(existing, ov, resolveDependsOn)
			if dir != "." {
				existing.Inputs.Include = appendUnique(existing.Inputs.Include, relPath)
			}
			continue
		}

		// New custom step.
		if !ov.Disable && strings.TrimSpace(ov.Command) == "" {
			return fmt.Errorf("custom step %q must define command", name)
		}

		stepKey := name
		stepApp := ""
		stepGroup := ""
		stepLabel := ov.Label
		if app != nil {
			stepApp = app.Name
			stepGroup = app.Name
			if !strings.HasPrefix(name, app.Name+"-") {
				stepKey = app.Name + "-" + name
			}
			if stepLabel == "" {
				stepLabel = app.Name + ": " + name
			}
		} else if stepLabel == "" {
			stepLabel = name
		}

		stepDir := ov.Dir
		if stepDir == "" {
			stepDir = dir
		}

		var include []string
		if len(ov.Inputs) > 0 {
			include = appendUnique(include, ov.Inputs...)
		} else {
			include = appendUnique(include, ov.AddInputs...)
			if app != nil {
				include = appendUnique(include, m.AddInputs...)
			}
		}
		alwaysRun := false
		if ov.AlwaysRun != nil {
			alwaysRun = *ov.AlwaysRun
		}
		if !alwaysRun && len(include) == 0 && dir != "." {
			include = append(include, dir+"/**")
		}
		if !alwaysRun && len(include) > 0 && dir != "." {
			include = appendUnique(include, relPath)
		}

		var exclude []string
		if app != nil {
			exclude = appendUnique(exclude, m.ExcludeInputs...)
		}
		exclude = appendUnique(exclude, ov.ExcludeInputs...)

		step := &graph.Step{
			Key:       stepKey,
			Label:     stepLabel,
			App:       stepApp,
			Group:     stepGroup,
			Dir:       stepDir,
			Command:   ov.Command,
			Env:       maps.Clone(ov.Env),
			DependsOn: resolveDependsOn(ov.DependsOn),
			Inputs: graph.Inputs{
				Include: include,
				Exclude: exclude,
			},
			AlwaysRun: alwaysRun,
			Disabled:  ov.Disable,
			Source:    "custom",
			CI:        buildCIMetadata(nil, ov),
		}
		g.Steps = append(g.Steps, step)
	}

	return nil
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
		ci.Secrets = appendUnique(ci.Secrets, ov.Secrets...)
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
			if strings.HasPrefix(s.Key, oldPrefix) {
				s.Key = newPrefix + strings.TrimPrefix(s.Key, oldPrefix)
			}
			if strings.HasPrefix(s.Label, oldName+": ") {
				s.Label = newName + ": " + strings.TrimPrefix(s.Label, oldName+": ")
			}
		}
		for i, dep := range s.DependsOn {
			if dep == oldName {
				s.DependsOn[i] = newName
			} else if strings.HasPrefix(dep, oldPrefix) {
				s.DependsOn[i] = newPrefix + strings.TrimPrefix(dep, oldPrefix)
			}
		}
	}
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
