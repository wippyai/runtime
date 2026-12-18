// SPDX-License-Identifier: MPL-2.0

package tokenstore_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	envapi "github.com/wippyai/runtime/api/env"
	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/resource"
	"github.com/wippyai/runtime/api/security"
	memapi "github.com/wippyai/runtime/api/service/store/memory"
	envsvc "github.com/wippyai/runtime/service/env"
	envos "github.com/wippyai/runtime/service/env/os"
	tokenimpl "github.com/wippyai/runtime/service/security/tokenstore"
	memorystore "github.com/wippyai/runtime/service/store/memory"
	sysenv "github.com/wippyai/runtime/system/env"
	"github.com/wippyai/runtime/system/eventbus"
	"github.com/wippyai/runtime/system/registry/topology"
	securitysys "github.com/wippyai/runtime/system/security"
	"go.uber.org/zap"
)

// lateKeyHarness registers a token store whose signing key is named by an
// environment variable that has no value yet, the state of a first boot before
// the key is generated.
type lateKeyHarness struct {
	ctx     context.Context
	t       *testing.T
	manager *tokenimpl.Manager
	entry   registry.Entry
}

func newLateKeyHarness(t *testing.T, tokenData map[string]any) *lateKeyHarness {
	t.Helper()
	t.Setenv("LATE_SIGNING_KEY", "")
	ctx := ctxapi.NewRootContext()
	bus := eventbus.NewBus()
	t.Cleanup(bus.Stop)
	envreg := sysenv.NewRegistry(bus, zap.NewNop())
	ctx = envapi.WithRegistry(ctx, envreg)
	dtt := &jsonTranscoder{}
	resources := newTestResourceRegistry()
	storeID := registry.NewID("app", "tokens")
	mem := memorystore.NewStore(storeID, &memapi.Config{MaxSize: 100, CleanupInterval: time.Second}, zap.NewNop())
	started, err := mem.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mem.Stop(ctx)) })
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("store does not start")
	}
	resources.Register(storeID, mem)
	manager := tokenimpl.NewManager(bus, dtt, resources, newTestSecurityRegistry(), zap.NewNop())
	osm := envos.NewManager(bus, dtt, zap.NewNop())
	variables := envsvc.NewVariableManager(bus, dtt, zap.NewNop())

	data := map[string]any{"store": storeID.String(), "token_length": 32}
	for key, value := range tokenData {
		data[key] = value
	}
	entry := registry.Entry{ID: registry.NewID("app", "auth"), Kind: "security.token_store", Data: payload.New(data)}
	entries := registry.State{
		entry,
		{ID: registry.NewID("settings", "signing"), Kind: "env.variable", Data: payload.New(map[string]any{"storage": "settings:os", "variable": "LATE_SIGNING_KEY"})},
		{ID: registry.NewID("settings", "os"), Kind: "env.storage.os", Data: payload.New(map[string]any{})},
	}
	resolver := topology.NewResolver()
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.*_env", AllowWildcard: true}))
	sorted, err := topology.SortEntriesByDependency(entries, resolver)
	require.NoError(t, err)
	for _, e := range sorted {
		switch e.Kind {
		case "env.storage.os":
			require.NoError(t, osm.Add(ctx, e))
		case "env.variable":
			require.NoError(t, variables.Add(ctx, e))
		case "security.token_store":
			require.NoError(t, manager.Add(ctx, e))
		}
	}
	return &lateKeyHarness{t: t, manager: manager, entry: entry, ctx: ctx}
}

func (h *lateKeyHarness) acquire() (*tokenimpl.TokenStore, error) {
	res, err := h.manager.Acquire(h.ctx, h.entry.ID, resource.ModeNormal)
	if err != nil {
		return nil, err
	}
	h.t.Cleanup(res.Release)
	value, err := res.Get()
	require.NoError(h.t, err)
	ts, ok := value.(*tokenimpl.TokenStore)
	require.True(h.t, ok)
	return ts, nil
}

func (h *lateKeyHarness) issue(ts *tokenimpl.TokenStore) security.Token {
	h.t.Helper()
	token, err := ts.Create(h.ctx, security.Actor{ID: "member"}, securitysys.NewScope(nil), security.TokenDetails{})
	require.NoError(h.t, err)
	return token
}

func TestTokenStoreSignsWithEnvKeyThatAppearsAfterRegistration(t *testing.T) {
	h := newLateKeyHarness(t, map[string]any{"token_key": "", "token_key_env": "LATE_SIGNING_KEY"})

	// The key is not generated yet: no store is built, so no unsigned token is issued.
	_, err := h.acquire()
	require.Error(t, err)
	require.True(t, errors.Is(err, tokenimpl.ErrEnvValueUnavailable), "got %v", err)
	var typed apierror.Error
	require.True(t, errors.As(err, &typed))
	require.Equal(t, apierror.Unavailable, typed.Kind())
	require.Equal(t, apierror.True, typed.Retryable())

	// The key appears after registration, as a bootloader writing it would.
	t.Setenv("LATE_SIGNING_KEY", "late-generated-signing-key")
	store, err := h.acquire()
	require.NoError(t, err)
	token := h.issue(store)
	require.Equal(t, 2, len(strings.Split(string(token), ".")), "a token issued once the key exists is signed")
	_, _, err = store.Validate(h.ctx, token)
	require.NoError(t, err)

	// A reload of the entry keeps validating it.
	require.NoError(t, h.manager.Update(h.ctx, h.entry))
	reloaded, err := h.acquire()
	require.NoError(t, err)
	actor, _, err := reloaded.Validate(h.ctx, token)
	require.NoError(t, err)
	require.Equal(t, "member", actor.ID)
}

func TestTokenStoreSignsWithPlaceholderKeyThatAppearsAfterRegistration(t *testing.T) {
	h := newLateKeyHarness(t, map[string]any{"token_key": "${env:LATE_SIGNING_KEY}"})

	// The key is not generated yet: no store is built, so no unsigned token is issued.
	_, err := h.acquire()
	require.Error(t, err)
	require.True(t, errors.Is(err, tokenimpl.ErrEnvValueUnavailable), "got %v", err)
	var typed apierror.Error
	require.True(t, errors.As(err, &typed))
	require.Equal(t, apierror.Unavailable, typed.Kind())
	require.Equal(t, apierror.True, typed.Retryable())

	// The key appears after registration, as a bootloader writing it would.
	t.Setenv("LATE_SIGNING_KEY", "late-generated-signing-key")
	store, err := h.acquire()
	require.NoError(t, err)
	token := h.issue(store)
	require.Equal(t, 2, len(strings.Split(string(token), ".")), "a token issued once the key exists is signed")
	_, _, err = store.Validate(h.ctx, token)
	require.NoError(t, err)

	// A reload of the entry keeps validating it.
	require.NoError(t, h.manager.Update(h.ctx, h.entry))
	reloaded, err := h.acquire()
	require.NoError(t, err)
	actor, _, err := reloaded.Validate(h.ctx, token)
	require.NoError(t, err)
	require.Equal(t, "member", actor.ID)
}

func TestTokenStoreKeepsUnsignedModeForInlineEmptyKey(t *testing.T) {
	h := newLateKeyHarness(t, map[string]any{"token_key": ""})

	store, err := h.acquire()
	require.NoError(t, err)
	token := h.issue(store)
	require.Equal(t, 1, len(strings.Split(string(token), ".")), "an inline empty key keeps issuing unsigned tokens")
	_, _, err = store.Validate(h.ctx, token)
	require.NoError(t, err)
}

// keyEnvManager is a manager with a memory backing store; the entry takes its signing key from LATE_SIGNING_KEY.
func keyEnvManager(t *testing.T) (*tokenimpl.Manager, registry.Entry) {
	t.Helper()
	ctx := ctxapi.NewRootContext()
	bus := eventbus.NewBus()
	t.Cleanup(bus.Stop)
	storeID := registry.NewID("app", "tokens")
	mem := memorystore.NewStore(storeID, &memapi.Config{MaxSize: 100, CleanupInterval: time.Second}, zap.NewNop())
	started, err := mem.Start(ctx)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mem.Stop(ctx)) })
	<-started
	resources := newTestResourceRegistry()
	resources.Register(storeID, mem)
	manager := tokenimpl.NewManager(bus, &jsonTranscoder{}, resources, newTestSecurityRegistry(), zap.NewNop())
	entry := registry.Entry{ID: registry.NewID("app", "auth"), Kind: "security.token_store", Data: payload.New(map[string]any{
		"store": storeID.String(), "token_length": 32, "token_key": "${env:LATE_SIGNING_KEY}",
	})}
	return manager, entry
}

// laterFailingEnv answers every lookup from its variables until fail is switched on, then fails them with err.
type laterFailingEnv struct {
	envRegistryMock
	err  error
	fail bool
}

func (e *laterFailingEnv) Get(ctx context.Context, name string) (string, error) {
	if e.fail {
		return "", e.err
	}
	return e.envRegistryMock.Get(ctx, name)
}

// Only a variable with no value is "not available yet"; a failing read is reported as the failure it is.
func TestTokenStoreReportsAFailingKeyReadAsItself(t *testing.T) {
	manager, entry := keyEnvManager(t)
	failure := errors.New("env storage unreachable")
	env := &laterFailingEnv{envRegistryMock: envRegistryMock{vars: map[string]string{"LATE_SIGNING_KEY": "k"}}, err: failure}
	ctx := envapi.WithRegistry(ctxapi.NewRootContext(), env)
	require.NoError(t, manager.Add(ctx, entry))
	env.fail = true

	_, err := manager.Acquire(ctx, entry.ID, resource.ModeNormal)
	require.Error(t, err)
	require.True(t, errors.Is(err, failure), "the storage error is kept: %v", err)
	require.Contains(t, err.Error(), "LATE_SIGNING_KEY", "the variable is named")
	require.False(t, errors.Is(err, tokenimpl.ErrEnvValueUnavailable), "a failing read is not a missing value")
}

// A malformed entry is rejected when it is added, before any environment value is needed.
func TestTokenStoreRejectsInvalidEntryAtAdd(t *testing.T) {
	manager, entry := keyEnvManager(t)
	entry.Data = payload.New(map[string]any{"token_length": 32, "token_key": "${env:LATE_SIGNING_KEY}"})

	require.Error(t, manager.Add(ctxapi.NewRootContext(), entry))
}
