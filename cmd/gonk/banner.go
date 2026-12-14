package main

import (
	"fmt"
	"io"
	"os"
	"strings"
)

const (
	ansiReset     = "\x1b[0m"
	ansiDim       = "\x1b[2m"
	ansiGreen     = "\x1b[32m"
	ansiBoldGreen = "\x1b[1;32m"
	ansiYellow    = "\x1b[33m"
)

func printBanner(w io.Writer) {
	_, _ = io.WriteString(w, renderBanner(version, shouldUseColor(w)))
	_, _ = fmt.Fprintln(w)
}

func renderBanner(ver string, color bool) string {
	prompt := paint(color, ansiBoldGreen, ">_")
	node := paint(color, ansiYellow, "o")
	link := paint(color, ansiDim, "--")
	arrow := paint(color, ansiBoldGreen, ">")
	pipelineMotif := node + link + node + link + node + arrow
	seam := paint(color, ansiDim, "============")
	vents := paint(color, ansiDim, "| || |")

	lines := []string{
		"     __[]__",
		"   ./ [" + prompt + `] \.     ` + paint(color, ansiGreen, " ██████╗  ██████╗ ███╗   ██╗██╗  ██╗"),
		"  / " + pipelineMotif + ` \    ` + paint(color, ansiGreen, "██╔════╝ ██╔═══██╗████╗  ██║██║ ██╔╝"),
		" |____________|   " + paint(color, ansiGreen, "██║  ███╗██║   ██║██╔██╗ ██║█████╔╝"),
		" |" + seam + "|   " + paint(color, ansiGreen, "██║   ██║██║   ██║██║╚██╗██║██╔═██╗"),
		`  \  ` + vents + `  /    ` + paint(color, ansiGreen, "╚██████╔╝╚██████╔╝██║ ╚████║██║  ██╗"),
		"   '--------'     " + paint(color, ansiGreen, " ╚═════╝  ╚═════╝ ╚═╝  ╚═══╝╚═╝  ╚═╝"),
		"     ||  ||       local-first build runner & pipeline generator",
		"    [__][__]      " + paint(color, ansiDim, "version: "+ver),
	}
	return strings.Join(lines, "\n") + "\n"
}

func paint(enabled bool, code, s string) string {
	if !enabled {
		return s
	}
	return code + s + ansiReset
}

func shouldUseColor(w io.Writer) bool {
	if os.Getenv("NO_COLOR") != "" {
		return false
	}
	if force := os.Getenv("CLICOLOR_FORCE"); force != "" && force != "0" {
		return true
	}
	if force := os.Getenv("FORCE_COLOR"); force != "" && force != "0" {
		return true
	}
	if os.Getenv("BUILDKITE") == "true" {
		return true
	}
	if os.Getenv("TERM") == "dumb" {
		return false
	}
	f, ok := w.(*os.File)
	if !ok {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return info.Mode()&os.ModeCharDevice != 0
}
