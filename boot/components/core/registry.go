// SPDX-License-Identifier: MPL-2.0

package core

import (
	"context"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"go.uber.org/zap"

	"github.com/wippyai/runtime/api/boot"
	"github.com/wippyai/runtime/api/event"
	logapi "github.com/wippyai/runtime/api/logs"
	regapi "github.com/wippyai/runtime/api/registry"
	bootpkg "github.com/wippyai/runtime/boot"
	"github.com/wippyai/runtime/boot/deps/artifact"
	hubdeps "github.com/wippyai/runtime/boot/deps/hub"
	"github.com/wippyai/runtime/boot/deps/lock"
	"github.com/wippyai/runtime/system/registry"
	regexp "github.com/wippyai/runtime/system/registry/expansion"
	historymem "github.com/wippyai/runtime/system/registry/history/memory"
	historynil "github.com/wippyai/runtime/system/registry/history/nil"
	"github.com/wippyai/runtime/system/registry/history/postgres"
	"github.com/wippyai/runtime/system/registry/history/sqlite"
	"github.com/wippyai/runtime/system/registry/runner"
	regtop "github.com/wippyai/runtime/system/registry/topology"
)

func Registry() boot.Component {
	return RegistryWithClient(nil)
}

// RegistryWithClient uses an explicitly selected Hub client for dependency
// operations. A nil client retains the default registry and live credentials.
func RegistryWithClient(client hubdeps.HubClient) boot.Component {
	var histCloser io.Closer
	var hist regapi.History
	var reg *registry.Reg
	var depHandler *hubdeps.DependencyHandler
	var logger *zap.Logger
	var watchCancel context.CancelFunc
	var watchWG sync.WaitGroup

	return boot.New(boot.P{
		Name:      RegistryName,
		DependsOn: []boot.Name{ArtifactName},
		Load: func(ctx context.Context) (context.Context, error) {
			logger = logapi.GetLogger(ctx).Named("registry")
			bus := event.GetBus(ctx)

			// Create dependency resolver with default patterns
			resolver := regtop.NewResolver()

			// Register all default patterns
			defaultPatterns := getDefaultDependencyPatterns()
			for _, pattern := range defaultPatterns {
				if err := resolver.RegisterPattern(pattern); err != nil {
					logger.Warn("failed to register default pattern",
						zap.String("path", pattern.Path),
						zap.Error(err))
				}
			}

			cfg := boot.GetConfig(ctx)
			var err error
			var closer io.Closer
			hist, closer, err = OpenRegistryHistory(cfg, logger.Named("history"))
			if err != nil {
				return nil, err
			}
			histCloser = closer

			// Create state builder
			stateBuilder := regtop.NewStateBuilder(logger, resolver)

			internalKinds := defaultDispatchInternalKinds()
			// Unset means no fixed cap: an operation waits as long as its
			// context allows, because a listener that compiles or analyzes an
			// entry has no meaningful fixed budget. A configured value caps it.
			eventWaitTimeout := time.Duration(0)
			if cfg != nil {
				registryCfg := cfg.Sub(RegistryName)
				if kinds, ok := readKindSlice(registryCfg, RegistryDispatchInternalKinds); ok {
					internalKinds = kinds
				}
				eventWaitTimeout = registryCfg.GetDuration(RegistryEventWaitTimeout, eventWaitTimeout)
			}

			registryOpts := []registry.Option{}

			depHandler, err = NewDependencyHandler(ctx, cfg, logger.Named("dependency"), resolver, client)
			if err != nil {
				logger.Warn("dependency handler disabled", zap.Error(err))
			} else if depHandler != nil {
				// Materialize exact recorded artifacts before baseline reconciliation.
				// Verified local artifacts require no Hub access.
				restoreCtx := regapi.WithDependencyAccess(ctx, regapi.DependencyAccessOnline)
				if err := depHandler.PrepareRestore(restoreCtx, hist); err != nil {
					depHandler.Close()
					// Startup stops here, so the shutdown hook that owns the history
					// never runs; release it now or the store stays open.
					if histCloser != nil {
						err = errors.Join(err, histCloser.Close())
					}
					return nil, NewDependencyRestoreError(err)
				}
				registryOpts = append(registryOpts,
					registry.WithKindDirective(regapi.NamespaceDependency, regexp.NewDependencyDirective(depHandler.Expand).WithResolutionTransition(depHandler.ReconcileResolution).WithChangesExpansion(depHandler.ExpandChanges)),
				)
			}

			// Create registry with resolver
			reg = registry.NewRegistry(
				hist,
				runner.NewBusRunner(bus, logger.Named("runner"), stateBuilder,
					runner.WithDispatchPolicy(runner.NewKindDispatchPolicy(internalKinds)),
					runner.WithEventWaitTimeout(eventWaitTimeout),
					runner.WithTransactionParticipants(func() []string {
						handlerRegistry := bootpkg.GetHandlerRegistry(ctx)
						if handlerRegistry == nil {
							return nil
						}
						return handlerRegistry.TransactionParticipants()
					}),
					runner.WithKindHandlerCheck(func(kind regapi.Kind) bool {
						handlerRegistry := bootpkg.GetHandlerRegistry(ctx)
						if handlerRegistry == nil {
							return true
						}
						return handlerRegistry.HandlesKind(kind)
					}),
				),
				stateBuilder,
				resolver,
				logger.Named("registry"),
				registryOpts...,
			)

			ctx = regapi.WithResolver(ctx, resolver)
			ctx = regapi.WithRegistry(ctx, reg)

			return ctx, nil
		},
		Start: func(ctx context.Context) error {
			watcher, ok := hist.(regapi.HeadWatcher)
			if !ok || reg == nil {
				return nil
			}
			watchCtx, cancel := context.WithCancel(ctx)
			watchCancel = cancel
			syncCtx := regapi.WithDependencyAccess(watchCtx, regapi.DependencyAccessOnline)
			syncTrigger := make(chan struct{}, 1)
			signalSync := func() {
				select {
				case syncTrigger <- struct{}{}:
				default:
				}
			}

			watchWG.Add(2)
			go func() {
				defer watchWG.Done()
				if err := watcher.WatchHead(watchCtx, func(_ regapi.Version) {
					signalSync()
				}); err != nil && watchCtx.Err() == nil {
					logger.Warn("registry head watcher stopped with error", zap.Error(err))
				}
			}()
			go func() {
				defer watchWG.Done()
				if !reg.WaitLoaded(watchCtx) {
					return
				}
				syncOnce := func() bool {
					if err := reg.SyncHead(syncCtx); err != nil {
						if watchCtx.Err() == nil {
							logger.Warn("failed to synchronize registry to shared head", zap.Error(err))
						}
						return false
					}
					return true
				}
				syncLoop := func() {
					backoff := 250 * time.Millisecond
					for !syncOnce() {
						timer := time.NewTimer(backoff)
						select {
						case <-watchCtx.Done():
							timer.Stop()
							return
						case <-timer.C:
						}
						if backoff < 5*time.Second {
							backoff *= 2
						}
					}
				}
				// Initial catch-up for any commits that landed during boot LoadState.
				syncLoop()
				for {
					select {
					case <-watchCtx.Done():
						return
					case <-syncTrigger:
						syncLoop()
					}
				}
			}()
			return nil
		},
		Stop: func(_ context.Context) error {
			if watchCancel != nil {
				watchCancel()
			}
			watchWG.Wait()
			depHandler.Close()
			if histCloser != nil {
				return histCloser.Close()
			}
			return nil
		},
	})
}

// OpenRegistryHistory opens the configured history store. The caller owns the returned closer.
func OpenRegistryHistory(cfg boot.Config, logger *zap.Logger) (regapi.History, io.Closer, error) {
	var histCloser io.Closer
	var hist regapi.History
	if cfg != nil {
		registryCfg := cfg.Sub(RegistryName)
		enableHistory := registryCfg.GetBool(RegistryEnableHistory, true)

		if !enableHistory {
			hist = historynil.New()
		} else {
			historyType := registryCfg.GetString(RegistryHistoryType, "memory")

			switch historyType {
			case "sqlite":
				historyPath := registryCfg.GetString(RegistryHistoryPath, ".wippy/registry.db")
				absPath, err := filepath.Abs(historyPath)
				if err != nil {
					return nil, nil, NewHistoryPathError(err)
				}

				sqliteHist, err := sqlite.NewSQLite(absPath, logger)
				if err != nil {
					return nil, nil, NewSQLiteHistoryError(err)
				}
				hist = sqliteHist
				histCloser = sqliteHist

			case "postgres":
				historyDSN := registryCfg.GetString(RegistryHistoryDSN, "")
				historySchema := registryCfg.GetString(RegistryHistorySchema, "")

				postgresHist, err := postgres.NewPostgres(historyDSN, historySchema, logger)
				if err != nil {
					return nil, nil, NewPostgresHistoryError(err)
				}
				hist = postgresHist
				histCloser = postgresHist

			case "nil":
				hist = historynil.New()

			case "memory":
				hist = historymem.New()

			default:
				logger.Warn("unknown history type, defaulting to memory", zap.String("type", historyType))
				hist = historymem.New()
			}
		}
	} else {
		hist = historymem.New()
	}
	return hist, histCloser, nil
}

// getDefaultDependencyPatterns returns the core dependency patterns.
// These are generic patterns that don't belong to any specific component.
func getDefaultDependencyPatterns() []regapi.DependencyPattern {
	return []regapi.DependencyPattern{
		{Path: "meta.parent", Description: "Reference to parent component in metadata"},
		{Path: "meta.depends_on", Description: "Explicit dependencies in metadata", AllowWildcard: true},
		{Path: "meta.groups", Description: "Group membership list in metadata", AllowWildcard: true},
		{Path: "data.config", Description: "Reference to a configuration entry"},
		{Path: "data.groups", Description: "Group membership list in data", AllowWildcard: true},
		{Path: "data.imports.*", Description: "Imported components (values only)", AllowWildcard: true},
		{Path: "data.*.depends_on", Description: "Explicit dependencies in nested structures", AllowWildcard: true},
	}
}

func defaultDispatchInternalKinds() []regapi.Kind {
	return []regapi.Kind{
		regapi.EntryKind,
		regapi.NamespaceDependency,
		regapi.NamespaceRequirement,
		regapi.NamespaceDefinition,
	}
}

func readKindSlice(cfg boot.Config, key boot.Name) ([]regapi.Kind, bool) {
	raw, ok := cfg.Get(key)
	if !ok {
		return nil, false
	}

	var values []string
	switch v := raw.(type) {
	case []string:
		values = v
	case []any:
		values = make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				values = append(values, s)
			}
		}
	case string:
		values = []string{v}
	default:
		return nil, false
	}

	kinds := make([]regapi.Kind, 0, len(values))
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed == "" {
			continue
		}
		kinds = append(kinds, trimmed)
	}
	return kinds, true
}

// NewDependencyHandler configures the registry dependency handler from the host
// configuration. A nil client uses the default registry and live credentials.
func NewDependencyHandler(
	ctx context.Context,
	cfg boot.Config,
	logger *zap.Logger,
	resolver regapi.DependencyResolver,
	client hubdeps.HubClient,
) (*hubdeps.DependencyHandler, error) {
	var registryCfg boot.Config
	if cfg != nil {
		registryCfg = cfg.Sub(RegistryName)
	}

	opts := hubdeps.DependencyHandlerOptions{
		Hub:      client,
		Logger:   logger,
		Resolver: resolver,
	}
	artifactRegistry := artifact.GetRegistry(ctx)
	if artifactRegistry == nil {
		return nil, ErrArtifactRegistryNotAvailable
	}
	opts.Artifacts = artifactRegistry
	workspaceReplacements, err := lock.WorkspaceReplacements(cfg)
	if err != nil {
		return nil, NewWorkspaceReplacementsError(err)
	}
	opts.WorkspaceReplacements = workspaceReplacements
	unpackModules, err := lock.WorkspaceUnpackModules(cfg)
	if err != nil {
		return nil, NewWorkspaceOptionsError(err)
	}
	opts.UnpackModules = unpackModules

	if registryCfg != nil {
		opts.ResolveTimeout = registryCfg.GetDuration(RegistryDependencyResolveTimeout, 0)
		opts.DownloadTimeout = registryCfg.GetDuration(RegistryDependencyDownloadTimeout, 0)
		opts.LockPath = registryCfg.GetString(RegistryDependencyLockPath, "")
		opts.VendorDir = registryCfg.GetString(RegistryDependencyVendorDir, "")
	}
	opts.ArtifactRoot = artifact.ConfiguredRoot(cfg, "")

	return hubdeps.NewDependencyHandler(opts)
}
