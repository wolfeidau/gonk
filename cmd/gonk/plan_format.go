package main

import (
	"fmt"
	"strings"

	"github.com/wolfeidau/gonk/internal/graph"
)

func formatPlanText(plan *graph.Plan, explain bool) string {
	var b strings.Builder

	fmt.Fprintf(&b, "Mode: %s (git diff: %s / %s)\n", plan.Mode, plan.Diff.Mode, plan.Diff.Status)
	if plan.Diff.Reason != "" {
		fmt.Fprintf(&b, "Reason: %s\n", plan.Diff.Reason)
	}
	if plan.Diff.BaseRef != "" {
		if plan.Diff.BaseSHA != "" {
			fmt.Fprintf(&b, "Base: %s (%s)\n", plan.Diff.BaseRef, shortSHA(plan.Diff.BaseSHA))
		} else {
			fmt.Fprintf(&b, "Base: %s\n", plan.Diff.BaseRef)
		}
	}
	if plan.Diff.MergeBaseSHA != "" {
		fmt.Fprintf(&b, "Merge-base: %s\n", shortSHA(plan.Diff.MergeBaseSHA))
	}
	if plan.Diff.HeadSHA != "" {
		fmt.Fprintf(&b, "HEAD: %s\n", shortSHA(plan.Diff.HeadSHA))
	}

	if len(plan.Warnings) > 0 {
		b.WriteString("\nWarnings:\n")
		for _, w := range plan.Warnings {
			fmt.Fprintf(&b, "  - %s\n", w)
		}
	}

	if explain {
		b.WriteString("\nDiscovered apps:\n")
		if len(plan.Apps) == 0 {
			b.WriteString("  (none)\n")
		} else {
			for _, app := range plan.Apps {
				if app.ManifestPath != "" {
					fmt.Fprintf(&b, "  - %s (kind=%s, dir=%s, source=%s, manifest=%s)\n",
						app.Name, app.Kind, app.Dir, app.Source, app.ManifestPath)
				} else {
					fmt.Fprintf(&b, "  - %s (kind=%s, dir=%s, source=%s)\n",
						app.Name, app.Kind, app.Dir, app.Source)
				}
			}
		}

		if len(plan.GlobalInputs) > 0 {
			fmt.Fprintf(&b, "\nGlobal inputs: %s\n", strings.Join(plan.GlobalInputs, ", "))
		}
		if len(plan.GlobalExcludes) > 0 {
			fmt.Fprintf(&b, "Global excludes: %s\n", strings.Join(plan.GlobalExcludes, ", "))
		}
	}

	if len(plan.Diff.ChangedPaths) > 0 {
		fmt.Fprintf(&b, "\nChanged files (%d):\n", len(plan.Diff.ChangedPaths))
		for _, p := range plan.Diff.ChangedPaths {
			fmt.Fprintf(&b, "  - %s\n", p)
		}
	}

	b.WriteString("\nSelected steps:\n")
	if plan.NoOp {
		fmt.Fprintf(&b, "  (none; emit fallback: %s)\n", graph.NoOpStepKey)
	} else {
		for _, s := range plan.SelectedSteps {
			fmt.Fprintf(&b, "  - %s: %s", s.Key, s.Command)
			if len(s.DependsOn) > 0 {
				fmt.Fprintf(&b, " [depends_on: %s]", strings.Join(s.DependsOn, ", "))
			}
			b.WriteByte('\n')
		}
	}

	if explain {
		b.WriteString("\nDecisions:\n")
		for _, d := range plan.Decisions {
			verdict := "OMIT"
			if d.Selected {
				verdict = "RUN "
			}
			fmt.Fprintf(&b, "  [%s] %s: %s\n", verdict, d.Key, d.Reason)
			if len(d.EffectiveInputs.Include) > 0 {
				fmt.Fprintf(&b, "         include: %s\n", strings.Join(d.EffectiveInputs.Include, ", "))
			}
			if len(d.EffectiveInputs.Exclude) > 0 {
				fmt.Fprintf(&b, "         exclude: %s\n", strings.Join(d.EffectiveInputs.Exclude, ", "))
			}
			if len(d.MatchedPaths) > 0 {
				fmt.Fprintf(&b, "         matched: %s\n", strings.Join(d.MatchedPaths, ", "))
			}
		}
	} else if len(plan.OmittedSteps) > 0 {
		b.WriteString("\nOmitted steps:\n")
		for _, s := range plan.OmittedSteps {
			fmt.Fprintf(&b, "  - %s\n", s.Key)
		}
	}

	if plan.Shadow != nil {
		b.WriteString("\nShadow report:\n")
		if !plan.Shadow.CanFilter {
			fmt.Fprintf(&b, "  unavailable: %s\n", plan.Shadow.Reason)
		} else {
			fmt.Fprintf(&b, "  would select (%d): %s\n", len(plan.Shadow.WouldSelect), joinOrNone(plan.Shadow.WouldSelect))
			fmt.Fprintf(&b, "  would omit (%d): %s\n", len(plan.Shadow.WouldOmit), joinOrNone(plan.Shadow.WouldOmit))
		}
	}

	return b.String()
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
