package graph

import (
	"fmt"
	"slices"

	"drjosh.dev/zzglob"

	"github.com/wolfeidau/gonk/internal/gitdiff"
)

// PlanMode describes the effective execution policy of a resolved plan.
type PlanMode string

const (
	PlanModeNormal   PlanMode = "normal"
	PlanModeFull     PlanMode = "full"
	PlanModeFailOpen PlanMode = "fail-open"
	PlanModeShadow   PlanMode = "shadow"
)

// NoOpStepKey is the key used when zero steps remain after change filtering.
const NoOpStepKey = "gonk-noop"

// ResolveOptions controls how a Graph is filtered against a gitdiff.Result.
type ResolveOptions struct {
	Shadow bool
	Only   []string
}

// Decision records why an individual step was selected or omitted.
type Decision struct {
	Key             string   `json:"key"`
	Label           string   `json:"label,omitempty"`
	App             string   `json:"app,omitempty"`
	Group           string   `json:"group,omitempty"`
	Selected        bool     `json:"selected"`
	Disabled        bool     `json:"disabled,omitempty"`
	Reason          string   `json:"reason"`
	MatchedPaths    []string `json:"matched_paths,omitempty"`
	EffectiveInputs Inputs   `json:"effective_inputs,omitempty"`
}

// ShadowReport captures the would-be change-filtered subset during a shadow run.
type ShadowReport struct {
	CanFilter    bool       `json:"can_filter"`
	Reason       string     `json:"reason,omitempty"`
	ChangedPaths []string   `json:"changed_paths"`
	WouldSelect  []string   `json:"would_select"`
	WouldOmit    []string   `json:"would_omit"`
	WouldNoOp    bool       `json:"would_noop"`
	Decisions    []Decision `json:"decisions"`
}

// Plan is the resolved, pruned execution plan ready for local running or Buildkite emission.
type Plan struct {
	Mode           PlanMode       `json:"mode"`
	Diff           gitdiff.Result `json:"diff"`
	Apps           []*App         `json:"apps,omitempty"`
	GlobalInputs   []string       `json:"global_inputs,omitempty"`
	GlobalExcludes []string       `json:"global_excludes,omitempty"`
	SelectedGroups []*Group       `json:"selected_groups,omitempty"`
	SelectedSteps  []*Step        `json:"selected_steps"`
	OmittedSteps   []*Step        `json:"omitted_steps,omitempty"`
	Decisions      []Decision     `json:"decisions"`
	NoOp           bool           `json:"noop"`
	NoOpStep       *Step          `json:"noop_step,omitempty"`
	Shadow         *ShadowReport  `json:"shadow,omitempty"`
	Warnings       []string       `json:"warnings,omitempty"`
}

// Resolve evaluates a Graph against a gitdiff.Result, applying glob matching,
// dependency pruning, empty group dropping, no-op fallback, and shadow reporting.
func Resolve(g *Graph, diff gitdiff.Result, opts ResolveOptions) (*Plan, error) {
	if g == nil {
		return nil, fmt.Errorf("graph is nil")
	}

	if err := validateStepKeys(g.Steps); err != nil {
		return nil, err
	}

	onlySet, err := buildOnlyFilter(g, opts.Only)
	if err != nil {
		return nil, err
	}

	plan := &Plan{
		Mode:           planMode(diff, opts.Shadow),
		Diff:           diff,
		Apps:           g.Apps,
		GlobalInputs:   slices.Clone(g.GlobalInputs),
		GlobalExcludes: slices.Clone(g.GlobalExcludes),
	}

	if opts.Shadow {
		// Shadow mode never alters the executed pipeline: run all enabled (and --only matched) steps,
		// while recording the would-be filtered subset in plan.Shadow.
		fullSelected, fullOmitted, fullDecisions := selectAllEnabled(g, onlySet, "shadow mode (full pipeline executed)")
		plan.SelectedSteps, plan.SelectedGroups = pruneAndAssemble(g, fullSelected)
		plan.OmittedSteps = fullOmitted
		plan.Decisions = fullDecisions
		if len(plan.SelectedSteps) == 0 {
			plan.NoOp = true
			plan.NoOpStep = defaultNoOpStep()
		}

		plan.Shadow = buildShadowReport(g, diff, onlySet, &plan.Warnings)
		return plan, nil
	}

	if diff.RunAll() {
		reason := diff.Reason
		if reason == "" {
			if diff.Status == gitdiff.StatusFailOpen {
				reason = "fail-open: running all steps"
			} else {
				reason = "full run"
			}
		}
		selected, omitted, decisions := selectAllEnabled(g, onlySet, reason)
		plan.SelectedSteps, plan.SelectedGroups = pruneAndAssemble(g, selected)
		plan.OmittedSteps = omitted
		plan.Decisions = decisions
		if len(plan.SelectedSteps) == 0 {
			plan.NoOp = true
			plan.NoOpStep = defaultNoOpStep()
		}
		return plan, nil
	}

	selected, omitted, decisions, warnings := evaluateFiltered(g, diff.ChangedPaths, onlySet)
	plan.Warnings = append(plan.Warnings, warnings...)
	plan.SelectedSteps, plan.SelectedGroups = pruneAndAssemble(g, selected)
	plan.OmittedSteps = omitted
	plan.Decisions = decisions
	if len(plan.SelectedSteps) == 0 {
		plan.NoOp = true
		plan.NoOpStep = defaultNoOpStep()
	}
	return plan, nil
}

func planMode(diff gitdiff.Result, shadow bool) PlanMode {
	if shadow {
		return PlanModeShadow
	}
	switch diff.Status {
	case gitdiff.StatusFailOpen:
		return PlanModeFailOpen
	case gitdiff.StatusFullRun:
		return PlanModeFull
	default:
		return PlanModeNormal
	}
}

func defaultNoOpStep() *Step {
	return &Step{
		Key:     NoOpStepKey,
		Label:   "No matching steps",
		Command: "echo 'gonk: no steps matched changed files'",
		Source:  "noop",
	}
}

func validateStepKeys(steps []*Step) error {
	seen := make(map[string]struct{}, len(steps))
	for _, s := range steps {
		if s.Key == "" {
			return fmt.Errorf("step has empty key")
		}
		if _, dup := seen[s.Key]; dup {
			return fmt.Errorf("duplicate step key %q", s.Key)
		}
		seen[s.Key] = struct{}{}
	}
	return nil
}

func buildOnlyFilter(g *Graph, only []string) (map[string]struct{}, error) {
	if len(only) == 0 {
		return nil, nil
	}
	stepKeys := make(map[string]struct{}, len(g.Steps))
	appSteps := make(map[string][]string)
	for _, s := range g.Steps {
		if s.Disabled {
			continue
		}
		stepKeys[s.Key] = struct{}{}
		if s.App != "" {
			appSteps[s.App] = append(appSteps[s.App], s.Key)
		}
	}

	selected := make(map[string]struct{})
	for _, target := range only {
		if _, ok := stepKeys[target]; ok {
			selected[target] = struct{}{}
			continue
		}
		if keys, ok := appSteps[target]; ok && len(keys) > 0 {
			for _, k := range keys {
				selected[k] = struct{}{}
			}
			continue
		}
		return nil, fmt.Errorf("unknown --only target %q", target)
	}
	return selected, nil
}

func selectAllEnabled(g *Graph, onlySet map[string]struct{}, reason string) ([]*Step, []*Step, []Decision) {
	var selected, omitted []*Step
	decisions := make([]Decision, 0, len(g.Steps))

	for _, s := range g.Steps {
		eff := effectiveInputs(g, s)
		if s.Disabled {
			omitted = append(omitted, s.Clone())
			decisions = append(decisions, Decision{
				Key:             s.Key,
				Label:           s.Label,
				App:             s.App,
				Group:           s.Group,
				Selected:        false,
				Disabled:        true,
				Reason:          "disabled by manifest",
				EffectiveInputs: eff,
			})
			continue
		}
		if onlySet != nil {
			if _, ok := onlySet[s.Key]; !ok {
				omitted = append(omitted, s.Clone())
				decisions = append(decisions, Decision{
					Key:             s.Key,
					Label:           s.Label,
					App:             s.App,
					Group:           s.Group,
					Selected:        false,
					Reason:          "excluded by --only filter",
					EffectiveInputs: eff,
				})
				continue
			}
		}
		selected = append(selected, s.Clone())
		decisions = append(decisions, Decision{
			Key:             s.Key,
			Label:           s.Label,
			App:             s.App,
			Group:           s.Group,
			Selected:        true,
			Reason:          reason,
			EffectiveInputs: eff,
		})
	}
	return selected, omitted, decisions
}

func evaluateFiltered(g *Graph, changedPaths []string, onlySet map[string]struct{}) ([]*Step, []*Step, []Decision, []string) {
	var selected, omitted []*Step
	var warnings []string
	decisions := make([]Decision, 0, len(g.Steps))

	globalInc, globalIncErr := compileGlobs(g.GlobalInputs)
	globalExc, globalExcErr := compileGlobs(g.GlobalExcludes)
	if globalIncErr != nil {
		warnings = append(warnings, fmt.Sprintf("fail-open on global_inputs: %v", globalIncErr))
	}
	if globalExcErr != nil {
		warnings = append(warnings, fmt.Sprintf("fail-open on global_excludes: %v", globalExcErr))
	}

	for _, s := range g.Steps {
		eff := effectiveInputs(g, s)
		if s.Disabled {
			omitted = append(omitted, s.Clone())
			decisions = append(decisions, Decision{
				Key:             s.Key,
				Label:           s.Label,
				App:             s.App,
				Group:           s.Group,
				Selected:        false,
				Disabled:        true,
				Reason:          "disabled by manifest",
				EffectiveInputs: eff,
			})
			continue
		}
		if onlySet != nil {
			if _, ok := onlySet[s.Key]; !ok {
				omitted = append(omitted, s.Clone())
				decisions = append(decisions, Decision{
					Key:             s.Key,
					Label:           s.Label,
					App:             s.App,
					Group:           s.Group,
					Selected:        false,
					Reason:          "excluded by --only filter",
					EffectiveInputs: eff,
				})
				continue
			}
		}

		if s.AlwaysRun || len(s.Inputs.Include) == 0 {
			selected = append(selected, s.Clone())
			decisions = append(decisions, Decision{
				Key:             s.Key,
				Label:           s.Label,
				App:             s.App,
				Group:           s.Group,
				Selected:        true,
				Reason:          "always run (no change filter)",
				EffectiveInputs: eff,
			})
			continue
		}

		if globalIncErr != nil || globalExcErr != nil {
			errMsg := globalIncErr
			if errMsg == nil {
				errMsg = globalExcErr
			}
			selected = append(selected, s.Clone())
			decisions = append(decisions, Decision{
				Key:             s.Key,
				Label:           s.Label,
				App:             s.App,
				Group:           s.Group,
				Selected:        true,
				Reason:          fmt.Sprintf("fail-open: invalid global glob: %v", errMsg),
				EffectiveInputs: eff,
			})
			continue
		}

		stepInc, incErr := compileGlobs(s.Inputs.Include)
		stepExc, excErr := compileGlobs(s.Inputs.Exclude)
		if incErr != nil || excErr != nil {
			errMsg := incErr
			if errMsg == nil {
				errMsg = excErr
			}
			warnings = append(warnings, fmt.Sprintf("fail-open on step %q: %v", s.Key, errMsg))
			selected = append(selected, s.Clone())
			decisions = append(decisions, Decision{
				Key:             s.Key,
				Label:           s.Label,
				App:             s.App,
				Group:           s.Group,
				Selected:        true,
				Reason:          fmt.Sprintf("fail-open: invalid glob: %v", errMsg),
				EffectiveInputs: eff,
			})
			continue
		}

		matched, reason := matchPaths(changedPaths, globalInc, globalExc, stepInc, stepExc)
		if len(matched) > 0 {
			selected = append(selected, s.Clone())
			decisions = append(decisions, Decision{
				Key:             s.Key,
				Label:           s.Label,
				App:             s.App,
				Group:           s.Group,
				Selected:        true,
				Reason:          reason,
				MatchedPaths:    matched,
				EffectiveInputs: eff,
			})
		} else {
			omitted = append(omitted, s.Clone())
			decisions = append(decisions, Decision{
				Key:             s.Key,
				Label:           s.Label,
				App:             s.App,
				Group:           s.Group,
				Selected:        false,
				Reason:          "no changed files matched inputs",
				EffectiveInputs: eff,
			})
		}
	}

	return selected, omitted, decisions, warnings
}

func buildShadowReport(g *Graph, diff gitdiff.Result, onlySet map[string]struct{}, warnings *[]string) *ShadowReport {
	if diff.Status == gitdiff.StatusFailOpen {
		return &ShadowReport{
			CanFilter: false,
			Reason:    fmt.Sprintf("shadow diff unavailable: %s", diff.Reason),
		}
	}
	if diff.Status == gitdiff.StatusFullRun && len(diff.ChangedPaths) == 0 {
		return &ShadowReport{
			CanFilter: false,
			Reason:    fmt.Sprintf("shadow diff unavailable: %s", diff.Reason),
		}
	}

	wouldSel, wouldOmit, decisions, w := evaluateFiltered(g, diff.ChangedPaths, onlySet)
	*warnings = append(*warnings, w...)

	selKeys := make([]string, 0, len(wouldSel))
	for _, s := range wouldSel {
		selKeys = append(selKeys, s.Key)
	}
	omitKeys := make([]string, 0, len(wouldOmit))
	for _, s := range wouldOmit {
		omitKeys = append(omitKeys, s.Key)
	}

	return &ShadowReport{
		CanFilter:    true,
		Reason:       diff.Reason,
		ChangedPaths: slices.Clone(diff.ChangedPaths),
		WouldSelect:  selKeys,
		WouldOmit:    omitKeys,
		WouldNoOp:    len(selKeys) == 0,
		Decisions:    decisions,
	}
}

type compiledGlob struct {
	raw     string
	pattern *zzglob.Pattern
}

func compileGlobs(patterns []string) ([]compiledGlob, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	out := make([]compiledGlob, 0, len(patterns))
	for _, raw := range patterns {
		p, err := zzglob.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("pattern %q: %w", raw, err)
		}
		out = append(out, compiledGlob{raw: raw, pattern: p})
	}
	return out, nil
}

func matchPaths(changedPaths []string, globalInc, globalExc, stepInc, stepExc []compiledGlob) ([]string, string) {
	var matched []string
	var firstReason string

	for _, cp := range changedPaths {
		if matchesAny(cp, globalExc) {
			continue
		}
		if pat, ok := firstMatch(cp, globalInc); ok {
			matched = append(matched, cp)
			if firstReason == "" {
				firstReason = fmt.Sprintf("matched global input %q (%s)", pat, cp)
			}
			continue
		}
		if matchesAny(cp, stepExc) {
			continue
		}
		if pat, ok := firstMatch(cp, stepInc); ok {
			matched = append(matched, cp)
			if firstReason == "" {
				firstReason = fmt.Sprintf("matched %q (%s)", pat, cp)
			}
		}
	}

	return matched, firstReason
}

func matchesAny(path string, globs []compiledGlob) bool {
	for _, g := range globs {
		if g.pattern.Match(path) {
			return true
		}
	}
	return false
}

func firstMatch(path string, globs []compiledGlob) (string, bool) {
	for _, g := range globs {
		if g.pattern.Match(path) {
			return g.raw, true
		}
	}
	return "", false
}

func effectiveInputs(g *Graph, s *Step) Inputs {
	if s.AlwaysRun || len(s.Inputs.Include) == 0 {
		return Inputs{}
	}
	return Inputs{
		Include: dedupeOrder(s.Inputs.Include, g.GlobalInputs),
		Exclude: dedupeOrder(s.Inputs.Exclude, g.GlobalExcludes),
	}
}

func dedupeOrder(lists ...[]string) []string {
	var out []string
	seen := make(map[string]struct{})
	for _, list := range lists {
		for _, item := range list {
			if item == "" {
				continue
			}
			if _, ok := seen[item]; ok {
				continue
			}
			seen[item] = struct{}{}
			out = append(out, item)
		}
	}
	return out
}

// pruneAndAssemble drops empty groups and rewrites depends_on references so
// omitted intermediate steps preserve transitive edges to surviving steps and
// dangling references are cleanly removed.
func pruneAndAssemble(g *Graph, selectedSteps []*Step) ([]*Step, []*Group) {
	survivingSteps := make(map[string]struct{}, len(selectedSteps))
	usedGroups := make(map[string]struct{})
	for _, s := range selectedSteps {
		survivingSteps[s.Key] = struct{}{}
		if s.Group != "" {
			usedGroups[s.Group] = struct{}{}
		}
	}

	survivingGroups := make(map[string]struct{}, len(usedGroups))
	var selectedGroups []*Group
	for _, grp := range g.Groups {
		if _, ok := usedGroups[grp.Key]; ok {
			survivingGroups[grp.Key] = struct{}{}
			selectedGroups = append(selectedGroups, grp.Clone())
		}
	}

	// Build full dependency lookup over all original steps and groups to resolve
	// transitive dependencies through omitted nodes.
	depsByKey := make(map[string][]string, len(g.Steps)+len(g.Groups))
	for _, s := range g.Steps {
		depsByKey[s.Key] = s.DependsOn
	}
	for _, grp := range g.Groups {
		depsByKey[grp.Key] = grp.DependsOn
	}

	isSurviving := func(key string) bool {
		if _, ok := survivingSteps[key]; ok {
			return true
		}
		_, ok := survivingGroups[key]
		return ok
	}

	pruneDeps := func(ownerKey string, rawDeps []string) []string {
		if len(rawDeps) == 0 {
			return nil
		}
		var result []string
		added := make(map[string]struct{})
		visited := map[string]struct{}{ownerKey: {}}

		queue := append([]string(nil), rawDeps...)
		for len(queue) > 0 {
			dep := queue[0]
			queue = queue[1:]

			if _, seen := visited[dep]; seen {
				continue
			}
			visited[dep] = struct{}{}

			if isSurviving(dep) {
				if _, ok := added[dep]; !ok {
					added[dep] = struct{}{}
					result = append(result, dep)
				}
				continue
			}

			// Omitted node: traverse its own dependencies so ordering is preserved.
			if next, ok := depsByKey[dep]; ok {
				queue = append(queue, next...)
			}
		}
		return result
	}

	for _, s := range selectedSteps {
		s.DependsOn = pruneDeps(s.Key, s.DependsOn)
	}
	for _, grp := range selectedGroups {
		grp.DependsOn = pruneDeps(grp.Key, grp.DependsOn)
	}

	return selectedSteps, selectedGroups
}
