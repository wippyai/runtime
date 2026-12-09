// SPDX-License-Identifier: MPL-2.0

package native

import "io"

// pseudoTerminal is the parent side of a child started on a pseudo-terminal.
// Reads return what the child draws, writes are the child's keyboard input,
// and Close releases the terminal. A backend that creates the child itself,
// instead of through os/exec, also implements processWaitOwner.
type pseudoTerminal interface {
	io.ReadWriteCloser
	Resize(width, height int) error
}
