// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestHostStreamInputSharesLineAndByteReads(t *testing.T) {
	in, out, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer in.Close()
	if _, err = io.WriteString(out, "Xfirst\nnext\nlast"); err != nil {
		out.Close()
		t.Fatal(err)
	}
	if err := out.Close(); err != nil {
		t.Fatal(err)
	}
	stream, ok := hostStreamInput(in).(*streamInput)
	if !ok {
		t.Fatal("expected redirected stdin for a pipe")
	}
	head := make([]byte, 1)
	if _, err := io.ReadFull(stream, head); err != nil || string(head) != "X" || stream.buffered != nil {
		t.Fatalf("byte read before first line = %q, %v", head, err)
	}
	line, err := stream.ReadString('\n')
	if line != "first\n" || err != nil {
		t.Fatalf("first line = %q, %v", line, err)
	}
	tail := make([]byte, 9)
	if _, err := io.ReadFull(stream, tail); err != nil || string(tail) != "next\nlast" {
		t.Fatalf("remaining bytes = %q, %v", tail, err)
	}
}

func TestRedirectedInputConcurrentLines(t *testing.T) {
	const count = 32
	stream := &streamInput{source: strings.NewReader(strings.Repeat("line\n", count))}
	var done sync.WaitGroup
	for range count {
		done.Go(func() {
			if line, err := stream.ReadString('\n'); err != nil || line != "line\n" {
				t.Errorf("line = %q, %v", line, err)
			}
		})
	}
	done.Wait()
	if n, err := stream.Read(make([]byte, 1)); n != 0 || !errors.Is(err, io.EOF) {
		t.Errorf("end of input = %d, %v", n, err)
	}
}

func BenchmarkRedirectedInputReadLines(b *testing.B) {
	input := bytes.Repeat([]byte(strings.Repeat("x", 79)+"\n"), 1024)
	b.SetBytes(int64(len(input)))
	b.ReportAllocs()
	for b.Loop() {
		r := &streamInput{source: bytes.NewReader(input)}
		for range 1024 {
			if _, err := r.ReadString('\n'); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func TestEventStreamCancelWhileLineReaderOwnsInput(t *testing.T) {
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	stream := &streamInput{source: r, reading: make(chan struct{}, 1)}
	lineDone := make(chan string, 1)
	go func() {
		line, _ := stream.ReadString('\n')
		lineDone <- line
	}()
	// A completed pipe write proves the line reader is inside ReadString.
	if _, err := w.Write([]byte("partial")); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	events := &eventStream{ctx: ctx, input: stream}
	stopped := make(chan error, 1)
	go func() {
		var one [1]byte
		_, err := events.Read(one[:])
		stopped <- err
	}()
	cancel()
	select {
	case err := <-stopped:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("event read returned %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("stopping events waited for an unfinished line")
	}
	if _, err := w.Write([]byte("\n")); err != nil {
		t.Fatal(err)
	}
	if got := <-lineDone; got != "partial\n" {
		t.Fatalf("line read after event cancellation = %q", got)
	}
}

func TestHostStreamInputRetainsPipeDeadlines(t *testing.T) {
	input, output, err := os.Pipe()
	require.NoError(t, err)
	defer input.Close()
	defer output.Close()

	if err := input.SetReadDeadline(time.Time{}); errors.Is(err, os.ErrNoDeadline) {
		t.Skip("platform does not support deadlines on anonymous pipes")
	} else {
		require.NoError(t, err)
	}
	stream := hostStreamInput(input).(*streamInput)
	done := make(chan error, 1)
	go func() {
		_, err := stream.ReadString('\n')
		done <- err
	}()
	require.NoError(t, stream.SetReadDeadline(time.Now().Add(20*time.Millisecond)))
	select {
	case err := <-done:
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
	case <-time.After(time.Second):
		t.Fatal("source deadline did not interrupt a pending line read")
	}
	require.NoError(t, stream.SetDeadline(time.Time{}))
	_, err = io.WriteString(output, "line\nxy")
	require.NoError(t, err)
	line, err := stream.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "line\n", line)
	var tail [2]byte
	_, err = io.ReadFull(stream, tail[:])
	require.NoError(t, err)
	require.Equal(t, "xy", string(tail[:]))
}

type streamTestReader func([]byte) (int, error)

func (r streamTestReader) Read(p []byte) (int, error) { return r(p) }

func TestHostConsoleByteReadDoesNotRefillAhead(t *testing.T) {
	first := true
	tail := strings.NewReader("XY")
	marker := errors.New("line source interrupted")
	source := streamTestReader(func(p []byte) (int, error) {
		if first {
			first = false
			return copy(p, "line\n"), marker
		}
		return tail.Read(p)
	})
	stream := &streamInput{source: source, windowsConsole: true}

	line, err := stream.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "line\n", line)
	var b [1]byte
	n, err := stream.Read(b[:])
	require.Zero(t, n)
	require.ErrorIs(t, err, marker)
	_, err = io.ReadFull(stream, b[:])
	require.NoError(t, err)
	require.Equal(t, byte('X'), b[0])
	require.Equal(t, 1, tail.Len())
}

func TestHostStreamDiscardsLookaheadAfterConsoleFlush(t *testing.T) {
	source := strings.NewReader("first\nstale")
	stream := &streamInput{source: source, windowsConsole: true}
	line, err := stream.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "first\n", line)
	require.Equal(t, len("stale"), stream.buffered.Buffered())

	// Model the new keys arriving after the native console has been flushed.
	stream.discardLookahead.Store(true)
	source.Reset("z")
	var b [1]byte
	_, err = io.ReadFull(stream, b[:])
	require.NoError(t, err)
	require.Equal(t, byte('z'), b[0])
}

func TestHostByteReadAfterLineDoesNotDrainPipe(t *testing.T) {
	in, out, err := os.Pipe()
	require.NoError(t, err)
	defer in.Close()
	defer out.Close()
	stream := hostStreamInput(in).(*streamInput)
	_, err = io.WriteString(out, "ready\n")
	require.NoError(t, err)
	line, err := stream.ReadString('\n')
	require.NoError(t, err)
	require.Equal(t, "ready\n", line)

	// A subsequent byte read must leave the rest of this new write
	// available to a child that inherits stdin.
	_, err = io.WriteString(out, "Xchild")
	require.NoError(t, err)
	require.NoError(t, out.Close())
	var b [1]byte
	_, err = io.ReadFull(stream, b[:])
	require.NoError(t, err)
	require.Equal(t, byte('X'), b[0])
	tail, err := io.ReadAll(in)
	require.NoError(t, err)
	require.Equal(t, "child", string(tail))
}
