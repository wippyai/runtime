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
	require.Equal(t, Handle(1), plain)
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
	table.generation = ^uint32(0) - 1
	last := table.InsertVersioned(1, "last")
	require.NotZero(t, last)
	require.Zero(t, table.InsertVersioned(1, "overflow"))
	require.NotZero(t, table.Insert(1, "plain"))
	require.NoError(t, table.Close())
	require.Zero(t, table.InsertVersioned(1, "closed"))
}
