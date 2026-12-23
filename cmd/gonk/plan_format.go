package main

import (
	"fmt"
	"strings"

	"github.com/wolfeidau/gonk/internal/graph"
)

func formatPlanText(plan *graph.Plan, explain bool) string {
	var b strings.Builder

	writePlanHeader(&b, plan)
	if explain {
		writePlanExplainMeta(&b, plan)
	}
	writeChangedFiles(&b, plan.Diff.ChangedPaths)
	writeSelectedSteps(&b, plan)
	if explain {
		writeDecisions(&b, plan.Decisions)
	} else {
		writeOmittedSteps(&b, plan.OmittedSteps)
	}
	writeShadowReport(&b, plan.Shadow)

	return b.String()
}

func writePlanHeader(b *strings.Builder, plan *graph.Plan) {
	fmt.Fprintf(b, "Mode: %s (git diff: %s / %s)\n", plan.Mode, plan.Diff.Mode, plan.Diff.Status)
	if plan.Diff.Reason != "" {
		fmt.Fprintf(b, "Reason: %s\n", plan.Diff.Reason)
	}
	if plan.Diff.BaseRef != "" {
		if plan.Diff.BaseSHA != "" {
			fmt.Fprintf(b, "Base: %s (%s)\n", plan.Diff.BaseRef, shortSHA(plan.Diff.BaseSHA))
		} else {
			fmt.Fprintf(b, "Base: %s\n", plan.Diff.BaseRef)
		}
	}
	if plan.Diff.MergeBaseSHA != "" {
		fmt.Fprintf(b, "Merge-base: %s\n", shortSHA(plan.Diff.MergeBaseSHA))
	}
	if plan.Diff.HeadSHA != "" {
		fmt.Fprintf(b, "HEAD: %s\n", shortSHA(plan.Diff.HeadSHA))
	}

	if len(plan.Warnings) > 0 {
		b.WriteString("\nWarnings:\n")
		for _, w := range plan.Warnings {
			fmt.Fprintf(b, "  - %s\n", w)
		}
	}
}

func writePlanExplainMeta(b *strings.Builder, plan *graph.Plan) {
	b.WriteString("\nDiscovered apps:\n")
	if len(plan.Apps) == 0 {
		b.WriteString("  (none)\n")
	} else {
		for _, app := range plan.Apps {
			writeAppExplainLine(b, app)
		}
	}

	if len(plan.OmittedApps) > 0 {
		b.WriteString("\nOmitted apps:\n")
		for _, app := range plan.OmittedApps {
			fmt.Fprintf(b, "  - %s (kind=%s, dir=%s): %s\n", app.Name, app.Kind, app.Dir, app.Reason)
		}
	}

	if len(plan.GlobalInputs) > 0 {
		fmt.Fprintf(b, "\nGlobal inputs: %s\n", strings.Join(plan.GlobalInputs, ", "))
	}
	if len(plan.GlobalExcludes) > 0 {
		fmt.Fprintf(b, "Global excludes: %s\n", strings.Join(plan.GlobalExcludes, ", "))
	}
}

func writeAppExplainLine(b *strings.Builder, app *graph.App) {
	parts := []string{
		"kind=" + app.Kind,
		"dir=" + app.Dir,
		"source=" + app.Source,
	}
	if app.ManifestPath != "" {
		parts = append(parts, "manifest="+app.ManifestPath)
	}
	if len(app.Dependencies) > 0 {
		parts = append(parts, "deps="+strings.Join(app.Dependencies, ","))
	}
	fmt.Fprintf(b, "  - %s (%s)\n", app.Name, strings.Join(parts, ", "))
}

func writeChangedFiles(b *strings.Builder, paths []string) {
	if len(paths) == 0 {
		return
	}
	fmt.Fprintf(b, "\nChanged files (%d):\n", len(paths))
	for _, p := range paths {
		fmt.Fprintf(b, "  - %s\n", p)
	}
}

func writeSelectedSteps(b *strings.Builder, plan *graph.Plan) {
	b.WriteString("\nSelected steps:\n")
	if plan.NoOp {
		fmt.Fprintf(b, "  (none; emit fallback: %s)\n", graph.NoOpStepKey)
		return
	}
	for _, s := range plan.SelectedSteps {
		fmt.Fprintf(b, "  - %s: %s", s.Key, s.Command)
		if len(s.DependsOn) > 0 {
			fmt.Fprintf(b, " [depends_on: %s]", strings.Join(s.DependsOn, ", "))
		}
		b.WriteByte('\n')
	}
}

func writeDecisions(b *strings.Builder, decisions []graph.Decision) {
	b.WriteString("\nDecisions:\n")
	for _, d := range decisions {
		verdict := "OMIT"
		if d.Selected {
			verdict = "RUN "
		}
		fmt.Fprintf(b, "  [%s] %s: %s\n", verdict, d.Key, d.Reason)
		if len(d.EffectiveInputs.Include) > 0 {
			fmt.Fprintf(b, "         include: %s\n", strings.Join(d.EffectiveInputs.Include, ", "))
		}
		if len(d.EffectiveInputs.GlobalInclude) > 0 {
			fmt.Fprintf(b, "         global include: %s\n", strings.Join(d.EffectiveInputs.GlobalInclude, ", "))
		}
		if len(d.EffectiveInputs.Exclude) > 0 {
			fmt.Fprintf(b, "         exclude: %s\n", strings.Join(d.EffectiveInputs.Exclude, ", "))
		}
		if len(d.MatchedPaths) > 0 {
			fmt.Fprintf(b, "         matched: %s\n", strings.Join(d.MatchedPaths, ", "))
		}
	}
}

func writeOmittedSteps(b *strings.Builder, steps []*graph.Step) {
	if len(steps) == 0 {
		return
	}
	b.WriteString("\nOmitted steps:\n")
	for _, s := range steps {
		fmt.Fprintf(b, "  - %s\n", s.Key)
	}
}

func writeShadowReport(b *strings.Builder, shadow *graph.ShadowReport) {
	if shadow == nil {
		return
	}
	b.WriteString("\nShadow report:\n")
	if !shadow.CanFilter {
		fmt.Fprintf(b, "  unavailable: %s\n", shadow.Reason)
		return
	}
	fmt.Fprintf(b, "  would select (%d): %s\n", len(shadow.WouldSelect), joinOrNone(shadow.WouldSelect))
	fmt.Fprintf(b, "  would omit (%d): %s\n", len(shadow.WouldOmit), joinOrNone(shadow.WouldOmit))
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func joinOrNone(items []string) string {
	if len(items) == 0 {
		return "(none)"
	}
	return strings.Join(items, ", ")
}
