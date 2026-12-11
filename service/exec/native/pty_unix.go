// SPDX-License-Identifier: MPL-2.0

//go:build !windows

package native

import (
	"errors"
	"os"
	"os/exec"

	"github.com/creack/pty"
	execapi "github.com/wippyai/runtime/api/service/exec"
)

// ptyMaster is the master side of a Unix pseudo-terminal. The child is an
// os/exec command, so its reap stays with exec.Cmd.Wait.
type ptyMaster struct{ *os.File }

func (m ptyMaster) Resize(width, height int) error {
	return pty.Setsize(m.File, &pty.Winsize{Cols: uint16(width), Rows: uint16(height)})
}

// startPseudoTerminal starts cmd as the session leader of a new
// pseudo-terminal of the given size and returns its master and the child pid.
func startPseudoTerminal(cmd *exec.Cmd, width, height int) (pseudoTerminal, int, error) {
	master, err := pty.StartWithSize(cmd, &pty.Winsize{Cols: uint16(width), Rows: uint16(height)})
	if err != nil {
		if errors.Is(err, pty.ErrUnsupported) {
			return nil, 0, execapi.ErrPTYUnavailable.WithCause(err)
		}
		return nil, 0, err
	}
	return ptyMaster{master}, cmd.Process.Pid, nil
}
