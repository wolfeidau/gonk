package emit

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/ordered"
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
func BuildPipeline(plan *graph.Plan) (*pipeline.Pipeline, error) {
	if plan.NoOp {
		noop := plan.NoOpStep
		if noop == nil {
			noop = &graph.Step{
				Key:     graph.NoOpStepKey,
				Label:   "No matching steps",
				Command: "echo 'gonk: no steps matched changed files'",
			}
		}
		cs, err := toCommandStep(noop)
		if err != nil {
			return nil, err
		}
		return &pipeline.Pipeline{
			Steps: pipeline.Steps{cs},
		}, nil
	}

	groupByKey := make(map[string]*graph.Group, len(plan.SelectedGroups))
	for _, grp := range plan.SelectedGroups {
		groupByKey[grp.Key] = grp
	}

	groupSteps := make(map[string]pipeline.Steps, len(plan.SelectedGroups))
	stepCmds := make(map[string]*pipeline.CommandStep, len(plan.SelectedSteps))
	for _, s := range plan.SelectedSteps {
		cs, err := toCommandStep(s)
		if err != nil {
			return nil, err
		}
		stepCmds[s.Key] = cs
		if s.Group != "" {
			if _, ok := groupByKey[s.Group]; ok {
				groupSteps[s.Group] = append(groupSteps[s.Group], cs)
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
		topSteps = append(topSteps, stepCmds[s.Key])
	}

	return &pipeline.Pipeline{
		Steps: topSteps,
	}, nil
}

// Marshal serializes a resolved plan as a Buildkite YAML or JSON pipeline.
func Marshal(plan *graph.Plan, format Format) ([]byte, error) {
	if format == "" {
		format = FormatYAML
	}
	p, err := BuildPipeline(plan)
	if err != nil {
		return nil, err
	}

	var node yaml.Node
	if err := node.Encode(p); err != nil {
		return nil, fmt.Errorf("failed to encode pipeline: %w", err)
	}
	normalizeSecretsYAML(&node)

	switch format {
	case FormatJSON:
		var raw any
		if err := node.Decode(&raw); err != nil {
			return nil, fmt.Errorf("failed to decode pipeline for JSON: %w", err)
		}
		data, err := json.MarshalIndent(raw, "", "  ")
		if err != nil {
			return nil, fmt.Errorf("failed to marshal pipeline JSON: %w", err)
		}
		return append(data, '\n'), nil
	case FormatYAML:
		var buf bytes.Buffer
		enc := yaml.NewEncoder(&buf)
		enc.SetIndent(2)
		if err := enc.Encode(&node); err != nil {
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

// normalizeSecretsYAML rewrites go-pipeline's `secrets: [{key, environment_variable}]`
// sequence into Buildkite's official schema-valid forms: `[]string` when no secret binds
// a custom environment variable, or `{ENV_VAR: key}` mapping when any secret does.
func normalizeSecretsYAML(node *yaml.Node) {
	if node == nil {
		return
	}
	if node.Kind == yaml.MappingNode {
		for i := 0; i+1 < len(node.Content); i += 2 {
			if node.Content[i].Value == "secrets" && node.Content[i+1].Kind == yaml.SequenceNode {
				rewriteSecretsNode(node.Content[i+1])
				continue
			}
			normalizeSecretsYAML(node.Content[i+1])
		}
		return
	}
	for _, child := range node.Content {
		normalizeSecretsYAML(child)
	}
}

func rewriteSecretsNode(seq *yaml.Node) {
	var parsed []graph.Secret
	hasEnvOverride := false
	for _, item := range seq.Content {
		if item.Kind != yaml.MappingNode {
			return
		}
		var sec graph.Secret
		for i := 0; i+1 < len(item.Content); i += 2 {
			switch item.Content[i].Value {
			case "key":
				sec.Key = item.Content[i+1].Value
			case "environment_variable":
				sec.EnvironmentVariable = item.Content[i+1].Value
			}
		}
		if sec.Key == "" {
			return
		}
		if sec.EnvironmentVariable != "" {
			hasEnvOverride = true
		}
		parsed = append(parsed, sec)
	}

	if !hasEnvOverride {
		seq.Content = make([]*yaml.Node, 0, len(parsed))
		for _, sec := range parsed {
			seq.Content = append(seq.Content, &yaml.Node{
				Kind:  yaml.ScalarNode,
				Tag:   "!!str",
				Value: sec.Key,
			})
		}
		return
	}

	seq.Kind = yaml.MappingNode
	seq.Tag = "!!map"
	seq.Content = make([]*yaml.Node, 0, len(parsed)*2)
	for _, sec := range parsed {
		envName := sec.EnvironmentVariable
		if envName == "" {
			envName = sec.Key
		}
		seq.Content = append(seq.Content,
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: envName},
			&yaml.Node{Kind: yaml.ScalarNode, Tag: "!!str", Value: sec.Key},
		)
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

func toCommandStep(s *graph.Step) (*pipeline.CommandStep, error) {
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
		if err := applyCIMetadata(cs, rem, s.CI); err != nil {
			return nil, fmt.Errorf("step %q: %w", s.Key, err)
		}
	}
	if len(rem) > 0 {
		cs.RemainingFields = rem
	}
	return cs, nil
}

func applyCIMetadata(cs *pipeline.CommandStep, rem map[string]any, ci *graph.CIMetadata) error {
	if len(ci.ArtifactPaths) > 0 {
		cs.ArtifactPaths = slices.Clone(ci.ArtifactPaths)
	}
	if len(ci.Secrets) > 0 {
		cs.Secrets = buildSecrets(ci.Secrets)
	}
	if len(ci.Plugins) > 0 {
		cs.Plugins = buildPlugins(ci.Plugins)
	}
	if ci.Matrix != nil {
		m, err := buildMatrix(ci.Matrix)
		if err != nil {
			return err
		}
		cs.Matrix = m
	}
	if len(ci.Agents) > 0 {
		rem["agents"] = maps.Clone(ci.Agents)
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
	return nil
}

func buildMatrix(raw any) (*pipeline.Matrix, error) {
	var node yaml.Node
	if err := node.Encode(raw); err != nil {
		return nil, fmt.Errorf("failed to encode matrix: %w", err)
	}
	var m pipeline.Matrix
	if err := ordered.Unmarshal(&node, &m); err != nil {
		return nil, fmt.Errorf("invalid matrix configuration: %w", err)
	}
	return &m, nil
}

func buildSecrets(items []graph.Secret) pipeline.Secrets {
	secrets := make(pipeline.Secrets, 0, len(items))
	for _, s := range items {
		secrets = append(secrets, pipeline.Secret{
			Key:                 s.Key,
			EnvironmentVariable: s.EnvironmentVariable,
		})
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
