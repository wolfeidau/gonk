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
	_, _ = fmt.Fprint(w, `Usage: gonk <command> [flags]

Commands:
  plan     Inspect discovered projects, changed files, and selected/omitted steps
  run      Execute selected steps locally in depends_on order
  emit     Emit Buildkite pipeline YAML/JSON and collapsible <details> annotation
  version  Print build version metadata

Run "gonk <command> --help" for command-specific flags.
`)
}

type commonFlags struct {
	dir       string
	base      string
	mode      string
	fetchBase bool
	all       bool
	shadow    bool
	only      stringSliceFlag
	verbose   bool
}

func registerCommonFlags(fs *flag.FlagSet, defaultMode string) *commonFlags {
	c := &commonFlags{}
	fs.StringVar(&c.dir, "dir", ".", "Repository root directory")
	fs.StringVar(&c.base, "base", "", "Explicit git base ref to diff against (e.g. origin/main)")
	fs.StringVar(&c.mode, "mode", defaultMode, "Diff mode: local or ci")
	fs.BoolVar(&c.fetchBase, "fetch-base", false, "Fetch base ref from remote using an explicit refspec")
	fs.BoolVar(&c.all, "all", false, "Run all enabled steps regardless of git diff")
	fs.BoolVar(&c.shadow, "shadow", false, "Run full pipeline while recording would-be change-filtered subset")
	fs.Var(&c.only, "only", "Limit execution to specific step keys or app names (comma-separated or repeatable)")
	fs.BoolVar(&c.verbose, "verbose", false, "Enable debug logging to stderr")
	return c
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

func resolvePlan(ctx context.Context, c *commonFlags, logger *slog.Logger) (*graph.Plan, error) {
	mode, err := c.diffMode()
	if err != nil {
		return nil, err
	}

	g, err := discover.Discover(ctx, c.dir, logger)
	if err != nil {
		return nil, fmt.Errorf("discovery failed: %w", err)
	}
	if err := manifest.Apply(ctx, c.dir, g, logger); err != nil {
		return nil, fmt.Errorf("manifest error: %w", err)
	}

	diffRes := gitdiff.Detect(ctx, gitdiff.Options{
		Dir:       c.dir,
		Mode:      mode,
		BaseRef:   c.base,
		FetchBase: c.fetchBase,
		Shadow:    c.shadow,
		All:       c.all,
		Logger:    logger,
	})

	plan, err := graph.Resolve(g, diffRes, graph.ResolveOptions{
		Shadow: c.shadow,
		Only:   c.only,
	})
	if err != nil {
		return nil, fmt.Errorf("plan resolution failed: %w", err)
	}
	return plan, nil
}

func runPlan(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	defaultMode := string(gitdiff.ModeLocal)
	if os.Getenv("BUILDKITE") == "true" {
		defaultMode = string(gitdiff.ModeCI)
	}

	fs := flag.NewFlagSet("plan", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := registerCommonFlags(fs, defaultMode)
	explain := fs.Bool("explain", false, "Explain discovered apps, effective watched inputs, and step decisions")
	jsonOut := fs.Bool("json", false, "Output resolved plan as JSON")

	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := c.logger(stderr)
	plan, err := resolvePlan(ctx, c, logger)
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
	c := registerCommonFlags(fs, string(gitdiff.ModeLocal))
	concurrency := fs.Int("concurrency", 0, "Maximum number of parallel steps (0 = auto)")
	keepGoing := fs.Bool("keep-going", false, "Continue running independent steps after a failure")

	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := c.logger(stderr)
	plan, err := resolvePlan(ctx, c, logger)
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

func runEmit(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("emit", flag.ContinueOnError)
	fs.SetOutput(stderr)
	c := registerCommonFlags(fs, string(gitdiff.ModeCI))
	format := fs.String("format", string(emit.FormatYAML), "Pipeline output format: yaml or json")
	annotationOut := fs.String("annotation-out", "", "Write Buildkite <details> Markdown annotation to this file")
	annotationOnly := fs.Bool("annotation-only", false, "Write only the Buildkite <details> Markdown annotation to stdout")
	shadowOut := fs.String("shadow-out", "", "Write structured JSON shadow report to this file")

	if err := fs.Parse(args); err != nil {
		return err
	}

	logger := c.logger(stderr)
	plan, err := resolvePlan(ctx, c, logger)
	if err != nil {
		return err
	}

	annotation := emit.RenderAnnotation(plan)
	if *annotationOut != "" {
		if err := writeOutputFile(*annotationOut, []byte(annotation)); err != nil {
			return fmt.Errorf("failed to write annotation file %q: %w", *annotationOut, err)
		}
	}

	if *shadowOut != "" {
		if plan.Shadow == nil {
			return fmt.Errorf("--shadow-out requires --shadow")
		}
		data, err := json.MarshalIndent(plan.Shadow, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal shadow report: %w", err)
		}
		if err := writeOutputFile(*shadowOut, append(data, '\n')); err != nil {
			return fmt.Errorf("failed to write shadow report %q: %w", *shadowOut, err)
		}
	}

	if *annotationOnly {
		_, err = io.WriteString(stdout, annotation)
		return err
	}

	out, err := emit.Marshal(plan, emit.Format(*format))
	if err != nil {
		return err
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

type stringSliceFlag []string

func (s *stringSliceFlag) String() string {
	return strings.Join(*s, ",")
}

func (s *stringSliceFlag) Set(val string) error {
	for part := range strings.SplitSeq(val, ",") {
		part = strings.TrimSpace(part)
		if part != "" {
			*s = append(*s, part)
		}
	}
	return nil
}
