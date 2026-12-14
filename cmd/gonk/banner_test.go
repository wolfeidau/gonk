package main

import (
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

var ansiRegexp = regexp.MustCompile(`\x1b\[[0-9;]*m`)

func TestRenderBannerAlignmentAndColor(t *testing.T) {
	plain := renderBanner("0.2.0", false)
	colored := renderBanner("0.2.0", true)

	require.Contains(t, plain, "[>_]")
	require.Contains(t, plain, "o--o--o>")
	require.Contains(t, plain, "version: 0.2.0")
	require.NotContains(t, plain, "\x1b[")

	require.Contains(t, colored, "\x1b[")
	require.Equal(t, plain, ansiRegexp.ReplaceAllString(colored, ""))
}
