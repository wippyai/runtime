// SPDX-License-Identifier: MPL-2.0

//go:build windows

package terminal

import (
	"fmt"
	"os"

	"golang.org/x/sys/windows"
	xterm "golang.org/x/term"
)

// terminalSize reports the window size of the console stdin is attached to.
// A console reports its size through the active screen buffer, CONOUT$; the
// input handle has none, and stdout may be redirected away from the console.
func terminalSize(_ *os.File) (int, int, error) {
	name, err := windows.UTF16PtrFromString("CONOUT$")
	if err != nil {
		return 0, 0, err
	}
	buffer, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		return 0, 0, fmt.Errorf("open console screen buffer: %w", err)
	}
	defer windows.CloseHandle(buffer) //nolint:errcheck
	return xterm.GetSize(int(buffer))
}
