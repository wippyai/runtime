// SPDX-License-Identifier: MPL-2.0

package registry

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/internal/version"
	historymem "github.com/wippyai/runtime/system/registry/history/memory"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

func envRefreshEntry(id string, kind registry.Kind, data map[string]any) registry.Entry {
	return registry.Entry{ID: registry.ParseID(id), Kind: kind, Data: payload.New(data)}
}

type recordingTransitions struct {
	*MockRunner
	transitions []registry.ChangeSet
}

func newEnvRefreshRegistry(t *testing.T, entries ...registry.Entry) (*Reg, *recordingTransitions) {
	t.Helper()
	builder := topology.NewStateBuilder(zap.NewNop(), nil)
	runner := &recordingTransitions{MockRunner: newApplyingMockRunner(builder)}
	apply := runner.RunFunc
	runner.RunFunc = func(state registry.State, cs registry.ChangeSet) (registry.State, error) {
		runner.transitions = append(runner.transitions, append(registry.ChangeSet(nil), cs...))
		return apply(state, cs)
	}
	reg := NewRegistry(historymem.New(), runner, builder, topology.NewResolver(), zap.NewNop())
	if len(entries) > 0 {
		ops := make(registry.ChangeSet, 0, len(entries))
		for _, entry := range entries {
			ops = append(ops, registry.Operation{Kind: registry.EntryCreate, Entry: entry})
		}
		_, err := reg.Apply(context.Background(), ops)
		require.NoError(t, err)
	}
	runner.transitions = nil
	return reg, runner
}

func operationIDs(cs registry.ChangeSet) []string {
	out := make([]string, 0, len(cs))
	for _, op := range cs {
		out = append(out, op.Kind+" "+op.Entry.ID.String())
	}
	return out
}

func TestReg_ApplyReappliesEntriesThatReadAChangedVariable(t *testing.T) {
	storage := envRefreshEntry("app:mem", "env.storage.memory", map[string]any{})
	variable := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem"})
	consumer := envRefreshEntry("app:web", "http.service", map[string]any{"addr": ":${env:PORT}"})
	other := envRefreshEntry("app:other", "http.service", map[string]any{"addr": ":9000"})
	reg, runner := newEnvRefreshRegistry(t, storage, variable, consumer, other)

	changed := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem", "default": "8080"})
	v, err := reg.Apply(context.Background(), registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: changed}})
	require.NoError(t, err)

	require.Len(t, runner.transitions, 1)
	assert.Equal(t, []string{"entry.update app:port", "entry.update app:web"}, operationIDs(runner.transitions[0]),
		"the consumer is built again after the variable it reads")

	recorded, err := reg.History().Get(v)
	require.NoError(t, err)
	assert.Equal(t, []string{"entry.update app:port"}, operationIDs(recorded), "history holds what was applied, not the re-applied consumer")
}

func TestReg_PlanShowsTheReappliedEntries(t *testing.T) {
	storage := envRefreshEntry("app:mem", "env.storage.memory", map[string]any{})
	variable := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem"})
	consumer := envRefreshEntry("app:web", "http.service", map[string]any{"addr": ":${env:PORT}"})
	reg, runner := newEnvRefreshRegistry(t, storage, variable, consumer)

	base, err := reg.Current()
	require.NoError(t, err)
	changed := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem", "default": "8080"})
	plan, err := reg.Plan(context.Background(), base, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: changed}})
	require.NoError(t, err)
	assert.Equal(t, []string{"entry.update app:port", "entry.update app:web"}, operationIDs(plan.Changes))
	assert.Equal(t, []string{"entry.update app:port"}, operationIDs(plan.History))

	_, err = reg.ApplyPlan(context.Background(), plan)
	require.NoError(t, err)
	require.Len(t, runner.transitions, 1)
	assert.Equal(t, operationIDs(plan.Changes), operationIDs(runner.transitions[0]))
}

func TestReg_ApplyVersionReappliesAnOverlayOwnedReader(t *testing.T) {
	storage := envRefreshEntry("app:mem", "env.storage.memory", map[string]any{})
	variable := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem"})
	reg, runner := newEnvRefreshRegistry(t, storage, variable)
	v1, err := reg.Current()
	require.NoError(t, err)

	changed := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem", "default": "8080"})
	_, err = reg.Apply(context.Background(), registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: changed}})
	require.NoError(t, err)

	reader := envRefreshEntry("app:web", "http.service", map[string]any{"addr": ":${env:PORT}"})
	_, err = reg.ApplyOverlay(context.Background(), "owner:a", 0, registry.ChangeSet{{Kind: registry.EntryCreate, Entry: reader}})
	require.NoError(t, err)
	runner.transitions = nil

	require.NoError(t, reg.ApplyVersion(context.Background(), v1))
	require.Len(t, runner.transitions, 1)
	assert.Equal(t, []string{"entry.update app:port", "entry.update app:web"}, operationIDs(runner.transitions[0]))
}

func TestReg_ApplyOverlayReappliesReadersOfAVariableItChanges(t *testing.T) {
	storage := envRefreshEntry("app:mem", "env.storage.memory", map[string]any{})
	variable := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem"})
	reader := envRefreshEntry("app:web", "http.service", map[string]any{"addr": ":${env:PORT}"})
	reg, runner := newEnvRefreshRegistry(t, storage, variable, reader)

	shadow := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem", "default": "8080"})
	_, err := reg.ApplyOverlay(context.Background(), "owner:a", 0, registry.ChangeSet{{Kind: registry.EntryUpdate, Entry: shadow}})
	require.NoError(t, err)
	require.Len(t, runner.transitions, 1)
	assert.Equal(t, []string{"entry.update app:port", "entry.update app:web"}, operationIDs(runner.transitions[0]))
}

func TestReg_LoadStateReappliesReadersOfAVariableItChanges(t *testing.T) {
	storage := envRefreshEntry("app:mem", "env.storage.memory", map[string]any{})
	variable := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem"})
	reader := envRefreshEntry("app:web", "http.service", map[string]any{"addr": ":${env:PORT}"})
	reg, runner := newEnvRefreshRegistry(t)
	root := version.New(registry.RootVersion)
	require.NoError(t, reg.LoadState(context.Background(), registry.State{storage, variable, reader}, root))
	runner.transitions = nil

	changed := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem", "default": "8080"})
	require.NoError(t, reg.LoadState(context.Background(), registry.State{storage, changed, reader}, root))
	require.Len(t, runner.transitions, 1)
	assert.Equal(t, []string{"entry.update app:port", "entry.update app:web"}, operationIDs(runner.transitions[0]))
}

type undoRecorder struct {
	err   error
	calls int
}

func (u *undoRecorder) undo(context.Context) error {
	u.calls++
	return u.err
}

func TestReg_ApplyEnvironmentUndoesTheChangeBeforeRollingBack(t *testing.T) {
	storage := envRefreshEntry("app:mem", "env.storage.memory", map[string]any{})
	variable := envRefreshEntry("app:port", "env.variable", map[string]any{"variable": "PORT", "storage": "app:mem"})
	reader := envRefreshEntry("app:web", "http.service", map[string]any{"addr": ":${env:PORT}"})

	for _, tc := range []struct {
		undoErr error
		name    string
		desync  bool
	}{
		{name: "undone"},
		{name: "undo fails", undoErr: errors.New("storage unavailable"), desync: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reg, runner := newEnvRefreshRegistry(t, storage, variable, reader)
			refused := errors.New("refused")
			apply := runner.RunFunc
			runner.RunFunc = func(state registry.State, cs registry.ChangeSet) (registry.State, error) {
				state, _ = apply(state, cs)
				return state, refused
			}
			undo := &undoRecorder{err: tc.undoErr}

			err := reg.ApplyEnvironment(context.Background(), func(context.Context) ([]registry.ID, func(context.Context) error, error) {
				return []registry.ID{variable.ID}, undo.undo, nil
			})
			require.Error(t, err)
			require.ErrorIs(t, err, refused)
			assert.Equal(t, 1, undo.calls)
			assert.Equal(t, []string{"entry.update app:web"}, operationIDs(runner.transitions[0]))
			if tc.desync {
				assert.Contains(t, err.Error(), "could not be undone")
			} else {
				assert.Contains(t, err.Error(), "not applied; it is undone")
			}
		})
	}
}
