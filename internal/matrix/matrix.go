// Package matrix parses Buildkite matrix configuration and expands steps into
// one step per permutation.
package matrix

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/buildkite/go-pipeline"
	"github.com/buildkite/go-pipeline/ordered"
	"gopkg.in/yaml.v3"

	"github.com/wolfeidau/gonk/internal/graph"
)

// Parse converts a manifest matrix value into a pipeline.Matrix.
func Parse(raw any) (*pipeline.Matrix, error) {
	var node yaml.Node
	if err := node.Encode(raw); err != nil {
		return nil, fmt.Errorf("failed to encode matrix: %w", err)
	}
	var m pipeline.Matrix
	if err := ordered.Unmarshal(&node, &m); err != nil {
		return nil, fmt.Errorf("invalid matrix configuration: %w", err)
	}
	return &m, nil
}

// Expand returns one step per matrix permutation, with tokens in the command,
// label and env interpolated. A step without a matrix is returned unchanged.
// The input step is never mutated.
func Expand(s *graph.Step) ([]*graph.Step, error) {
	if s.CI == nil || s.CI.Matrix == nil {
		return []*graph.Step{s}, nil
	}
	m, err := Parse(s.CI.Matrix)
	if err != nil {
		return nil, err
	}
	perms, err := permutations(m)
	if err != nil {
		return nil, err
	}

	out := make([]*graph.Step, 0, len(perms))
	for _, perm := range perms {
		// Only the fields the local runner uses, so tokens elsewhere are not checked.
		cs := &pipeline.CommandStep{
			Command: s.Command,
			Label:   s.Label,
			Env:     maps.Clone(s.Env),
			Matrix:  m,
		}
		suffix := keySuffix(perm)
		if err := cs.InterpolateMatrixPermutation(perm); err != nil {
			return nil, fmt.Errorf("matrix permutation [%s]: %w", suffix, err)
		}
		cp := s.Clone()
		cp.Key = s.Key + "[" + suffix + "]"
		cp.Command = cs.Command
		cp.Label = cs.Label
		cp.Env = cs.Env
		cp.CI.Matrix = nil
		out = append(out, cp)
	}
	return out, nil
}

// permutations orders the setup cross product by sorted dimension name and
// declared value, followed by combinations added by adjustments.
func permutations(m *pipeline.Matrix) ([]pipeline.MatrixPermutation, error) {
	// go-pipeline checks adjustments only while validating a permutation, and can
	// return before reaching a bad one, so check them all up front.
	if err := checkAdjustments(m); err != nil {
		return nil, err
	}

	dims := slices.Sorted(maps.Keys(m.Setup))
	var candidates []pipeline.MatrixPermutation
	if len(dims) > 0 {
		candidates = []pipeline.MatrixPermutation{{}}
	}
	for _, dim := range dims {
		var next []pipeline.MatrixPermutation
		for _, base := range candidates {
			for _, val := range m.Setup[dim] {
				perm := maps.Clone(base)
				perm[dim] = val
				next = append(next, perm)
			}
		}
		candidates = next
	}
	for _, adj := range m.Adjustments {
		candidates = append(candidates, pipeline.MatrixPermutation(adj.With))
	}

	seen := make(map[string]struct{}, len(candidates))
	var out []pipeline.MatrixPermutation
	for _, perm := range candidates {
		var id strings.Builder
		for _, dim := range dims {
			id.WriteString(perm[dim] + "\x00")
		}
		if _, dup := seen[id.String()]; dup || skipped(m, perm) {
			continue
		}
		seen[id.String()] = struct{}{}
		out = append(out, perm)
	}
	if len(out) == 0 {
		return nil, errors.New("matrix has no permutations to run")
	}
	return out, nil
}

func checkAdjustments(m *pipeline.Matrix) error {
	for i, adj := range m.Adjustments {
		if adj == nil {
			return fmt.Errorf("matrix adjustment %d is empty", i+1)
		}
		if len(adj.With) != len(m.Setup) {
			return fmt.Errorf("matrix adjustment %d has wrong length: %d != %d", i+1, len(adj.With), len(m.Setup))
		}
		for dim := range adj.With {
			if m.Setup[dim] == nil {
				return fmt.Errorf("matrix adjustment %d has unknown dimension %q", i+1, dim)
			}
		}
	}
	return nil
}

func skipped(m *pipeline.Matrix, perm pipeline.MatrixPermutation) bool {
	return slices.ContainsFunc(m.Adjustments, func(adj *pipeline.MatrixAdjustment) bool {
		return adj.ShouldSkip() && maps.Equal(adj.With, pipeline.MatrixAdjustmentWith(perm))
	})
}

func keySuffix(perm pipeline.MatrixPermutation) string {
	parts := make([]string, 0, len(perm))
	for _, dim := range slices.Sorted(maps.Keys(perm)) {
		val := perm[dim]
		// Quote values containing separators so distinct permutations never share a key.
		if strings.ContainsAny(val, `,="`) {
			val = strconv.Quote(val)
		}
		if dim != "" {
			val = dim + "=" + val
		}
		parts = append(parts, val)
	}
	return strings.Join(parts, ",")
}
