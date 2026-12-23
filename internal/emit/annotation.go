package emit

import (
	"fmt"
	"strings"

	"github.com/wolfeidau/gonk/internal/graph"
)

const maxListedChangedFiles = 50

// RenderAnnotation renders a Buildkite-compatible Markdown annotation with a
// collapsible <details> fold explaining mode, refs, changed files, step decisions,
// and shadow-mode comparison when enabled.
func RenderAnnotation(plan *graph.Plan) string {
	var b strings.Builder

	b.WriteString("<details>\n")
	fmt.Fprintf(&b, "<summary>%s</summary>\n\n", escapeHTML(annotationSummary(plan)))

	writeAnnotationMeta(&b, plan)
	writeAnnotationWarnings(&b, plan.Warnings)
	writeAnnotationChangedFiles(&b, plan.Diff.ChangedPaths)
	writeAnnotationSelected(&b, plan)
	writeAnnotationOmitted(&b, plan.Decisions)
	writeAnnotationOmittedApps(&b, plan.OmittedApps)
	writeAnnotationShadow(&b, plan)

	b.WriteString("</details>\n")
	return b.String()
}

func writeAnnotationMeta(b *strings.Builder, plan *graph.Plan) {
	fmt.Fprintf(b, "- Mode: `%s` (git diff: `%s` / `%s`)\n", plan.Mode, plan.Diff.Mode, plan.Diff.Status)
	if plan.Diff.Reason != "" {
		fmt.Fprintf(b, "- Reason: %s\n", plan.Diff.Reason)
	}
	if plan.Diff.BaseRef != "" {
		if plan.Diff.BaseSHA != "" {
			fmt.Fprintf(b, "- Base: `%s` (`%s`)\n", plan.Diff.BaseRef, shortSHA(plan.Diff.BaseSHA))
		} else {
			fmt.Fprintf(b, "- Base: `%s`\n", plan.Diff.BaseRef)
		}
	}
	if plan.Diff.MergeBaseSHA != "" {
		fmt.Fprintf(b, "- Merge-base: `%s`\n", shortSHA(plan.Diff.MergeBaseSHA))
	}
	if plan.Diff.HeadSHA != "" {
		fmt.Fprintf(b, "- HEAD: `%s`\n", shortSHA(plan.Diff.HeadSHA))
	}
	b.WriteString("\n")
}

func writeAnnotationWarnings(b *strings.Builder, warnings []string) {
	if len(warnings) == 0 {
		return
	}
	b.WriteString("### Warnings\n\n")
	for _, w := range warnings {
		fmt.Fprintf(b, "- %s\n", w)
	}
	b.WriteString("\n")
}

func writeAnnotationChangedFiles(b *strings.Builder, paths []string) {
	if len(paths) == 0 {
		return
	}
	fmt.Fprintf(b, "### Changed files (%d)\n\n", len(paths))
	limit := min(len(paths), maxListedChangedFiles)
	for _, p := range paths[:limit] {
		fmt.Fprintf(b, "- `%s`\n", p)
	}
	if len(paths) > limit {
		fmt.Fprintf(b, "- ... and %d more\n", len(paths)-limit)
	}
	b.WriteString("\n")
}

func writeAnnotationSelected(b *strings.Builder, plan *graph.Plan) {
	b.WriteString("### Selected steps\n\n")
	if plan.NoOp {
		fmt.Fprintf(b, "No steps matched changed files. Emitted fallback no-op step `%s`.\n\n", graph.NoOpStepKey)
		return
	}
	b.WriteString("| Step | App | Reason |\n")
	b.WriteString("| --- | --- | --- |\n")
	for _, d := range plan.Decisions {
		if !d.Selected {
			continue
		}
		fmt.Fprintf(b, "| `%s` | `%s` | %s |\n", d.Key, dashIfEmpty(d.App), escapeTableCell(d.Reason))
	}
	b.WriteString("\n")
}

func writeAnnotationOmitted(b *strings.Builder, decisions []graph.Decision) {
	var omitted []graph.Decision
	for _, d := range decisions {
		if !d.Selected {
			omitted = append(omitted, d)
		}
	}
	if len(omitted) == 0 {
		return
	}
	b.WriteString("### Omitted steps\n\n")
	b.WriteString("| Step | App | Reason |\n")
	b.WriteString("| --- | --- | --- |\n")
	for _, d := range omitted {
		fmt.Fprintf(b, "| `%s` | `%s` | %s |\n", d.Key, dashIfEmpty(d.App), escapeTableCell(d.Reason))
	}
	b.WriteString("\n")
}

func writeAnnotationOmittedApps(b *strings.Builder, apps []graph.OmittedApp) {
	if len(apps) == 0 {
		return
	}
	b.WriteString("### Omitted apps\n\n")
	b.WriteString("| App | Kind | Dir | Reason |\n")
	b.WriteString("| --- | --- | --- | --- |\n")
	for _, a := range apps {
		fmt.Fprintf(b, "| `%s` | `%s` | `%s` | %s |\n", a.Name, a.Kind, a.Dir, escapeTableCell(a.Reason))
	}
	b.WriteString("\n")
}

func writeAnnotationShadow(b *strings.Builder, plan *graph.Plan) {
	if plan.Shadow == nil {
		return
	}
	b.WriteString("### Shadow comparison\n\n")
	if !plan.Shadow.CanFilter {
		fmt.Fprintf(b, "Shadow filtering unavailable: %s\n\n", plan.Shadow.Reason)
		return
	}
	fmt.Fprintf(b, "Executed full pipeline (%d steps). Change filtering would have selected %d and omitted %d.\n\n",
		len(plan.SelectedSteps), len(plan.Shadow.WouldSelect), len(plan.Shadow.WouldOmit))
	b.WriteString("| Step | Would run | Reason |\n")
	b.WriteString("| --- | --- | --- |\n")
	for _, d := range plan.Shadow.Decisions {
		verdict := "omit"
		if d.Selected {
			verdict = "run"
		}
		fmt.Fprintf(b, "| `%s` | %s | %s |\n", d.Key, verdict, escapeTableCell(d.Reason))
	}
	b.WriteString("\n")
}

func annotationSummary(plan *graph.Plan) string {
	basePart := ""
	if plan.Diff.BaseRef != "" {
		basePart = ", base: " + plan.Diff.BaseRef
	}
	if plan.Mode == graph.PlanModeShadow && plan.Shadow != nil && plan.Shadow.CanFilter {
		return fmt.Sprintf("gonk: %d selected (shadow would select %d, omit %d; mode: shadow%s)",
			len(plan.SelectedSteps), len(plan.Shadow.WouldSelect), len(plan.Shadow.WouldOmit), basePart)
	}
	if plan.NoOp {
		return fmt.Sprintf("gonk: 0 selected, %d omitted, emitting no-op (mode: %s%s)",
			len(plan.OmittedSteps), plan.Mode, basePart)
	}
	return fmt.Sprintf("gonk: %d selected, %d omitted (mode: %s%s)",
		len(plan.SelectedSteps), len(plan.OmittedSteps), plan.Mode, basePart)
}

func shortSHA(sha string) string {
	if len(sha) > 10 {
		return sha[:10]
	}
	return sha
}

func dashIfEmpty(s string) string {
	if s == "" {
		return "-"
	}
	return s
}

func escapeHTML(s string) string {
	r := strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")
	return r.Replace(s)
}

func escapeTableCell(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "|", `\|`), "\n", " ")
}
