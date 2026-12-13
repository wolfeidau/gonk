package graph

import (
	"fmt"
	"slices"
	"strings"
)

type dagIndex struct {
	byKey      map[string]*Step
	orderIdx   map[string]int
	inDegree   map[string]int
	dependents map[string][]string
}

// TopoOrder validates step dependencies and returns steps in a deterministic
// topological order. It returns an error if a cycle or unknown dependency exists.
// Dependencies that reference a group key are expanded to all steps in that group.
func TopoOrder(steps []*Step) ([]*Step, error) {
	if len(steps) == 0 {
		return nil, nil
	}

	idx, err := buildDAGIndex(steps)
	if err != nil {
		return nil, err
	}

	var ready []string
	for _, s := range steps {
		if idx.inDegree[s.Key] == 0 {
			ready = append(ready, s.Key)
		}
	}

	ordered := make([]*Step, 0, len(steps))
	for len(ready) > 0 {
		slices.SortFunc(ready, func(a, b string) int {
			return idx.orderIdx[a] - idx.orderIdx[b]
		})
		curr := ready[0]
		ready = ready[1:]
		ordered = append(ordered, idx.byKey[curr])

		for _, next := range idx.dependents[curr] {
			idx.inDegree[next]--
			if idx.inDegree[next] == 0 {
				ready = append(ready, next)
			}
		}
	}

	if len(ordered) != len(steps) {
		var stuck []string
		for _, s := range steps {
			if idx.inDegree[s.Key] > 0 {
				stuck = append(stuck, s.Key)
			}
		}
		return nil, fmt.Errorf("dependency cycle detected among steps: %s", strings.Join(stuck, ", "))
	}

	return ordered, nil
}

func buildDAGIndex(steps []*Step) (*dagIndex, error) {
	idx := &dagIndex{
		byKey:      make(map[string]*Step, len(steps)),
		orderIdx:   make(map[string]int, len(steps)),
		inDegree:   make(map[string]int, len(steps)),
		dependents: make(map[string][]string, len(steps)),
	}
	groupMembers := make(map[string][]string)

	for i, s := range steps {
		if _, dup := idx.byKey[s.Key]; dup {
			return nil, fmt.Errorf("duplicate step key %q", s.Key)
		}
		idx.byKey[s.Key] = s
		idx.orderIdx[s.Key] = i
		idx.inDegree[s.Key] = 0
		if s.Group != "" {
			groupMembers[s.Group] = append(groupMembers[s.Group], s.Key)
		}
	}

	for _, s := range steps {
		if err := addStepEdges(idx, s, groupMembers); err != nil {
			return nil, err
		}
	}
	return idx, nil
}

func addStepEdges(idx *dagIndex, s *Step, groupMembers map[string][]string) error {
	seenDep := make(map[string]struct{})
	for _, dep := range s.DependsOn {
		expanded, err := expandDependency(s.Key, dep, idx.byKey, groupMembers)
		if err != nil {
			return err
		}
		for _, d := range expanded {
			if d == s.Key {
				return fmt.Errorf("dependency cycle involving %q", s.Key)
			}
			if _, dup := seenDep[d]; dup {
				continue
			}
			seenDep[d] = struct{}{}
			idx.dependents[d] = append(idx.dependents[d], s.Key)
			idx.inDegree[s.Key]++
		}
	}
	return nil
}

func expandDependency(stepKey, dep string, byKey map[string]*Step, groupMembers map[string][]string) ([]string, error) {
	if _, ok := byKey[dep]; ok {
		return []string{dep}, nil
	}
	if members, ok := groupMembers[dep]; ok {
		return members, nil
	}
	return nil, fmt.Errorf("step %q depends on unknown key %q", stepKey, dep)
}
