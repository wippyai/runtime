// SPDX-License-Identifier: MPL-2.0

// Package resource provides process-local resource table management.
package resource

import "sync"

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
}

// Table manages typed resources with handle allocation and lifecycle tracking.
// Uses a free list for handle reuse to minimize allocations.
// Thread-safe for concurrent access.
type Table struct {
	entries    []entry
	freeList   []Handle
	mu         sync.RWMutex
	closed     bool
	generation uint32
}

// NewTable creates a new resource table.
func NewTable() *Table {
	return &Table{
		entries:  make([]entry, 0, 64),
		freeList: make([]Handle, 0, 16),
	}
}

// Insert adds a value with the given type ID and returns its handle.
func (t *Table) Insert(typeID uint32, value any) Handle {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return 0
	}

	return t.insert(typeID, value, 0)
}

// InsertVersioned returns a full-width handle for resources whose consumers
// can retain a reference past automatic retirement. Unlike Insert, reusing
// the backing slot never revives an earlier versioned handle. Returns zero
// if closed or out of versions. Callers must preserve all 64 bits.
func (t *Table) InsertVersioned(typeID uint32, value any) Handle {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed || t.generation == ^uint32(0) {
		return 0
	}
	t.generation++
	return t.insert(typeID, value, t.generation)
}

func (t *Table) insert(typeID uint32, value any, generation uint32) Handle {
	e := entry{typeID: typeID, value: value, valid: true, generation: generation}
	var slot Handle
	if n := len(t.freeList); n > 0 {
		slot = t.freeList[n-1]
		t.freeList = t.freeList[:n-1]
		t.entries[slot-1] = e
	} else {
		if uint64(len(t.entries)) >= uint64(^uint32(0)) {
			return 0
		}
		t.entries = append(t.entries, e)
		slot = Handle(len(t.entries))
	}
	return slot | Handle(generation)<<32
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
	if handle == 0 {
		return nil, false
	}

	t.mu.Lock()
	defer t.mu.Unlock()

	e := t.lookup(handle)
	if e == nil {
		return nil, false
	}

	if e.borrowCount > 0 {
		return nil, false
	}

	value := e.value

	if d, ok := value.(Dropper); ok {
		d.Drop()
	}

	e.valid = false
	e.value = nil
	e.borrowCount = 0
	t.freeList = append(t.freeList, Handle(uint32(handle)))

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
	for _, e := range t.entries {
		if e.valid {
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

	for i, e := range t.entries {
		if e.valid {
			if !fn(Handle(i+1)|Handle(e.generation)<<32, e.typeID, e.value) {
				break
			}
		}
	}
}

// Clear drops all resources without closing the table.
func (t *Table) Clear() {
	t.mu.Lock()
	defer t.mu.Unlock()

	for i := range t.entries {
		if t.entries[i].valid {
			if d, ok := t.entries[i].value.(Dropper); ok {
				d.Drop()
			}
			t.entries[i].valid = false
			t.entries[i].value = nil
		}
	}
	t.freeList = t.freeList[:0]
}

// Close releases all resources and prevents further operations.
func (t *Table) Close() error {
	t.mu.Lock()
	defer t.mu.Unlock()

	if t.closed {
		return nil
	}
	t.closed = true

	for i := range t.entries {
		if t.entries[i].valid {
			if d, ok := t.entries[i].value.(Dropper); ok {
				d.Drop()
			}
			t.entries[i].valid = false
			t.entries[i].value = nil
		}
	}

	t.entries = nil
	t.freeList = nil
	return nil
}

// Reset clears all resources and prepares the table for reuse.
// Unlike Close, allows the table to be used again.
func (t *Table) Reset() {
	t.mu.Lock()
	defer t.mu.Unlock()

	for i := range t.entries {
		if t.entries[i].valid {
			if d, ok := t.entries[i].value.(Dropper); ok {
				d.Drop()
			}
			t.entries[i].valid = false
			t.entries[i].value = nil
		}
	}
	t.entries = t.entries[:0]
	t.freeList = t.freeList[:0]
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
	if _, ok := t.table.GetTyped(handle, t.typeID); !ok {
		return zero, false
	}
	v, ok := t.table.Remove(handle)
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
