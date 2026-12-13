package greeting

import "strings"

// Format returns a greeting for name, falling back to "world" when blank.
func Format(name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		trimmed = "world"
	}
	return "hello, " + trimmed
}
