// SPDX-License-Identifier: MPL-2.0

// Package resource provides process-local resource table management.
package resource

import (
	"slices"
	"sync"
)

// Handle is an opaque reference to a resource.
// Handle 0 is reserved and always invalid.
// Uses uint64 for WASM Component Model compatibility.
type Handle uint64

// Dropper is implemented by resources that need cleanup when removed.
type Dropper interface {
	Drop()
}

type entry struct {
	value       any
	typeID      uint32
	borrowCount uint32
	generation  uint32
	valid       bool
	versioned   bool
	touched     bool
}

// Table manages typed resources with handle allocation and lifecycle tracking.
// Uses a free list for handle reuse to minimize allocations.
// Thread-safe for concurrent access.
type Table struct {
	entries       []entry
	freeList      []Handle
	versionedFree []Handle
	// Record each slot used since the last reset once. A pooled table may
	// be much larger than the current process's active set.
	touched []uint32
	// Ordinary free slots are partitioned into three consecutive groups.
	// [0:cleared] retired until Reset, [cleared:unused] not issued since
	// Reset, and [unused:] returned by Remove since the last Clear.
	cleared      int
	unused       int
	mu           sync.RWMutex
	closedSlots  uint32
	closed       bool
	hasVersioned bool
}

// NewTable creates a new resource table.
func NewTable() *Table {
	return &Table{
		entries:  make([]entry, 0, 64),
		freeList: make([]Handle, 0, 16),
	}
}

// Insert adds a value and returns a reusable one-based handle.
func (t *Table) Insert(typeID uint32, value any) Handle {
	return t.insert(typeID, value, false, nil)
}

// InsertVersioned adds a resource whose handle may outlive its slot.
// Returns zero if closed or full. Callers must retain all 64 bits. Removal retires
// its handle. The next occupant of the same slot gets a new generation.
// If required handles are supplied, insertion succeeds only while all of them
// refer to live versioned resources in this table.
func (t *Table) InsertVersioned(typeID uint32, value any, required ...Handle) Handle {
	return t.insert(typeID, value, true, required)
}

func (t *Table) insert(typeID uint32, value any, versioned bool, required []Handle) Handle {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0
	}
	for _, h := range required {
		e := t.lookup(h)
		if e == nil || !e.versioned {
			return 0
		}
	}

	// Ordinary slots can be reused by clients with 32-bit handles. Never
	// give them a slot whose first handle belonged to a versioned resource.
	free, first := &t.freeList, t.cleared
	if versioned {
		free, first = &t.versionedFree, 0
	}
	var h Handle
	if n := len(*free); n > first {
		h = (*free)[n-1]
		*free = (*free)[:n-1]
		if !versioned && n == t.unused {
			t.unused--
		}
	} else {
		if uint64(len(t.entries)) >= uint64(^uint32(0)) {
			return 0
		}
		t.entries = append(t.entries, entry{})
		h = Handle(len(t.entries))
	}
	if versioned {
		t.hasVersioned = true
	}
	slot := uint32(h)
	e := &t.entries[slot-1]
	if !e.touched {
		t.touched = append(t.touched, slot)
	}
	*e = entry{
		typeID: typeID, value: value, valid: true, touched: true,
		versioned: versioned, generation: uint32(h >> 32),
	}
	return h
}

func (t *Table) retire(e *entry, slot uint32) {
	if e.versioned {
		// Never wrap. One exhausted slot does not prevent other insertions.
		if e.generation != ^uint32(0) {
			t.versionedFree = append(t.versionedFree, Handle(e.generation+1)<<32|Handle(slot))
		}
	} else {
		t.freeList = append(t.freeList, Handle(slot))
	}
	*e = entry{touched: true}
}

// lookup requires the table lock. The low word is the one-based slot.
func (t *Table) lookup(h Handle) *entry {
	slot := uint32(h)
	if slot == 0 || uint64(slot) > uint64(len(t.entries)) {
		return nil
	}
	e := &t.entries[slot-1]
	if !e.valid || e.generation != uint32(h>>32) {
		return nil
	}
	return e
}

// Get retrieves a value by handle, regardless of type.
func (t *Table) Get(handle Handle) (any, bool) {
	if handle == 0 {
		return nil, false
	}

	t.mu.RLock()
	defer t.mu.RUnlock()

	e := t.lookup(handle)
	if e == nil {
		return nil, false
	}
	return e.value, true
}

// GetTyped retrieves a value only if it matches the expected type ID.
func (t *Table) GetTyped(handle Handle, typeID uint32) (any, bool) {
	if handle == 0 {
		return nil, false
	}

	t.mu.RLock()
	defer t.mu.RUnlock()

	e := t.lookup(handle)
	if e == nil || e.typeID != typeID {
		return nil, false
	}
	return e.value, true
}

// Remove drops a resource and returns the value if found.
// Calls Drop() on values implementing Dropper.
// Returns false if handle is invalid or has outstanding borrows.
func (t *Table) Remove(handle Handle) (any, bool) {
	return t.remove(handle, nil)
}

func (t *Table) remove(handle Handle, typeID *uint32) (any, bool) {
	if handle == 0 {
		return nil, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	e := t.lookup(handle)
	if e == nil {
		return nil, false
	}

	if e.borrowCount > 0 || (typeID != nil && e.typeID != *typeID) {
		return nil, false
	}

	value := e.value

	if d, ok := value.(Dropper); ok {
		d.Drop()
	}

	t.retire(e, uint32(handle))

	return value, true
}

// Borrow increments the borrow count for a handle.
func (t *Table) Borrow(handle Handle) bool {
	if handle == 0 {
		return false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	e := t.lookup(handle)
	if e == nil {
		return false
	}

	e.borrowCount++
	return true
}

// ReturnBorrow decrements the borrow count for a handle.
func (t *Table) ReturnBorrow(handle Handle) bool {
	if handle == 0 {
		return false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	e := t.lookup(handle)
	if e == nil || e.borrowCount == 0 {
		return false
	}

	e.borrowCount--
	return true
}

// TypeID returns the type ID for a handle.
func (t *Table) TypeID(handle Handle) (uint32, bool) {
	if handle == 0 {
		return 0, false
	}

	t.mu.RLock()
	defer t.mu.RUnlock()

	e := t.lookup(handle)
	if e == nil {
		return 0, false
	}
	return e.typeID, true
}

// Len returns the number of active resources.
func (t *Table) Len() int {
	t.mu.RLock()
	defer t.mu.RUnlock()

	count := 0
	for _, slot := range t.touched {
		if t.entries[slot-1].valid {
			count++
		}
	}
	return count
}

// Each iterates over all active resources.
// Iteration stops if fn returns false.
func (t *Table) Each(fn func(Handle, uint32, any) bool) {
	t.mu.RLock()
	defer t.mu.RUnlock()

	// Keep slot order. A dense table can be scanned directly, while a
	// sparse pooled table only needs to visit this lifetime's slots.
	if len(t.touched) >= len(t.entries)/2 {
		for i := range t.entries {
			e := &t.entries[i]
			if e.valid && !fn(Handle(e.generation)<<32|Handle(i+1), e.typeID, e.value) {
				return
			}
		}
		return
	}
	slots := t.touched
	if !slices.IsSorted(slots) {
		var local [32]uint32
		slots = append(local[:0], slots...)
		slices.Sort(slots)
	}
	for _, slot := range slots {
		e := &t.entries[slot-1]
		if e.valid && !fn(Handle(e.generation)<<32|Handle(slot), e.typeID, e.value) {
			return
		}
	}
}

// Clear drops all resources without closing the table.
func (t *Table) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clear()
	// Move just the slots issued since the previous Clear into the
	// retired prefix. Unused slots remain available without a full scan.
	for i := t.unused; i < len(t.freeList); i++ {
		t.freeList[t.cleared], t.freeList[i] = t.freeList[i], t.freeList[t.cleared]
		t.cleared++
	}
	t.unused = len(t.freeList)
}

func (t *Table) clear() {
	// Preserve the original ascending Drop order even after slot reuse.
	if len(t.touched) > 1 {
		slices.Sort(t.touched)
	}
	for _, slot := range t.touched {
		e := &t.entries[slot-1]
		if e.valid {
			if d, ok := e.value.(Dropper); ok {
				d.Drop()
			}
			t.retire(e, slot)
		}
		e.touched = false
	}
	t.touched = t.touched[:0]
}

// Close drops all live resources. Keep the retired slots for Reset so
// queued commands cannot target a resource created after the table reopens.
func (t *Table) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.closed {
		t.closed = true
		t.clear()
		// Keep just the free handles needed to reconstruct the slot space.
		if t.hasVersioned {
			t.closedSlots = uint32(len(t.entries))
		} else {
			t.freeList = nil
			t.cleared, t.unused = 0, 0
		}
		t.entries = nil
		t.touched = nil
	}
	return nil
}

// Reset clears the table for reuse, preserving generations across pooled
// processes because queued stream commands may outlive their submitter.
func (t *Table) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.clear()
	if t.closedSlots != 0 {
		t.entries = make([]entry, t.closedSlots)
		t.closedSlots = 0
	}
	if !t.hasVersioned {
		t.entries = t.entries[:0]
		t.freeList = t.freeList[:0]
	}
	t.cleared = 0
	t.unused = len(t.freeList)
	t.closed = false
}

// IsClosed returns true if the table has been closed.
func (t *Table) IsClosed() bool {
	t.mu.RLock()
	defer t.mu.RUnlock()
	return t.closed
}

// TypedTable provides type-safe access to resources of a specific type.
type TypedTable[T any] struct {
	table  *Table
	typeID uint32
}

// NewTypedTable creates a typed wrapper around a resource table.
func NewTypedTable[T any](table *Table, typeID uint32) *TypedTable[T] {
	return &TypedTable[T]{
		table:  table,
		typeID: typeID,
	}
}

// Insert adds a value and returns its handle.
func (t *TypedTable[T]) Insert(value T) Handle {
	return t.table.Insert(t.typeID, value)
}

// Get retrieves a value by handle.
func (t *TypedTable[T]) Get(handle Handle) (T, bool) {
	var zero T
	v, ok := t.table.GetTyped(handle, t.typeID)
	if !ok {
		return zero, false
	}
	return v.(T), true
}

// Remove drops a resource and returns the value if found.
func (t *TypedTable[T]) Remove(handle Handle) (T, bool) {
	var zero T
	v, ok := t.table.remove(handle, &t.typeID)
	if !ok {
		return zero, false
	}
	return v.(T), true
}

// Len returns the number of resources of this type.
func (t *TypedTable[T]) Len() int {
	count := 0
	t.table.Each(func(_ Handle, typeID uint32, _ any) bool {
		if typeID == t.typeID {
			count++
		}
		return true
	})
	return count
}

// Each iterates over resources of this type.
func (t *TypedTable[T]) Each(fn func(Handle, T) bool) {
	t.table.Each(func(h Handle, typeID uint32, v any) bool {
		if typeID == t.typeID {
			return fn(h, v.(T))
		}
		return true
	})
}
