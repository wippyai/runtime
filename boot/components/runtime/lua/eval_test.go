// SPDX-License-Identifier: MPL-2.0

package lua

import (
	"testing"
	"time"

	"github.com/wippyai/runtime/api/boot"
	"github.com/wippyai/runtime/runtime/lua/evalhost"
)

func TestEvalMaxSteps(t *testing.T) {
	tests := []struct {
		value   any
		name    string
		want    uint64
		wantErr bool
	}{
		{name: "omitted", want: evalhost.DefaultMaxSteps},
		{name: "explicit unlimited", value: 0, want: 0},
		{name: "positive", value: 25000, want: 25000},
		{name: "negative", value: -1, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			values := map[string]any{}
			if tt.value != nil {
				values["eval.max_steps"] = tt.value
			}
			cfg := boot.NewConfig(boot.WithSection("lua", values)).Sub("lua")
			got, err := evalMaxSteps(cfg)
			if tt.wantErr {
				if err == nil {
					t.Fatal("expected an error")
				}
				return
			}
			if err != nil {
				t.Fatalf("evalMaxSteps returned error: %v", err)
			}
			if got != tt.want {
				t.Fatalf("evalMaxSteps = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestEvalCacheConfig(t *testing.T) {
	defaults := evalhost.HostConfig{CacheSize: 256}
	for _, tc := range []struct {
		values  map[string]any
		name    string
		want    evalhost.HostConfig
		invalid bool
	}{
		{name: "no config", want: defaults},
		{name: "omitted", values: map[string]any{}, want: defaults},
		{name: "disabled", values: map[string]any{"eval.cache_size": 0}},
		{
			name:   "custom",
			values: map[string]any{"eval.cache_size": 37, "eval.cache_ttl": "5m", "eval.cache_max_bytes": 32 << 20},
			want:   evalhost.HostConfig{CacheSize: 37, CacheTTL: 5 * time.Minute, CacheMaxBytes: 32 << 20},
		},
		{name: "invalid budget", values: map[string]any{"eval.cache_max_bytes": -1}, want: defaults, invalid: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cfg boot.Config
			if tc.values != nil {
				cfg = boot.NewConfig(boot.WithSection("lua", tc.values)).Sub("lua")
			}
			got, err := evalCacheConfig(cfg)
			if got != tc.want || (err != nil) != tc.invalid {
				t.Fatalf("got %+v, %v", got, err)
			}
		})
	}
}
