// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package terminal

import (
	"os"

	xterm "golang.org/x/term"
)

// terminalSize reports the size of the terminal stdin is attached to.
func terminalSize(stdin *os.File) (int, int, error) {
	return xterm.GetSize(int(stdin.Fd()))
}
