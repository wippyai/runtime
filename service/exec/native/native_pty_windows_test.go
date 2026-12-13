// SPDX-License-Identifier: MPL-2.0

//go:build windows

package native

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/wippyai/runtime/api/service/exec"
	"go.uber.org/zap"
	"golang.org/x/sys/windows"
)

const conPTYTestTimeout = 30 * time.Second

var consoleControl = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07\x1b]*(\x07|\x1b\\)|\x1b[@-_]`)

// consoleOutput collects what a pseudoconsole child draws until the stream
// ends.
type consoleOutput struct {
	chunks chan string
	ended  chan error
	text   strings.Builder
}

func readConsole(stream io.Reader) *consoleOutput {
	output := &consoleOutput{chunks: make(chan string, 64), ended: make(chan error, 1)}
	go func() {
		buffer := make([]byte, 4096)
		for {
			n, err := stream.Read(buffer)
			if n > 0 {
				output.chunks <- string(buffer[:n])
			}
			if err != nil {
				output.ended <- err
				close(output.chunks)
				return
			}
		}
	}()
	return output
}

// waitFor reads until match reports true for the text drawn so far, with
// control sequences removed.
func (o *consoleOutput) waitFor(t *testing.T, what string, match func(string) bool) {
	t.Helper()
	deadline := time.After(conPTYTestTimeout)
	for !match(consoleControl.ReplaceAllString(o.text.String(), "")) {
		select {
		case chunk, ok := <-o.chunks:
			if !ok {
				t.Fatalf("console output ended before %s: %q", what, o.text.String())
			}
			o.text.WriteString(chunk)
		case <-deadline:
			t.Fatalf("console never showed %s: %q", what, o.text.String())
		}
	}
}

// waitEnd drains the output until the stream ends.
func (o *consoleOutput) waitEnd(t *testing.T) {
	t.Helper()
	deadline := time.After(conPTYTestTimeout)
	for {
		select {
		case chunk, ok := <-o.chunks:
			if ok {
				o.text.WriteString(chunk)
				continue
			}
			err := <-o.ended
			require.True(t, errors.Is(err, io.EOF) || errors.Is(err, os.ErrClosed), "console output ended with %v", err)
			return
		case <-deadline:
			t.Fatal("console output never ended")
		}
	}
}

func startConPTY(t *testing.T, command string, width, height int) *ptyProcess {
	t.Helper()
	executor := NewNativeExecutor(zap.NewNop(), &exec.NativeExecutorConfig{})
	handle, err := executor.NewProcess(command, exec.ProcessOptions{
		Env: map[string]string{"PATH": os.Getenv("PATH")},
		PTY: &exec.PTYOptions{Width: width, Height: height},
	})
	require.NoError(t, err)
	process, ok := handle.(*ptyProcess)
	require.True(t, ok)
	require.NoError(t, process.Start())
	t.Cleanup(process.Stop)
	return process
}

func waitProcess(t *testing.T, process *ptyProcess) error {
	t.Helper()
	waited := make(chan error, 1)
	go func() { waited <- process.Wait() }()
	select {
	case err := <-waited:
		return err
	case <-time.After(conPTYTestTimeout):
		t.Fatal("pseudoconsole child was never reaped")
		return nil
	}
}

func TestConPTYEchoesInput(t *testing.T) {
	process := startConPTY(t, "cmd", 80, 24)
	pid, err := process.Pid()
	require.NoError(t, err)
	require.Positive(t, pid)
	output := readConsole(process.Stdout())

	// The empty substring expansion keeps the typed line distinct from the
	// line the shell prints.
	require.NoError(t, process.WriteStdin([]byte("echo conpty-%CD:~0,0%echo\r\n")))
	output.waitFor(t, "the echoed line", func(text string) bool { return strings.Contains(text, "conpty-echo") })

	require.NoError(t, process.WriteStdin([]byte("exit\r\n")))
	require.NoError(t, waitProcess(t, process))
	output.waitEnd(t)
}

func TestConPTYStartsWithSizeAndResizes(t *testing.T) {
	exe, err := os.Executable()
	require.NoError(t, err)
	command := `"` + filepath.ToSlash(exe) + `" -test.run=^TestConPTYSizeProbe$ conpty-size-probe`
	process := startConPTY(t, command, 100, 30)
	output := readConsole(process.Stdout())
	output.waitFor(t, "child to verify the initial size", func(text string) bool {
		return strings.Contains(text, "initial size verified")
	})

	require.NoError(t, process.Resize(120, 40))
	output.waitFor(t, "the child to observe 120x40", func(text string) bool {
		return strings.Contains(text, "console resized to 120x40")
	})
	waitErr := waitProcess(t, process)
	output.waitEnd(t)
	require.NoError(t, waitErr, "%s", output.text.String())
}

func TestConPTYSizeProbe(t *testing.T) {
	if flag.Arg(0) != "conpty-size-probe" {
		t.Skip("invoked inside the pseudoconsole by the resize test")
	}

	handle := windows.Handle(os.Stdout.Fd())
	var initial windows.ConsoleScreenBufferInfo
	require.NoError(t, windows.GetConsoleScreenBufferInfo(handle, &initial))
	require.Equal(t, windows.Coord{X: 100, Y: 30}, initial.Size)
	fmt.Println("initial size verified")

	// A resize can repaint the old screen. Read the geometry from the child
	// console itself so the observation is independent of VT redraw timing.
	last := initial.Size
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		var resized windows.ConsoleScreenBufferInfo
		require.NoError(c, windows.GetConsoleScreenBufferInfo(handle, &resized))
		if resized.Size != last {
			fmt.Printf("console resized to %dx%d\n", resized.Size.X, resized.Size.Y)
			last = resized.Size
		}
		require.Equal(c, windows.Coord{X: 120, Y: 40}, resized.Size)
	}, conPTYTestTimeout, 10*time.Millisecond)
}

func TestConPTYReportsExitCode(t *testing.T) {
	process := startConPTY(t, "cmd /c exit 7", 80, 24)
	output := readConsole(process.Stdout())

	err := waitProcess(t, process)
	var exitErr *ExitError
	require.ErrorAs(t, err, &exitErr)
	require.Equal(t, 7, exitErr.Code)
	output.waitEnd(t)
}

func TestConPTYWaitReleasesUnreadConsole(t *testing.T) {
	process := startConPTY(t, "cmd /c echo unread", 80, 24)
	require.NoError(t, waitProcess(t, process))
	require.ErrorIs(t, process.Resize(100, 30), os.ErrClosed)
}

func TestConPTYStopEndsOutput(t *testing.T) {
	process := startConPTY(t, "cmd", 80, 24)
	output := readConsole(process.Stdout())
	process.Stop()
	_ = waitProcess(t, process)
	output.waitEnd(t)
}

func TestConPTYRejectsSizeBeyondConsoleCoordinates(t *testing.T) {
	process := startConPTY(t, "cmd", 80, 24)
	require.ErrorIs(t, process.Resize(40000, 1), exec.ErrInvalidPTYSize)
}

func TestConPTYResolvesExecutableInChildWorkDir(t *testing.T) {
	dir := t.TempDir()
	exe, err := os.Executable()
	require.NoError(t, err)
	data, err := os.ReadFile(exe)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(dir, "child-test.exe"), data, 0700))
	for _, command := range []string{"./child-test.exe", "./child-test"} {
		t.Run(command, func(t *testing.T) {
			executor := NewNativeExecutor(zap.NewNop(), &exec.NativeExecutorConfig{})
			handle, err := executor.NewProcess(command+" -test.run=^TestConPTYChildWorkingDirectory$", exec.ProcessOptions{
				Env: map[string]string{"CONPTY_EXPECT_DIR": dir}, WorkDir: dir, PTY: &exec.PTYOptions{Width: 80, Height: 24},
			})
			require.NoError(t, err)
			process := handle.(*ptyProcess)
			require.NoError(t, process.Start())
			t.Cleanup(process.Stop)
			output := readConsole(process.Stdout())
			waitErr := waitProcess(t, process)
			output.waitEnd(t)
			require.NoError(t, waitErr, "%s", output.text.String())
		})
	}
}

func TestConPTYChildWorkingDirectory(t *testing.T) {
	want := os.Getenv("CONPTY_EXPECT_DIR")
	if want == "" {
		t.Skip("invoked by the working-directory test")
	}
	got, err := os.Getwd()
	require.NoError(t, err)
	require.True(t, strings.EqualFold(want, got), "expected working directory %q, got %q", want, got)
}
