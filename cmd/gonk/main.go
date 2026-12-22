package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"

	"github.com/wolfeidau/gonk/internal/discover"
	"github.com/wolfeidau/gonk/internal/emit"
	"github.com/wolfeidau/gonk/internal/gitdiff"
	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/manifest"
	"github.com/wolfeidau/gonk/internal/runner"
	"github.com/wolfeidau/gonk/internal/validate"
)

var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

func main() {
	os.Exit(mainExitCode())
}

func mainExitCode() int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := run(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		if !errors.Is(err, flag.ErrHelp) {
			slog.New(slog.NewTextHandler(os.Stderr, nil)).Error("command failed", "err", err)
			return 1
		}
		return 2
	}
	return 0
}

func run(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		printUsage(stderr)
		return fmt.Errorf("missing subcommand")
	}

	switch args[0] {
	case "plan":
		return runPlan(ctx, args[1:], stdout, stderr)
	case "run":
		return runExec(ctx, args[1:], stdout, stderr)
	case "emit":
		return runEmit(ctx, args[1:], stdout, stderr)
	case "validate":
		return runValidate(ctx, args[1:], stdout, stderr)
	case "mcp":
		return runMCP(ctx, args[1:], stderr)
	case "version", "--version", "-v":
		_, err := fmt.Fprintf(stdout, "gonk %s (commit %s, built %s)\n", version, commit, date)
		return err
	case "-h", "--help", "help":
		printUsage(stdout)
		return nil
	default:
		printUsage(stderr)
		return fmt.Errorf("unknown subcommand %q", args[0])
	}
}

func printUsage(w io.Writer) {
	if noBanner, err := envBool("GONK_NO_BANNER"); err == nil && !noBanner {
		printBanner(w)
	}
	_, _ = fmt.Fprint(w, `Usage: gonk <command> [flags]

Commands:
  plan      Inspect discovered projects, changed files, and selected/omitted steps
  run       Execute selected steps locally in depends_on order
  emit      Emit Buildkite pipeline YAML/JSON and collapsible <details> annotation
  validate  Check manifests, dependencies, input globs, and Buildkite cache references
  mcp       Run a read-only MCP stdio server for coding agents
  version   Print build version metadata

Run "gonk <command> --help" for command-specific flags.
`)
}

type commonFlags struct {
	dir       string
	base      string
	mode      string
	fetchBase bool
	all       bool
	shadow    shadowMode
	only      stringSliceFlag
	verbose   bool
	noBanner  bool
}

func registerCommonFlags(fs *flag.FlagSet, defaultMode string) (*commonFlags, error) {
	fetchBase, err := envBool("GONK_FETCH_BASE")
	if err != nil {
		return nil, err
	}
	all, err := envBool("GONK_ALL")
	if err != nil {
		return nil, err
	}
	shadow, err := envShadow("GONK_SHADOW")
	if err != nil {
		return nil, err
	}
	verbose, err := envBool("GONK_VERBOSE")
	if err != nil {
		return nil, err
	}
	noBanner, err := envBool("GONK_NO_BANNER")
	if err != nil {
		return nil, err
	}

	c := &commonFlags{shadow: shadow}
	if onlyEnv := os.Getenv("GONK_ONLY"); onlyEnv != "" {
		c.only.setEnvDefault(onlyEnv)
	}

	fs.StringVar(&c.dir, "dir", envString("GONK_DIR", "."), "Repository root directory (env: GONK_DIR)")
	fs.StringVar(&c.base, "base", envString("GONK_BASE", ""), "Explicit git base ref to diff against (env: GONK_BASE)")
	fs.StringVar(&c.mode, "mode", envString("GONK_MODE", defaultMode), "Diff mode: local or ci (env: GONK_MODE)")
	fs.BoolVar(&c.fetchBase, "fetch-base", fetchBase, "Fetch base ref from remote using an explicit refspec (env: GONK_FETCH_BASE)")
	fs.BoolVar(&c.all, "all", all, "Run all enabled steps regardless of git diff (env: GONK_ALL)")
	fs.Var(&c.shadow, "shadow", "Shadow mode: false, true, or default-branch (env: GONK_SHADOW)")
	fs.Var(&c.only, "only", "Limit execution to specific step keys or app names (env: GONK_ONLY)")
	fs.BoolVar(&c.verbose, "verbose", verbose, "Enable debug logging and stream passing step output (env: GONK_VERBOSE)")
	fs.BoolVar(&c.noBanner, "no-banner", noBanner, "Disable ASCII banner output on stderr (env: GONK_NO_BANNER)")
	return c, nil
}

func (c *commonFlags) maybePrintBanner(stderr io.Writer) {
	if !c.noBanner {
		printBanner(stderr)
	}
}

func (c *commonFlags) logger(stderr io.Writer) *slog.Logger {
	level := slog.LevelWarn
	if c.verbose {
		level = slog.LevelDebug
	}
	return slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))
}

func (c *commonFlags) diffMode() (gitdiff.Mode, error) {
	switch c.mode {
	case string(gitdiff.ModeCI):
		return gitdiff.ModeCI, nil
	case string(gitdiff.ModeLocal):
		return gitdiff.ModeLocal, nil
	default:
		return "", fmt.Errorf("invalid --mode %q (expected local or ci)", c.mode)
	}
}

func loadGraphWithManifests(ctx context.Context, dir string, logger *slog.Logger) (*graph.Graph, []manifest.Loaded, error) {
	g, err := discover.Discover(ctx, dir, logger)
	if err != nil {
		return nil, nil, fmt.Errorf("discovery failed: %w", err)
	}
	loaded, err := manifest.LoadAll(ctx, dir)
	if err != nil {
		return nil, nil, fmt.Errorf("manifest error: %w", err)
	}
	if err := manifest.ApplyLoaded(g, loaded, logger); err != nil {
		return nil, nil, fmt.Errorf("manifest error: %w", err)
	}
	return g, loaded, nil
}

func resolvePlan(ctx context.Context, c *commonFlags, changedPaths []string, logger *slog.Logger) (*graph.Plan, error) {
	if _, err := c.diffMode(); err != nil {
		return nil, err
	}
	g, _, err := loadGraphWithManifests(ctx, c.dir, logger)
	if err != nil {
		return nil, err
	}
	return resolvePlanFromGraph(ctx, c, g, changedPaths, logger)
}

func resolvePlanFromGraph(ctx context.Context, c *commonFlags, g *graph.Graph, changedPaths []string, logger *slog.Logger) (*graph.Plan, error) {
	mode, err := c.diffMode()
	if err != nil {
		return nil, err
	}

	var diffRes gitdiff.Result
	shadowActive := false
	if len(changedPaths) > 0 {
		diffRes, err = gitdiff.Simulate(changedPaths)
		if err != nil {
			return nil, err
		}
	} else {
		shadowActive = c.shadow.active()
		diffRes = gitdiff.Detect(ctx, gitdiff.Options{
			Dir:       c.dir,
			Mode:      mode,
			BaseRef:   c.base,
			FetchBase: c.fetchBase,
			Shadow:    shadowActive,
			All:       c.all,
			Logger:    logger,
		})
	}

	plan, err := graph.Resolve(g, diffRes, graph.ResolveOptions{
		Shadow: shadowActive,
		Only:   c.only.values,
	})
	if err != nil {
		return nil, fmt.Errorf("plan resolution failed: %w", err)
	}
	return plan, nil
}

func rejectUnexpectedArgs(fs *flag.FlagSet) error {
	if fs.NArg() == 0 {
		return nil
	}
	return fmt.Errorf("unexpected positional arguments: %s (for optional-value flags such as --validate or --shadow, use --flag=value)", strings.Join(fs.Args(), " "))
}

func validateChangedPathFlags(c *commonFlags) error {
	switch {
	case c.all:
		return fmt.Errorf("--changed-path cannot be combined with --all")
	case c.base != "":
		return fmt.Errorf("--changed-path cannot be combined with --base")
	case c.fetchBase:
		return fmt.Errorf("--changed-path cannot be combined with --fetch-base")
	case c.shadow.enabled():
		return fmt.Errorf("--changed-path cannot be combined with --shadow")
	default:
		return nil
	}
}

func runPlan(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	defaultMode := string(gitdiff.ModeLocal)
	if os.Getenv("BUILDKITE") == "true" {
		defaultMode = string(gitdiff.ModeCI)
	}

	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c, err := registerCommonFlags(fs, defaultMode)
	if err != nil {
		return err
	}
	explain := fs.Bool("explain", false, "Explain discovered apps, effective watched inputs, and step decisions")
	jsonOut := fs.Bool("json", false, "Output resolved plan as JSON")
	var changedPaths repeatableStringFlag
	fs.Var(&changedPaths, "changed-path", "Simulate a changed repo-relative file path instead of running git diff (repeatable)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := rejectUnexpectedArgs(fs); err != nil {
		return err
	}
	if len(changedPaths.values) > 0 {
		if err := validateChangedPathFlags(c); err != nil {
			return err
		}
	}

	c.maybePrintBanner(stderr)

	logger := c.logger(stderr)
	plan, err := resolvePlan(ctx, c, changedPaths.values, logger)
	if err != nil {
		return err
	}

	if *jsonOut {
		data, err := json.MarshalIndent(plan, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal plan JSON: %w", err)
		}
		_, err = stdout.Write(append(data, '\n'))
		return err
	}

	_, err = io.WriteString(stdout, formatPlanText(plan, *explain))
	return err
}

func runExec(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c, err := registerCommonFlags(fs, string(gitdiff.ModeLocal))
	if err != nil {
		return err
	}
	defaultConcurrency, err := envInt("GONK_CONCURRENCY")
	if err != nil {
		return err
	}
	defaultKeepGoing, err := envBool("GONK_KEEP_GOING")
	if err != nil {
		return err
	}
	defaultMise, err := envBool("GONK_MISE")
	if err != nil {
		return err
	}
	concurrency := fs.Int("concurrency", defaultConcurrency, "Maximum number of parallel steps, 0 = auto (env: GONK_CONCURRENCY)")
	keepGoing := fs.Bool("keep-going", defaultKeepGoing, "Continue running independent steps after a failure (env: GONK_KEEP_GOING)")
	miseIsolate := fs.Bool("mise", defaultMise, "Isolate each step's PATH and env using its scoped mise.toml with MISE_CEILING_PATHS and MISE_LOCKED=1 (env: GONK_MISE)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := rejectUnexpectedArgs(fs); err != nil {
		return err
	}

	c.maybePrintBanner(stderr)

	logger := c.logger(stderr)
	plan, err := resolvePlan(ctx, c, nil, logger)
	if err != nil {
		return err
	}

	if plan.NoOp {
		_, _ = fmt.Fprintln(stderr, "gonk: no steps matched changed files")
		return nil
	}

	absDir, err := filepath.Abs(c.dir)
	if err != nil {
		return fmt.Errorf("failed to resolve directory %q: %w", c.dir, err)
	}

	results, runErr := runner.Run(ctx, plan.SelectedSteps, runner.Options{
		RootDir:     absDir,
		Concurrency: *concurrency,
		Stdout:      stdout,
		Stderr:      stderr,
		KeepGoing:   *keepGoing,
		Verbose:     c.verbose,
		MiseIsolate: *miseIsolate,
		Logger:      logger,
	})

	for _, r := range results {
		status := "PASS"
		if r.Skipped {
			status = "SKIP"
		} else if r.Err != nil {
			status = "FAIL"
		}
		_, _ = fmt.Fprintf(stderr, "gonk: %s %s (%s)\n", status, r.Key, r.Duration.Round(1e6))
	}

	return runErr
}

type emitFlags struct {
	format            string
	pipelineOut       string
	annotationOut     string
	annotationOnly    bool
	annotate          bool
	annotationContext string
	annotationStyle   string
	shadowOut         string
	validate          validateMode
}

func registerEmitFlags(fs *flag.FlagSet) (*emitFlags, error) {
	annotationOnly, err := envBool("GONK_ANNOTATION_ONLY")
	if err != nil {
		return nil, err
	}
	annotate, err := envBool("GONK_ANNOTATE")
	if err != nil {
		return nil, err
	}
	valMode, err := envValidate("GONK_VALIDATE")
	if err != nil {
		return nil, err
	}

	e := &emitFlags{validate: valMode}
	fs.StringVar(&e.format, "format", envString("GONK_FORMAT", string(emit.FormatYAML)), "Pipeline output format: yaml or json (env: GONK_FORMAT)")
	fs.StringVar(&e.pipelineOut, "pipeline-out", envString("GONK_PIPELINE_OUT", ""), "Also write emitted pipeline to this file (env: GONK_PIPELINE_OUT)")
	fs.StringVar(&e.annotationOut, "annotation-out", envString("GONK_ANNOTATION_OUT", ""), "Write Buildkite <details> Markdown annotation to this file (env: GONK_ANNOTATION_OUT)")
	fs.BoolVar(&e.annotationOnly, "annotation-only", annotationOnly, "Write only the Buildkite <details> Markdown annotation to stdout (env: GONK_ANNOTATION_ONLY)")
	fs.BoolVar(&e.annotate, "annotate", annotate, "Send <details> annotation directly to buildkite-agent annotate via stdin (env: GONK_ANNOTATE)")
	fs.StringVar(&e.annotationContext, "annotation-context", envString("GONK_ANNOTATION_CONTEXT", "gonk-plan"), "Buildkite annotation --context value (env: GONK_ANNOTATION_CONTEXT)")
	fs.StringVar(&e.annotationStyle, "annotation-style", envString("GONK_ANNOTATION_STYLE", "info"), "Buildkite annotation --style value (env: GONK_ANNOTATION_STYLE)")
	fs.StringVar(&e.shadowOut, "shadow-out", envString("GONK_SHADOW_OUT", ""), "Write structured JSON shadow report to this file when shadow mode is active (env: GONK_SHADOW_OUT)")
	fs.Var(&e.validate, "validate", "Validate configuration before emitting: false, true, or strict (env: GONK_VALIDATE)")
	return e, nil
}

func runEmit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("emit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c, err := registerCommonFlags(fs, string(gitdiff.ModeCI))
	if err != nil {
		return err
	}
	e, err := registerEmitFlags(fs)
	if err != nil {
		return err
	}

	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := rejectUnexpectedArgs(fs); err != nil {
		return err
	}
	if e.shadowOut != "" && !c.shadow.enabled() {
		return fmt.Errorf("--shadow-out requires --shadow")
	}
	if _, err := c.diffMode(); err != nil {
		return err
	}

	c.maybePrintBanner(stderr)

	logger := c.logger(stderr)
	g, loaded, err := loadGraphWithManifests(ctx, c.dir, logger)
	if err != nil {
		return err
	}

	var valWarnings []string
	if e.validate.enabled() {
		valWarnings, err = validateBeforeEmit(ctx, g, loaded, e.validate, stderr)
		if err != nil {
			return err
		}
	}

	plan, err := resolvePlanFromGraph(ctx, c, g, nil, logger)
	if err != nil {
		return err
	}
	plan.Warnings = append(plan.Warnings, valWarnings...)

	return writeEmitOutputs(ctx, plan, e, stdout, stderr)
}

func validateBeforeEmit(ctx context.Context, g *graph.Graph, loaded []manifest.Loaded, mode validateMode, stderr io.Writer) ([]string, error) {
	valRes, err := validate.CheckGraph(ctx, g.RootDir, g, loaded, mode.strict())
	if err != nil {
		return nil, err
	}
	if len(valRes.Issues) > 0 {
		_, _ = io.WriteString(stderr, formatValidateText(valRes))
	}
	if !valRes.OK {
		return nil, fmt.Errorf("validation failed: %d error(s), %d warning(s)", valRes.Errors, valRes.Warnings)
	}
	warnings := make([]string, 0, len(valRes.Issues))
	for _, iss := range valRes.Issues {
		warnings = append(warnings, formatValidateIssue(iss))
	}
	return warnings, nil
}

func writeEmitOutputs(ctx context.Context, plan *graph.Plan, e *emitFlags, stdout, stderr io.Writer) error {
	annotation := emit.RenderAnnotation(plan)
	if e.annotationOut != "" {
		if err := writeOutputFile(e.annotationOut, []byte(annotation)); err != nil {
			return fmt.Errorf("failed to write annotation file %q: %w", e.annotationOut, err)
		}
	}
	if e.annotate {
		if err := annotateBuildkite(ctx, e.annotationStyle, e.annotationContext, annotation, stderr); err != nil {
			return err
		}
	}

	if e.shadowOut != "" && plan.Shadow != nil {
		data, err := json.MarshalIndent(plan.Shadow, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal shadow report: %w", err)
		}
		if err := writeOutputFile(e.shadowOut, append(data, '\n')); err != nil {
			return fmt.Errorf("failed to write shadow report %q: %w", e.shadowOut, err)
		}
	}

	if e.annotationOnly {
		_, err := io.WriteString(stdout, annotation)
		return err
	}

	out, err := emit.Marshal(plan, emit.Format(e.format))
	if err != nil {
		return err
	}
	if e.pipelineOut != "" {
		if err := writeOutputFile(e.pipelineOut, out); err != nil {
			return fmt.Errorf("failed to write pipeline file %q: %w", e.pipelineOut, err)
		}
	}
	_, err = stdout.Write(out)
	return err
}

func writeOutputFile(path string, data []byte) error {
	if dir := filepath.Dir(path); dir != "" && dir != "." {
		if err := os.MkdirAll(dir, 0o750); err != nil {
			return err
		}
	}
	return os.WriteFile(path, data, 0o600)
}

type stringSliceFlag struct {
	values  []string
	fromEnv bool
}

func (s *stringSliceFlag) String() string {
	return strings.Join(s.values, ",")
}

func (s *stringSliceFlag) setEnvDefault(val string) {
	s.values = nil
	s.appendCSV(val)
	s.fromEnv = true
}

func (s *stringSliceFlag) Set(val string) error {
	if s.fromEnv {
		s.values = nil
		s.fromEnv = false
	}
	s.appendCSV(val)
	return nil
}

func (s *stringSliceFlag) appendCSV(val string) {
	for part := range strings.SplitSeq(val, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			s.values = append(s.values, part)
		}
	}
}

type repeatableStringFlag struct {
	values []string
}

func (r *repeatableStringFlag) String() string {
	return strings.Join(r.values, ",")
}

func (r *repeatableStringFlag) Set(val string) error {
	r.values = append(r.values, val)
	return nil
}
