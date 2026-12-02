// SPDX-License-Identifier: MPL-2.0
package hub

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/rand"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	"github.com/wippyai/runtime/api/payload"
	regapi "github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

// Reference implementation deliberately retains the original per-target scan.
func entryDependsOn(entry regapi.Entry, target regapi.ID, universe dependencyEntryUniverseView, resolver regapi.DependencyResolver) bool {
	dependencies := entry.Meta.GetSlice(regapi.TagDependsOn)
	dependencies = append(dependencies, resolver.Extract(entry)...)
	for _, dep := range dependencies {
		switch depType, value := parseDependencyRef(dep); depType {
		case "direct":
			if resolveDependencyRef(entry.ID.NS, value) == target {
				return true
			}
		case "group":
			for _, id := range universe.groups[value] {
				if id == target {
					return true
				}
			}
		case "namespace":
			for _, id := range universe.ns[value] {
				if id == target {
					return true
				}
			}
		}
	}
	return false
}

func legacyLiveDependent(target regapi.ID, current, desired map[string]regapi.Entry, controlled map[string]struct{}, resolver regapi.DependencyResolver) bool {
	if resolver == nil {
		return false
	}
	universe := dependencyEntryUniverse(current)
	targetKey := idKey(target)
	for key, entry := range current {
		if key == targetKey {
			continue
		}
		if next, ok := desired[key]; ok {
			entry = next
		} else if missingDesiredEntryWillBeDeleted(entry, controlled) {
			continue
		}
		if entryDependsOn(entry, target, universe, resolver) {
			return true
		}
	}
	return false
}

func TestLiveDependencyIndexMatchesOriginalScan(t *testing.T) {
	resolver := topology.NewResolver()
	require.NoError(t, resolver.RegisterPattern(regapi.DependencyPattern{Path: "data.imports.*", AllowWildcard: true}))
	random := rand.New(rand.NewSource(71))
	matched, unmatched := 0, 0
	for trial := 0; trial < 100; trial++ {
		current, desired := map[string]regapi.Entry{}, map[string]regapi.Entry{}
		controlled := map[string]struct{}{"acme/removable": {}}
		if trial%3 == 0 {
			controlled = nil
		}
		for i := 0; i < 48; i++ {
			id := regapi.NewID(fmt.Sprintf("ns%d", i%4), fmt.Sprintf("e%d", i))
			ref := regapi.NewID(fmt.Sprintf("ns%d", random.Intn(4)), fmt.Sprintf("e%d", random.Intn(48)))
			var deps []string
			switch i % 6 {
			case 0:
				deps = []string{id.String(), id.String()}
			case 1:
				deps = []string{ref.String()}
			case 2:
				deps = []string{"group:g" + fmt.Sprint(random.Intn(6))}
			case 3:
				deps = []string{"ns:ns" + fmt.Sprint(random.Intn(4))}
			}

			entry := regapi.Entry{ID: id, Kind: "function.lua", Meta: attrs.NewBagFrom(map[string]any{regapi.TagGroups: []string{"g" + fmt.Sprint(i%6)}, regapi.TagDependsOn: deps}), Data: payload.New(map[string]any{"imports": map[string]any{"dep": ref.String()}})}
			if i%2 == 0 {
				entry.Registry.Owner = "acme/removable"
			} else if i%3 == 0 {
				entry.Registry.Owner = "acme/survivor"
			}
			current[idKey(id)] = entry
			if i%4 != 0 {
				desired[idKey(id)] = entry
			}
			if i%11 == 0 {
				changed := entry
				changed.Meta = attrs.NewBagFrom(map[string]any{regapi.TagDependsOn: []string{"ns:ns1"}})
				desired[idKey(id)] = changed
			}
		}
		index := buildLiveDependencyIndex(current, desired, controlled, resolver)
		for key, entry := range current {
			if _, ok := desired[key]; ok || !missingDesiredEntryWillBeDeleted(entry, controlled) {
				continue
			}
			want := legacyLiveDependent(entry.ID, current, desired, controlled, resolver)
			if want {
				matched++
			} else {
				unmatched++
			}
			require.Equal(t, want, index.hasDependent(entry), "trial=%d entry=%s", trial, entry.ID.String())
		}
	}
	require.Positive(t, matched)
	require.Positive(t, unmatched)
}

func TestDeletePlanDoesNotRetainSelfReferentialCandidate(t *testing.T) {
	entry := regapi.Entry{ID: regapi.NewID("acme.tool", "self"), Kind: "function.lua",
		Registry: regapi.EntryMetadata{Owner: "acme/tool"},
		Meta:     attrs.NewBagFrom(map[string]any{regapi.TagDependsOn: []string{"self", "group:own", "ns:acme.tool"}, regapi.TagGroups: []string{"own"}})}
	ops, err := (operationPlanner{resolver: topology.NewResolver()}).plan(regapi.State{entry}, nil,
		operationPlanOptions{controlledModules: map[string]struct{}{"acme/tool": {}}})
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.Equal(t, regapi.EntryDelete, ops[0].Kind)
	require.Equal(t, entry.ID, ops[0].Entry.ID)
}

func TestDeletePlanKeepsOriginalOperationOrderAndDigest(t *testing.T) {
	resolver := topology.NewResolver()
	root := regapi.Entry{ID: regapi.NewID("app.deps", "tool"), Kind: regapi.NamespaceDependency}
	state := regapi.State{root}
	for i := 0; i < 30; i++ {
		e := regapi.Entry{ID: regapi.NewID("acme.tool", fmt.Sprintf("item%d", i)), Kind: "function.lua", Registry: regapi.EntryMetadata{Owner: "acme/tool"}}
		e.Meta = attrs.NewBagFrom(map[string]any{regapi.TagGroups: []string{fmt.Sprintf("g%d", i)}})
		state = append(state, e)
	}
	survivor := regapi.Entry{ID: regapi.NewID("other", "resident"), Kind: "function.lua", Registry: regapi.EntryMetadata{Owner: "acme/other"}, Meta: attrs.NewBagFrom(map[string]any{regapi.TagDependsOn: []string{"group:g2", "acme.tool:item4"}})}
	state = append(state, survivor)
	desired := regapi.State{root, survivor}
	controlled := map[string]struct{}{"acme/tool": {}}
	ops, err := (operationPlanner{resolver: resolver}).plan(state, desired, operationPlanOptions{controlledModules: controlled, originalKey: idKey(root.ID)})
	require.NoError(t, err)
	current, desiredMap := map[string]regapi.Entry{}, map[string]regapi.Entry{}
	for _, e := range state {
		current[idKey(e.ID)] = e
	}
	for _, e := range desired {
		desiredMap[idKey(e.ID)] = e
	}
	legacy := regapi.ChangeSet{}
	for key, e := range current {
		if key == idKey(root.ID) {
			continue
		}
		if _, ok := desiredMap[key]; ok {
			continue
		}
		if entryModule(e) != "" && !legacyLiveDependent(e.ID, current, desiredMap, controlled, resolver) {
			legacy = append(legacy, regapi.Operation{Kind: regapi.EntryDelete, Entry: regapi.Entry{ID: e.ID}})
		}
	}
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	got, err := builder.SortChangeSet(state, ops)
	require.NoError(t, err)
	want, err := builder.SortChangeSet(state, legacy)
	require.NoError(t, err)
	require.Equal(t, want, got)
	a, err := json.Marshal(got)
	require.NoError(t, err)
	b, err := json.Marshal(want)
	require.NoError(t, err)
	require.Equal(t, sha256.Sum256(b), sha256.Sum256(a))
	removed := []string{}
	for _, op := range got {
		removed = append(removed, op.Entry.ID.String())
	}
	sort.Strings(removed)
	require.NotContains(t, removed, "acme.tool:item2")
	require.NotContains(t, removed, "acme.tool:item4")
	require.Len(t, removed, 28)
}
