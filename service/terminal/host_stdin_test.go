// SPDX-License-Identifier: MPL-2.0

package terminal

import (
	"bytes"
	"errors"
	"io"
	"os"
	"strings"
	"sync"
	"testing"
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
	stream, ok := hostStreamInput(in).(*redirectedInput)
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
	stream := &redirectedInput{source: strings.NewReader(strings.Repeat("line\n", count))}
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
		r := &redirectedInput{source: bytes.NewReader(input)}
		for range 1024 {
			if _, err := r.ReadString('\n'); err != nil {
				b.Fatal(err)
			}
		}
	}
}
