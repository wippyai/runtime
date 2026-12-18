// SPDX-License-Identifier: MPL-2.0

package env

import (
	"context"
	"errors"
	"sort"

	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/registry"
	"go.uber.org/zap"
)

// outcome records the result of resolving one variable name via Registry.Get.
// found=false covers both an unregistered name and a registered variable with
// neither a stored value nor a default.
type outcome struct {
	value string
	found bool
}

type consumerRecord struct {
	outcomes   map[string]outcome
	resolvedAt uint64
}

type dirtyVar struct {
	names map[string]struct{}
	id    registry.ID
	idStr string
	seq   uint64
}

func (d dirtyVar) matchesName(name string) bool {
	if _, ok := d.names[name]; ok {
		return true
	}
	if name == d.idStr || (d.id.Name != "" && name == d.id.Name) {
		return true
	}
	parsed := registry.ParseID(name)
	return parsed.Equal(d.id)
}

type resolution struct {
	reg      *Registry
	outcomes map[string]outcome
	consumer env.Consumer
	startSeq uint64
}

// Resolve opens a tracked resolution for one consumer.
func (r *Registry) Resolve(consumer env.Consumer) env.Resolution {
	consumer.Entry = consumer.Entry.Canonical()

	r.consumersMu.Lock()
	startSeq := r.mutationSeq
	r.consumersMu.Unlock()

	return &resolution{
		reg:      r,
		consumer: consumer,
		outcomes: make(map[string]outcome),
		startSeq: startSeq,
	}
}

func (res *resolution) Get(ctx context.Context, name string) (string, error) {
	value, err := res.reg.Get(ctx, name)
	if err == nil {
		res.outcomes[name] = outcome{value: value, found: true}
		return value, nil
	}
	if errors.Is(err, env.ErrVariableNotFound) {
		res.outcomes[name] = outcome{found: false}
		return "", err
	}
	return "", err
}

func (res *resolution) Commit() {
	r := res.reg
	r.consumersMu.Lock()
	defer r.consumersMu.Unlock()

	if len(res.outcomes) == 0 {
		delete(r.records, res.consumer)
		return
	}

	copied := make(map[string]outcome, len(res.outcomes))
	for name, out := range res.outcomes {
		copied[name] = out
	}
	r.records[res.consumer] = consumerRecord{
		outcomes:   copied,
		resolvedAt: res.startSeq,
	}
}

// Forget removes every consumer record belonging to entry.
func (r *Registry) Forget(entry registry.ID) {
	canon := entry.Canonical()
	r.consumersMu.Lock()
	for consumer := range r.records {
		if consumer.Entry.Equal(canon) {
			delete(r.records, consumer)
		}
	}
	r.consumersMu.Unlock()
}

// markDefinitionDirty records a variable definition change. Listeners make
// these while a registry transition applies env entries, and a rollback of
// that transition reverses them, so they settle inside the transition.
func (r *Registry) markDefinitionDirty(id registry.ID, names ...string) {
	r.consumersMu.Lock()
	r.markDirtyLocked(r.definitionDirty, id, names)
	r.consumersMu.Unlock()
}

// markValueDirty records a stored value change made by Set. A storage write
// survives the rollback of any transition running beside it, so it settles in
// a transaction of its own.
func (r *Registry) markValueDirty(id registry.ID, names ...string) {
	r.consumersMu.Lock()
	r.markDirtyLocked(r.valueDirty, id, names)
	r.consumersMu.Unlock()
}

func (r *Registry) markDirtyLocked(target map[registry.ID]dirtyVar, id registry.ID, names []string) {
	canon := id.Canonical()
	r.mutationSeq++
	seq := r.mutationSeq

	dv, ok := target[canon]
	if !ok {
		dv = dirtyVar{
			id:    canon,
			idStr: canon.String(),
			names: make(map[string]struct{}, len(names)),
		}
	}
	dv.seq = seq
	for _, name := range names {
		if name != "" {
			dv.names[name] = struct{}{}
		}
	}
	target[canon] = dv
}

func (r *Registry) markAllDirty() {
	r.consumersMu.Lock()
	r.mutationSeq++
	r.dirtyAllSeq = r.mutationSeq
	r.consumersMu.Unlock()
}

// DrainStale clears pending dirty markers for the requested scope and returns
// the consumer entries whose recorded outcomes differ from their current
// Registry.Get outcomes, along with the variable names that changed.
func (r *Registry) DrainStale(ctx context.Context, scope registry.StaleDrainScope) (registry.StaleBatch, error) {
	r.consumersMu.Lock()
	dirtyAllSeq := r.dirtyAllSeq
	definitionVars := r.definitionDirty
	var valueVars map[registry.ID]dirtyVar
	if scope == registry.StaleDrainAll {
		valueVars = r.valueDirty
	}
	if dirtyAllSeq == 0 && len(definitionVars) == 0 && len(valueVars) == 0 {
		r.consumersMu.Unlock()
		return registry.StaleBatch{}, nil
	}
	r.dirtyAllSeq = 0
	if len(definitionVars) > 0 {
		r.definitionDirty = make(map[registry.ID]dirtyVar)
	}
	if scope == registry.StaleDrainAll && len(valueVars) > 0 {
		r.valueDirty = make(map[registry.ID]dirtyVar)
	}

	dirtyVars := mergeDirtyVars(definitionVars, valueVars)

	type checkItem struct {
		entry    registry.ID
		name     string
		recorded outcome
	}
	var checks []checkItem
	namesToFetch := make(map[string]struct{})

	for consumer, rec := range r.records {
		checkAll := dirtyAllSeq > rec.resolvedAt
		for name, recorded := range rec.outcomes {
			needCheck := checkAll
			if !needCheck {
				for _, dv := range dirtyVars {
					if dv.seq > rec.resolvedAt && dv.matchesName(name) {
						needCheck = true
						break
					}
				}
			}
			if !needCheck {
				continue
			}
			checks = append(checks, checkItem{
				entry:    consumer.Entry,
				name:     name,
				recorded: recorded,
			})
			namesToFetch[name] = struct{}{}
		}
	}
	r.consumersMu.Unlock()

	if len(checks) == 0 {
		return registry.StaleBatch{}, nil
	}

	currentByName := make(map[string]outcome, len(namesToFetch))
	resolvedOK := make(map[string]bool, len(namesToFetch))
	for name := range namesToFetch {
		if cur, ok := r.currentOutcome(ctx, name); ok {
			currentByName[name] = cur
			resolvedOK[name] = true
		}
	}

	entrySet := make(map[registry.ID]struct{})
	varSet := make(map[string]struct{})
	for _, item := range checks {
		if !resolvedOK[item.name] {
			continue
		}
		if currentByName[item.name] != item.recorded {
			entrySet[item.entry] = struct{}{}
			varSet[item.name] = struct{}{}
		}
	}
	if len(entrySet) == 0 {
		return registry.StaleBatch{}, nil
	}

	vars := make([]string, 0, len(varSet))
	for name := range varSet {
		vars = append(vars, name)
	}
	sort.Strings(vars)

	return registry.StaleBatch{
		Entries:   sortedIDs(entrySet),
		Variables: vars,
	}, nil
}

func (r *Registry) currentOutcome(ctx context.Context, name string) (outcome, bool) {
	value, err := r.Get(ctx, name)
	if err == nil {
		return outcome{value: value, found: true}, true
	}
	if errors.Is(err, env.ErrVariableNotFound) || errors.Is(err, env.ErrStorageNotFound) {
		return outcome{found: false}, true
	}
	r.log.Error("failed to read environment variable for consumer refresh",
		zap.String("variable", name),
		zap.Error(err))
	return outcome{}, false
}

func mergeDirtyVars(a, b map[registry.ID]dirtyVar) map[registry.ID]dirtyVar {
	if len(b) == 0 {
		return a
	}
	if len(a) == 0 {
		return b
	}
	merged := make(map[registry.ID]dirtyVar, len(a)+len(b))
	for id, dv := range a {
		merged[id] = dv
	}
	for id, dv := range b {
		if existing, ok := merged[id]; ok {
			if dv.seq > existing.seq {
				existing.seq = dv.seq
			}
			for name := range dv.names {
				existing.names[name] = struct{}{}
			}
			merged[id] = existing
			continue
		}
		merged[id] = dv
	}
	return merged
}

func sortedIDs(set map[registry.ID]struct{}) []registry.ID {
	ids := make([]registry.ID, 0, len(set))
	for id := range set {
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

var (
	_ env.Tracker               = (*Registry)(nil)
	_ registry.StaleEntrySource = (*Registry)(nil)
)
