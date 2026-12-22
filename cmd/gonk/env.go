package main

import (
	"cmp"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"strings"
)

type shadowMode string

const (
	shadowFalse         shadowMode = "false"
	shadowTrue          shadowMode = "true"
	shadowDefaultBranch shadowMode = "default-branch"
)

func (s *shadowMode) String() string {
	if *s == "" {
		return string(shadowFalse)
	}
	return string(*s)
}

func (s *shadowMode) Set(raw string) error {
	val := strings.ToLower(strings.TrimSpace(raw))
	switch val {
	case "", "false", "0", "no":
		*s = shadowFalse
	case "true", "1", "yes":
		*s = shadowTrue
	case "default-branch":
		*s = shadowDefaultBranch
	default:
		return fmt.Errorf("invalid shadow value %q (expected true, false, or default-branch)", raw)
	}
	return nil
}

// IsBoolFlag allows --shadow without a value while still accepting --shadow=default-branch.
func (s *shadowMode) IsBoolFlag() bool {
	return true
}

func (s *shadowMode) enabled() bool {
	return *s == shadowTrue || *s == shadowDefaultBranch
}

func (s *shadowMode) active() bool {
	switch *s {
	case shadowTrue:
		return true
	case shadowDefaultBranch:
		defaultBranch := cmp.Or(os.Getenv("BUILDKITE_PIPELINE_DEFAULT_BRANCH"), "main")
		return os.Getenv("BUILDKITE_BRANCH") == defaultBranch || os.Getenv("BUILDKITE_TAG") != ""
	default:
		return false
	}
}

type validateMode string

const (
	validateFalse  validateMode = "false"
	validateTrue   validateMode = "true"
	validateStrict validateMode = "strict"
)

func (v *validateMode) String() string {
	if *v == "" {
		return string(validateFalse)
	}
	return string(*v)
}

func (v *validateMode) Set(raw string) error {
	val := strings.ToLower(strings.TrimSpace(raw))
	switch val {
	case "", "false", "0", "no":
		*v = validateFalse
	case "true", "1", "yes":
		*v = validateTrue
	case "strict":
		*v = validateStrict
	default:
		return fmt.Errorf("invalid validate value %q (expected false, true, or strict)", raw)
	}
	return nil
}

// IsBoolFlag allows --validate without a value while still accepting --validate=strict.
func (v *validateMode) IsBoolFlag() bool {
	return true
}

func (v *validateMode) enabled() bool {
	return *v == validateTrue || *v == validateStrict
}

func (v *validateMode) strict() bool {
	return *v == validateStrict
}

func envString(key, fallback string) string {
	if val, ok := os.LookupEnv(key); ok && val != "" {
		return val
	}
	return fallback
}

func envBool(key string) (bool, error) {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return false, nil
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(val))
	if err != nil {
		return false, fmt.Errorf("invalid %s=%q: %w", key, val, err)
	}
	return parsed, nil
}

func envInt(key string) (int, error) {
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return 0, nil
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(val))
	if err != nil {
		return 0, fmt.Errorf("invalid %s=%q: %w", key, val, err)
	}
	return parsed, nil
}

func envShadow(key string) (shadowMode, error) {
	mode := shadowFalse
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return mode, nil
	}
	if err := mode.Set(val); err != nil {
		return shadowFalse, fmt.Errorf("invalid %s=%q: %w", key, val, err)
	}
	return mode, nil
}

func envValidate(key string) (validateMode, error) {
	mode := validateFalse
	val, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(val) == "" {
		return mode, nil
	}
	if err := mode.Set(val); err != nil {
		return validateFalse, fmt.Errorf("invalid %s=%q: %w", key, val, err)
	}
	return mode, nil
}

func annotateBuildkite(ctx context.Context, style, contextKey, body string, stderr io.Writer) error {
	bin := cmp.Or(os.Getenv("BUILDKITE_AGENT_BIN"), "buildkite-agent")
	args := []string{"annotate"}
	if style != "" {
		args = append(args, "--style", style)
	}
	if contextKey != "" {
		args = append(args, "--context", contextKey)
	}

	cmd := exec.CommandContext(ctx, bin, args...) //nolint:gosec // invokes buildkite-agent (or test override) with controlled flags
	cmd.Stdin = strings.NewReader(body)
	// Route agent output to stderr so stdout stays pure pipeline YAML for piping.
	cmd.Stdout = stderr
	cmd.Stderr = stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("buildkite-agent annotate failed: %w", err)
	}
	return nil
}
