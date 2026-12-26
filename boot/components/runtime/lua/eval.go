// SPDX-License-Identifier: MPL-2.0

package lua

import (
	"context"
	"fmt"
	"time"

	glua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/boot"
	dispatcherapi "github.com/wippyai/runtime/api/dispatcher"
	logapi "github.com/wippyai/runtime/api/logs"
	"github.com/wippyai/runtime/api/registry"
	"github.com/wippyai/runtime/boot/components/dispatchers"
	"github.com/wippyai/runtime/runtime/lua/code"
	"github.com/wippyai/runtime/runtime/lua/evalhost"
)

// defaultEvalCacheSize bounds the eval compile cache when not configured.
const defaultEvalCacheSize = 256

const EvalHostName boot.Name = "runtime.lua.eval"

func evalMaxSteps(luaCfg boot.Config) (uint64, error) {
	if luaCfg == nil {
		return evalhost.DefaultMaxSteps, nil
	}
	configured := luaCfg.GetInt("eval.max_steps", int(evalhost.DefaultMaxSteps))
	if configured < 0 {
		return 0, fmt.Errorf("lua.eval.max_steps cannot be negative")
	}
	return uint64(configured), nil
}

// evalImportLoader resolves eval imports to the code manager's compiled
// prototype, retained per node version and released when the registry changes
// the node or its dependencies.
func evalImportLoader(cm *code.Manager) evalhost.ImportLoader {
	return func(id registry.ID) (*glua.FunctionProto, error) {
		compiled, err := cm.Compile(id, nil)
		if err != nil {
			return nil, err
		}
		return compiled.Main, nil
	}
}

// Eval creates the eval host boot component.
func Eval() boot.Component {
	var host *evalhost.Host
	return boot.New(boot.P{
		Name:      EvalHostName,
		DependsOn: []boot.Name{dispatchers.ClockDispatcherName, EngineName},
		Load: func(ctx context.Context) (context.Context, error) {
			logger := logapi.GetLogger(ctx)
			reg := dispatcherapi.GetRegistrar(ctx)
			if reg == nil {
				return ctx, ErrDispatcherRegistrarNotFound
			}

			// Get code manager for dynamic module lookup
			cm := GetCodeManager(ctx)
			if cm == nil {
				return ctx, ErrCodeManagerNotFound
			}

			// Resolve compile-cache settings (bounds recompilation of frequently
			// evaluated source).
			evalCacheSize := defaultEvalCacheSize
			var evalCacheTTL time.Duration
			maxSteps := evalhost.DefaultMaxSteps
			if cfg := boot.GetConfig(ctx); cfg != nil {
				if luaCfg := cfg.Sub("lua"); luaCfg != nil {
					evalCacheSize = luaCfg.GetInt("eval.cache_size", evalCacheSize)
					evalCacheTTL = luaCfg.GetDuration("eval.cache_ttl", evalCacheTTL)
					resolvedMaxSteps, err := evalMaxSteps(luaCfg)
					if err != nil {
						return ctx, err
					}
					maxSteps = resolvedMaxSteps
				}
			}

			// Create eval host with dynamic module provider
			evalLogger := logger.Named("eval")
			host = evalhost.NewHost(
				evalLogger,
				cm.ModuleDefsByName,
				evalhost.WithProgramCache(evalhost.HostConfig{
					CacheSize: evalCacheSize,
					CacheTTL:  evalCacheTTL,
				}),
				evalhost.WithDefaultMaxSteps(maxSteps),
			)

			host.WithImportLoader(evalImportLoader(cm))

			// Register dispatcher handlers
			d := evalhost.NewDispatcher(host)
			d.RegisterAll(reg.Register)

			return ctx, nil
		},
		Stop: func(context.Context) error {
			if host != nil {
				host.Close()
			}
			return nil
		},
	})
}
