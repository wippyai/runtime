// SPDX-License-Identifier: MPL-2.0

//go:build unix

package native

import (
	"io"
	osexec "os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/service/exec"
	"go.uber.org/zap"
)

func TestPTYProcessRefusesCloseStdin(t *testing.T) {
	executor := NewNativeExecutor(zap.NewNop(), &exec.NativeExecutorConfig{})
	process, err := executor.NewProcess("cat", exec.ProcessOptions{PTY: &exec.PTYOptions{Width: 80, Height: 24}})
	require.NoError(t, err)
	require.NoError(t, process.Start())
	closer, ok := process.(exec.StdinCloser)
	require.True(t, ok)
	require.ErrorIs(t, closer.CloseStdin(), ErrStdinPTY)
	require.NoError(t, process.Signal(int(syscall.SIGKILL)))
	_ = process.Wait()
}

func TestPTYWaitReleasesMasterFile(t *testing.T) {
	executor := NewNativeExecutor(zap.NewNop(), &exec.NativeExecutorConfig{})
	handle, err := executor.NewProcess("true", exec.ProcessOptions{PTY: &exec.PTYOptions{}})
	require.NoError(t, err)
	process := handle.(*ptyProcess)
	require.NoError(t, process.Start())
	master, ok := process.terminal.(ptyMaster)
	require.True(t, ok)
	require.NoError(t, process.Wait())
	_, err = master.Stat()
	require.Error(t, err, "Wait must release a PTY master even when no stdout stream was acquired")
}

func TestPTYWaitLeavesAcquiredOutputForCallerToDrain(t *testing.T) {
	executor := NewNativeExecutor(zap.NewNop(), &exec.NativeExecutorConfig{})
	handle, err := executor.NewProcess("sh -c 'printf final-frame'", exec.ProcessOptions{PTY: &exec.PTYOptions{}})
	require.NoError(t, err)
	process := handle.(*ptyProcess)
	require.NoError(t, process.Start())
	output := process.Stdout()
	require.NotNil(t, output)
	// A PTY child may wait for its output to be drained before it exits (as
	// macOS does). The reader owns the master, so drain it while waiting.
	drained := make(chan []byte, 1)
	go func() {
		payload, _ := io.ReadAll(output)
		drained <- payload
	}()
	waited := make(chan error, 1)
	go func() { waited <- process.Wait() }()
	select {
	case waitErr := <-waited:
		require.NoError(t, waitErr)
	case <-time.After(5 * time.Second):
		state, _ := osexec.CommandContext(t.Context(), "ps", "-p", strconv.Itoa(process.pid), "-o", "pid,ppid,stat,command").CombinedOutput()
		process.Stop()
		t.Fatalf("PTY child did not exit: %s", state)
	}
	var payload []byte
	select {
	case payload = <-drained:
	case <-time.After(5 * time.Second):
		_ = output.Close()
		t.Fatal("PTY output did not finish draining")
	}
	require.Contains(t, string(payload), "final-frame")
	_, err = process.terminal.(ptyMaster).Stat()
	require.NoError(t, err, "Wait must not close an acquired PTY master")
	require.NoError(t, output.Close())
}
