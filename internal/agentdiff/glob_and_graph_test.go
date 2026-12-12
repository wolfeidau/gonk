package agentdiff_test

import (
	"testing"

	"drjosh.dev/zzglob"
	"github.com/stretchr/testify/require"
)

func TestZZGlobQuirks(t *testing.T) {
	tests := []struct {
		name    string
		pattern string
		path    string
		want    bool
	}{
		{
			name:    "double_star_slash_matches_root_file",
			pattern: "**/*.go",
			path:    "main.go",
			want:    true, // zzglob treats **/ as zero or more directories
		},
		{
			name:    "double_star_slash_matches_nested_file",
			pattern: "**/*.go",
			path:    "app-a/sub/main.go",
			want:    true,
		},
		{
			name:    "double_star_dot_go_matches_root_and_nested",
			pattern: "**.go",
			path:    "main.go",
			want:    true,
		},
		{
			name:    "double_star_dot_go_matches_nested",
			pattern: "**.go",
			path:    "app-a/sub/main.go",
			want:    true,
		},
		{
			name:    "dir_double_star_matches_direct_child",
			pattern: "app-a/**",
			path:    "app-a/main.go",
			want:    true,
		},
		{
			name:    "dir_double_star_matches_dotfile",
			pattern: ".buildkite/**",
			path:    ".buildkite/pipeline.yml",
			want:    true,
		},
		{
			name:    "double_star_matches_dotfile_by_default",
			pattern: "**",
			path:    ".golangci.yml",
			want:    true,
		},
		{
			name:    "brace_expansion_supported",
			pattern: "go.{mod,sum}",
			path:    "go.mod",
			want:    true,
		},
		{
			name:    "c_quoted_utf8_path_fails_match",
			pattern: "app-a/**",
			path:    `"app-a/caf\303\251.go"`,
			want:    false,
		},
		{
			name:    "unquoted_utf8_path_matches",
			pattern: "app-a/**",
			path:    "app-a/café.go",
			want:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p, err := zzglob.Parse(tc.pattern)
			require.NoError(t, err)
			require.Equal(t, tc.want, p.Match(tc.path), "pattern=%q path=%q", tc.pattern, tc.path)
		})
	}
}
