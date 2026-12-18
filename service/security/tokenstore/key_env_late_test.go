// SPDX-License-Identifier: MPL-2.0

package tokenstore_test

import (
	"context"
	"errors"
	"os"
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
	tokenstoreapi "github.com/wippyai/runtime/api/service/security/tokenstore"
	memapi "github.com/wippyai/runtime/api/service/store/memory"
	envsvc "github.com/wippyai/runtime/service/env"
	envos "github.com/wippyai/runtime/service/env/os"
	tokenimpl "github.com/wippyai/runtime/service/security/tokenstore"
	memorystore "github.com/wippyai/runtime/service/store/memory"
	entryutil "github.com/wippyai/runtime/system/entry"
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
	h, err := tryLateKeyHarness(t, tokenData)
	require.NoError(t, err)
	return h
}

// tryLateKeyHarness registers the entry and returns the error its Add reports.
func tryLateKeyHarness(t *testing.T, tokenData map[string]any) (*lateKeyHarness, error) {
	t.Helper()
	t.Setenv("LATE_SIGNING_KEY", "")
	if os.Getenv("LATE_VALUE") == "" {
		t.Setenv("LATE_VALUE", "")
	}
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
		{ID: registry.NewID("settings", "length"), Kind: "env.variable", Data: payload.New(map[string]any{"storage": "settings:os", "variable": "LATE_VALUE"})},
		{ID: registry.NewID("settings", "os"), Kind: "env.storage.os", Data: payload.New(map[string]any{})},
	}
	resolver := topology.NewResolver()
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.*_env", AllowWildcard: true}))
	sorted, err := topology.SortEntriesByDependency(entries, resolver)
	require.NoError(t, err)
	h := &lateKeyHarness{t: t, manager: manager, entry: entry, ctx: ctx}
	for _, e := range sorted {
		switch e.Kind {
		case "env.storage.os":
			require.NoError(t, osm.Add(ctx, e))
		case "env.variable":
			require.NoError(t, variables.Add(ctx, e))
		case "security.token_store":
			if err := manager.Add(ctx, e); err != nil {
				return h, err
			}
		}
	}
	return h, nil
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

func tokenLength(t *testing.T, h *lateKeyHarness) int {
	t.Helper()
	store, err := h.acquire()
	require.NoError(t, err)
	return len(h.issue(store))
}

func TestTokenStoreLengthFromPlaceholderLoadsAndBuilds(t *testing.T) {
	t.Setenv("LATE_VALUE", "16")
	want := tokenLength(t, newLateKeyHarness(t, map[string]any{"token_length": 16}))

	h, err := tryLateKeyHarness(t, map[string]any{"token_length": "${env:LATE_VALUE|32}"})
	require.NoError(t, err)
	require.Equal(t, want, tokenLength(t, h))
}

func TestTokenStoreLengthPlaceholderDefaultApplies(t *testing.T) {
	want := tokenLength(t, newLateKeyHarness(t, map[string]any{"token_length": 16}))

	h, err := tryLateKeyHarness(t, map[string]any{"token_length": "${env:LATE_VALUE|16}"})
	require.NoError(t, err)
	require.Equal(t, want, tokenLength(t, h), "the inline default applies while the variable has no value")
}

func requireUnavailable(t *testing.T, err error, path string) {
	t.Helper()
	require.Error(t, err)
	require.True(t, errors.Is(err, tokenimpl.ErrEnvValueUnavailable), "got %v", err)
	var typed apierror.Error
	require.True(t, errors.As(err, &typed))
	require.Equal(t, apierror.True, typed.Retryable())
	require.Equal(t, []string{path}, typed.Details().GetSlice("paths"))
}

func TestTokenStoreValuelessNumberLoadsAndWaits(t *testing.T) {
	h, err := tryLateKeyHarness(t, map[string]any{"token_length": "${env:LATE_VALUE}"})
	require.NoError(t, err, "a declared variable without a value does not fail the load")

	_, err = h.acquire()
	requireUnavailable(t, err, "token_length")
}

func TestTokenStoreValuelessReferenceLoadsAndWaits(t *testing.T) {
	h, err := tryLateKeyHarness(t, map[string]any{"store": "${env:LATE_VALUE}"})
	require.NoError(t, err, "a declared variable without a value does not fail the load")

	_, err = h.acquire()
	requireUnavailable(t, err, "store")

	t.Setenv("LATE_VALUE", "app:tokens")
	h.issue(mustAcquire(t, h))
}

func mustAcquire(t *testing.T, h *lateKeyHarness) *tokenimpl.TokenStore {
	t.Helper()
	store, err := h.acquire()
	require.NoError(t, err)
	return store
}

// Add accepts and rejects the same entries as the strict decode that validated them before the store was
// built lazily, except an entry whose environment reference names a declared variable that has no value yet.
func TestTokenStoreLoadAcceptanceMatchesStrictDecode(t *testing.T) {
	cases := []struct {
		name     string
		data     map[string]any
		intended bool
	}{
		{name: "valid literal", data: map[string]any{"token_key": "k"}},
		{name: "unknown variable", data: map[string]any{"token_key": "${env:NO_SUCH_VARIABLE}"}},
		{name: "unknown variable in interpolation", data: map[string]any{"token_key": "a-${env:NO_SUCH_VARIABLE}"}},
		{name: "valueless variable", data: map[string]any{"token_key": "${env:LATE_VALUE}"}, intended: true},
		{name: "valueless variable in interpolation", data: map[string]any{"token_key": "a-${env:LATE_VALUE}"}, intended: true},
		{name: "valueless variable with default", data: map[string]any{"token_key": "${env:LATE_VALUE|fallback}"}},
		{name: "valueless variable with typed default", data: map[string]any{"token_length": "${env:LATE_VALUE|16}"}},
		{name: "valueless directive", data: map[string]any{"token_key_env": "LATE_VALUE"}},
		{name: "unknown directive", data: map[string]any{"token_key_env": "NO_SUCH_VARIABLE"}},
		{name: "wrong inline type", data: map[string]any{"token_length": "abc"}},
		{name: "negative length", data: map[string]any{"token_length": -1}},
		{name: "store of the wrong type", data: map[string]any{"store": 5}},
		{name: "missing store", data: map[string]any{"store": ""}},
		{name: "bad expiration", data: map[string]any{"default_expiration": "tomorrow"}},
		{name: "valueless store reference", data: map[string]any{"store": "${env:LATE_VALUE}"}, intended: true},
		{name: "valueless length", data: map[string]any{"token_length": "${env:LATE_VALUE}"}, intended: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, addErr := tryLateKeyHarness(t, tc.data)
			_, strictErr := entryutil.DecodeEntryConfig[tokenstoreapi.Config](h.ctx, &jsonTranscoder{}, h.entry)
			if tc.intended {
				require.Error(t, strictErr)
				require.NoError(t, addErr)
				return
			}
			require.Equal(t, strictErr == nil, addErr == nil, "strict: %v, add: %v", strictErr, addErr)
		})
	}
}

func TestTokenStoreRejectsStructurallyWrongEntryAtAdd(t *testing.T) {
	cases := map[string]map[string]any{
		"wrong inline type":       {"token_length": "abc"},
		"negative length":         {"token_length": -1},
		"store of the wrong type": {"store": 5},
		"missing store":           {"store": ""},
		"bad expiration":          {"default_expiration": "tomorrow"},
	}
	for name, data := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := tryLateKeyHarness(t, data)
			require.Error(t, err)
		})
	}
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
