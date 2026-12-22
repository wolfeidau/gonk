package discover

import (
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/wolfeidau/gonk/internal/graph"
)

const terraformValidateCommand = `tmp=$(mktemp -d) && trap 'rm -rf "$tmp"' EXIT && TF_DATA_DIR="$tmp" terraform init -backend=false -input=false && TF_DATA_DIR="$tmp" terraform validate`

var (
	tfModuleStartRe = regexp.MustCompile(`(?m)^\s*module\s+"[^"]+"\s*\{`)
	tfSourceAttrRe  = regexp.MustCompile(`(?m)^\s*source\s*=\s*"([^"]+)"`)
)

func discoverTerraform(g *graph.Graph, scan *repoScan, usedNames map[string]struct{}, logger *slog.Logger) {
	if len(scan.terraformDirs) == 0 {
		return
	}

	var rootStacks []string
	for _, dir := range scan.terraformDirs {
		if isReusableTerraformModuleDir(dir) {
			continue
		}
		rootStacks = append(rootStacks, dir)
	}

	for _, dir := range rootStacks {
		baseName := filepath.Base(scan.absRoot)
		if dir != "." {
			baseName = path.Base(dir)
		}
		appName := reserveUniqueName(baseName, dir, "terraform", usedNames)
		addTerraformStack(g, scan.absRoot, rootStacks, dir, appName, logger)
	}
}

func isReusableTerraformModuleDir(relDir string) bool {
	if relDir == "." {
		return false
	}
	for seg := range strings.SplitSeq(relDir, "/") {
		if seg == "modules" {
			return true
		}
	}
	return false
}

func addTerraformStack(g *graph.Graph, absRoot string, allStacks []string, dir, appName string, logger *slog.Logger) {
	stackAbsDir := repoAbsDir(absRoot, dir)
	depMods := traceTerraformLocalModules(absRoot, dir)

	baseInclude := terraformBaseIncludes(absRoot, dir, depMods)
	baseExclude := terraformExcludes(allStacks, dir)

	tflintInclude := slices.Clone(baseInclude)
	if fileExists(filepath.Join(stackAbsDir, ".tflint.hcl")) {
		tflintInclude = appendUnique(tflintInclude, prefixGlob(dir, ".tflint.hcl"))
	}
	if dir != "." && fileExists(filepath.Join(absRoot, ".tflint.hcl")) {
		tflintInclude = appendUnique(tflintInclude, ".tflint.hcl")
	}

	g.Apps = append(g.Apps, &graph.App{
		Name:         appName,
		Dir:          dir,
		Kind:         "terraform",
		Source:       "discovered",
		Dependencies: depMods,
	})
	g.Groups = append(g.Groups, &graph.Group{
		Key:   appName,
		Label: appName,
	})
	g.Steps = append(g.Steps,
		newConventionStep(appName, "fmt", dir, "terraform fmt -check -recursive -diff", slices.Clone(baseInclude), baseExclude),
		newConventionStep(appName, "validate", dir, terraformValidateCommand, slices.Clone(baseInclude), baseExclude),
		newConventionStep(appName, "tflint", dir, "tflint", tflintInclude, baseExclude),
	)

	logger.Debug("discovered terraform stack", "app", appName, "dir", dir, "modules", len(depMods))
}

func terraformBaseIncludes(absRoot, dir string, depMods []string) []string {
	inc := []string{
		prefixGlob(dir, "*.tf"),
		prefixGlob(dir, "*.tf.json"),
		prefixGlob(dir, ".terraform.lock.hcl"),
	}
	inc = appendUnique(inc, appToolInputs(absRoot, dir, "")...)

	for _, modDir := range depMods {
		inc = appendUnique(inc,
			prefixGlob(modDir, "**/*.tf"),
			prefixGlob(modDir, "**/*.tf.json"),
		)
		if fileExists(filepath.Join(repoAbsDir(absRoot, modDir), ".tflint.hcl")) {
			inc = appendUnique(inc, prefixGlob(modDir, ".tflint.hcl"))
		}
	}
	return inc
}

func terraformExcludes(allStacks []string, dir string) []string {
	exc := []string{
		prefixGlob(dir, "**/*.md"),
		prefixGlob(dir, ".terraform/**"),
	}
	for _, other := range allStacks {
		if other == dir {
			continue
		}
		if dir == "." || strings.HasPrefix(other, dir+"/") {
			exc = append(exc, other+"/**")
		}
	}
	return exc
}

// traceTerraformLocalModules recursively resolves relative `module { source = "..." }`
// paths starting from stackRelDir and returns sorted repo-relative module directories.
func traceTerraformLocalModules(absRoot, stackRelDir string) []string {
	visited := map[string]struct{}{stackRelDir: {}}
	queue := []string{stackRelDir}
	var deps []string

	for len(queue) > 0 {
		curr := queue[0]
		queue = queue[1:]

		for _, src := range readTerraformModuleSources(repoAbsDir(absRoot, curr)) {
			target, ok := resolveLocalModuleDir(absRoot, curr, src)
			if !ok {
				continue
			}
			if _, seen := visited[target]; seen {
				continue
			}
			visited[target] = struct{}{}
			deps = append(deps, target)
			queue = append(queue, target)
		}
	}

	slices.Sort(deps)
	return deps
}

func resolveLocalModuleDir(absRoot, currRelDir, source string) (string, bool) {
	if !strings.HasPrefix(source, "./") && !strings.HasPrefix(source, "../") {
		return "", false
	}
	base := repoAbsDir(absRoot, currRelDir)
	resolved := filepath.Clean(filepath.Join(base, filepath.FromSlash(source)))
	if !dirExists(resolved) {
		return "", false
	}
	rel, err := filepath.Rel(absRoot, resolved)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return filepath.ToSlash(rel), true
}

func readTerraformModuleSources(absDir string) []string {
	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil
	}

	var sources []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".tf") {
			continue
		}
		fullPath := filepath.Join(absDir, entry.Name())
		data, readErr := os.ReadFile(fullPath) //nolint:gosec // .tf file is discovered inside the scanned repository root
		if readErr != nil {
			continue
		}
		sources = append(sources, parseHCLModuleSources(string(data))...)
	}
	return sources
}

func parseHCLModuleSources(content string) []string {
	stripped := stripHCLComments(content)
	matches := tfModuleStartRe.FindAllStringIndex(stripped, -1)
	if len(matches) == 0 {
		return nil
	}

	var sources []string
	for _, idx := range matches {
		blockBody := extractBraceBlock(stripped[idx[1]-1:])
		if m := tfSourceAttrRe.FindStringSubmatch(blockBody); len(m) == 2 {
			sources = append(sources, m[1])
		}
	}
	return sources
}

func stripHCLComments(s string) string {
	var b strings.Builder
	b.Grow(len(s))

	for i := 0; i < len(s); i++ {
		ch := s[i]
		if ch == '"' {
			i = copyHCLString(&b, s, i)
			continue
		}
		if ch == '#' || (ch == '/' && i+1 < len(s) && s[i+1] == '/') {
			i = skipHCLLineComment(&b, s, i)
			continue
		}
		if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
			i = skipHCLBlockComment(&b, s, i)
			continue
		}
		b.WriteByte(ch)
	}
	return b.String()
}

func copyHCLString(b *strings.Builder, s string, start int) int {
	b.WriteByte(s[start])
	for i := start + 1; i < len(s); i++ {
		ch := s[i]
		b.WriteByte(ch)
		if ch == '\\' && i+1 < len(s) {
			i++
			b.WriteByte(s[i])
		} else if ch == '"' {
			return i
		}
	}
	return len(s) - 1
}

func skipHCLLineComment(b *strings.Builder, s string, start int) int {
	i := start
	for i < len(s) && s[i] != '\n' {
		i++
	}
	if i < len(s) {
		b.WriteByte('\n')
	}
	return i
}

func skipHCLBlockComment(b *strings.Builder, s string, start int) int {
	i := start + 2
	for i+1 < len(s) && (s[i] != '*' || s[i+1] != '/') {
		if s[i] == '\n' {
			b.WriteByte('\n')
		}
		i++
	}
	return i + 1
}

func extractBraceBlock(s string) string {
	depth := 0
	inString := false
	for i := 0; i < len(s); i++ {
		ch := s[i]
		if inString {
			if ch == '\\' && i+1 < len(s) {
				i++
			} else if ch == '"' {
				inString = false
			}
			continue
		}
		switch ch {
		case '"':
			inString = true
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return s[1:i]
			}
		}
	}
	return ""
}
