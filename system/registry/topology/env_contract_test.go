// SPDX-License-Identifier: MPL-2.0

package topology

import (
	"fmt"
	"math/rand"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/attrs"
	envapi "github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"go.uber.org/zap"
)

func environmentContractResolver(t *testing.T) *Resolver {
	t.Helper()
	r := NewResolver()
	for _, path := range []string{"data.*_env", "meta.*_env", "data.env", "data.imports"} {
		require.NoError(t, r.RegisterPattern(registry.DependencyPattern{Path: path, AllowWildcard: true}))
	}
	return r
}

func environmentContractVariable(id, name string) registry.Entry {
	return registry.Entry{ID: registry.ParseID(id), Kind: "env.variable", Data: payload.New(map[string]any{"variable": name})}
}

func requireEnvironmentContractEdges(t *testing.T, state registry.State, resolver registry.DependencyResolver, consumer registry.ID, want []registry.ID) *DepIndex {
	t.Helper()
	byID := NewStateMap(state)
	require.ElementsMatch(t, want, ResolveDependencies(byID, resolver)[consumer])
	index := BuildDepIndex(state, resolver)
	var indexed []registry.ID
	require.NoError(t, index.VisitDependencies(byID, nil, resolver, func(source, target registry.ID) error {
		if source == consumer {
			indexed = append(indexed, target)
		}
		return nil
	}))
	require.ElementsMatch(t, want, indexed, "full and indexed views must agree")
	for _, entry := range state {
		if entry.ID.Equal(consumer) {
			continue
		}
		dependents := make(map[registry.ID]struct{})
		index.Dependents(entry, dependents)
		expected := false
		for _, id := range want {
			expected = expected || id.Equal(entry.ID)
		}
		_, present := dependents[consumer]
		require.Equal(t, expected, present, "reverse dependencies for %s must match forward edges", entry.ID.String())
	}
	return index
}

func TestEnvironmentContractMetadataAndTypedDeclarations(t *testing.T) {
	for _, provider := range []string{"map", "value", "pointer"} {
		for _, reference := range []string{"data", "meta", "data.env"} {
			t.Run(provider+"/"+reference, func(t *testing.T) {
				variable := environmentContractVariable("settings:key", "KEY")
				value := envapi.Variable{ID: variable.ID, Name: "KEY", StorageID: registry.ParseID("settings:os")}
				switch provider {
				case "value":
					variable.Data = payload.New(value)
				case "pointer":
					variable.Data = payload.New(&value)
				}
				consumer := registry.Entry{ID: registry.ParseID("app:consumer")}
				switch reference {
				case "data":
					consumer.Data = payload.New(map[string]any{"key_env": "KEY"})
				case "meta":
					consumer.Meta = attrs.Bag{"key_env": "KEY"}
				case "data.env":
					consumer.Data = payload.New(map[string]any{"env": "KEY"})
				}
				requireEnvironmentContractEdges(t, registry.State{consumer, variable}, environmentContractResolver(t), consumer.ID, []registry.ID{variable.ID})
			})
		}
	}
}

func TestEnvironmentContractNamePriorityKeepsExplicitRegistryEdges(t *testing.T) {
	for _, reference := range []string{"companion", "placeholder", "shorthand", "metadata"} {
		for _, explicit := range []string{"none", "depends_on", "imports"} {
			t.Run(reference+"/"+explicit, func(t *testing.T) {
				alias := environmentContractVariable("settings:key", "KEY")
				local := environmentContractVariable("app:KEY", "LOCAL")
				consumer := registry.Entry{ID: registry.ParseID("app:consumer"), Meta: attrs.Bag{}}
				switch reference {
				case "companion":
					consumer.Data = payload.New(map[string]any{"key_env": "KEY"})
				case "placeholder":
					consumer.Data = payload.New(map[string]any{"key": "${env:KEY}"})
				case "shorthand":
					consumer.Data = payload.New(map[string]any{"key": "${KEY|default}"})
				case "metadata":
					consumer.Meta["key_env"] = "KEY"
				}
				want := []registry.ID{alias.ID}
				switch explicit {
				case "depends_on":
					consumer.Meta[registry.TagDependsOn] = []string{"KEY"}
					want = append(want, local.ID)
				case "imports":
					data := map[string]any{}
					if consumer.Data != nil {
						data = consumer.Data.Data().(map[string]any)
					}
					data["imports"] = []any{"KEY"}
					consumer.Data = payload.New(data)
					want = append(want, local.ID)
				}
				requireEnvironmentContractEdges(t, registry.State{consumer, local, alias}, environmentContractResolver(t), consumer.ID, want)
			})
		}
	}
}

func TestEnvironmentContractNamePriorityDoesNotCreateFalseCycle(t *testing.T) {
	alias := environmentContractVariable("settings:key", "KEY")
	local := environmentContractVariable("app:KEY", "LOCAL")
	local.Data = payload.New(map[string]any{"variable": "LOCAL", "default": "${env:OTHER}"})
	consumer := environmentContractVariable("app:consumer", "OTHER")
	consumer.Data = payload.New(map[string]any{"variable": "OTHER", "default": "${env:KEY}"})
	resolver := environmentContractResolver(t)
	state := registry.State{local, consumer, alias}
	requireEnvironmentContractEdges(t, state, resolver, consumer.ID, []registry.ID{alias.ID})
	sorted, err := SortEntriesByDependency(state, resolver)
	require.NoError(t, err)
	require.Equal(t, []registry.ID{alias.ID, consumer.ID, local.ID}, []registry.ID{sorted[0].ID, sorted[1].ID, sorted[2].ID})
	consumer.Meta = attrs.Bag{registry.TagDependsOn: []string{"KEY"}}
	_, err = SortEntriesByDependency(registry.State{local, consumer, alias}, resolver)
	require.Error(t, err, "a real explicit registry cycle must not be hidden by an environment alias")
}

func TestEnvironmentContractCandidateShadowingIsNotCommittedEarly(t *testing.T) {
	local := environmentContractVariable("app:KEY", "LOCAL")
	consumer := registry.Entry{ID: registry.ParseID("app:consumer"), Data: payload.New(map[string]any{"key_env": "KEY"})}
	resolver := environmentContractResolver(t)
	baseline := registry.State{local, consumer}
	index := requireEnvironmentContractEdges(t, baseline, resolver, consumer.ID, []registry.ID{local.ID})
	alias := environmentContractVariable("settings:key", "KEY")
	candidate := NewStateMap(append(append(registry.State(nil), baseline...), alias))
	changes := registry.ChangeSet{{Kind: registry.EntryCreate, Entry: alias}}
	var targets []registry.ID
	require.NoError(t, index.VisitDependencies(candidate, changes, resolver, func(source, target registry.ID) error {
		if source == consumer.ID {
			targets = append(targets, target)
		}
		return nil
	}))
	require.Equal(t, []registry.ID{alias.ID}, targets)
	dependents := map[registry.ID]struct{}{}
	index.Dependents(local, dependents)
	require.Contains(t, dependents, consumer.ID, "uncommitted candidate cannot alter live name selection")
	index.Patch(changes, resolver)
	dependents = map[registry.ID]struct{}{}
	index.Dependents(local, dependents)
	require.NotContains(t, dependents, consumer.ID)
	dependents = map[registry.ID]struct{}{}
	index.Dependents(alias, dependents)
	require.Contains(t, dependents, consumer.ID)
	index.Patch(registry.ChangeSet{{Kind: registry.EntryDelete, Entry: alias}}, resolver)
	dependents = map[registry.ID]struct{}{}
	index.Dependents(local, dependents)
	require.Contains(t, dependents, consumer.ID, "removing the alias restores ID fallback")
}

func TestEnvironmentContractSortUsesResidentAliasOutsideBatch(t *testing.T) {
	alias := environmentContractVariable("settings:key", "KEY")
	local := environmentContractVariable("app:KEY", "LOCAL")
	local.Data = payload.New(map[string]any{"variable": "LOCAL", "default": "${env:OTHER}"})
	consumer := environmentContractVariable("app:consumer", "OTHER")
	consumer.Data = payload.New(map[string]any{"variable": "OTHER", "default": "${env:KEY}"})
	resolver := environmentContractResolver(t)
	baseline := registry.State{alias, local, consumer}
	changes := registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: local}, {Kind: registry.EntryUpdate, Entry: consumer}}
	builder := NewStateBuilder(zap.NewNop(), resolver)
	for _, index := range []*DepIndex{nil, BuildDepIndex(baseline, resolver)} {
		sorted, err := builder.SortChangeSetWithIndex(baseline, changes, index)
		require.NoError(t, err)
		require.Equal(t, consumer.ID, sorted[0].Entry.ID)
		require.Equal(t, local.ID, sorted[1].Entry.ID)
	}
}

func TestEnvironmentContractFallbacksAndSelfReferences(t *testing.T) {
	local := environmentContractVariable("app:key", "LOCAL")
	local.Meta = attrs.Bag{registry.TagGroups: []string{"keys"}}
	self := environmentContractVariable("app:self", "SELF")
	self.Data = payload.New(map[string]any{"variable": "SELF", "default": "${env:SELF}"})
	consumer := registry.Entry{ID: registry.ParseID("app:consumer")}
	resolver := environmentContractResolver(t)
	for _, reference := range []string{"key", "app:key", "group:keys", "ns:app"} {
		t.Run(reference, func(t *testing.T) {
			consumer.Data = payload.New(map[string]any{"nested": []any{map[string]any{"key_env": reference}}})
			want := []registry.ID{local.ID}
			if reference == "ns:app" {
				want = append(want, self.ID)
			}
			index := requireEnvironmentContractEdges(t, registry.State{local, self, consumer}, resolver, consumer.ID, want)
			dependents := map[registry.ID]struct{}{}
			index.Dependents(consumer, dependents)
			require.NotContains(t, dependents, consumer.ID)
			index.Dependents(self, dependents)
			require.NotContains(t, dependents, self.ID)
		})
	}
}

func TestEnvironmentContractDuplicateNamesRemainConservative(t *testing.T) {
	first := environmentContractVariable("settings:first", "KEY")
	second := environmentContractVariable("settings:second", "KEY")
	local := environmentContractVariable("app:KEY", "LOCAL")
	consumer := registry.Entry{ID: registry.ParseID("app:consumer"), Data: payload.New(map[string]any{"key_env": "KEY"})}
	// The first registrant owns the runtime shortcut. Topology does not know
	// registration history, so it orders after every possible named provider.
	index := requireEnvironmentContractEdges(t, registry.State{local, first, second, consumer}, nil, consumer.ID, []registry.ID{first.ID, second.ID})
	index.OnDelete(first)
	dependents := map[registry.ID]struct{}{}
	index.Dependents(local, dependents)
	require.NotContains(t, dependents, consumer.ID, "one remaining declaration still shadows the ID fallback")
}

func TestEnvironmentContractReplacementKeepsNewProvider(t *testing.T) {
	old := environmentContractVariable("settings:key", "OLD")
	newProvider := environmentContractVariable("settings:key", "KEY")
	consumer := registry.Entry{ID: registry.ParseID("app:consumer"), Data: payload.New(map[string]any{"key_env": "KEY"})}
	baseline := registry.State{old}
	changes := registry.ChangeSet{
		{Kind: registry.EntryCreate, Entry: consumer},
		{Kind: registry.EntryCreate, Entry: newProvider},
		{Kind: registry.EntryDelete, Entry: old},
	}
	resolver := environmentContractResolver(t)
	builder := NewStateBuilder(zap.NewNop(), resolver)
	for _, index := range []*DepIndex{nil, BuildDepIndex(baseline, resolver)} {
		sorted, err := builder.SortChangeSetWithIndex(baseline, changes, index)
		require.NoError(t, err)
		require.Equal(t, registry.EntryDelete, sorted[0].Kind)
		require.Equal(t, newProvider.ID, sorted[1].Entry.ID)
		require.Equal(t, consumer.ID, sorted[2].Entry.ID)
	}
}

func TestEnvironmentContractAliasRemovalOrdersExplicitFallbackBeforeConsumer(t *testing.T) {
	alias := environmentContractVariable("settings:key", "KEY")
	local := environmentContractVariable("app:KEY", "LOCAL")
	consumer := registry.Entry{ID: registry.ParseID("app:aaa"), Data: payload.New(map[string]any{"key_env": "KEY"})}
	baseline := registry.State{alias, local, consumer}
	// Move the consumer explicitly before deleting its live provider. Leaving
	// KEY unchanged would still resolve to the alias during the update event.
	next := consumer
	next.Data = payload.New(map[string]any{"key_env": "app:KEY"})
	changes := registry.ChangeSet{
		{Kind: registry.EntryDelete, Entry: alias},
		{Kind: registry.EntryUpdate, Entry: local},
		{Kind: registry.EntryUpdate, Entry: next},
	}
	resolver := environmentContractResolver(t)
	builder := NewStateBuilder(zap.NewNop(), resolver)
	sorted, err := builder.SortChangeSetWithIndex(baseline, changes, BuildDepIndex(baseline, resolver))
	require.NoError(t, err)
	require.Equal(t, local.ID, sorted[0].Entry.ID)
	require.Equal(t, consumer.ID, sorted[1].Entry.ID)
	require.Equal(t, alias.ID, sorted[2].Entry.ID)
	assertAppliesWithoutIncomingDependencyDelete(t, builder, baseline, sorted)
}

func TestEnvironmentContractPublicExtractionAndEscaping(t *testing.T) {
	resolver := NewResolver()
	consumer := registry.Entry{ID: registry.ParseID("app:consumer"),
		Data: payload.New(map[string]any{"key_env": "KEY", "literal": "$${env:IGNORED}", "values": []string{"${KEY|fallback}", "${env:KEY}"}}),
		Meta: attrs.Bag{"description": "${env:IGNORED}"}}
	require.Equal(t, []string{"KEY"}, resolver.Extract(consumer), "public extraction retains placeholder semantics")
	consumer.Data = payload.New(map[string]any{"key_env": "KEY"})
	require.Empty(t, resolver.Extract(consumer), "unregistered companion fields remain topology-only")
	alias := environmentContractVariable("settings:key", "KEY")
	ignored := environmentContractVariable("settings:ignored", "IGNORED")
	requireEnvironmentContractEdges(t, registry.State{consumer, alias, ignored}, resolver, consumer.ID, []registry.ID{alias.ID})
	consumer.Data = payload.New(map[string]any{"literal": "$${env:IGNORED}", "key_env": ""})
	requireEnvironmentContractEdges(t, registry.State{consumer, alias, ignored}, resolver, consumer.ID, nil)
}

type environmentContractCustomResolver struct{}

func (environmentContractCustomResolver) Extract(registry.Entry) []string { return []string{"KEY"} }
func (environmentContractCustomResolver) RegisterPattern(registry.DependencyPattern) error {
	return nil
}

func TestEnvironmentContractCustomResolverRetainsExplicitEdges(t *testing.T) {
	alias := environmentContractVariable("settings:key", "KEY")
	local := environmentContractVariable("app:KEY", "LOCAL")
	consumer := registry.Entry{ID: registry.ParseID("app:consumer"), Data: payload.New(map[string]any{"key_env": "KEY"})}
	index := requireEnvironmentContractEdges(t, registry.State{local, alias, consumer}, environmentContractCustomResolver{}, consumer.ID, []registry.ID{alias.ID, local.ID})
	dependents := map[registry.ID]struct{}{alias.ID: {}}
	index.Dependents(alias, dependents)
	require.Contains(t, dependents, alias.ID, "lookup must preserve results accumulated for another target")
}

func TestEnvironmentContractExtractionDoesNotMutateDependsOn(t *testing.T) {
	backing := []string{"app:database", "sentinel", "sentinel"}
	entry := registry.Entry{ID: registry.ParseID("app:consumer"),
		Meta: attrs.Bag{registry.TagDependsOn: backing[:1]},
		Data: payload.New(map[string]any{"imports": []string{"app:library"}})}
	index := BuildDepIndex(registry.State{entry}, environmentContractResolver(t))
	require.NotNil(t, index)
	require.Equal(t, []string{"app:database", "sentinel", "sentinel"}, backing)
}

func TestEnvironmentContractIncrementalMutationParity(t *testing.T) {
	resolver := environmentContractResolver(t)
	state := NewStateMap(nil)
	index := BuildDepIndex(nil, resolver)
	rng := rand.New(rand.NewSource(950))
	for step := 0; step < 150; step++ {
		id := registry.NewID("app", fmt.Sprintf("entry%d", rng.Intn(16)))
		entry := registry.Entry{ID: id, Kind: "test.entry", Meta: attrs.Bag{registry.TagGroups: []string{"keys"}}}
		if rng.Intn(3) == 0 {
			entry.Kind = "env.variable"
			entry.Data = payload.New(map[string]any{"variable": fmt.Sprintf("KEY%d", rng.Intn(4))})
		} else {
			entry.Data = payload.New(map[string]any{"key_env": fmt.Sprintf("KEY%d", rng.Intn(4)), "nested": map[string]any{"other_env": "group:keys"}})
			entry.Meta[registry.TagDependsOn] = []string{"entry0"}
		}
		previous, exists := state[id]
		op := registry.Operation{Kind: registry.EntryCreate, Entry: entry}
		if exists {
			op.Kind, op.OriginalEntry = registry.EntryUpdate, &previous
			if rng.Intn(4) == 0 {
				op.Kind = registry.EntryDelete
			}
		}
		candidate := NewStateMap(StateMapToSlice(state))
		if op.Kind == registry.EntryDelete {
			delete(candidate, id)
		} else {
			candidate[id] = entry
		}
		changes := registry.ChangeSet{op}
		want := ResolveDependencies(candidate, resolver)
		got := make(map[registry.ID][]registry.ID)
		require.NoError(t, index.VisitDependencies(candidate, changes, resolver, func(source, target registry.ID) error {
			got[source] = append(got[source], target)
			return nil
		}))
		for source := range candidate {
			require.ElementsMatch(t, want[source], got[source], "step %d candidate %s", step, source.String())
		}
		index.Patch(changes, resolver)
		state = candidate
		for target, entry := range state {
			dependents := map[registry.ID]struct{}{}
			index.Dependents(entry, dependents)
			for source := range state {
				expected := false
				for _, dependency := range want[source] {
					expected = expected || dependency == target
				}
				_, actual := dependents[source]
				require.Equal(t, expected, actual, "step %d reverse %s -> %s", step, source.String(), target.String())
			}
		}
	}
}

// A consumer reads a variable whose value lives in a storage. When one change
// set updates that storage and creates or updates the consumer, the storage is
// applied first even though the variable between them is resident and unchanged.
func TestEnvironmentContractOrdersStorageBeforeConsumerThroughResidentVariable(t *testing.T) {
	storage := registry.Entry{ID: registry.ParseID("cfg:static"), Kind: "env.storage.static", Data: payload.New(map[string]any{})}
	variable := registry.Entry{ID: registry.ParseID("cfg:var"), Kind: "env.variable", Data: payload.New(map[string]any{
		"variable": "HTTP_ADDR", "storage": "cfg:static",
	})}
	consumer := registry.Entry{ID: registry.ParseID("app:web"), Kind: "http.service", Data: payload.New(map[string]any{
		"addr": "${env:HTTP_ADDR}",
	})}

	resolver := environmentContractResolver(t)
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
	baseline := registry.State{storage, variable}
	changes := registry.ChangeSet{
		{Kind: registry.EntryCreate, Entry: consumer},
		{Kind: registry.EntryUpdate, Entry: storage},
	}
	builder := NewStateBuilder(zap.NewNop(), resolver)
	for _, index := range []*DepIndex{nil, BuildDepIndex(baseline, resolver)} {
		sorted, err := builder.SortChangeSetWithIndex(baseline, changes, index)
		require.NoError(t, err)
		require.Len(t, sorted, 2)
		require.Equal(t, storage.ID, sorted[0].Entry.ID, "the storage is applied before the consumer of its variable")
		require.Equal(t, consumer.ID, sorted[1].Entry.ID)
	}
}

func TestEnvironmentContractStorageEdgeStopsAtTheVariablesOwnStorage(t *testing.T) {
	entry := func(id, kind string, data map[string]any) registry.Entry {
		return registry.Entry{ID: registry.ParseID(id), Kind: kind, Data: payload.New(data)}
	}
	newResolver := func(t *testing.T) *Resolver {
		resolver := environmentContractResolver(t)
		require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
		require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storages"}))
		return resolver
	}
	sortBoth := func(t *testing.T, baseline registry.State, changes registry.ChangeSet) [][]registry.Operation {
		t.Helper()
		resolver := newResolver(t)
		builder := NewStateBuilder(zap.NewNop(), resolver)
		var orders [][]registry.Operation
		for _, index := range []*DepIndex{nil, BuildDepIndex(baseline, resolver)} {
			sorted, err := builder.SortChangeSetWithIndex(baseline, changes, index)
			require.NoError(t, err)
			orders = append(orders, sorted)
		}
		return orders
	}
	position := func(order []registry.Operation, kind string, id registry.ID) int {
		for i, op := range order {
			if op.Kind == kind && op.Entry.ID.Equal(id) {
				return i
			}
		}
		return -1
	}

	t.Run("only the storage the consumer reads is ordered before it", func(t *testing.T) {
		// The consumer waits for the storage it reads. The unrelated storage
		// sorts after both, so it comes after the consumer unless an edge
		// makes the consumer wait for it too.
		read := entry("zzz:read", "env.storage.static", map[string]any{})
		variable := entry("zzz:var", "env.variable", map[string]any{"variable": "HTTP_ADDR", "storage": "zzz:read"})
		unrelated := entry("zzz:unrelated", "env.storage.static", map[string]any{})
		consumer := entry("aaa:web", "http.service", map[string]any{"addr": "${env:HTTP_ADDR}"})
		baseline := registry.State{read, variable, unrelated}
		changes := registry.ChangeSet{
			{Kind: registry.EntryUpdate, Entry: read},
			{Kind: registry.EntryCreate, Entry: consumer},
			{Kind: registry.EntryUpdate, Entry: unrelated},
		}
		for _, order := range sortBoth(t, baseline, changes) {
			require.Less(t, position(order, registry.EntryUpdate, read.ID), position(order, registry.EntryCreate, consumer.ID), "the read storage comes first")
			require.Less(t, position(order, registry.EntryCreate, consumer.ID), position(order, registry.EntryUpdate, unrelated.ID), "the unrelated storage keeps its place after the consumer")
		}
	})

	t.Run("a resident storage's own dependencies add no edge", func(t *testing.T) {
		// The storage depends on app:x, app:x now depends on the consumer.
		// The storage is resident and stays as it is, so app:x has no part in
		// the value the consumer resolves, and the consumer comes first.
		storage := entry("cfg:static", "env.storage.static", map[string]any{})
		storage.Meta = attrs.Bag{registry.TagDependsOn: []any{"app:x"}}
		variable := entry("cfg:var", "env.variable", map[string]any{"variable": "K", "storage": "cfg:static"})
		before := entry("app:x", "svc", map[string]any{})
		after := entry("app:x", "svc", map[string]any{"v": 2})
		after.Meta = attrs.Bag{registry.TagDependsOn: []any{"app:zweb"}}
		consumer := entry("app:zweb", "http.service", map[string]any{"addr": "${env:K}"})
		replacedOld := entry("other:r", "svc", map[string]any{})
		replacedNew := entry("other:r", "svc", map[string]any{"v": 2})
		baseline := registry.State{storage, variable, before, replacedOld}
		changes := registry.ChangeSet{
			{Kind: registry.EntryUpdate, Entry: after},
			{Kind: registry.EntryCreate, Entry: consumer},
			{Kind: registry.EntryDelete, Entry: replacedOld},
			{Kind: registry.EntryCreate, Entry: replacedNew},
		}
		for _, order := range sortBoth(t, baseline, changes) {
			require.Less(t, position(order, registry.EntryCreate, consumer.ID), position(order, registry.EntryUpdate, after.ID))
			require.Less(t, position(order, registry.EntryDelete, replacedOld.ID), position(order, registry.EntryCreate, replacedNew.ID), "a replacement deletes before it creates")
		}
	})

	t.Run("a variable moved to a new storage in the same change set", func(t *testing.T) {
		oldStorage := entry("zzz:old", "env.storage.static", map[string]any{})
		newStorage := entry("zzz:new", "env.storage.static", map[string]any{})
		variable := entry("zzz:var", "env.variable", map[string]any{"variable": "HTTP_ADDR", "storage": "zzz:old"})
		moved := entry("zzz:var", "env.variable", map[string]any{"variable": "HTTP_ADDR", "storage": "zzz:new"})
		consumer := entry("aaa:web", "http.service", map[string]any{"addr": "${env:HTTP_ADDR}"})
		baseline := registry.State{oldStorage, variable}
		changes := registry.ChangeSet{
			{Kind: registry.EntryCreate, Entry: consumer},
			{Kind: registry.EntryUpdate, Entry: moved},
			{Kind: registry.EntryCreate, Entry: newStorage},
		}
		for _, order := range sortBoth(t, baseline, changes) {
			require.Less(t, position(order, registry.EntryCreate, newStorage.ID), position(order, registry.EntryUpdate, moved.ID))
			require.Less(t, position(order, registry.EntryUpdate, moved.ID), position(order, registry.EntryCreate, consumer.ID))
		}
	})

	t.Run("a typed variable declaration", func(t *testing.T) {
		storage := entry("zzz:static", "env.storage.static", map[string]any{})
		variable := registry.Entry{ID: registry.ParseID("zzz:var"), Kind: "env.variable", Data: payload.New(envapi.Variable{
			ID: registry.ParseID("zzz:var"), Name: "HTTP_ADDR", StorageID: registry.ParseID("zzz:static"),
		})}
		consumer := entry("aaa:web", "http.service", map[string]any{"addr": "${env:HTTP_ADDR}"})
		baseline := registry.State{storage, variable}
		changes := registry.ChangeSet{
			{Kind: registry.EntryCreate, Entry: consumer},
			{Kind: registry.EntryUpdate, Entry: storage},
		}
		for _, order := range sortBoth(t, baseline, changes) {
			require.Less(t, position(order, registry.EntryUpdate, storage.ID), position(order, registry.EntryCreate, consumer.ID))
		}
	})
}

// A consumer can name a variable by its ID instead of its variable name; the
// runtime resolves both. The storage behind a variable referenced by ID is
// ordered before the consumer the same way, with a relative ID resolved in the
// consumer's namespace.
func TestEnvironmentContractOrdersStorageBeforeConsumerOfVariableReferencedByID(t *testing.T) {
	storage := registry.Entry{ID: registry.ParseID("cfg:static"), Kind: "env.storage.static", Data: payload.New(map[string]any{})}
	variable := registry.Entry{ID: registry.ParseID("cfg:var"), Kind: "env.variable", Data: payload.New(map[string]any{
		"variable": "HTTP_ADDR", "storage": "cfg:static",
	})}
	resolver := environmentContractResolver(t)
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
	builder := NewStateBuilder(zap.NewNop(), resolver)
	baseline := registry.State{storage, variable}

	for name, consumer := range map[string]registry.Entry{
		"placeholder with a full ID":                      {ID: registry.ParseID("app:web"), Kind: "http.service", Data: payload.New(map[string]any{"addr": "${env:cfg:var}"})},
		"directive with a full ID":                        {ID: registry.ParseID("app:web"), Kind: "http.service", Data: payload.New(map[string]any{"addr_env": "cfg:var"})},
		"placeholder with an ID relative to the consumer": {ID: registry.ParseID("cfg:aaa_web"), Kind: "http.service", Data: payload.New(map[string]any{"addr": "${env:var}"})},
	} {
		t.Run(name, func(t *testing.T) {
			changes := registry.ChangeSet{
				{Kind: registry.EntryCreate, Entry: consumer},
				{Kind: registry.EntryUpdate, Entry: storage},
			}
			for _, index := range []*DepIndex{nil, BuildDepIndex(baseline, resolver)} {
				sorted, err := builder.SortChangeSetWithIndex(baseline, changes, index)
				require.NoError(t, err)
				require.Len(t, sorted, 2)
				require.Equal(t, storage.ID, sorted[0].Entry.ID, "the storage is applied before the consumer of its variable")
			}
		})
	}

	t.Run("a relative ID resolved in another namespace adds no edge", func(t *testing.T) {
		// app:web's ${env:var} resolves to app:var, which does not exist.
		consumer := registry.Entry{ID: registry.ParseID("app:web"), Kind: "http.service", Data: payload.New(map[string]any{"addr": "${env:var}"})}
		changes := registry.ChangeSet{
			{Kind: registry.EntryUpdate, Entry: storage},
			{Kind: registry.EntryCreate, Entry: consumer},
		}
		for _, index := range []*DepIndex{nil, BuildDepIndex(baseline, resolver)} {
			sorted, err := builder.SortChangeSetWithIndex(baseline, changes, index)
			require.NoError(t, err)
			require.Equal(t, consumer.ID, sorted[0].Entry.ID, "with no edge the order is by id")
		}
	})
}

// The sort reads storage edges either from a maintained index or from the
// state itself. While variables, their storages and their consumers are
// created, updated, moved between storages and deleted in random change sets,
// the incrementally maintained index orders every change set exactly like an
// index rebuilt from the state, and like the plain path where the sort allows
// it (change sets without deletes).
func TestEnvironmentContractSortPathsAgreeWithStorageEdges(t *testing.T) {
	resolver := environmentContractResolver(t)
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
	builder := NewStateBuilder(zap.NewNop(), resolver)
	rng := rand.New(rand.NewSource(1332))
	state := NewStateMap(nil)
	index := BuildDepIndex(nil, resolver)

	randomEntry := func(id registry.ID) registry.Entry {
		switch rng.Intn(3) {
		case 0:
			return registry.Entry{ID: id, Kind: "env.storage.static", Data: payload.New(map[string]any{})}
		case 1:
			data := map[string]any{"variable": fmt.Sprintf("KEY%d", rng.Intn(3))}
			if rng.Intn(4) != 0 {
				data["storage"] = fmt.Sprintf("entry%d", rng.Intn(12))
			}
			return registry.Entry{ID: id, Kind: "env.variable", Data: payload.New(data)}
		default:
			reference := fmt.Sprintf("KEY%d", rng.Intn(3))
			if rng.Intn(3) == 0 {
				reference = fmt.Sprintf("entry%d", rng.Intn(12))
			}
			return registry.Entry{ID: id, Kind: "test.consumer", Data: payload.New(map[string]any{"addr": "${env:" + reference + "}"})}
		}
	}
	requireSameOrder := func(t *testing.T, step int, want, got registry.ChangeSet) {
		t.Helper()
		require.Equal(t, len(want), len(got), "step %d", step)
		for i := range want {
			require.Equal(t, want[i].Kind, got[i].Kind, "step %d position %d", step, i)
			require.True(t, want[i].Entry.ID.Equal(got[i].Entry.ID), "step %d position %d: %s vs %s", step, i, want[i].Entry.ID.String(), got[i].Entry.ID.String())
		}
	}

	for step := 0; step < 300; step++ {
		var changes registry.ChangeSet
		touched := map[registry.ID]struct{}{}
		for n := rng.Intn(3) + 1; n > 0; n-- {
			id := registry.NewID("app", fmt.Sprintf("entry%d", rng.Intn(12)))
			if _, dup := touched[id]; dup {
				continue
			}
			touched[id] = struct{}{}
			previous, exists := state[id]
			switch {
			case !exists:
				changes = append(changes, registry.Operation{Kind: registry.EntryCreate, Entry: randomEntry(id)})
			case rng.Intn(4) == 0:
				changes = append(changes, registry.Operation{Kind: registry.EntryDelete, Entry: previous})
			default:
				original := previous
				changes = append(changes, registry.Operation{Kind: registry.EntryUpdate, Entry: randomEntry(id), OriginalEntry: &original})
			}
		}
		if len(changes) == 0 {
			continue
		}
		baseline := StateMapToSlice(state)
		maintained, maintainedErr := builder.SortChangeSetWithIndex(baseline, changes, index)
		rebuilt, rebuiltErr := builder.SortChangeSetWithIndex(baseline, changes, BuildDepIndex(baseline, resolver))
		require.Equal(t, rebuiltErr == nil, maintainedErr == nil, "step %d: both indexes succeed or both fail", step)
		if maintainedErr == nil {
			requireSameOrder(t, step, rebuilt, maintained)
		}
		if !hasDeleteOp(changes) {
			plain, plainErr := builder.SortChangeSetWithIndex(baseline, changes, nil)
			require.Equal(t, plainErr == nil, maintainedErr == nil, "step %d: plain and indexed succeed or both fail", step)
			if plainErr == nil {
				requireSameOrder(t, step, plain, maintained)
			}
		}
		index.Patch(changes, resolver)
		for _, op := range changes {
			if op.Kind == registry.EntryDelete {
				delete(state, op.Entry.ID)
			} else {
				state[op.Entry.ID] = op.Entry
			}
		}
	}
}
