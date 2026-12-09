// SPDX-License-Identifier: MPL-2.0

//go:build windows

package terminal

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	execapi "github.com/wippyai/runtime/api/service/exec"
	tty "github.com/wippyai/runtime/api/tty"
	"github.com/wippyai/runtime/service/exec/native"
	"go.uber.org/zap"
)

// consoleSizeHelperEnv makes the test binary run as a console program that
// reports the size events of an InputReader on its console.
const consoleSizeHelperEnv = "WIPPY_TERMINAL_CONSOLE_SIZE_HELPER"

var consoleControl = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-_]`)

func TestMain(m *testing.M) {
	if os.Getenv(consoleSizeHelperEnv) == "1" {
		os.Exit(reportConsoleSizes())
	}
	os.Exit(m.Run())
}

// reportConsoleSizes prints every start and resize event as one word, since
// the console host may draw spaces as cursor movement.
func reportConsoleSizes() int {
	reader := NewEventInputReader(os.Stdin, os.Stdout, nil, func(event tty.Event) {
		if event.Type == "start" || event.Type == "resize" {
			fmt.Fprintf(os.Stdout, "size-event:%s:%dx%d\r\n", event.Type, event.Width, event.Height)
		}
	})
	if err := reader.Start(); err != nil {
		fmt.Fprintf(os.Stdout, "size-helper-failed:%v\r\n", err)
		return 2
	}
	<-reader.Done()
	return 0
}

func TestConsoleResizeReachesInputReader(t *testing.T) {
	executable, err := os.Executable()
	require.NoError(t, err)
	executor := native.NewNativeExecutor(zap.NewNop(), &execapi.NativeExecutorConfig{})
	handle, err := executor.NewProcess("'"+executable+"'", execapi.ProcessOptions{
		Env: map[string]string{consoleSizeHelperEnv: "1", "PATH": os.Getenv("PATH")},
		PTY: &execapi.PTYOptions{Width: 100, Height: 30},
	})
	require.NoError(t, err)
	process, ok := handle.(execapi.PTYProcess)
	require.True(t, ok)
	require.NoError(t, process.Start())
	t.Cleanup(func() {
		_ = process.Signal(int(syscall.SIGKILL))
		_ = process.Wait()
	})

	chunks := make(chan string, 64)
	go func() {
		stdout := process.Stdout()
		buffer := make([]byte, 4096)
		for {
			n, readErr := stdout.Read(buffer)
			if n > 0 {
				chunks <- string(buffer[:n])
			}
			if readErr != nil {
				close(chunks)
				return
			}
		}
	}()
	var drawn strings.Builder
	waitFor := func(line string) {
		t.Helper()
		deadline := time.After(30 * time.Second)
		for !strings.Contains(consoleControl.ReplaceAllString(drawn.String(), ""), line) {
			select {
			case chunk, open := <-chunks:
				if !open {
					t.Fatalf("console output ended before %s: %q", line, drawn.String())
				}
				drawn.WriteString(chunk)
			case <-deadline:
				t.Fatalf("console never showed %s: %q", line, drawn.String())
			}
		}
	}

	waitFor("size-event:start:100x30")
	require.NoError(t, process.Resize(120, 40))
	waitFor("size-event:resize:120x40")
}
