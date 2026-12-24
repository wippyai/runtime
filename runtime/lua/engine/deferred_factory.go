// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"sync"
	"sync/atomic"

	"github.com/wippyai/runtime/api/process"
)

// deferredFactory builds its factory on the first process creation. Concurrent
// first callers share one build. A failed build is retried by the next call.
type deferredFactory struct {
	build func() (process.FactoryFunc, error)
	built atomic.Pointer[process.FactoryFunc]
	mu    sync.Mutex
}

func (d *deferredFactory) create() (process.Process, error) {
	create, err := d.factory()
	if err != nil {
		return nil, err
	}
	return create()
}

func (d *deferredFactory) factory() (process.FactoryFunc, error) {
	if built := d.built.Load(); built != nil {
		return *built, nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if built := d.built.Load(); built != nil {
		return *built, nil
	}
	create, err := d.build()
	if err != nil {
		return nil, err
	}
	d.built.Store(&create)
	return create, nil
}
