package main

import (
	"context"
	"flag"
	"io"
	"log/slog"

	gonkmcp "github.com/wolfeidau/gonk/internal/mcp"
)

func runMCP(ctx context.Context, args []string, stderr io.Writer) error {
	fs := flag.NewFlagSet("mcp", flag.ContinueOnError)
	fs.SetOutput(stderr)

	verboseDefault, err := envBool("GONK_VERBOSE")
	if err != nil {
		return err
	}

	dir := fs.String("dir", envString("GONK_DIR", "."), "Repository root directory (env: GONK_DIR)")
	verbose := fs.Bool("verbose", verboseDefault, "Enable debug logging to stderr (env: GONK_VERBOSE)")

	if err := fs.Parse(args); err != nil {
		return err
	}
	if err := rejectUnexpectedArgs(fs); err != nil {
		return err
	}

	level := slog.LevelWarn
	if *verbose {
		level = slog.LevelDebug
	}
	logger := slog.New(slog.NewTextHandler(stderr, &slog.HandlerOptions{Level: level}))

	// Never print the ASCII banner on MCP stdio startup so stdout and client stderr stay clean.
	return gonkmcp.ServeStdio(ctx, gonkmcp.Options{
		Dir:     *dir,
		Version: version,
		Logger:  logger,
	})
}
