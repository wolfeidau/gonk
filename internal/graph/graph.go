package graph

import "maps"

// Graph is the plain intermediate representation shared across discovery,
// manifest overrides, change filtering, local execution, and Buildkite emission.
type Graph struct {
	RootDir        string       `json:"root_dir,omitempty"`
	GlobalInputs   []string     `json:"global_inputs,omitempty"`
	GlobalExcludes []string     `json:"global_excludes,omitempty"`
	Apps           []*App       `json:"apps,omitempty"`
	OmittedApps    []OmittedApp `json:"omitted_apps,omitempty"`
	Groups         []*Group     `json:"groups,omitempty"`
	Steps          []*Step      `json:"steps"`
}

// OmittedApp records a project directory intentionally skipped during discovery
// (such as a crate excluded by a Cargo workspace) so --explain and CI annotations
// can explain why no steps were generated for it.
type OmittedApp struct {
	Name   string `json:"name"`
	Dir    string `json:"dir"`
	Kind   string `json:"kind"`
	Reason string `json:"reason"`
}

// App describes a discovered or manifest-defined project in the repository.
type App struct {
	Name         string   `json:"name"`
	Dir          string   `json:"dir"`
	Kind         string   `json:"kind"`
	Source       string   `json:"source"`
	ManifestPath string   `json:"manifest_path,omitempty"`
	Dependencies []string `json:"dependencies,omitempty"`
}

// Group models a Buildkite group block containing one or more steps.
type Group struct {
	Key       string   `json:"key"`
	Label     string   `json:"label"`
	DependsOn []string `json:"depends_on,omitempty"`
	If        string   `json:"if,omitempty"`
}

// Inputs defines zzglob include and exclude patterns watched by a step.
// GlobalInclude holds the ordered repository-wide global_inputs (including any ! negations),
// kept separate from Include because global negations only apply within GlobalInclude.
type Inputs struct {
	Include       []string `json:"include,omitempty"`
	Exclude       []string `json:"exclude,omitempty"`
	GlobalInclude []string `json:"global_include,omitempty"`
}

// Step is a single runnable command unit in the task graph.
type Step struct {
	Key       string            `json:"key"`
	Label     string            `json:"label,omitempty"`
	App       string            `json:"app,omitempty"`
	Group     string            `json:"group,omitempty"`
	Dir       string            `json:"dir,omitempty"`
	Command   string            `json:"command"`
	Env       map[string]string `json:"env,omitempty"`
	DependsOn []string          `json:"depends_on,omitempty"`
	Inputs    Inputs            `json:"inputs,omitzero"`
	AlwaysRun bool              `json:"always_run,omitempty"`
	Disabled  bool              `json:"disabled,omitempty"`
	Source    string            `json:"source,omitempty"`
	CI        *CIMetadata       `json:"ci,omitempty"`
}

// Secret represents a Buildkite secret reference, optionally bound to a custom env var.
type Secret struct {
	Key                 string `json:"key"`
	EnvironmentVariable string `json:"environment_variable,omitempty"`
}

// CIMetadata holds Buildkite-specific attributes ignored by the local runner.
type CIMetadata struct {
	Plugins          []map[string]any `json:"plugins,omitempty"`
	Agents           map[string]any   `json:"agents,omitempty"`
	Matrix           any              `json:"matrix,omitempty"`
	Secrets          []Secret         `json:"secrets,omitempty"`
	ArtifactPaths    []string         `json:"artifact_paths,omitempty"`
	Retry            any              `json:"retry,omitempty"`
	Concurrency      int              `json:"concurrency,omitempty"`
	ConcurrencyGroup string           `json:"concurrency_group,omitempty"`
	If               string           `json:"if,omitempty"`
	TimeoutInMinutes int              `json:"timeout_in_minutes,omitempty"`
}

// Clone returns a deep copy of the step so plan pruning does not mutate the source graph.
func (s *Step) Clone() *Step {
	if s == nil {
		return nil
	}
	cp := *s
	if s.Env != nil {
		cp.Env = maps.Clone(s.Env)
	}
	if s.DependsOn != nil {
		cp.DependsOn = append([]string(nil), s.DependsOn...)
	}
	if s.Inputs.Include != nil {
		cp.Inputs.Include = append([]string(nil), s.Inputs.Include...)
	}
	if s.Inputs.Exclude != nil {
		cp.Inputs.Exclude = append([]string(nil), s.Inputs.Exclude...)
	}
	if s.Inputs.GlobalInclude != nil {
		cp.Inputs.GlobalInclude = append([]string(nil), s.Inputs.GlobalInclude...)
	}
	if s.CI != nil {
		ci := *s.CI
		if s.CI.Secrets != nil {
			ci.Secrets = append([]Secret(nil), s.CI.Secrets...)
		}
		if s.CI.ArtifactPaths != nil {
			ci.ArtifactPaths = append([]string(nil), s.CI.ArtifactPaths...)
		}
		if s.CI.Agents != nil {
			ci.Agents = maps.Clone(s.CI.Agents)
		}
		if s.CI.Plugins != nil {
			ci.Plugins = make([]map[string]any, len(s.CI.Plugins))
			for i, p := range s.CI.Plugins {
				ci.Plugins[i] = maps.Clone(p)
			}
		}
		cp.CI = &ci
	}
	return &cp
}

// Clone returns a copy of the group.
func (g *Group) Clone() *Group {
	if g == nil {
		return nil
	}
	cp := *g
	if g.DependsOn != nil {
		cp.DependsOn = append([]string(nil), g.DependsOn...)
	}
	return &cp
}
