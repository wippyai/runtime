// SPDX-License-Identifier: MPL-2.0

package tokenstore_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	envapi "github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/event"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/api/resource"
	"github.com/wippyai/runtime/api/security"
	envsvc "github.com/wippyai/runtime/api/service/env"
	memapi "github.com/wippyai/runtime/api/service/store/memory"
	envsvcimpl "github.com/wippyai/runtime/service/env"
	envmem "github.com/wippyai/runtime/service/env/memory"
	tokenimpl "github.com/wippyai/runtime/service/security/tokenstore"
	memorystore "github.com/wippyai/runtime/service/store/memory"
	sysenv "github.com/wippyai/runtime/system/env"
	"github.com/wippyai/runtime/system/eventbus"
	sysreg "github.com/wippyai/runtime/system/registry"
	regevents "github.com/wippyai/runtime/system/registry/events"
	historymem "github.com/wippyai/runtime/system/registry/history/memory"
	"github.com/wippyai/runtime/system/registry/runner"
	"github.com/wippyai/runtime/system/registry/topology"
	securitysys "github.com/wippyai/runtime/system/security"
	"go.uber.org/zap"
)

func TestTokenStore_RefreshesSynchronouslyWhenEmptyKeyVariableIsSetLater(t *testing.T) {
	ctx, cancel := context.WithCancel(ctxapi.NewRootContext())
	t.Cleanup(cancel)

	bus := eventbus.NewBus()
	t.Cleanup(bus.Stop)
	ctx = event.WithBus(ctx, bus)

	awaitSvc := eventbus.NewAwaitService(bus)
	require.NoError(t, awaitSvc.Start(ctx))
	t.Cleanup(func() { _ = awaitSvc.Stop() })
	ctx = event.WithAwaitService(ctx, awaitSvc)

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
	memEnvMgr := envmem.NewManager(bus, dtt, zap.NewNop())
	varMgr := envsvcimpl.NewVariableManager(bus, dtt, zap.NewNop())

	resolver := topology.NewResolver()
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.storage"}))
	require.NoError(t, resolver.RegisterPattern(registry.DependencyPattern{Path: "data.*_env", AllowWildcard: true}))
	builder := topology.NewStateBuilder(zap.NewNop(), resolver)
	busRunner := runner.NewBusRunner(bus, zap.NewNop(), builder)
	reg := sysreg.NewRegistry(historymem.New(), busRunner, builder, resolver, zap.NewNop())

	envReg := sysenv.NewRegistry(bus, zap.NewNop(), sysenv.WithEntrySettler(reg))
	reg.SetStaleEntrySource(envReg)
	ctx = envapi.WithRegistry(ctx, envReg)
	require.NoError(t, envReg.Start(ctx))
	t.Cleanup(func() { require.NoError(t, envReg.Stop()) })

	router, err := eventbus.StartRouter(ctx, bus, eventbus.WithHandlers(
		regevents.NewRegistryHandler(envsvc.StorageMemory, memEnvMgr),
		regevents.NewRegistryHandler(envsvc.Variable, varMgr),
		regevents.NewRegistryHandler("security.token_store", manager),
	))
	require.NoError(t, err)
	t.Cleanup(func() { _ = router.Stop() })

	storageID := registry.NewID("settings", "memory")
	tokenEntry := registry.Entry{
		ID:   registry.NewID("app", "auth"),
		Kind: "security.token_store",
		Data: payload.New(map[string]any{
			"store":         storeID.String(),
			"token_key_env": "TOKEN_KEY",
			"token_length":  32,
		}),
	}

	// Apply storage, empty variable, and token_store through the real registry.
	_, err = reg.Apply(ctx, registry.ChangeSet{
		{
			Kind:  registry.EntryCreate,
			Entry: registry.Entry{ID: storageID, Kind: envsvc.StorageMemory, Data: payload.New(map[string]any{})},
		},
		{
			Kind: registry.EntryCreate,
			Entry: registry.Entry{
				ID:   registry.NewID("settings", "token_key"),
				Kind: envsvc.Variable,
				Data: payload.New(map[string]any{
					"variable": "TOKEN_KEY",
					"storage":  storageID.String(),
				}),
			},
		},
		{
			Kind:  registry.EntryCreate,
			Entry: tokenEntry,
		},
	})
	require.NoError(t, err)

	acquire := func() *tokenimpl.TokenStore {
		res, err := manager.Acquire(ctx, tokenEntry.ID, resource.ModeNormal)
		require.NoError(t, err)
		t.Cleanup(res.Release)
		val, err := res.Get()
		require.NoError(t, err)
		ts, ok := val.(*tokenimpl.TokenStore)
		require.True(t, ok)
		return ts
	}

	actor := security.Actor{ID: "member"}
	scope := securitysys.NewScope(nil)

	initialStore := acquire()
	unsignedToken, err := initialStore.Create(ctx, actor, scope, security.TokenDetails{})
	require.NoError(t, err)
	require.Equal(t, 1, len(strings.Split(string(unsignedToken), ".")), "token before key is set must be unsigned")

	// Bootloader generates the key later and calls env.Set; read-your-writes
	// guarantees the token_store is already refreshed when Set returns.
	require.NoError(t, envReg.Set(ctx, "TOKEN_KEY", "generated-signing-key"))

	refreshedStore := acquire()
	signedToken, err := refreshedStore.Create(ctx, actor, scope, security.TokenDetails{})
	require.NoError(t, err)
	require.Equal(t, 2, len(strings.Split(string(signedToken), ".")), "token immediately after env.Set must be signed")

	validated, _, err := refreshedStore.Validate(ctx, signedToken)
	require.NoError(t, err)
	require.Equal(t, actor.ID, validated.ID)
}
