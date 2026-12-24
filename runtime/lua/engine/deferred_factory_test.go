// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"errors"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/process"
)

func TestDeferredFactoryRetriesFailureAndSharesSuccessfulBuild(t *testing.T) {
	buildErr := errors.New("first build failed")
	createErr := errors.New("process creation failed")
	var builds, calls atomic.Int32
	d := deferredFactory{build: func() (process.FactoryFunc, error) {
		if builds.Add(1) == 1 {
			return nil, buildErr
		}
		return func() (process.Process, error) {
			calls.Add(1)
			return nil, createErr
		}, nil
	}}

	_, err := d.create()
	require.ErrorIs(t, err, buildErr)
	require.Zero(t, calls.Load())

	// A failed build must be retried. A failed process creation must not
	// discard a successfully built factory, even with simultaneous callers.
	const workers = 32
	start := make(chan struct{})
	results := make(chan error, workers)
	for range workers {
		go func() {
			<-start
			_, err := d.create()
			results <- err
		}()
	}
	close(start)
	for range workers {
		require.ErrorIs(t, <-results, createErr)
	}
	require.Equal(t, int32(2), builds.Load())
	require.Equal(t, int32(workers), calls.Load())
}
