// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"bufio"
	"context"
	"io"
	"os"
	"runtime"
	"sync"

	"golang.org/x/term"
)

// Windows consoles deliver native input records to the event reader. Keep
// their stream reads on the descriptor. Unix terminals and redirected inputs
// use a shared byte cursor.
func hostStreamInput(file *os.File) io.Reader {
	if file == nil {
		return nil
	}
	stream := &streamInput{source: file}
	if term.IsTerminal(int(file.Fd())) {
		if runtime.GOOS == "windows" {
			return file
		}
		stream.reading = make(chan struct{}, 1)
	}
	return stream
}

// All stream consumers on this host share the same cursor, including WASI.
// Byte reads stay unbuffered until a line read needs lookahead.
type streamInput struct {
	source   io.Reader
	buffered *bufio.Reader
	reading  chan struct{}
	mu       sync.Mutex
}

// A raw event session must be able to cancel while waiting for a line read.
// Redirected streams have no event sessions and use the ordinary mutex.
func (r *streamInput) lock() {
	if r.reading == nil {
		r.mu.Lock()
		return
	}
	r.reading <- struct{}{}
}

func (r *streamInput) unlock() {
	if r.reading == nil {
		r.mu.Unlock()
		return
	}
	<-r.reading
}

func (r *streamInput) Read(p []byte) (int, error) {
	r.lock()
	defer r.unlock()
	if r.buffered == nil {
		return r.source.Read(p)
	}
	return r.buffered.Read(p)
}

func (r *streamInput) ReadString(delim byte) (string, error) {
	r.lock()
	defer r.unlock()
	if r.buffered == nil {
		r.buffered = bufio.NewReader(r.source)
	}
	return r.buffered.ReadString(delim)
}

// eventStream drains any line read-ahead before waiting on the physical
// descriptor. Stop can cancel both the wait for the cursor and the native read.
type eventStream struct {
	terminalInputReader
	ctx   context.Context
	input *streamInput
}

func (s *eventStream) Read(p []byte) (int, error) {
	select {
	case s.input.reading <- struct{}{}:
		defer func() { <-s.input.reading }()
	case <-s.ctx.Done():
		return 0, s.ctx.Err()
	}
	if err := s.ctx.Err(); err != nil {
		return 0, err
	}
	if b := s.input.buffered; b != nil && b.Buffered() > 0 {
		return b.Read(p)
	}
	return s.terminalInputReader.Read(p)
}
