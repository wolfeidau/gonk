package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/wolfeidau/gonk/internal/validate"
)

func runValidate(ctx context.Context, args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("validate", flag.ContinueOnError)
	fs.SetOutput(stderr)

	strictDefault, err := envBool("GONK_STRICT")
	if err != nil {
		return err
	}
	verboseDefault, err := envBool("GONK_VERBOSE")
	if err != nil {
		return err
	}
	noBannerDefault, err := envBool("GONK_NO_BANNER")
	if err != nil {
		return err
	}

	dir := fs.String("dir", envString("GONK_DIR", "."), "Repository root directory (env: GONK_DIR)")
	strict := fs.Bool("strict", strictDefault, "Treat warnings (such as unmatched globs) as errors (env: GONK_STRICT)")
	jsonOut := fs.Bool("json", false, "Output validation result as JSON")
	verbose := fs.Bool("verbose", verboseDefault, "Enable debug logging to stderr (env: GONK_VERBOSE)")
	noBanner := fs.Bool("no-banner", noBannerDefault, "Disable ASCII banner output on stderr (env: GONK_NO_BANNER)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := rejectUnexpectedArgs(fs); err != nil {
		return err
	}

	if !*noBanner {
		printBanner(stderr)
	}

	level := slog.LevelWarn
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	res, err := validate.Check(ctx, validate.Options{
		Dir:    *dir,
		Strict: *strict,
		Logger: logger,
	})
	if err != nil {
		return err
	}

	if *jsonOut {
		data, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return fmt.Errorf("failed to marshal validation JSON: %w", err)
		}
		if _, err := stdout.Write(append(data, '\n')); err != nil {
			return err
		}
	} else {
		if _, err := io.WriteString(stdout, formatValidateText(res)); err != nil {
			return err
		}
	}

	if !res.OK {
		return fmt.Errorf("validation failed: %d error(s), %d warning(s)", res.Errors, res.Warnings)
	}
	return nil
}

func formatValidateText(res *validate.Result) string {
	var b strings.Builder

	for _, iss := range res.Issues {
		b.WriteString(formatValidateIssue(iss))
		b.WriteByte('\n')
	}

	if len(res.Issues) > 0 {
		b.WriteByte('\n')
	}

	status := "OK"
	if !res.OK {
		status = "FAILED"
	}
	fmt.Fprintf(&b, "gonk validate: %s (%d %s, %d %s)\n",
		status,
		res.Errors, pluralize(res.Errors, "error", "errors"),
		res.Warnings, pluralize(res.Warnings, "warning", "warnings"),
	)
	return b.String()
}

func formatValidateIssue(iss validate.Issue) string {
	tag := "WARN "
	if iss.Severity == validate.SeverityError {
		tag = "ERROR"
	}
	var meta []string
	if iss.Step != "" {
		meta = append(meta, "step: "+iss.Step)
	}
	if iss.Source != "" {
		meta = append(meta, "source: "+iss.Source)
	}
	if len(meta) > 0 {
		return fmt.Sprintf("[%s] %s (%s): %s", tag, iss.Code, strings.Join(meta, ", "), iss.Message)
	}
	return fmt.Sprintf("[%s] %s: %s", tag, iss.Code, iss.Message)
}

func pluralize(n int, singular, plural string) string {
	if n == 1 {
		return singular
	}
	return plural
}
