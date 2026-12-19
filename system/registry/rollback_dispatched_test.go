// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/internal/version"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

// An apply that dispatched an unchanged entry and then fails to save its
// version dispatches that entry again while returning listeners to the
// committed state.
func TestReg_AbortedApplyDispatchesUnchangedEntriesAgain(t *testing.T) {
	v0 := version.New(registry.RootVersion)
	hist := NewErrorHistory()
	_ = hist.Save(v0, registry.ChangeSet{}, true)

	builder := topology.NewStateBuilder(zap.NewNop(), nil)
	runner := newApplyingMockRunner(builder)
	var transitions []registry.ChangeSet
	apply := runner.RunFunc
	runner.RunFunc = func(state registry.State, cs registry.ChangeSet) (registry.State, error) {
		transitions = append(transitions, cs)
		return apply(state, cs)
	}
	reg := NewRegistry(hist, runner, builder, topology.NewResolver(), zap.NewNop())

	consumer := registry.Entry{ID: registry.NewID("app", "consumer"), Kind: "test", Data: payload.New("config")}
	reg.state = registry.State{consumer}
	reg.currentVersion = v0

	created := registry.Entry{ID: registry.NewID("app", "created"), Kind: "test", Data: payload.New("data")}
	_, err := reg.Apply(context.Background(), registry.ChangeSet{
		{Kind: registry.EntryCreate, Entry: created},
		{Kind: registry.EntryUpdate, Entry: consumer},
	})
	require.Error(t, err)

	require.Len(t, transitions, 2)
	rollback := transitions[1]
	kinds := make(map[registry.ID]string, len(rollback))
	for _, op := range rollback {
		kinds[op.Entry.ID] = op.Kind
	}
	assert.Equal(t, map[registry.ID]string{
		created.ID:  registry.EntryDelete,
		consumer.ID: registry.EntryUpdate,
	}, kinds)
	assert.Equal(t, registry.State{consumer}, reg.state)
}
