package runner

import (
	"fmt"
	"slices"

	"github.com/wolfeidau/gonk/internal/graph"
	"github.com/wolfeidau/gonk/internal/matrix"
)

// expandMatrices replaces each matrix step with its permutations and points
// dependencies on the original key at all of them.
func expandMatrices(steps []*graph.Step) ([]*graph.Step, error) {
	out := make([]*graph.Step, 0, len(steps))
	expanded := make(map[string][]string)
	for _, s := range steps {
		perms, err := matrix.Expand(s)
		if err != nil {
			return nil, fmt.Errorf("step %q: %w", s.Key, err)
		}
		if s.CI != nil && s.CI.Matrix != nil {
			for _, p := range perms {
				expanded[s.Key] = append(expanded[s.Key], p.Key)
			}
		}
		out = append(out, perms...)
	}

	for i, s := range out {
		if !slices.ContainsFunc(s.DependsOn, func(dep string) bool { return expanded[dep] != nil }) {
			continue
		}
		cp := s.Clone()
		cp.DependsOn = nil
		for _, dep := range s.DependsOn {
			if keys, ok := expanded[dep]; ok {
				cp.DependsOn = append(cp.DependsOn, keys...)
				continue
			}
			cp.DependsOn = append(cp.DependsOn, dep)
		}
		out[i] = cp
	}
	return out, nil
}
