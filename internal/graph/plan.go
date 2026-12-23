package graph

import (
	"fmt"
	"slices"
	"strings"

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
	EffectiveInputs Inputs   `json:"effective_inputs,omitzero"`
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
	OmittedApps    []OmittedApp   `json:"omitted_apps,omitempty"`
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
		OmittedApps:    slices.Clone(g.OmittedApps),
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
		eff := g.EffectiveInputs(s)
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

	globalInc, globalExc, globalWarnings, globalErr := compileGlobalGlobs(g)
	warnings = append(warnings, globalWarnings...)

	for _, s := range g.Steps {
		dec, warn := evaluateStep(g, s, changedPaths, onlySet, globalInc, globalExc, globalErr)
		if warn != "" {
			warnings = append(warnings, warn)
		}
		decisions = append(decisions, dec)
		if dec.Selected {
			selected = append(selected, s.Clone())
		} else {
			omitted = append(omitted, s.Clone())
		}
	}

	return selected, omitted, decisions, warnings
}

func compileGlobalGlobs(g *Graph) ([]compiledGlob, []compiledGlob, []string, error) {
	var warnings []string
	globalInc, incErr := compileGlobalInputGlobs(g.GlobalInputs)
	globalExc, excErr := compileGlobs(g.GlobalExcludes)
	if incErr != nil {
		warnings = append(warnings, fmt.Sprintf("fail-open on global_inputs: %v", incErr))
	}
	if excErr != nil {
		warnings = append(warnings, fmt.Sprintf("fail-open on global_excludes: %v", excErr))
	}
	globalErr := incErr
	if globalErr == nil {
		globalErr = excErr
	}
	return globalInc, globalExc, warnings, globalErr
}

func evaluateStep(g *Graph, s *Step, changedPaths []string, onlySet map[string]struct{}, globalInc, globalExc []compiledGlob, globalErr error) (Decision, string) {
	dec := Decision{
		Key:             s.Key,
		Label:           s.Label,
		App:             s.App,
		Group:           s.Group,
		EffectiveInputs: g.EffectiveInputs(s),
	}

	if s.Disabled {
		dec.Disabled = true
		dec.Reason = "disabled by manifest"
		return dec, ""
	}
	if onlySet != nil {
		if _, ok := onlySet[s.Key]; !ok {
			dec.Reason = "excluded by --only filter"
			return dec, ""
		}
	}
	if s.AlwaysRun || len(s.Inputs.Include) == 0 {
		dec.Selected = true
		dec.Reason = "always run (no change filter)"
		return dec, ""
	}
	if globalErr != nil {
		dec.Selected = true
		dec.Reason = fmt.Sprintf("fail-open: invalid global glob: %v", globalErr)
		return dec, ""
	}

	stepInc, incErr := compileGlobs(s.Inputs.Include)
	stepExc, excErr := compileGlobs(s.Inputs.Exclude)
	if incErr != nil || excErr != nil {
		errMsg := incErr
		if errMsg == nil {
			errMsg = excErr
		}
		dec.Selected = true
		dec.Reason = fmt.Sprintf("fail-open: invalid glob: %v", errMsg)
		return dec, fmt.Sprintf("fail-open on step %q: %v", s.Key, errMsg)
	}

	matched, reason := matchPaths(changedPaths, globalInc, globalExc, stepInc, stepExc)
	if len(matched) > 0 {
		dec.Selected = true
		dec.Reason = reason
		dec.MatchedPaths = matched
		return dec, ""
	}
	dec.Reason = "no changed files matched inputs"
	return dec, ""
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
	negated bool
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

// ParseGlobalInputPattern parses a global_inputs pattern (supporting a leading !
// negation) and returns the compiled zzglob pattern and whether it is negated.
func ParseGlobalInputPattern(raw string) (*zzglob.Pattern, bool, error) {
	expr := raw
	negated := false
	if trimmed, ok := strings.CutPrefix(raw, "!"); ok {
		negated = true
		expr = trimmed
		if expr == "" {
			return nil, false, fmt.Errorf("pattern %q: empty negated pattern", raw)
		}
	}
	p, err := zzglob.Parse(expr)
	if err != nil {
		return nil, false, fmt.Errorf("pattern %q: %w", raw, err)
	}
	return p, negated, nil
}

func compileGlobalInputGlobs(patterns []string) ([]compiledGlob, error) {
	if len(patterns) == 0 {
		return nil, nil
	}
	out := make([]compiledGlob, 0, len(patterns))
	for _, raw := range patterns {
		p, negated, err := ParseGlobalInputPattern(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, compiledGlob{raw: raw, pattern: p, negated: negated})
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
		if pat, ok := matchGlobalInput(cp, globalInc); ok {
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

func matchGlobalInput(path string, globs []compiledGlob) (string, bool) {
	var matchedPat string
	matched := false
	for _, g := range globs {
		if !g.pattern.Match(path) {
			continue
		}
		if g.negated {
			matched = false
			matchedPat = ""
			continue
		}
		if !matched {
			matchedPat = g.raw
			matched = true
		}
	}
	return matchedPat, matched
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

// EffectiveInputs returns the step and global glob inputs watched by s.
// GlobalInclude preserves g.GlobalInputs in evaluation order so ! negations
// remain scoped to global inputs rather than appearing to negate step inputs.
// Steps that always run or have no include globs return an empty Inputs value.
func (g *Graph) EffectiveInputs(s *Step) Inputs {
	if s.AlwaysRun || len(s.Inputs.Include) == 0 {
		return Inputs{}
	}
	return Inputs{
		Include:       dedupeOrder(s.Inputs.Include),
		Exclude:       dedupeOrder(s.Inputs.Exclude, g.GlobalExcludes),
		GlobalInclude: nonEmptyPatterns(g.GlobalInputs),
	}
}

func nonEmptyPatterns(patterns []string) []string {
	var out []string
	for _, p := range patterns {
		if p != "" {
			out = append(out, p)
		}
	}
	return out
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

// PruneDependencies clones steps and rewrites each step's DependsOn using the
// same transitive pruning logic as Resolve, preserving edges through omitted or
// disabled intermediate nodes while dropping dangling references.
func (g *Graph) PruneDependencies(steps []*Step) []*Step {
	cloned := make([]*Step, len(steps))
	for i, s := range steps {
		cloned[i] = s.Clone()
	}
	pruned, _ := pruneAndAssemble(g, cloned)
	return pruned
}

// pruneAndAssemble drops empty groups and rewrites depends_on references so
// omitted intermediate steps preserve transitive edges to surviving steps and
// dangling references are cleanly removed.
func pruneAndAssemble(g *Graph, selectedSteps []*Step) ([]*Step, []*Group) {
	surviving := make(map[string]struct{}, len(selectedSteps)+len(g.Groups))
	usedGroups := make(map[string]struct{})
	for _, s := range selectedSteps {
		surviving[s.Key] = struct{}{}
		if s.Group != "" {
			usedGroups[s.Group] = struct{}{}
		}
	}

	var selectedGroups []*Group
	for _, grp := range g.Groups {
		if _, ok := usedGroups[grp.Key]; ok {
			surviving[grp.Key] = struct{}{}
			selectedGroups = append(selectedGroups, grp.Clone())
		}
	}

	depsByKey := buildDependencyLookup(g)
	for _, s := range selectedSteps {
		s.DependsOn = pruneDependencies(s.Key, s.DependsOn, surviving, depsByKey)
	}
	for _, grp := range selectedGroups {
		grp.DependsOn = pruneDependencies(grp.Key, grp.DependsOn, surviving, depsByKey)
	}

	return selectedSteps, selectedGroups
}

func buildDependencyLookup(g *Graph) map[string][]string {
	depsByKey := make(map[string][]string, len(g.Steps)+len(g.Groups))
	for _, s := range g.Steps {
		depsByKey[s.Key] = s.DependsOn
	}
	for _, grp := range g.Groups {
		depsByKey[grp.Key] = grp.DependsOn
	}
	return depsByKey
}

func pruneDependencies(ownerKey string, rawDeps []string, surviving map[string]struct{}, depsByKey map[string][]string) []string {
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

		if _, ok := surviving[dep]; ok {
			if _, dup := added[dep]; !dup {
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
