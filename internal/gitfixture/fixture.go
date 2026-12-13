package gitfixture

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Repo manages a bare "origin" remote and a seed working tree for building
// deterministic git histories and realistic CI checkouts.
type Repo struct {
	t         testing.TB
	RootDir   string
	OriginDir string
	SeedDir   string
	clock     time.Time
}

// New creates a new bare origin repository and seed clone with a baseline commit on main.
func New(tb testing.TB) *Repo {
	tb.Helper()
	r := NewEmpty(tb)
	r.WriteFile("go.mod", "module example.com/model\n\ngo 1.27\n")
	r.WriteFile("app-a/main.go", "package main\n\nfunc main() {}\n")
	r.WriteFile("app-a/helper.go", "package main\n\nfunc helper() string { return \"a\" }\n")
	r.WriteFile("app-a/util.go", "package main\n\nfunc util() string { return \"util\" }\n")
	r.WriteFile("app-b/main.go", "package main\n\nfunc main() {}\n")
	r.WriteFile("docs/README.md", "# Model App\n")
	r.WriteFile(".buildkite/pipeline.yml", "steps:\n  - command: echo ok\n")
	r.Commit("initial baseline")
	r.Push("main")
	return r
}

// NewEmpty creates a bare origin repository and an empty seed repo on branch main (no commits yet).
func NewEmpty(tb testing.TB) *Repo {
	tb.Helper()
	root := tb.TempDir()
	origin := filepath.Join(root, "origin.git")
	seed := filepath.Join(root, "seed")

	r := &Repo{
		t:         tb,
		RootDir:   root,
		OriginDir: origin,
		SeedDir:   seed,
		clock:     time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}

	r.git(root, "init", "--bare", "--initial-branch=main", origin)
	r.git(root, "init", "--initial-branch=main", seed)
	r.git(seed, "remote", "add", "origin", origin)
	return r
}

// WriteFile writes a file inside the seed working tree.
func (r *Repo) WriteFile(rel, content string) {
	r.t.Helper()
	WriteFile(r.t, r.SeedDir, rel, content)
}

// WriteFile writes content to a relative path inside dir, creating parent directories.
func WriteFile(tb testing.TB, dir, rel, content string) {
	tb.Helper()
	full := filepath.Join(dir, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(full), 0o750); err != nil {
		tb.Fatalf("mkdir %s: %v", full, err)
	}
	if err := os.WriteFile(full, []byte(content), 0o600); err != nil {
		tb.Fatalf("write %s: %v", full, err)
	}
}

// Remove deletes a tracked file via git rm in the seed repo.
func (r *Repo) Remove(rel string) {
	r.t.Helper()
	r.git(r.SeedDir, "rm", "--", rel)
}

// Move renames a tracked file via git mv in the seed repo.
func (r *Repo) Move(src, dst string) {
	r.t.Helper()
	dstFull := filepath.Join(r.SeedDir, filepath.FromSlash(dst))
	if err := os.MkdirAll(filepath.Dir(dstFull), 0o750); err != nil {
		r.t.Fatalf("mkdir %s: %v", dstFull, err)
	}
	r.git(r.SeedDir, "mv", "--", src, dst)
}

// Commit stages all changes in the seed repo and commits with a deterministic timestamp.
func (r *Repo) Commit(msg string) string {
	r.t.Helper()
	r.git(r.SeedDir, "add", "-A")
	r.git(r.SeedDir, "commit", "-m", msg)
	return r.RevParse(r.SeedDir, "HEAD")
}

// Branch creates and switches to a new branch from the current HEAD in the seed repo.
func (r *Repo) Branch(name string) {
	r.t.Helper()
	r.git(r.SeedDir, "checkout", "-b", name)
}

// Checkout switches to an existing branch or ref in the seed repo.
func (r *Repo) Checkout(ref string) {
	r.t.Helper()
	r.git(r.SeedDir, "checkout", ref)
}

// Merge merges ref into the current branch in the seed repo with --no-ff.
func (r *Repo) Merge(ref, msg string) string {
	r.t.Helper()
	r.git(r.SeedDir, "merge", "--no-ff", "-m", msg, ref)
	return r.RevParse(r.SeedDir, "HEAD")
}

// Tag creates a lightweight tag at ref in the seed repo and pushes it to origin.
func (r *Repo) Tag(name, ref string) {
	r.t.Helper()
	r.git(r.SeedDir, "tag", name, ref)
	r.git(r.SeedDir, "push", "origin", "refs/tags/"+name)
}

// Push pushes a branch from seed to origin.
func (r *Repo) Push(branch string) {
	r.t.Helper()
	r.git(r.SeedDir, "push", "origin", branch)
}

// PushRef pushes an arbitrary src:dst refspec from seed to origin (e.g. refs/pull/1/head).
func (r *Repo) PushRef(src, dst string) {
	r.t.Helper()
	r.git(r.SeedDir, "push", "origin", src+":"+dst)
}

// RevParse resolves ref inside dir.
func (r *Repo) RevParse(dir, ref string) string {
	r.t.Helper()
	return strings.TrimSpace(r.git(dir, "rev-parse", ref))
}

// CloneFull performs a normal clone of origin and checks out ref.
func (r *Repo) CloneFull(name, ref string) string {
	r.t.Helper()
	dst := filepath.Join(r.RootDir, "checkout-"+name)
	r.git(r.RootDir, "clone", "file://"+r.OriginDir, dst)
	r.git(dst, "checkout", ref)
	return dst
}

// CloneDetached performs a full clone and checks out commit in detached HEAD state.
func (r *Repo) CloneDetached(name, commit string) string {
	r.t.Helper()
	dst := filepath.Join(r.RootDir, "checkout-"+name)
	r.git(r.RootDir, "clone", "file://"+r.OriginDir, dst)
	r.git(dst, "checkout", "--detach", commit)
	return dst
}

// CloneSingleBranch clones only the given branch (no origin/main ref unless branch == main).
func (r *Repo) CloneSingleBranch(name, branch string) string {
	r.t.Helper()
	dst := filepath.Join(r.RootDir, "checkout-"+name)
	r.git(r.RootDir, "clone", "--single-branch", "--branch", branch, "file://"+r.OriginDir, dst)
	return dst
}

// CloneShallowAllBranches clones all branches truncated to depth, so origin/main exists
// but the merge-base commit is absent if depth is shallower than branch divergence.
func (r *Repo) CloneShallowAllBranches(name, branch string, depth int) string {
	r.t.Helper()
	dst := filepath.Join(r.RootDir, "checkout-"+name)
	r.git(r.RootDir, "clone", fmt.Sprintf("--depth=%d", depth), "--no-single-branch", "--branch", branch, "file://"+r.OriginDir, dst)
	return dst
}

// CloneBlobless performs a partial blobless clone (--filter=blob:none) of origin.
func (r *Repo) CloneBlobless(name, branch string) string {
	r.t.Helper()
	// Allow uploadpack.allowFilter on the local bare origin.
	r.git(r.OriginDir, "config", "uploadpack.allowFilter", "true")
	dst := filepath.Join(r.RootDir, "checkout-"+name)
	r.git(r.RootDir, "clone", "--filter=blob:none", "--branch", branch, "file://"+r.OriginDir, dst)
	return dst
}

// CloneBuildkiteRef simulates Buildkite agent's default checkout for a PR ref
// (git init + fetch specific refspec + detached checkout of FETCH_HEAD, no origin/main).
func (r *Repo) CloneBuildkiteRef(name, refspec string) string {
	r.t.Helper()
	dst := filepath.Join(r.RootDir, "checkout-"+name)
	if err := os.MkdirAll(dst, 0o750); err != nil {
		r.t.Fatalf("mkdir %s: %v", dst, err)
	}
	r.git(dst, "init", "--initial-branch=main")
	r.git(dst, "remote", "add", "origin", "file://"+r.OriginDir)
	r.git(dst, "fetch", "--", "origin", refspec)
	r.git(dst, "checkout", "--detach", "FETCH_HEAD")
	return dst
}

// RunGit executes a git command in dir with deterministic env and fails the test on error.
func (r *Repo) RunGit(dir string, args ...string) string {
	r.t.Helper()
	return r.git(dir, args...)
}

func (r *Repo) git(dir string, args ...string) string {
	r.t.Helper()
	r.clock = r.clock.Add(time.Minute)
	ts := r.clock.Format(time.RFC3339)

	cmd := exec.CommandContext(r.t.Context(), "git", args...) //nolint:gosec // test fixture helper invokes git with controlled arguments
	cmd.Dir = dir
	cmd.Env = []string{
		"PATH=" + os.Getenv("PATH"),
		"HOME=" + r.RootDir,
		"GIT_CONFIG_GLOBAL=/dev/null",
		"GIT_CONFIG_SYSTEM=/dev/null",
		"GIT_CONFIG_NOSYSTEM=1",
		"GIT_AUTHOR_NAME=Gonk Test",
		"GIT_AUTHOR_EMAIL=gonk@example.com",
		"GIT_COMMITTER_NAME=Gonk Test",
		"GIT_COMMITTER_EMAIL=gonk@example.com",
		"GIT_AUTHOR_DATE=" + ts,
		"GIT_COMMITTER_DATE=" + ts,
		"GIT_TERMINAL_PROMPT=0",
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		r.t.Fatalf("git %s (in %s) failed: %v\nstdout: %s\nstderr: %s",
			strings.Join(args, " "), dir, err, stdout.String(), stderr.String())
	}
	return stdout.String()
}
