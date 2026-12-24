// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/lib/pq"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/boot"
	"github.com/wippyai/runtime/api/payload"
	regapi "github.com/wippyai/runtime/api/registry"
	bootpkg "github.com/wippyai/runtime/boot"
	"github.com/wippyai/runtime/internal/version"
	"go.uber.org/zap"
)

type testRouteListener struct {
	routes map[string]bool
	mu     sync.Mutex
}

func (l *testRouteListener) Add(_ context.Context, entry regapi.Entry) error {
	l.mu.Lock()
	l.routes[entry.ID.String()] = true
	l.mu.Unlock()
	return nil
}

func (l *testRouteListener) Update(_ context.Context, entry regapi.Entry) error {
	l.mu.Lock()
	l.routes[entry.ID.String()] = true
	l.mu.Unlock()
	return nil
}

func (l *testRouteListener) Delete(_ context.Context, entry regapi.Entry) error {
	l.mu.Lock()
	delete(l.routes, entry.ID.String())
	l.mu.Unlock()
	return nil
}

func (l *testRouteListener) has(id regapi.ID) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.routes[id.String()]
}

// TestRegistryComponent_PostgresCrossNodeLiveSync proves end-to-end against a
// shared PostgreSQL wippy_registry schema that:
//  1. Committing a new route/entry on Node 1 automatically notifies Node 2,
//     replays the version, dispatches EntryCreate on Node 2's local event bus
//     (reloading HTTP routers / listeners), and updates Node 2's snapshot.
//  2. Sequential commits alternating across Node 1 and Node 2 advance cleanly
//     without version ID collisions or stale-head conflicts.
func TestRegistryComponent_PostgresCrossNodeLiveSync(t *testing.T) {
	dsn := os.Getenv("WIPPY_POSTGRES_HISTORY_TEST_DSN")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("WIPPY_POSTGRES_HISTORY_TEST_DSN is not set")
	}

	schemaName := fmt.Sprintf("wippy_registry_nodes_%d", os.Getpid())
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schemaName))
	require.NoError(t, err)
	defer func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schemaName))
	}()

	type peerNode struct {
		ctx      context.Context
		reg      regapi.Registry
		listener *testRouteListener
	}

	bootPeer := func() *peerNode {
		t.Helper()
		cfg := boot.NewConfig(boot.WithSection(RegistryName, map[string]any{
			RegistryEnableHistory: true,
			RegistryHistoryType:   "postgres",
			RegistryHistoryDSN:    dsn,
			RegistryHistorySchema: schemaName,
		}))
		ctx, err := bootpkg.NewBootstrapContext(zap.NewNop(), cfg)
		require.NoError(t, err)

		listener := &testRouteListener{routes: make(map[string]bool)}
		handlers := bootpkg.GetHandlerRegistry(ctx)
		require.NotNil(t, handlers)
		handlers.RegisterListener("http.endpoint", listener)

		loader, err := bootpkg.NewLoader(Artifacts(), Registry(), EventRouter())
		require.NoError(t, err)
		ctx, err = loader.Load(ctx)
		require.NoError(t, err)
		require.NoError(t, loader.Start(ctx))
		t.Cleanup(func() { _ = loader.Shutdown(context.Background()) })

		reg := regapi.GetRegistry(ctx)
		require.NotNil(t, reg)
		require.NoError(t, reg.LoadState(ctx, nil, version.New(regapi.RootVersion)))

		return &peerNode{ctx: ctx, reg: reg, listener: listener}
	}

	node1 := bootPeer()
	node2 := bootPeer()

	// Give PG LISTEN watchers a brief moment to attach.
	time.Sleep(150 * time.Millisecond)

	waitRoute := func(p *peerNode, id regapi.ID, want bool) {
		t.Helper()
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			has := p.listener.has(id)
			_, err := p.reg.GetEntry(id)
			if want && has && err == nil {
				return
			}
			if !want && !has && err != nil {
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
		t.Fatalf("peer route %s did not reach expected state want=%v", id.String(), want)
	}

	// Commit 1 on Node 1: mount workflows endpoint.
	wfRoute := regapi.Entry{
		ID:   regapi.NewID("kickside.workflows", "run_endpoint"),
		Kind: "http.endpoint",
		Data: payload.New(map[string]any{"path": "/api/v1/workflows/run"}),
	}
	v1, err := node1.reg.Apply(node1.ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: wfRoute}})
	require.NoError(t, err)
	require.Equal(t, uint(1), v1.ID())

	// Node 2 automatically observes v1 and mounts the route via its event bus.
	waitRoute(node2, wfRoute.ID, true)
	cur2, err := node2.reg.Current()
	require.NoError(t, err)
	require.Equal(t, uint(1), cur2.ID())

	// Commit 2 on Node 2: mount webhooks endpoint sequentially with zero collision.
	whRoute := regapi.Entry{
		ID:   regapi.NewID("kickside.webhooks", "ingress_endpoint"),
		Kind: "http.endpoint",
		Data: payload.New(map[string]any{"path": "/api/public/hooks/1"}),
	}
	v2, err := node2.reg.Apply(node2.ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: whRoute}})
	require.NoError(t, err)
	require.Equal(t, uint(2), v2.ID())

	// Node 1 automatically observes v2 and serves both routes.
	waitRoute(node1, whRoute.ID, true)
	waitRoute(node1, wfRoute.ID, true)

	// Commit 3 on Node 1: mount kb10 endpoint sequentially with zero collision.
	kbRoute := regapi.Entry{
		ID:   regapi.NewID("kickside.kb10", "query_endpoint"),
		Kind: "http.endpoint",
		Data: payload.New(map[string]any{"path": "/api/v1/kb10/query"}),
	}
	v3, err := node1.reg.Apply(node1.ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: kbRoute}})
	require.NoError(t, err)
	require.Equal(t, uint(3), v3.ID())
	waitRoute(node2, kbRoute.ID, true)
}

// TestRegistryComponent_PostgresThreeNodeConcurrentColdBoot simulates a 3-replica
// Kubernetes cold boot where all 3 nodes simultaneously open a fresh PostgreSQL
// wippy_registry schema at v0, race LoadState while the fastest replica commits
// v1, and all 3 converge cleanly without "history head changed" crashes.
func TestRegistryComponent_PostgresThreeNodeConcurrentColdBoot(t *testing.T) {
	dsn := os.Getenv("WIPPY_POSTGRES_HISTORY_TEST_DSN")
	if strings.TrimSpace(dsn) == "" {
		t.Skip("WIPPY_POSTGRES_HISTORY_TEST_DSN is not set")
	}

	schemaName := fmt.Sprintf("wippy_registry_3node_boot_%d", os.Getpid())
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schemaName))
	require.NoError(t, err)
	defer func() {
		_, _ = db.ExecContext(context.Background(), fmt.Sprintf("DROP SCHEMA IF EXISTS %q CASCADE", schemaName))
	}()

	type replica struct {
		ctx      context.Context
		reg      regapi.Registry
		listener *testRouteListener
	}

	const replicaCount = 3
	replicas := make([]*replica, replicaCount)
	errs := make([]error, replicaCount)
	startGate := make(chan struct{})
	var commitOnce sync.Once
	bootRoute := regapi.Entry{
		ID:   regapi.NewID("kickside.uploads", "cold_boot_endpoint"),
		Kind: "http.endpoint",
		Data: payload.New(map[string]any{"path": "/api/v1/uploads/cold-boot"}),
	}

	var wg sync.WaitGroup
	for i := range replicaCount {
		idx := i
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-startGate

			cfg := boot.NewConfig(boot.WithSection(RegistryName, map[string]any{
				RegistryEnableHistory: true,
				RegistryHistoryType:   "postgres",
				RegistryHistoryDSN:    dsn,
				RegistryHistorySchema: schemaName,
			}))
			ctx, berr := bootpkg.NewBootstrapContext(zap.NewNop(), cfg)
			if berr != nil {
				errs[idx] = berr
				return
			}

			listener := &testRouteListener{routes: make(map[string]bool)}
			handlers := bootpkg.GetHandlerRegistry(ctx)
			handlers.RegisterListener("http.endpoint", listener)

			loader, lerr := bootpkg.NewLoader(Artifacts(), Registry(), EventRouter())
			if lerr != nil {
				errs[idx] = lerr
				return
			}
			ctx, lerr = loader.Load(ctx)
			if lerr != nil {
				errs[idx] = lerr
				return
			}
			if serr := loader.Start(ctx); serr != nil {
				errs[idx] = serr
				return
			}
			t.Cleanup(func() { _ = loader.Shutdown(context.Background()) })

			reg := regapi.GetRegistry(ctx)
			head, herr := reg.History().Head()
			if herr != nil {
				errs[idx] = herr
				return
			}
			// Introduce slight stagger on later replicas so one replica commits
			// v1 while another is inside LoadState(v0).
			if idx > 0 {
				time.Sleep(time.Duration(idx*40) * time.Millisecond)
			}
			if lerr := reg.LoadState(ctx, nil, head); lerr != nil {
				errs[idx] = lerr
				return
			}
			replicas[idx] = &replica{ctx: ctx, reg: reg, listener: listener}

			// First replica to finish LoadState immediately commits v1 while
			// peer replicas are still finishing LoadState(v0).
			commitOnce.Do(func() {
				if _, aerr := reg.Apply(ctx, regapi.ChangeSet{{Kind: regapi.EntryCreate, Entry: bootRoute}}); aerr != nil {
					errs[idx] = aerr
				}
			})
		}()
	}

	close(startGate)
	wg.Wait()

	for i, e := range errs {
		require.NoErrorf(t, e, "replica %d failed concurrent cold boot", i)
		require.NotNil(t, replicas[i])
	}

	// All 3 replicas converge cleanly to v1 with bootRoute mounted.
	deadline := time.Now().Add(5 * time.Second)
	for i, r := range replicas {
		for time.Now().Before(deadline) {
			if r.listener.has(bootRoute.ID) {
				if _, gerr := r.reg.GetEntry(bootRoute.ID); gerr == nil {
					break
				}
			}
			time.Sleep(25 * time.Millisecond)
		}
		require.Truef(t, r.listener.has(bootRoute.ID), "replica %d missing bootRoute listener", i)
		_, gerr := r.reg.GetEntry(bootRoute.ID)
		require.NoErrorf(t, gerr, "replica %d missing bootRoute entry", i)
	}
}
