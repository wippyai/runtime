// SPDX-License-Identifier: MPL-2.0
package hub

import (
	"fmt"
	"testing"

	"github.com/wippyai/runtime/api/attrs"
	"github.com/wippyai/runtime/api/payload"
	regapi "github.com/wippyai/runtime/api/registry"
	expansion "github.com/wippyai/runtime/system/registry/expansion"
	"github.com/wippyai/runtime/system/registry/topology"
	"go.uber.org/zap"
)

// BenchmarkDependencyDeletePlan measures real dependency expansion and its
// canonical operation sorting for one valid root deletion. It is synthetic:
// it does not reproduce the production app's artifacts, listeners or I/O.
func BenchmarkDependencyDeletePlan(b *testing.B) {
	const stateSize, moduleSize = 4633, 120
	ctx := newTestContext()
	resolver := topology.NewResolver()
	if err := resolver.RegisterPattern(regapi.DependencyPattern{Path: "data.imports", AllowWildcard: true}); err != nil {
		b.Fatal(err)
	}
	handler, err := NewDependencyHandler(DependencyHandlerOptions{Hub: &fakeHub{}, Logger: zap.NewNop(), VendorDir: b.TempDir(), Resolver: resolver})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(handler.manifestCache.Close)
	root := residentRoot("tool", "acme/tool")
	state := make(regapi.State, 0, stateSize)
	state = append(state, root)
	for i := 0; i < stateSize-1; i++ {
		entry := regapi.Entry{ID: regapi.NewID("app", fmt.Sprintf("item-%d", i)), Kind: "function.lua", Data: payload.New(map[string]any{"source": "return {}", "imports": map[string]any{}})}
		if i < moduleSize {
			entry.ID = regapi.NewID("acme.tool", fmt.Sprintf("item-%d", i))
			entry.Registry.Owner = "acme/tool"
			entry.Meta = attrs.NewBagFrom(map[string]any{regapi.TagGroups: []string{fmt.Sprintf("owned-%d", i)}})
			if i > 0 {
				entry.Meta.Set(regapi.TagDependsOn, []string{fmt.Sprintf("acme.tool:item-%d", i-1)})
			}
		} else if i == moduleSize {
			entry.Registry.Owner = "acme/survivor"
			entry.Meta = attrs.NewBagFrom(map[string]any{regapi.TagDependsOn: []string{"acme.tool:item-4", "group:owned-5"}})
		}
		state = append(state, entry)
	}
	planner := expansion.NewPlanner(map[regapi.Kind][]regapi.Directive{regapi.NamespaceDependency: {expansion.NewDependencyDirective(handler.Expand)}}, resolver, zap.NewNop())
	changes := regapi.ChangeSet{{Kind: regapi.EntryDelete, Entry: regapi.Entry{ID: root.ID}}}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		plan, err := planner.Expand(ctx, changes, state)
		if err != nil {
			b.Fatal(err)
		}
		if len(plan.Ops) != moduleSize-1 {
			b.Fatalf("unexpected delete expansion: %d", len(plan.Ops))
		}
		if _, err := planner.SortOps(state, plan.Ops); err != nil {
			b.Fatal(err)
		}
		planner.RollbackEffects(ctx, plan.Effects)
	}
}
