package runner_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/runner"
)

func TestRunMiseIsolationCeilingsScrubbingAndCaching(t *testing.T) {
	root := t.TempDir()
	canonicalRoot, err := filepath.EvalSymlinks(root)
	require.NoError(t, err)

	// Root mise.toml, subdir mise.toml (apps/go-app), nested workspace child (apps/bun/web -> apps/bun/mise.toml),
	// and a subdir without its own mise.toml (apps/inherits-root).
	writeTestFile(t, filepath.Join(root, "mise.toml"), "[tools]\ngo = \"1.27.5\"\n")
	writeTestFile(t, filepath.Join(root, "apps/go-app/mise.toml"), "[tools]\ngo = \"1.27.4\"\n")
	writeTestFile(t, filepath.Join(root, "apps/bun/mise.toml"), "[tools]\nbun = \"1.4.5\"\n")
	require.NoError(t, os.MkdirAll(filepath.Join(root, "apps/bun/web"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "apps/inherits-root"), 0o755))

	miseDataDir := filepath.Join(t.TempDir(), "mise-data")
	rootLeakBin := filepath.Join(miseDataDir, "installs", "root-tool", "1.0.0")
	shimsDir := filepath.Join(miseDataDir, "shims")
	scopedGoBin := filepath.Join(miseDataDir, "installs", "go", "1.27.4", "bin")
	require.NoError(t, os.MkdirAll(rootLeakBin, 0o755))
	require.NoError(t, os.MkdirAll(shimsDir, 0o755))
	require.NoError(t, os.MkdirAll(scopedGoBin, 0o755))

	stubDir := t.TempDir()
	callLog := filepath.Join(t.TempDir(), "mise-calls.log")
	miseStub := filepath.Join(stubDir, "mise")
	stubScript := `#!/bin/sh
set -eu
printf '%s|%s|%s|%s|%s\n' "$*" "${MISE_CEILING_PATHS:-}" "${MISE_LOCKED:-}" "${__MISE_DIFF:-}" "${PATH:-}" >> "` + callLog + `"
# args: --cd <dir> <subcmd> ...
shift 2
case "$1" in
  ls)
    printf '{}\n'
    ;;
  env)
    printf '{"PATH":"%s:%s","SCOPED_FROM_MISE":"yes","OVERRIDE_ME":"from-mise"}\n' "` + scopedGoBin + `" "$PATH"
    ;;
  *)
    exit 1
    ;;
esac
`
	require.NoError(t, os.WriteFile(miseStub, []byte(stubScript), 0o755))

	baseEnv := []string{
		"PATH=" + rootLeakBin + ":" + shimsDir + ":" + stubDir + ":/usr/bin:/bin",
		"HOME=" + t.TempDir(),
		"MISE_DATA_DIR=" + miseDataDir,
		"__MISE_DIFF=stale-shell-diff",
		"MISE_SHELL=zsh",
		"GOROOT=" + filepath.Join(miseDataDir, "installs", "go", "1.27.5"),
	}

	steps := []*graph.Step{
		{
			Key:     "root-step",
			Dir:     ".",
			Command: `printf 'ceiling=%s locked=%s scoped=%s\n' "$MISE_CEILING_PATHS" "$MISE_LOCKED" "$SCOPED_FROM_MISE"`,
		},
		{
			Key:     "go-lint",
			Dir:     "apps/go-app",
			Command: `printf 'ceiling=%s path=%s goroot=%s override=%s\n' "$MISE_CEILING_PATHS" "$PATH" "${GOROOT:-}" "$OVERRIDE_ME"`,
			Env:     map[string]string{"OVERRIDE_ME": "from-step"},
		},
		{
			Key:     "go-test",
			Dir:     "apps/go-app",
			Command: `printf 'cached-ok\n'`,
		},
		{
			Key:     "web-test",
			Dir:     "apps/bun/web",
			Command: `printf 'web-ceiling=%s\n' "$MISE_CEILING_PATHS"`,
		},
		{
			Key:     "inherits-step",
			Dir:     "apps/inherits-root",
			Command: `printf 'inherits-ceiling=%s\n' "$MISE_CEILING_PATHS"`,
		},
	}

	var stdout, stderr bytes.Buffer
	results, err := runner.Run(context.Background(), steps, runner.Options{
		RootDir:     root,
		Concurrency: 2,
		Stdout:      &stdout,
		Stderr:      &stderr,
		Env:         baseEnv,
		Verbose:     true,
		MiseIsolate: true,
		MiseBin:     miseStub,
	})
	require.NoError(t, err, "stderr=%s", stderr.String())
	require.Len(t, results, 5)
	for _, r := range results {
		require.NoError(t, r.Err)
	}

	out := stdout.String()
	// Root step and subdir without mise.toml stop at parent of repo root.
	require.Contains(t, out, "[root-step] ceiling="+filepath.Dir(canonicalRoot)+" locked=1 scoped=yes\n")
	require.Contains(t, out, "[inherits-step] inherits-ceiling="+filepath.Dir(canonicalRoot)+"\n")

	// Scoped subdir and nested workspace child stop at repo root (blocking root mise.toml).
	require.Contains(t, out, "[go-lint] ceiling="+canonicalRoot)
	require.Contains(t, out, "override=from-step\n")
	require.Contains(t, out, "goroot= ")
	require.Contains(t, out, scopedGoBin)
	require.NotContains(t, out, rootLeakBin)
	require.NotContains(t, out, shimsDir)
	require.Contains(t, out, "[web-test] web-ceiling="+canonicalRoot+"\n")

	// Verify stub calls: 4 unique scopes (go-lint and go-test share apps/go-app) x 2 calls (ls + env) = 8 calls.
	callBytes, err := os.ReadFile(callLog)
	require.NoError(t, err)
	callLines := strings.Split(strings.TrimSpace(string(callBytes)), "\n")
	require.Len(t, callLines, 8)
	for _, line := range callLines {
		parts := strings.Split(line, "|")
		require.Len(t, parts, 5)
		require.Equal(t, "1", parts[2], "MISE_LOCKED must be 1")
		require.Empty(t, parts[3], "__MISE_DIFF must be scrubbed")
		require.NotContains(t, parts[4], rootLeakBin, "mise installs path must be scrubbed before probing mise")
		require.NotContains(t, parts[4], shimsDir, "mise shims path must be scrubbed before probing mise")
	}
}

func TestRunMiseIsolationErrorsOnMissingToolsLockMismatchOrMissingBinary(t *testing.T) {
	root := t.TempDir()
	writeTestFile(t, filepath.Join(root, "apps/go-app/mise.toml"), "[tools]\ngo = \"1.27.4\"\n")

	// 1. Missing mise binary fails fast.
	_, err := runner.Run(context.Background(), []*graph.Step{{Key: "s", Dir: "apps/go-app", Command: "true"}}, runner.Options{
		RootDir:     root,
		Env:         []string{"PATH=/nonexistent", "HOME=" + t.TempDir()},
		MiseIsolate: true,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "mise")

	// 2. Missing locked tools reported by mise ls --missing --json.
	stubDir := t.TempDir()
	missingStub := filepath.Join(stubDir, "mise-missing")
	require.NoError(t, os.WriteFile(missingStub, []byte(`#!/bin/sh
printf '{"go":[{"version":"1.27.4"}],"tflint":[{"version":"0.66.0"}]}\n'
`), 0o755))

	_, err = runner.Run(context.Background(), []*graph.Step{{Key: "go-test", Dir: "apps/go-app", Command: "true"}}, runner.Options{
		RootDir:     root,
		Env:         []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()},
		MiseIsolate: true,
		MiseBin:     missingStub,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "go@1.27.4")
	require.Contains(t, err.Error(), "tflint@0.66.0")
	require.Contains(t, err.Error(), "install --locked")

	// 3. Lockfile mismatch warning on stderr fails fast.
	unlockStub := filepath.Join(stubDir, "mise-unlocked")
	require.NoError(t, os.WriteFile(unlockStub, []byte(`#!/bin/sh
echo "mise WARN go@1.27.4 is not in the lockfile" >&2
printf '{}\n'
`), 0o755))

	_, err = runner.Run(context.Background(), []*graph.Step{{Key: "go-test", Dir: "apps/go-app", Command: "true"}}, runner.Options{
		RootDir:     root,
		Env:         []string{"PATH=/usr/bin:/bin", "HOME=" + t.TempDir()},
		MiseIsolate: true,
		MiseBin:     unlockStub,
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "lockfile")
}

func writeTestFile(t *testing.T, fullPath, content string) {
	t.Helper()
	require.NoError(t, os.MkdirAll(filepath.Dir(fullPath), 0o755))
	require.NoError(t, os.WriteFile(fullPath, []byte(content), 0o600))
}
