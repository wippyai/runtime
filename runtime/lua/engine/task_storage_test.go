// SPDX-License-Identifier: MPL-2.0

package engine

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestExecutionReleasesTaskStorage(t *testing.T) {
	p := newSubscriptionMatrixProcess(t)
	defer p.Close()
	task := p.mainTask
	require.NotNil(t, task)
	p.channelQueue = NewTaskQueue()
	for _, q := range []*TaskQueue{p.queue, p.channelQueue} {
		q.Push(task)
		q.Push(task)
		q.Drain()
		q.Push(task)
	}
	p.externalTasks = append(p.externalTasks, task, task)
	p.outTasks = p.externalTasks[:1]
	p.yieldBuf = append(p.yieldBuf, task, task)
	p.yieldBuf = p.yieldBuf[:1]
	p.clearExecution()
	for name, buf := range map[string][]*Task{
		"threads": p.threads, "yield": p.yieldBuf, "external": p.externalTasks, "out": p.outTasks,
		"queue": p.queue.drainBuf, "channel": p.channelQueue.drainBuf,
	} {
		require.Empty(t, buf, name)
		for _, slot := range buf[:cap(buf)] {
			require.Nil(t, slot, name)
		}
	}
}
