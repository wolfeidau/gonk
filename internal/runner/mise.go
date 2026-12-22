package runner

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/wolfeidau/gonk/internal/graph"
)

type miseScope struct {
	relDir  string
	absDir  string
	ceiling string
}

type miseResolver struct {
	absRoot     string
	miseBin     string
	tmpCfgDir   string
	baseEnv     []string
	miseDataDir string
	logger      *slog.Logger
	cache       map[miseScope][]string
}

func newMiseResolver(rootDir, miseBin string, baseEnv []string, logger *slog.Logger) (*miseResolver, error) {
	absRoot, err := filepath.Abs(rootDir)
	if err != nil {
		return nil, fmt.Errorf("failed to resolve root dir %q: %w", rootDir, err)
	}
	if resolved, symErr := filepath.EvalSymlinks(absRoot); symErr == nil {
		absRoot = resolved
	}

	binName := cmp.Or(miseBin, "mise")
	resolvedBin, err := lookPathInEnv(binName, baseEnv)
	if err != nil {
		return nil, fmt.Errorf("mise isolation (--mise) requires %q in PATH: %w", binName, err)
	}

	tmpCfgDir, err := os.MkdirTemp("", "gonk-mise-config-*")
	if err != nil {
		return nil, fmt.Errorf("failed to create temporary mise config dir: %w", err)
	}

	rawEnv := baseEnv
	if rawEnv == nil {
		rawEnv = os.Environ()
	} else {
		rawEnv = slices.Clone(rawEnv)
	}

	return &miseResolver{
		absRoot:     absRoot,
		miseBin:     resolvedBin,
		tmpCfgDir:   tmpCfgDir,
		baseEnv:     rawEnv,
		miseDataDir: resolveMiseDataDir(rawEnv),
		logger:      logger,
		cache:       make(map[miseScope][]string),
	}, nil
}

func (m *miseResolver) close() {
	if m != nil && m.tmpCfgDir != "" {
		_ = os.RemoveAll(m.tmpCfgDir)
	}
}

func (m *miseResolver) resolveAll(ctx context.Context, steps []*graph.Step) (map[string][]string, error) {
	stepEnvs := make(map[string][]string, len(steps))
	for _, s := range steps {
		scope := m.scopeForStep(s)
		env, ok := m.cache[scope]
		if !ok {
			var err error
			env, err = m.resolveScope(ctx, scope)
			if err != nil {
				return nil, fmt.Errorf("step %q: %w", s.Key, err)
			}
			m.cache[scope] = env
		}
		stepEnvs[s.Key] = env
	}
	return stepEnvs, nil
}

func (m *miseResolver) scopeForStep(s *graph.Step) miseScope {
	relDir := s.Dir
	if relDir == "" {
		relDir = "."
	}
	relDir = filepath.ToSlash(filepath.Clean(relDir))

	absDir := m.absRoot
	if relDir != "." {
		absDir = filepath.Join(m.absRoot, filepath.FromSlash(relDir))
	}

	// Subdirectory steps with their own (or ancestor subdir) mise config stop at repo root
	// so they cannot inherit root mise.toml tools or tasks.
	ceiling := filepath.Dir(m.absRoot)
	if relDir != "." && hasScopedSubdirMiseConfig(m.absRoot, relDir) {
		ceiling = m.absRoot
	}

	return miseScope{
		relDir:  relDir,
		absDir:  absDir,
		ceiling: ceiling,
	}
}

func hasScopedSubdirMiseConfig(absRoot, relDir string) bool {
	curr := relDir
	for curr != "" && curr != "." && curr != "/" {
		absCurr := filepath.Join(absRoot, filepath.FromSlash(curr))
		if hasMiseConfigFile(absCurr) {
			return true
		}
		next := filepath.ToSlash(filepath.Dir(filepath.FromSlash(curr)))
		if next == curr {
			break
		}
		curr = next
	}
	return false
}

func hasMiseConfigFile(absDir string) bool {
	for _, name := range []string{"mise.toml", ".mise.toml", "mise.lock"} {
		info, err := os.Stat(filepath.Join(absDir, name))
		if err == nil && !info.IsDir() {
			return true
		}
	}
	return false
}

func (m *miseResolver) resolveScope(ctx context.Context, scope miseScope) ([]string, error) {
	probeEnv := m.scrubbedEnv(scope)

	if err := m.checkMissingTools(ctx, scope, probeEnv); err != nil {
		return nil, err
	}

	resolvedVars, err := m.readMiseEnv(ctx, scope, probeEnv)
	if err != nil {
		return nil, err
	}

	finalEnv := mergeEnvMap(probeEnv, resolvedVars)
	m.logger.Debug("resolved isolated mise environment",
		"dir", scope.relDir,
		"ceiling", scope.ceiling,
		"vars", len(resolvedVars),
	)
	return finalEnv, nil
}

type miseToolEntry struct {
	Version          string `json:"version"`
	RequestedVersion string `json:"requested_version"`
}

func (m *miseResolver) checkMissingTools(ctx context.Context, scope miseScope, probeEnv []string) error {
	stdout, stderr, err := m.runMise(ctx, probeEnv, "--cd", scope.absDir, "ls", "--missing", "--json")
	if err != nil {
		return fmt.Errorf("mise ls --missing failed for %q: %w (%s)", scope.relDir, err, strings.TrimSpace(stderr))
	}
	if strings.Contains(stderr, "not in the lockfile") {
		return fmt.Errorf("mise lockfile out of sync for %q: %s", scope.relDir, strings.TrimSpace(stderr))
	}

	trimmed := bytes.TrimSpace(stdout)
	if len(trimmed) == 0 {
		return nil
	}

	var missing map[string][]miseToolEntry
	if err := json.Unmarshal(trimmed, &missing); err != nil {
		return fmt.Errorf("failed to parse mise ls --missing JSON for %q: %w", scope.relDir, err)
	}
	if len(missing) == 0 {
		return nil
	}

	var tools []string
	for name, entries := range missing {
		for _, e := range entries {
			ver := cmp.Or(e.Version, e.RequestedVersion)
			if ver != "" {
				tools = append(tools, name+"@"+ver)
			} else {
				tools = append(tools, name)
			}
		}
	}
	slices.Sort(tools)
	return fmt.Errorf("missing locked mise tools in %q (%s); install them with: MISE_CEILING_PATHS=%q mise --cd %q install --locked",
		scope.relDir, strings.Join(tools, ", "), scope.ceiling, scope.relDir)
}

func (m *miseResolver) readMiseEnv(ctx context.Context, scope miseScope, probeEnv []string) (map[string]string, error) {
	stdout, stderr, err := m.runMise(ctx, probeEnv, "--cd", scope.absDir, "env", "--json")
	if err != nil {
		return nil, fmt.Errorf("mise env --json failed for %q: %w (%s)", scope.relDir, err, strings.TrimSpace(stderr))
	}
	if strings.Contains(stderr, "not in the lockfile") {
		return nil, fmt.Errorf("mise lockfile out of sync for %q: %s", scope.relDir, strings.TrimSpace(stderr))
	}

	var vars map[string]string
	if err := json.Unmarshal(bytes.TrimSpace(stdout), &vars); err != nil {
		return nil, fmt.Errorf("failed to parse mise env --json output for %q: %w", scope.relDir, err)
	}
	return vars, nil
}

func (m *miseResolver) runMise(ctx context.Context, env []string, args ...string) ([]byte, string, error) {
	cmd := exec.CommandContext(ctx, m.miseBin, args...) //nolint:gosec // invokes resolved mise binary with controlled flags
	cmd.Dir = m.absRoot
	cmd.Env = env

	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.Bytes(), stderr.String(), err
}

func (m *miseResolver) scrubbedEnv(scope miseScope) []string {
	installsDir := ""
	shimsDir := ""
	if m.miseDataDir != "" {
		installsDir = filepath.Clean(filepath.Join(m.miseDataDir, "installs"))
		shimsDir = filepath.Clean(filepath.Join(m.miseDataDir, "shims"))
	}

	out := make([]string, 0, len(m.baseEnv)+6)
	var rawPath string
	for _, kv := range m.baseEnv {
		key, val, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if shouldStripMiseEnvVar(key, val, installsDir) {
			continue
		}
		if key == "PATH" {
			rawPath = val
			continue
		}
		out = append(out, kv)
	}

	cleanPath := scrubMiseFromPath(rawPath, installsDir, shimsDir)
	out = append(out,
		"PATH="+cleanPath,
		"MISE_CONFIG_DIR="+m.tmpCfgDir,
		"MISE_CEILING_PATHS="+scope.ceiling,
		"MISE_LOCKED=1",
		"MISE_YES=1",
		"MISE_TRUSTED_CONFIG_PATHS="+m.absRoot,
	)
	return out
}

func shouldStripMiseEnvVar(key, val, installsDir string) bool {
	if strings.HasPrefix(key, "__MISE_") {
		return true
	}
	switch key {
	case "MISE_SHELL", "MISE_CONFIG_DIR", "MISE_CEILING_PATHS", "MISE_LOCKED", "MISE_TRUSTED_CONFIG_PATHS", "MISE_YES":
		return true
	case "GOROOT", "GOBIN":
		return isInsideDir(val, installsDir)
	default:
		return false
	}
}

func scrubMiseFromPath(rawPath, installsDir, shimsDir string) string {
	if rawPath == "" {
		return ""
	}
	parts := filepath.SplitList(rawPath)
	kept := make([]string, 0, len(parts))
	for _, entry := range parts {
		if entry == "" {
			continue
		}
		clean := filepath.Clean(entry)
		if isInsideDir(clean, installsDir) || (shimsDir != "" && clean == shimsDir) {
			continue
		}
		kept = append(kept, entry)
	}
	return strings.Join(kept, string(os.PathListSeparator))
}

func isInsideDir(target, dir string) bool {
	if target == "" || dir == "" {
		return false
	}
	cleanTarget := filepath.Clean(target)
	cleanDir := filepath.Clean(dir)
	return cleanTarget == cleanDir || strings.HasPrefix(cleanTarget, cleanDir+string(filepath.Separator))
}

func resolveMiseDataDir(env []string) string {
	if v := lookupEnv(env, "MISE_DATA_DIR"); v != "" {
		return filepath.Clean(v)
	}
	if xdg := lookupEnv(env, "XDG_DATA_HOME"); xdg != "" {
		return filepath.Clean(filepath.Join(xdg, "mise"))
	}
	if home := lookupEnv(env, "HOME"); home != "" {
		return filepath.Clean(filepath.Join(home, ".local", "share", "mise"))
	}
	return ""
}

func lookupEnv(env []string, name string) string {
	prefix := name + "="
	val := ""
	for _, kv := range env {
		if after, ok := strings.CutPrefix(kv, prefix); ok {
			val = after
		}
	}
	return val
}

func lookPathInEnv(bin string, env []string) (string, error) {
	if strings.ContainsRune(bin, filepath.Separator) {
		info, err := os.Stat(bin)
		if err != nil {
			return "", err
		}
		if info.IsDir() {
			return "", fmt.Errorf("%q is a directory", bin)
		}
		return filepath.Abs(bin)
	}
	if env == nil {
		return exec.LookPath(bin)
	}
	pathVal := lookupEnv(env, "PATH")
	for _, dir := range filepath.SplitList(pathVal) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, bin)
		info, err := os.Stat(candidate)
		if err == nil && !info.IsDir() && info.Mode()&0o111 != 0 {
			return candidate, nil
		}
	}
	return "", exec.ErrNotFound
}

func mergeEnvMap(base []string, overrides map[string]string) []string {
	if len(overrides) == 0 {
		return slices.Clone(base)
	}
	out := make([]string, 0, len(base)+len(overrides))
	for _, kv := range base {
		key, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		if _, replaced := overrides[key]; replaced {
			continue
		}
		out = append(out, kv)
	}
	keys := make([]string, 0, len(overrides))
	for k := range overrides {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		out = append(out, k+"="+overrides[k])
	}
	return out
}
