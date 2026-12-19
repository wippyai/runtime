// SPDX-License-Identifier: MPL-2.0

package system

import (
	"context"

	"github.com/wippyai/runtime/api/boot"
	envapi "github.com/wippyai/runtime/api/env"
	logapi "github.com/wippyai/runtime/api/logs"
	regapi "github.com/wippyai/runtime/api/registry"
	bootcore "github.com/wippyai/runtime/boot/components/core"
	"github.com/wippyai/runtime/system/env"
	"go.uber.org/zap"
)

func Environment() boot.Component {
	return boot.New(boot.P{
		Name:      EnvironmentName,
		DependsOn: []boot.Name{bootcore.RegistryName},
		Load: func(ctx context.Context) (context.Context, error) {
			logger := logapi.GetLogger(ctx).Named("env")
			if logger == nil {
				return ctx, ErrLoggerNotAvailable
			}

			reg := regapi.GetRegistry(ctx)
			if reg == nil {
				return ctx, ErrRegistryNotAvailable
			}

			// Register environment dependency patterns
			envPatterns := []regapi.DependencyPattern{
				{Path: "data.env", Description: "Reference to env"},
				{Path: "data.*_env", Description: "Environment variable dependencies", AllowWildcard: true},
				{Path: "meta.*_env", Description: "Environment variable dependencies in metadata", AllowWildcard: true},
			}
			for _, pattern := range envPatterns {
				if err := reg.RegisterDependencyPattern(pattern); err != nil {
					logger.Warn("failed to register environment dependency pattern", zap.String("path", pattern.Path), zap.Error(err))
				}
			}

			applier, ok := reg.(envapi.Applier)
			if !ok {
				return ctx, ErrRegistryAppliesNoEnvironment
			}
			return envapi.WithRegistry(ctx, env.NewRegistry(logger.Named("env"), env.WithApplier(applier))), nil
		},
	})
}
