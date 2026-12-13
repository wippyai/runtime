// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"bufio"
	"context"
	"io"
	"os"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/term"
)

// Stream readers share one cursor. Windows events use native records and
// discard previously unread console input when their session starts.
func hostStreamInput(file *os.File) io.Reader {
	if file == nil {
		return nil
	}
	var isTerminal bool
	if conn, err := file.SyscallConn(); err == nil {
		// File.Fd disassociates pollable files and can disable deadlines.
		_ = conn.Control(func(fd uintptr) {
			isTerminal = term.IsTerminal(int(fd))
		})
	}
	stream := &streamInput{
		source:         file,
		windowsConsole: isTerminal && runtime.GOOS == "windows",
	}
	if isTerminal && runtime.GOOS != "windows" {
		stream.reading = make(chan struct{}, 1)
	}
	return stream
}

// All stream consumers on this host share the same cursor, including WASI.
type streamInput struct {
	source           io.Reader
	buffered         *bufio.Reader
	reading          chan struct{}
	mu               sync.Mutex
	readSize         int
	discardLookahead atomic.Bool
	windowsConsole   bool
}

// streamSource limits refills during a byte read to the caller's requested
// size. Using the same bufio reader keeps its pending errors in stream order.
type streamSource struct{ input *streamInput }

func (s streamSource) Read(p []byte) (int, error) {
	if n := s.input.readSize; n > 0 {
		p = p[:min(len(p), n)]
	}
	return s.input.source.Read(p)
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

func (r *streamInput) clearDiscardedInput() {
	if r.windowsConsole && r.discardLookahead.Swap(false) && r.buffered != nil {
		r.buffered.Reset(streamSource{input: r})
	}
}

func (r *streamInput) Read(p []byte) (int, error) {
	r.lock()
	defer r.unlock()
	r.clearDiscardedInput()
	if r.buffered == nil {
		return r.source.Read(p)
	}
	if !r.windowsConsole {
		return r.buffered.Read(p)
	}
	r.readSize = len(p)
	n, err := r.buffered.Read(p)
	r.readSize = 0
	return n, err
}

func (r *streamInput) ReadString(delim byte) (string, error) {
	r.lock()
	defer r.unlock()
	r.clearDiscardedInput()
	if r.buffered == nil {
		source := r.source
		if r.windowsConsole {
			source = streamSource{input: r}
		}
		r.buffered = bufio.NewReader(source)
	}
	return r.buffered.ReadString(delim)
}

// SetReadDeadline forwards the deadline while a read owns the cursor.
func (r *streamInput) SetReadDeadline(deadline time.Time) error {
	if source, ok := r.source.(interface{ SetReadDeadline(time.Time) error }); ok {
		return source.SetReadDeadline(deadline)
	}
	return os.ErrNoDeadline
}

// SetDeadline forwards a deadline without waiting behind an in-flight read.
func (r *streamInput) SetDeadline(deadline time.Time) error {
	if source, ok := r.source.(interface{ SetDeadline(time.Time) error }); ok {
		return source.SetDeadline(deadline)
	}
	return os.ErrNoDeadline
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
