// SPDX-License-Identifier: MPL-2.0

package resource

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestVersionedHandleExpiresOnSlotReuse(t *testing.T) {
	table := NewTable()
	defer table.Close()
	old := table.InsertVersioned(1, "old")
	_, ok := table.Remove(old)
	require.True(t, ok)
	current := table.InsertVersioned(1, "current")
	require.NotEqual(t, old, current)
	require.Len(t, table.entries, 1)
	require.True(t, table.Borrow(current))
	for _, bad := range []Handle{old, Handle(uint32(current)), 1 << 32, ^Handle(0)} {
		_, ok := table.Get(bad)
		require.False(t, ok)
		_, ok = table.GetTyped(bad, 1)
		require.False(t, ok)
		_, ok = table.TypeID(bad)
		require.False(t, ok)
		require.False(t, table.Borrow(bad))
		require.False(t, table.ReturnBorrow(bad))
	}
	require.True(t, table.ReturnBorrow(current))
	_, ok = table.Remove(old)
	require.False(t, ok)
	var visited []Handle
	table.Each(func(h Handle, _ uint32, _ any) bool { visited = append(visited, h); return true })
	require.Equal(t, []Handle{current}, visited)
	_, ok = table.Remove(current)
	require.True(t, ok)
	plain := table.Insert(1, "plain")
	require.NotEqual(t, old, plain)
	require.Equal(t, plain, Handle(uint32(plain)))
	_, ok = table.Remove(current)
	require.False(t, ok)
	table.Reset()
	fresh := table.InsertVersioned(1, "fresh")
	require.NotZero(t, fresh)
	require.NotEqual(t, old, fresh)
	require.NotEqual(t, current, fresh)
}

func TestVersionedHandleExhaustion(t *testing.T) {
	table := NewTable()
	first := table.InsertVersioned(1, "first")
	table.entries[0].generation = ^uint32(0)
	last := Handle(^uint32(0))<<32 | first
	_, ok := table.Remove(last)
	require.True(t, ok)
	fresh := table.InsertVersioned(1, "fresh")
	require.NotZero(t, fresh)
	require.NotEqual(t, first, fresh)
	_, ok = table.Get(first)
	require.False(t, ok)
	require.NoError(t, table.Close())
	require.Zero(t, table.InsertVersioned(1, "closed"))
}

func TestVersionedAndOrdinarySlotReuseStayIndependent(t *testing.T) {
	table := NewTable()
	defer table.Close()
	var previous Handle
	for i := 0; i < 1000; i++ {
		plain := table.Insert(1, "simple")
		current := table.InsertVersioned(2, "stream")
		require.Equal(t, Handle(1), plain)
		require.Equal(t, uint32(2), uint32(current))
		require.Len(t, table.entries, 2)
		_, ok := table.Get(previous)
		require.False(t, ok)
		previous = current
		table.Reset()
	}
	retired := table.InsertVersioned(2, "stream")
	table.Clear()
	next := table.InsertVersioned(2, "next")
	require.NotEqual(t, retired, next)
	_, ok := table.Remove(retired)
	require.False(t, ok)
	require.Len(t, table.entries, 2)
}

func TestVersionedHandleRemainsRetiredAfterReopen(t *testing.T) {
	table := NewTable()
	old := table.InsertVersioned(1, "before")
	require.NoError(t, table.Close())
	table.Reset()
	defer table.Close()
	live := table.InsertVersioned(1, "after")
	require.NotEqual(t, old, live)
	_, ok := table.Remove(old)
	require.False(t, ok)
	value, ok := table.Get(live)
	require.True(t, ok)
	require.Equal(t, "after", value)
}

func TestVersionedInsertionRequiresLiveVersionedHandles(t *testing.T) {
	table := NewTable()
	defer table.Close()
	old := table.InsertVersioned(1, "before")
	require.NotZero(t, table.InsertVersioned(2, "dependent", old))
	table.Reset()
	_ = table.InsertVersioned(1, "replacement")
	live := table.InsertVersioned(1, "live")
	plain := table.Insert(1, "ordinary")
	require.Zero(t, table.InsertVersioned(2, "stale", live, old))
	require.Zero(t, table.InsertVersioned(2, "unversioned", plain))
	require.Equal(t, 3, table.Len())
	require.NotZero(t, table.InsertVersioned(2, "dependent", live))
}

func TestRepeatedRetirementKeepsOneSlotUntilReset(t *testing.T) {
	table := NewTable()
	defer table.Close()
	for range 10000 {
		h := table.InsertVersioned(1, "value")
		_, ok := table.Remove(h)
		require.True(t, ok)
	}
	require.Len(t, table.touched, 1)
	require.Len(t, table.versionedFree, 1)
	table.Reset()
	require.Empty(t, table.touched)
	require.Len(t, table.versionedFree, 1)
}
func BenchmarkResetAfterPeak(b *testing.B) {
	for _, tc := range []struct {
		name  string
		count int
	}{{"small", 1}, {"peak", 65536}} {
		b.Run(tc.name, func(b *testing.B) {
			table := NewTable()
			for range tc.count {
				table.InsertVersioned(2, nil)
			}
			table.Reset()
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				table.Insert(1, nil)
				table.Reset()
			}
		})
	}
}

func TestClearRetiresOrdinarySlotsOnlyUntilReset(t *testing.T) {
	table := NewTable()
	defer table.Close()
	for i := range 1000 {
		stream := table.InsertVersioned(2, nil)
		first := table.Insert(1, "first")
		removed := table.Insert(1, "removed")
		_, ok := table.Remove(removed)
		require.True(t, ok)
		table.Clear()
		next := table.Insert(1, "next")
		require.NotEqual(t, first, next)
		require.NotEqual(t, removed, next)
		require.Len(t, table.entries, 4)
		if i%2 == 0 {
			require.NoError(t, table.Close())
		}
		table.Reset()
		_, ok = table.Get(stream)
		require.False(t, ok)
	}
}

type slotDrop func()

func (f slotDrop) Drop() { f() }

func TestMixedSlotOrderAfterReset(t *testing.T) {
	table := NewTable()
	defer table.Close()
	for range 64 {
		table.InsertVersioned(1, nil)
	}
	table.Reset()
	var dropped, visited []uint32
	for range 3 {
		var slot uint32
		slot = uint32(table.InsertVersioned(1, slotDrop(func() { dropped = append(dropped, slot) })))
	}
	table.Each(func(h Handle, _ uint32, _ any) bool {
		visited = append(visited, uint32(h))
		return true
	})
	require.Equal(t, []uint32{62, 63, 64}, visited)
	table.Reset()
	require.Equal(t, visited, dropped)
}

func BenchmarkTypedLenAfterPeak(b *testing.B) {
	table := NewTable()
	for range 65536 {
		table.InsertVersioned(2, nil)
	}
	table.Reset()
	typed := NewTypedTable[int](table, 1)
	typed.Insert(1)
	b.ReportAllocs()
	for b.Loop() {
		if typed.Len() != 1 {
			b.Fatal("wrong active count")
		}
	}
}
