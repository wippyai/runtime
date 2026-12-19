// SPDX-License-Identifier: MPL-2.0

package topology

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
)

func refreshEntry(id string, kind registry.Kind, data map[string]any) registry.Entry {
	return registry.Entry{ID: registry.ParseID(id), Kind: kind, Data: payload.New(data)}
}

func refreshFixture(t *testing.T, entries ...registry.Entry) (registry.StateMap, *DepIndex) {
	t.Helper()
	resolver := NewResolver()
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storages", AllowWildcard: true}))
	state := registry.State(entries)
	return NewStateMap(state), BuildDepIndex(state, resolver)
}

func refreshed(state registry.StateMap, index *DepIndex, changes registry.ChangeSet) []string {
	var out []string
	for id := range EnvironmentRefresh(state, index, changes) {
		out = append(out, id.String())
	}
	return out
}

var (
	memStorage  = refreshEntry("app:mem", "env.storage.memory", map[string]any{})
	fileStorage = refreshEntry("app:file", "env.storage.file", map[string]any{"path": ".env"})
	router      = refreshEntry("app:router", "env.storage.router", map[string]any{"storages": []any{"app:mem", "app:file"}})
	portVar     = refreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem"})
	routedVar   = refreshEntry("app:routed", "env.variable", map[string]any{"variable": "ROUTED", "storage": "app:router"})
	byName      = refreshEntry("app:web", "http.service", map[string]any{"addr": ":${env:PORT}"})
	byID        = refreshEntry("app:api", "http.service", map[string]any{"addr": ":${env:app:port}"})
	byRouted    = refreshEntry("app:worker", "process.service", map[string]any{"token": "${env:ROUTED}"})
	unrelated   = refreshEntry("app:other", "http.service", map[string]any{"addr": ":9000"})
)

func TestEnvironmentRefreshReachesConsumersOfAChangedVariable(t *testing.T) {
	state, index := refreshFixture(t, memStorage, portVar, byName, byID, unrelated)
	changed := refreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem", "default": "80"})

	got := refreshed(state, index, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: changed}})
	assert.ElementsMatch(t, []string{"app:web", "app:api"}, got)
}

func TestEnvironmentRefreshReachesConsumersOfBothNamesOfARenamedVariable(t *testing.T) {
	listen := refreshEntry("app:listen", "http.service", map[string]any{"addr": ":${env:LISTEN}"})
	state, index := refreshFixture(t, memStorage, portVar, byName, listen)
	renamed := refreshEntry("app:port", "env.variable", map[string]any{"variable": "LISTEN", "storage": "app:mem"})

	got := refreshed(state, index, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: renamed}})
	assert.ElementsMatch(t, []string{"app:web", "app:listen"}, got)
}

func TestEnvironmentRefreshReachesThroughStoragesAndRouters(t *testing.T) {
	state, index := refreshFixture(t, memStorage, fileStorage, router, portVar, routedVar, byName, byRouted, unrelated)
	changed := refreshEntry("app:file", "env.storage.file", map[string]any{"path": "other.env"})

	got := refreshed(state, index, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: changed}})
	assert.ElementsMatch(t, []string{"app:router", "app:routed", "app:worker"}, got,
		"the file storage reaches the router listing it, the router's variable and that variable's consumer")
}

func TestEnvironmentRefreshReachesVariablesThatReadEnvironmentInTheirDefinition(t *testing.T) {
	storeVar := refreshEntry("app:store", "env.variable", map[string]any{"variable": "STORE", "storage": "app:mem"})
	templated := refreshEntry("app:templated", "env.variable", map[string]any{"variable": "TEMPLATED", "storage": "${env:STORE}"})
	consumer := refreshEntry("app:job", "process.service", map[string]any{"key": "${env:TEMPLATED}"})
	state, index := refreshFixture(t, memStorage, fileStorage, storeVar, templated, consumer, unrelated)

	t.Run("a variable it names", func(t *testing.T) {
		changed := refreshEntry("app:store", "env.variable", map[string]any{"variable": "STORE", "storage": "app:file"})
		got := refreshed(state, index, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: changed}})
		assert.ElementsMatch(t, []string{"app:templated", "app:job"}, got)
	})
	t.Run("any storage, since its storage is known only when decoded", func(t *testing.T) {
		changed := refreshEntry("app:file", "env.storage.file", map[string]any{"path": "other.env"})
		got := refreshed(state, index, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: changed}})
		assert.ElementsMatch(t, []string{"app:templated", "app:job"}, got)
	})
}

func TestEnvironmentRefreshLeavesOutEntriesTheChangeSetTouches(t *testing.T) {
	state, index := refreshFixture(t, memStorage, portVar, byName, byID)
	changed := refreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem", "default": "80"})
	created := refreshEntry("app:new", "http.service", map[string]any{"addr": ":${env:PORT}"})

	got := refreshed(state, index, registry.ChangeSet{
		{Kind: registry.EntryUpdate, Entry: changed},
		{Kind: registry.EntryUpdate, Entry: byName},
		{Kind: registry.EntryDelete, Entry: byID},
		{Kind: registry.EntryCreate, Entry: created},
	})
	assert.Empty(t, got)
}

func TestEnvironmentRefreshReachesConsumersOfANewVariable(t *testing.T) {
	state, index := refreshFixture(t, memStorage, byName, unrelated)

	got := refreshed(state, index, registry.ChangeSet{{Kind: registry.EntryCreate, Entry: portVar}})
	assert.ElementsMatch(t, []string{"app:web"}, got, "a consumer that resolved PORT without a variable resolves it through the new one")
}

func TestEnvironmentRefreshReachesConsumersOfADeletedVariable(t *testing.T) {
	state, index := refreshFixture(t, memStorage, portVar, byName, byID, unrelated)

	got := refreshed(state, index, registry.ChangeSet{{Kind: registry.EntryDelete, Entry: portVar}})
	assert.ElementsMatch(t, []string{"app:web", "app:api"}, got)
}

func TestEnvironmentRefreshIgnoresChangeSetsWithoutEnvDefinitions(t *testing.T) {
	state, index := refreshFixture(t, memStorage, portVar, byName)
	changed := refreshEntry("app:other", "http.service", map[string]any{"addr": ":9001"})

	assert.Empty(t, refreshed(state, index, registry.ChangeSet{{Kind: registry.EntryCreate, Entry: changed}}))
}

func sortedIDs(cs registry.ChangeSet) []string {
	out := make([]string, 0, len(cs))
	for _, op := range cs {
		out = append(out, op.Kind+" "+op.Entry.ID.String())
	}
	return out
}

func TestSortChangeSetWithRefreshPutsAReaderAfterTheDeleteItReadsThrough(t *testing.T) {
	reader := refreshEntry("app:a_web", "http.service", map[string]any{"addr": ":${env:PORT|5000}"})
	state := registry.State{memStorage, portVar, reader}
	resolver := NewResolver()
	builder := NewStateBuilder(nil, resolver)
	index := BuildDepIndex(state, resolver)

	cs := registry.ChangeSet{
		{Kind: registry.EntryUpdate, Entry: reader},
		{Kind: registry.EntryDelete, Entry: portVar},
	}
	refresh := map[registry.ID][]registry.ID{reader.ID: {portVar.ID}}

	plain, err := builder.SortChangeSetWithIndex(state, cs, index)
	require.NoError(t, err)
	assert.Equal(t, []string{"entry.update app:a_web", "entry.delete app:port"}, sortedIDs(plain),
		"a live dependent that lets go of the variable runs before its delete")

	sorted, err := builder.SortChangeSetWithRefresh(state, cs, index, refresh)
	require.NoError(t, err)
	assert.Equal(t, []string{"entry.delete app:port", "entry.update app:a_web"}, sortedIDs(sorted),
		"a reader applied again resolves PORT after the variable is gone")
}

func TestSortChangeSetWithRefreshKeepsACauseThatDependsOnTheRefreshedEntryFirst(t *testing.T) {
	resolver := NewResolver()
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
	builder := NewStateBuilder(nil, resolver)
	changedRouted := refreshEntry("app:routed", "env.variable", map[string]any{"variable": "ROUTED", "storage": "app:router", "default": "1"})
	state := registry.State{memStorage, router, routedVar}
	index := BuildDepIndex(state, resolver)

	cs := registry.ChangeSet{
		{Kind: registry.EntryUpdate, Entry: changedRouted},
		{Kind: registry.EntryUpdate, Entry: router},
	}
	sorted, err := builder.SortChangeSetWithRefresh(state, cs, index, map[registry.ID][]registry.ID{router.ID: {changedRouted.ID}})
	require.NoError(t, err)
	assert.Equal(t, []string{"entry.update app:router", "entry.update app:routed"}, sortedIDs(sorted),
		"the variable reads through the router, so the router comes first")
}

func TestSortChangeSetWithRefreshReplacesAVariableThatAReaderReads(t *testing.T) {
	reader := refreshEntry("app:a_web", "http.service", map[string]any{"addr": ":${env:PORT}"})
	state := registry.State{memStorage, portVar, reader}
	resolver := NewResolver()
	builder := NewStateBuilder(nil, resolver)
	index := BuildDepIndex(state, resolver)
	replacement := refreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem", "default": "80"})

	sorted, err := builder.SortChangeSetWithRefresh(state, registry.ChangeSet{
		{Kind: registry.EntryUpdate, Entry: reader},
		{Kind: registry.EntryDelete, Entry: portVar},
		{Kind: registry.EntryCreate, Entry: replacement},
	}, index, map[registry.ID][]registry.ID{reader.ID: {portVar.ID}})
	require.NoError(t, err)
	assert.Equal(t, []string{"entry.delete app:port", "entry.create app:port", "entry.update app:a_web"}, sortedIDs(sorted))
}
