package graph

import (
	"fmt"
	"slices"
	"strings"
)

// TopoOrder validates step dependencies and returns steps in a deterministic
// topological order. It returns an error if a cycle or unknown dependency exists.
// Dependencies that reference a group key are expanded to all steps in that group.
func TopoOrder(steps []*Step) ([]*Step, error) {
	if len(steps) == 0 {
		return nil, nil
	}

	byKey := make(map[string]*Step, len(steps))
	orderIdx := make(map[string]int, len(steps))
	groupMembers := make(map[string][]string)

	for i, s := range steps {
		if _, dup := byKey[s.Key]; dup {
			return nil, fmt.Errorf("duplicate step key %q", s.Key)
		}
		byKey[s.Key] = s
		orderIdx[s.Key] = i
		if s.Group != "" {
			groupMembers[s.Group] = append(groupMembers[s.Group], s.Key)
		}
	}

	inDegree := make(map[string]int, len(steps))
	dependents := make(map[string][]string, len(steps))
	for _, s := range steps {
		inDegree[s.Key] = 0
	}

	for _, s := range steps {
		seenDep := make(map[string]struct{})
		for _, dep := range s.DependsOn {
			var expanded []string
			if _, ok := byKey[dep]; ok {
				expanded = []string{dep}
			} else if members, ok := groupMembers[dep]; ok {
				expanded = members
			} else {
				return nil, fmt.Errorf("step %q depends on unknown key %q", s.Key, dep)
			}

			for _, d := range expanded {
				if d == s.Key {
					return nil, fmt.Errorf("dependency cycle involving %q", s.Key)
				}
				if _, dup := seenDep[d]; dup {
					continue
				}
				seenDep[d] = struct{}{}
				dependents[d] = append(dependents[d], s.Key)
				inDegree[s.Key]++
			}
		}
	}

	var ready []string
	for _, s := range steps {
		if inDegree[s.Key] == 0 {
			ready = append(ready, s.Key)
		}
	}

	ordered := make([]*Step, 0, len(steps))
	for len(ready) > 0 {
		// Pick the earliest step by original graph order for deterministic execution.
		slices.SortFunc(ready, func(a, b string) int {
			return orderIdx[a] - orderIdx[b]
		})
		curr := ready[0]
		ready = ready[1:]
		ordered = append(ordered, byKey[curr])

		for _, next := range dependents[curr] {
			inDegree[next]--
			if inDegree[next] == 0 {
				ready = append(ready, next)
			}
		}
	}

	if len(ordered) != len(steps) {
		var stuck []string
		for _, s := range steps {
			if inDegree[s.Key] > 0 {
				stuck = append(stuck, s.Key)
			}
		}
		return nil, fmt.Errorf("dependency cycle detected among steps: %s", strings.Join(stuck, ", "))
	}

	return ordered, nil
}
