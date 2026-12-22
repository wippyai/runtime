// SPDX-License-Identifier: MPL-2.0

package code

import (
	"fmt"
	"testing"

	"github.com/wippyai/runtime/api/registry"
)

// A shared dependency closure, as found in applications with many Lua entries.
func buildSharedGraph(tb testing.TB) (*MemoryGraph, registry.ID) {
	tb.Helper()
	g := NewMemoryGraph()
	root := createTestNode("root")
	if err := g.AddNode(root); err != nil {
		tb.Fatal(err)
	}
	for i := range 128 {
		if err := g.AddNode(createTestNode(fmt.Sprintf("leaf%03d", i))); err != nil {
			tb.Fatal(err)
		}
	}
	for i := range 8 {
		parent := createTestNode(fmt.Sprintf("parent%d", i))
		if err := g.AddNode(parent); err != nil {
			tb.Fatal(err)
		}
		if err := g.AddDependency(root.ID, parent.ID, parent.ID.Name); err != nil {
			tb.Fatal(err)
		}
		for j := range 128 {
			leaf := registry.ID{Name: fmt.Sprintf("leaf%03d", j)}
			if err := g.AddDependency(parent.ID, leaf, leaf.Name); err != nil {
				tb.Fatal(err)
			}
		}
	}
	return g, root.ID
}

func BenchmarkMemoryGraphBuildSharedClosure(b *testing.B) {
	g, root := buildSharedGraph(b)
	b.ReportAllocs()
	b.ResetTimer()
	for range b.N {
		if _, err := g.Build(root); err != nil {
			b.Fatal(err)
		}
	}
}

func TestMemoryGraphBuildAllocationBudget(t *testing.T) {
	g, root := buildSharedGraph(t)
	result := testing.Benchmark(func(b *testing.B) {
		for range b.N {
			if _, err := g.Build(root); err != nil {
				b.Fatal(err)
			}
		}
	})
	if got := result.AllocedBytesPerOp(); got > 450000 {
		t.Fatalf("shared closure allocated %d bytes; budget is 450000", got)
	}
}

func TestMemoryGraphCycleCheckSkipsUnreachableClosure(t *testing.T) {
	g, root := buildSharedGraph(t)
	entry := createTestNode("entry")
	if err := g.AddNode(entry); err != nil {
		t.Fatal(err)
	}
	allocs := testing.AllocsPerRun(10, func() {
		if g.hasCycle(entry.ID, root) {
			t.Fatal("a new entry cannot be reached from its dependency")
		}
	})
	if allocs != 0 {
		t.Fatalf("the cycle check of a new entry walked the dependency closure: %.0f allocations", allocs)
	}
	if !g.hasCycle(registry.ID{Name: "leaf000"}, root) {
		t.Fatal("an edge from a leaf back to the root must be a cycle")
	}
	if !g.hasCycle(registry.ID{Name: "parent0"}, root) {
		t.Fatal("an edge from a parent back to the root must be a cycle")
	}
	if g.hasCycle(registry.ID{Name: "parent0"}, registry.ID{Name: "parent1"}) {
		t.Fatal("two parents do not reach each other")
	}
}
