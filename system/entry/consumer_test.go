// SPDX-License-Identifier: MPL-2.0

package entry

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/env"
	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
)

type trackingEnvRegistry struct {
	*fakeEnvRegistry
	resolutions []*recordingResolution
	forgotten   []registry.ID
}

type recordingResolution struct {
	reg       *fakeEnvRegistry
	consumer  env.Consumer
	reads     []string
	committed bool
}

func (r *recordingResolution) Get(ctx context.Context, name string) (string, error) {
	r.reads = append(r.reads, name)
	return r.reg.Get(ctx, name)
}

func (r *recordingResolution) Commit() {
	r.committed = true
}

func (t *trackingEnvRegistry) Resolve(consumer env.Consumer) env.Resolution {
	res := &recordingResolution{
		reg:      t.fakeEnvRegistry,
		consumer: consumer,
	}
	t.resolutions = append(t.resolutions, res)
	return res
}

func (t *trackingEnvRegistry) Forget(entry registry.ID) {
	t.forgotten = append(t.forgotten, entry)
}

var (
	_ env.Registry = (*trackingEnvRegistry)(nil)
	_ env.Tracker  = (*trackingEnvRegistry)(nil)
)

type trackedConfig struct {
	Opts   map[string]string `json:"opts,omitempty"`
	Host   string            `json:"host"`
	Secret string            `json:"secret"`
	fail   bool
}

func (c *trackedConfig) Validate() error {
	if c.fail || c.Host == "invalid" {
		return errors.New("invalid host")
	}
	return nil
}

func TestDecodeEntryConfig_TrackingRegistersWithScopeAndCommitsOnScopeCommit(t *testing.T) {
	reg := &trackingEnvRegistry{
		fakeEnvRegistry: &fakeEnvRegistry{
			vars: []fakeVar{
				{name: "API_HOST", value: "example.com"},
				{name: "API_SECRET", value: "s3cret"},
				{name: "OPT_TOKEN", value: "tok"},
			},
		},
	}
	scope := env.NewScope()
	ctx := env.WithScope(ctxWithEnv(reg), scope)

	entry := registry.Entry{
		ID:   registry.NewID("app", "client"),
		Kind: "test.client",
		Data: payload.New(map[string]any{
			"host":       "${env:API_HOST}",
			"secret_env": "API_SECRET",
			"opts": map[string]any{
				"token_env": "OPT_TOKEN",
			},
		}),
	}

	cfg, err := DecodeEntryConfig[trackedConfig](ctx, realTranscoder{}, entry)
	require.NoError(t, err)
	assert.Equal(t, "example.com", cfg.Host)
	assert.Equal(t, "s3cret", cfg.Secret)
	assert.Equal(t, "tok", cfg.Opts["token"])

	require.Len(t, reg.resolutions, 1)
	res := reg.resolutions[0]
	assert.Equal(t, env.Consumer{
		Entry:  entry.ID,
		Config: reflect.TypeFor[trackedConfig]().String(),
	}, res.consumer)
	assert.False(t, res.committed, "decode must not commit before scope commits")
	assert.ElementsMatch(t, []string{"API_HOST", "API_SECRET", "OPT_TOKEN"}, res.reads)

	scope.Commit()
	assert.True(t, res.committed, "scope commit must commit resolution")
}

func TestDecodeEntryConfig_TrackingDiscardLeavesResolutionUncommitted(t *testing.T) {
	reg := &trackingEnvRegistry{
		fakeEnvRegistry: &fakeEnvRegistry{
			vars: []fakeVar{{name: "API_HOST", value: "example.com"}},
		},
	}
	scope := env.NewScope()
	ctx := env.WithScope(ctxWithEnv(reg), scope)

	entry := registry.Entry{
		ID:   registry.NewID("app", "client"),
		Kind: "test.client",
		Data: payload.New(map[string]any{"host": "${env:API_HOST}"}),
	}

	_, err := DecodeEntryConfig[trackedConfig](ctx, realTranscoder{}, entry)
	require.NoError(t, err)
	require.Len(t, reg.resolutions, 1)

	scope.Discard()
	scope.Commit()
	assert.False(t, reg.resolutions[0].committed)
}

func TestDecodeEntryConfig_WithoutScopeRecordsNothing(t *testing.T) {
	reg := &trackingEnvRegistry{
		fakeEnvRegistry: &fakeEnvRegistry{
			vars: []fakeVar{
				{name: "API_HOST", value: "dryrun.example.com"},
				{name: "API_SECRET", value: "dryrun-secret"},
			},
		},
	}
	ctx := ctxWithEnv(reg)

	entry := registry.Entry{
		ID:   registry.NewID("app", "dryrun"),
		Kind: "test.client",
		Data: payload.New(map[string]any{
			"host":       "${env:API_HOST}",
			"secret_env": "API_SECRET",
		}),
	}

	cfg, err := DecodeEntryConfig[trackedConfig](ctx, realTranscoder{}, entry)
	require.NoError(t, err)
	assert.Equal(t, "dryrun.example.com", cfg.Host)
	assert.Equal(t, "dryrun-secret", cfg.Secret)
	assert.Empty(t, reg.resolutions, "decode without scope (plan dry-run / direct decode) must not open tracker resolution")
}

func TestDecodeEntryConfig_ZeroVarsStillRegistersResolutionForCommit(t *testing.T) {
	reg := &trackingEnvRegistry{
		fakeEnvRegistry: &fakeEnvRegistry{},
	}
	scope := env.NewScope()
	ctx := env.WithScope(ctxWithEnv(reg), scope)

	entry := registry.Entry{
		ID:   registry.NewID("app", "static"),
		Kind: "test.client",
		Data: payload.New(map[string]any{"host": "literal.example.com"}),
	}

	cfg, err := DecodeEntryConfig[trackedConfig](ctx, realTranscoder{}, entry)
	require.NoError(t, err)
	assert.Equal(t, "literal.example.com", cfg.Host)

	require.Len(t, reg.resolutions, 1)
	assert.Empty(t, reg.resolutions[0].reads)
	assert.False(t, reg.resolutions[0].committed)
	scope.Commit()
	assert.True(t, reg.resolutions[0].committed)
}

func TestDecodeEntryConfig_TrackingDoesNotRegisterOnValidateError(t *testing.T) {
	reg := &trackingEnvRegistry{
		fakeEnvRegistry: &fakeEnvRegistry{
			vars: []fakeVar{
				{name: "API_HOST", value: "invalid"},
				{name: "API_SECRET", value: "s3cret"},
			},
		},
	}
	scope := env.NewScope()
	ctx := env.WithScope(ctxWithEnv(reg), scope)

	entry := registry.Entry{
		ID:   registry.NewID("app", "bad"),
		Kind: "test.client",
		Data: payload.New(map[string]any{
			"host":       "${env:API_HOST}",
			"secret_env": "API_SECRET",
		}),
	}

	_, err := DecodeEntryConfig[trackedConfig](ctx, realTranscoder{}, entry)
	require.Error(t, err)

	require.Len(t, reg.resolutions, 1)
	scope.Commit()
	assert.False(t, reg.resolutions[0].committed)
	assert.ElementsMatch(t, []string{"API_HOST", "API_SECRET"}, reg.resolutions[0].reads)
}

func TestDecodeEntryConfig_PlainRegistryWithoutTrackerUnchanged(t *testing.T) {
	reg := &fakeEnvRegistry{
		vars: []fakeVar{
			{name: "API_HOST", value: "plain.example.com"},
			{name: "API_SECRET", value: "plain-secret"},
		},
	}
	scope := env.NewScope()
	ctx := env.WithScope(ctxWithEnv(reg), scope)

	entry := registry.Entry{
		ID:   registry.NewID("app", "plain"),
		Kind: "test.client",
		Data: payload.New(map[string]any{
			"host":       "${env:API_HOST}",
			"secret_env": "API_SECRET",
		}),
	}

	cfg, err := DecodeEntryConfig[trackedConfig](ctx, realTranscoder{}, entry)
	require.NoError(t, err)
	assert.Equal(t, "plain.example.com", cfg.Host)
	assert.Equal(t, "plain-secret", cfg.Secret)
}

func TestResolveDataPlaceholders_DoesNotOpenTrackerResolution(t *testing.T) {
	reg := &trackingEnvRegistry{
		fakeEnvRegistry: &fakeEnvRegistry{
			vars: []fakeVar{{name: "API_HOST", value: "example.com"}},
		},
	}
	scope := env.NewScope()
	ctx := env.WithScope(ctxWithEnv(reg), scope)

	out, err := ResolveDataPlaceholders(ctx, map[string]any{"host": "${env:API_HOST}"})
	require.NoError(t, err)
	assert.Equal(t, "example.com", out["host"])
	assert.Empty(t, reg.resolutions)
}
