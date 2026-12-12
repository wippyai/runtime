// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"bufio"
	"io"
	"os"
	"sync"

	"golang.org/x/term"
)

// Interactive input also feeds the raw terminal event reader. Leave bytes
// after a line on the descriptor so that switching input modes preserves them.
func hostStreamInput(file *os.File) io.Reader {
	if file == nil {
		return nil
	}
	if term.IsTerminal(int(file.Fd())) {
		return file
	}
	return &redirectedInput{source: file}
}

// All stream consumers on this host share the same cursor, including WASI.
// Byte reads stay unbuffered until a line read needs lookahead.
type redirectedInput struct {
	source   io.Reader
	buffered *bufio.Reader
	mu       sync.Mutex
}

func (r *redirectedInput) Read(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buffered == nil {
		return r.source.Read(p)
	}
	return r.buffered.Read(p)
}

func (r *redirectedInput) ReadString(delim byte) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.buffered == nil {
		r.buffered = bufio.NewReader(r.source)
	}
	return r.buffered.ReadString(delim)
}
