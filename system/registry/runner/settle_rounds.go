// SPDX-License-Identifier: MPL-2.0

package runner

import (
	"sort"

	"github.com/wippyai/runtime/api/registry"
)

// SettleRounds bounds one settle of stale entries. Re-applying an entry can
// make another entry stale, so a settle runs in rounds. A settle over n
// distinct entries that converges needs at most n rounds; one that keeps
// producing stale entries past that is a reference cycle or a listener that
// changes its own input on every update.
type SettleRounds struct {
	refreshed map[registry.ID]struct{}
	variables map[string]struct{}
	rounds    int
}

// Next records a round that re-applies entries because variables changed. It
// returns the cycle error once the settle has run more rounds than the number
// of distinct entries it re-applied plus one.
func (s *SettleRounds) Next(entries []registry.ID, variables []string) error {
	if s.refreshed == nil {
		s.refreshed = make(map[registry.ID]struct{}, len(entries))
		s.variables = make(map[string]struct{}, len(variables))
	}
	s.rounds++
	for _, id := range entries {
		s.refreshed[id.Canonical()] = struct{}{}
	}
	for _, name := range variables {
		s.variables[name] = struct{}{}
	}
	if s.rounds > len(s.refreshed)+1 {
		return NewSettleCycleError(s.Refreshed(), s.sortedVariables(), s.rounds)
	}
	return nil
}

// Refreshed returns the distinct entries re-applied so far, in a stable order.
func (s *SettleRounds) Refreshed() []registry.ID {
	ids := make([]registry.ID, 0, len(s.refreshed))
	for id := range s.refreshed {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if ids[i].NS != ids[j].NS {
			return ids[i].NS < ids[j].NS
		}
		return ids[i].Name < ids[j].Name
	})
	return ids
}

func (s *SettleRounds) sortedVariables() []string {
	names := make([]string, 0, len(s.variables))
	for name := range s.variables {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
