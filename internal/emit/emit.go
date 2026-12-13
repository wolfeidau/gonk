package emit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/buildkite/go-pipeline"
	"gopkg.in/yaml.v3"

	"github.com/wolfeidau/gonk/internal/graph"
)

// Format controls emitted pipeline serialization format.
type Format string

const (
	FormatYAML Format = "yaml"
	FormatJSON Format = "json"
)

// BuildPipeline converts a resolved graph.Plan into a Buildkite pipeline.Pipeline.
// Empty groups are omitted, dangling depends_on references are already pruned,
// and zero remaining steps produce a lightweight no-op step.
func BuildPipeline(plan *graph.Plan) *pipeline.Pipeline {
	if plan.NoOp {
		noop := plan.NoOpStep
		if noop == nil {
			noop = &graph.Step{
				Key:     graph.NoOpStepKey,
				Label:   "No matching steps",
				Command: "echo 'gonk: no steps matched changed files'",
			}
		}
		return &pipeline.Pipeline{
			Steps: pipeline.Steps{toCommandStep(noop)},
		}
	}

	groupByKey := make(map[string]*graph.Group, len(plan.SelectedGroups))
	for _, grp := range plan.SelectedGroups {
		groupByKey[grp.Key] = grp
	}

	groupSteps := make(map[string]pipeline.Steps, len(plan.SelectedGroups))
	for _, s := range plan.SelectedSteps {
		if s.Group != "" {
			if _, ok := groupByKey[s.Group]; ok {
				groupSteps[s.Group] = append(groupSteps[s.Group], toCommandStep(s))
			}
		}
	}

	emittedGroups := make(map[string]bool, len(plan.SelectedGroups))
	var topSteps pipeline.Steps
	for _, s := range plan.SelectedSteps {
		if s.Group != "" {
			if grp, ok := groupByKey[s.Group]; ok {
				if emittedGroups[grp.Key] {
					continue
				}
				emittedGroups[grp.Key] = true
				topSteps = append(topSteps, toGroupStep(grp, groupSteps[grp.Key]))
				continue
			}
		}
		topSteps = append(topSteps, toCommandStep(s))
	}

	return &pipeline.Pipeline{
		Steps: topSteps,
	}
}

// Marshal serializes a resolved plan as a Buildkite YAML or JSON pipeline.
func Marshal(plan *graph.Plan, format Format) ([]byte, error) {
	if format == "" {
		format = FormatYAML
	}
	p := BuildPipeline(plan)

	switch format {
	case FormatJSON:
		data, err := json.MarshalIndent(p, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("failed to marshal pipeline JSON: %w", err)
		}
		return append(data, '\n'), nil
	case FormatYAML:
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(p); err != nil {
			return nil, fmt.Errorf("failed to marshal pipeline YAML: %w", err)
		}
		if err := enc.Close(); err != nil {
			return nil, fmt.Errorf("failed to close YAML encoder: %w", err)
		}
		return buf.Bytes(), nil
	default:
		return nil, fmt.Errorf("unsupported emit format %q (expected yaml or json)", format)
	}
}

func toGroupStep(grp *graph.Group, children pipeline.Steps) *pipeline.GroupStep {
	label := grp.Label
	if label == "" {
		label = grp.Key
	}
	gs := &pipeline.GroupStep{
		Key:   grp.Key,
		Group: &label,
		Steps: children,
	}
	rem := make(map[string]any)
	if len(grp.DependsOn) > 0 {
		rem["depends_on"] = slices.Clone(grp.DependsOn)
	}
	if grp.If != "" {
		rem["if"] = grp.If
	}
	if len(rem) > 0 {
		gs.RemainingFields = rem
	}
	return gs
}

func toCommandStep(s *graph.Step) *pipeline.CommandStep {
	cmd := s.Command
	if s.Dir != "" && s.Dir != "." {
		cmd = fmt.Sprintf("cd %s && %s", shellQuote(s.Dir), cmd)
	}

	cs := &pipeline.CommandStep{
		Key:     s.Key,
		Label:   s.Label,
		Command: cmd,
	}
	if len(s.Env) > 0 {
		cs.Env = maps.Clone(s.Env)
	}

	rem := make(map[string]any)
	if len(s.DependsOn) > 0 {
		rem["depends_on"] = slices.Clone(s.DependsOn)
	}
	if s.CI != nil {
		applyCIMetadata(cs, rem, s.CI)
	}
	if len(rem) > 0 {
		cs.RemainingFields = rem
	}
	return cs
}

func applyCIMetadata(cs *pipeline.CommandStep, rem map[string]any, ci *graph.CIMetadata) {
	if len(ci.ArtifactPaths) > 0 {
		cs.ArtifactPaths = slices.Clone(ci.ArtifactPaths)
	}
	if len(ci.Secrets) > 0 {
		cs.Secrets = buildSecrets(ci.Secrets)
	}
	if len(ci.Plugins) > 0 {
		cs.Plugins = buildPlugins(ci.Plugins)
	}
	if len(ci.Agents) > 0 {
		rem["agents"] = maps.Clone(ci.Agents)
	}
	if ci.Matrix != nil {
		rem["matrix"] = ci.Matrix
	}
	if ci.Retry != nil {
		rem["retry"] = ci.Retry
	}
	if ci.Concurrency > 0 {
		rem["concurrency"] = ci.Concurrency
	}
	if ci.ConcurrencyGroup != "" {
		rem["concurrency_group"] = ci.ConcurrencyGroup
	}
	if ci.If != "" {
		rem["if"] = ci.If
	}
	if ci.TimeoutInMinutes > 0 {
		rem["timeout_in_minutes"] = ci.TimeoutInMinutes
	}
}

func buildSecrets(keys []string) pipeline.Secrets {
	secrets := make(pipeline.Secrets, 0, len(keys))
	for _, key := range keys {
		secrets = append(secrets, pipeline.Secret{Key: key})
	}
	return secrets
}

func buildPlugins(rawPlugins []map[string]any) pipeline.Plugins {
	plugins := make(pipeline.Plugins, 0, len(rawPlugins))
	for _, raw := range rawPlugins {
		sources := make([]string, 0, len(raw))
		for src := range raw {
			sources = append(sources, src)
		}
		slices.Sort(sources)
		for _, src := range sources {
			plugins = append(plugins, &pipeline.Plugin{
				Source: src,
				Config: raw[src],
			})
		}
	}
	return plugins
}

func shellQuote(s string) string {
	if s == "" {
		return "''"
	}
	for _, r := range s {
		if !isShellSafeRune(r) {
			return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
		}
	}
	return s
}

func isShellSafeRune(r rune) bool {
	return (r >= 'a' && r <= 'z') ||
		(r >= 'A' && r <= 'Z') ||
		(r >= '0' && r <= '9') ||
		r == '/' || r == '-' || r == '_' || r == '.'
}
