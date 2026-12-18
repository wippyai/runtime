// SPDX-License-Identifier: MPL-2.0

package env

import (
	"context"
	"sync"

	"github.com/wippyai/runtime/api/registry"
)

// Consumer identifies a holder of values resolved from variables: one registry
// entry decoded into one configuration type.
type Consumer struct {
	Entry  registry.ID
	Config string // configuration type, e.g. reflect.Type.String()
}

// Resolution reads variables on behalf of one consumer and remembers every
// requested name and its outcome, including unresolved names.
type Resolution interface {
	// Get behaves exactly like Registry.Get.
	Get(ctx context.Context, name string) (string, error)
	// Commit replaces what the registry remembers for the consumer with the
	// outcomes this resolution observed.
	Commit()
}

// Tracker is implemented by a Registry that records consumer variable lookups
// so entries can be re-applied when a resolved outcome changes.
type Tracker interface {
	Resolve(consumer Consumer) Resolution
	Forget(entry registry.ID)
}

// Scope collects resolutions opened while a listener handles one entry event so
// they can be committed when the listener accepts or discarded on failure.
type Scope struct {
	resolutions []Resolution
	mu          sync.Mutex
}

// NewScope creates a resolution scope for one listener dispatch.
func NewScope() *Scope {
	return &Scope{}
}

// Add registers a resolution opened during this dispatch.
func (s *Scope) Add(res Resolution) {
	if s == nil || res == nil {
		return
	}
	s.mu.Lock()
	s.resolutions = append(s.resolutions, res)
	s.mu.Unlock()
}

// Commit commits every resolution registered with this scope.
func (s *Scope) Commit() {
	if s == nil {
		return
	}
	s.mu.Lock()
	resolutions := s.resolutions
	s.resolutions = nil
	s.mu.Unlock()

	for _, res := range resolutions {
		res.Commit()
	}
}

// Discard drops all uncommitted resolutions registered with this scope.
func (s *Scope) Discard() {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.resolutions = nil
	s.mu.Unlock()
}

type scopeContextKey struct{}

// WithScope attaches a resolution scope to ctx for a single listener dispatch.
func WithScope(ctx context.Context, scope *Scope) context.Context {
	if ctx == nil || scope == nil {
		return ctx
	}
	return context.WithValue(ctx, scopeContextKey{}, scope)
}

// GetScope returns the resolution scope attached to ctx, or nil when none is active.
func GetScope(ctx context.Context) *Scope {
	if ctx == nil {
		return nil
	}
	scope, _ := ctx.Value(scopeContextKey{}).(*Scope)
	return scope
}
