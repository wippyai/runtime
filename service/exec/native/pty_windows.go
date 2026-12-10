// SPDX-License-Identifier: MPL-2.0

//go:build windows

package native

import (
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"unicode/utf16"
	"unsafe"

	execapi "github.com/wippyai/runtime/api/service/exec"
	"golang.org/x/sys/windows"
)

var (
	kernel32                      = windows.NewLazySystemDLL("kernel32.dll")
	procCreatePseudoConsole       = kernel32.NewProc("CreatePseudoConsole")
	procUpdateProcThreadAttribute = kernel32.NewProc("UpdateProcThreadAttribute")
)

// conPTY is a Windows pseudoconsole and the child attached to it. The child is
// created with CreateProcess rather than os/exec, because os/exec cannot attach
// a pseudoconsole, so conPTY owns the process handle and its reap.
//
// The console host keeps the output pipe open after the child exits, so the
// reader sees end of file only once the pseudoconsole is closed. WaitProcess
// closes it as soon as the child is gone; the reader then drains the final
// frame and reaches end of file.
type conPTY struct {
	input    *os.File
	output   *os.File
	console  windows.Handle
	process  windows.Handle
	closeErr error
	mu       sync.RWMutex
	close    sync.Once
	released bool
}

var _ processWaitOwner = (*conPTY)(nil)

// startPseudoTerminal creates a pseudoconsole of the given size and starts cmd
// attached to it. It returns the console and the child pid.
func startPseudoTerminal(cmd *exec.Cmd, width, height int) (pseudoTerminal, int, error) {
	if cmd.Err != nil {
		return nil, 0, cmd.Err
	}
	if err := procCreatePseudoConsole.Find(); err != nil {
		return nil, 0, execapi.ErrPTYUnavailable.WithCause(err)
	}
	size, err := consoleSize(width, height)
	if err != nil {
		return nil, 0, err
	}
	environment, err := environmentBlock(cmd.Environ())
	if err != nil {
		return nil, 0, err
	}

	inputRead, inputWrite, err := os.Pipe()
	if err != nil {
		return nil, 0, err
	}
	outputRead, outputWrite, err := os.Pipe()
	if err != nil {
		_ = inputRead.Close()
		_ = inputWrite.Close()
		return nil, 0, err
	}
	var console windows.Handle
	err = windows.CreatePseudoConsole(size, windows.Handle(inputRead.Fd()), windows.Handle(outputWrite.Fd()), 0, &console)
	// The console host holds its own duplicates of these ends. The parent's
	// copies would keep the pipes open past the console's lifetime.
	_ = inputRead.Close()
	_ = outputWrite.Close()
	if err != nil {
		_ = inputWrite.Close()
		_ = outputRead.Close()
		return nil, 0, execapi.ErrPTYUnavailable.WithCause(fmt.Errorf("create pseudoconsole: %w", err))
	}
	terminal := &conPTY{input: inputWrite, output: outputRead, console: console}

	process, pid, err := createConsoleProcess(cmd, console, environment)
	if err != nil {
		_ = terminal.Close()
		return nil, 0, err
	}
	terminal.process = process
	return terminal, pid, nil
}

// consoleExecutable resolves a relative command from the child's working
// directory before CreateProcess interprets the application in the parent.
func consoleExecutable(path, dir string) (string, error) {
	if path == "" {
		return "", exec.ErrNotFound
	}
	if dir != "" && !filepath.IsAbs(path) {
		base, err := filepath.Abs(dir)
		if err != nil {
			return "", err
		}
		volume := filepath.VolumeName(path)
		switch {
		case os.IsPathSeparator(path[0]):
			path = filepath.VolumeName(base) + path
		case volume == "":
			path = filepath.Join(base, path)
		case len(path) == len(volume):
			return "", &os.PathError{Op: "resolve executable", Path: path, Err: os.ErrInvalid}
		case strings.EqualFold(volume, filepath.VolumeName(base)):
			path = filepath.Join(base, path[len(volume):])
		}
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return exec.LookPath(absolute)
}

// createConsoleProcess starts cmd attached to console.
func createConsoleProcess(cmd *exec.Cmd, console windows.Handle, environment []uint16) (windows.Handle, int, error) {
	path, err := consoleExecutable(cmd.Path, cmd.Dir)
	if err != nil {
		return 0, 0, err
	}
	application, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return 0, 0, fmt.Errorf("encode executable path: %w", err)
	}
	commandLine, err := windows.UTF16FromString(windows.ComposeCommandLine(cmd.Args))
	if err != nil {
		return 0, 0, fmt.Errorf("encode command line: %w", err)
	}
	var workDir *uint16
	if cmd.Dir != "" {
		workDir, err = windows.UTF16PtrFromString(cmd.Dir)
		if err != nil {
			return 0, 0, fmt.Errorf("encode working directory: %w", err)
		}
	}
	attributes, err := windows.NewProcThreadAttributeList(1)
	if err != nil {
		return 0, 0, fmt.Errorf("create launch attribute list: %w", err)
	}
	defer attributes.Delete()
	// The attribute value is the console handle itself, not a pointer to it.
	if r, _, callErr := procUpdateProcThreadAttribute.Call(
		uintptr(unsafe.Pointer(attributes.List())), 0,
		windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE, uintptr(console), unsafe.Sizeof(console),
		0, 0,
	); r == 0 {
		return 0, 0, fmt.Errorf("attach pseudoconsole: %w", callErr)
	}
	// Invalid standard handles keep the child on the pseudoconsole even when
	// this process has its own standard streams redirected.
	startup := windows.StartupInfoEx{
		StartupInfo: windows.StartupInfo{
			Cb:        uint32(unsafe.Sizeof(windows.StartupInfoEx{})),
			Flags:     windows.STARTF_USESTDHANDLES,
			StdInput:  windows.InvalidHandle,
			StdOutput: windows.InvalidHandle,
			StdErr:    windows.InvalidHandle,
		},
		ProcThreadAttributeList: attributes.List(),
	}
	var info windows.ProcessInformation
	flags := uint32(windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT)
	if err := windows.CreateProcess(application, &commandLine[0], nil, nil, false, flags,
		&environment[0], workDir, &startup.StartupInfo, &info); err != nil {
		return 0, 0, &os.PathError{Op: "CreateProcess", Path: cmd.Path, Err: err}
	}
	_ = windows.CloseHandle(info.Thread)
	return info.Process, int(info.ProcessId), nil
}

// consoleSize converts a terminal size to console coordinates, which are
// signed 16-bit.
func consoleSize(width, height int) (windows.Coord, error) {
	if width > math.MaxInt16 || height > math.MaxInt16 {
		return windows.Coord{}, execapi.ErrInvalidPTYSize
	}
	return windows.Coord{X: int16(width), Y: int16(height)}, nil
}

// environmentBlock encodes env as a CreateProcess Unicode environment block.
func environmentBlock(env []string) ([]uint16, error) {
	block := make([]uint16, 0, 1024)
	for _, entry := range env {
		if strings.IndexByte(entry, 0) >= 0 {
			return nil, errors.New("environment entry contains NUL")
		}
		block = append(block, utf16.Encode([]rune(entry))...)
		block = append(block, 0)
	}
	if len(block) == 0 {
		block = append(block, 0)
	}
	return append(block, 0), nil
}

func (c *conPTY) Read(p []byte) (int, error) { return c.output.Read(p) }

func (c *conPTY) Write(p []byte) (int, error) { return c.input.Write(p) }

// Resize changes the pseudoconsole size. The child receives it as a window
// buffer size event.
func (c *conPTY) Resize(width, height int) error {
	size, err := consoleSize(width, height)
	if err != nil {
		return err
	}
	c.mu.RLock()
	defer c.mu.RUnlock()
	if c.released {
		return os.ErrClosed
	}
	return windows.ResizePseudoConsole(c.console, size)
}

// WaitProcess waits for the child to exit, releases its handle and closes the
// pseudoconsole so the reader reaches end of file after the final frame.
func (c *conPTY) WaitProcess() error {
	event, err := windows.WaitForSingleObject(c.process, windows.INFINITE)
	if err != nil {
		return os.NewSyscallError("WaitForSingleObject", err)
	}
	if event != windows.WAIT_OBJECT_0 {
		return fmt.Errorf("unexpected process wait status %d", event)
	}
	var code uint32
	codeErr := windows.GetExitCodeProcess(c.process, &code)
	_ = windows.CloseHandle(c.process)
	// ClosePseudoConsole may wait for the reader to drain the final frame, so
	// it runs beside the reader rather than ahead of Wait's return.
	go c.releaseConsole()
	if codeErr != nil {
		return os.NewSyscallError("GetExitCodeProcess", codeErr)
	}
	if code != 0 {
		return &ExitError{Code: int(code)}
	}
	return nil
}

// releaseConsole closes the pseudoconsole once. Resize holds the read lock
// across its use of the handle, so the handle is never used after it closes.
func (c *conPTY) releaseConsole() {
	c.mu.Lock()
	if c.released {
		c.mu.Unlock()
		return
	}
	c.released = true
	c.mu.Unlock()
	windows.ClosePseudoConsole(c.console)
}

// Close closes the parent's pipe ends and the pseudoconsole. Closing the output
// end lets ClosePseudoConsole finish even when nobody drains the final frame.
func (c *conPTY) Close() error {
	c.close.Do(func() {
		released := make(chan struct{})
		go func() {
			c.releaseConsole()
			close(released)
		}()
		c.closeErr = errors.Join(c.input.Close(), c.output.Close())
		<-released
	})
	return c.closeErr
}
