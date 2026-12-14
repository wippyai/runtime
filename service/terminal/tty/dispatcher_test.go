// SPDX-License-Identifier: MPL-2.0

package tty

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/png"
	"io"
	"testing"
	"testing/iotest"
	"time"

	ctxapi "github.com/wippyai/runtime/api/context"
	"github.com/wippyai/runtime/api/dispatcher"
	"github.com/wippyai/runtime/api/runtime/resource"
	"github.com/wippyai/runtime/api/service/terminal"
	ttyapi "github.com/wippyai/runtime/api/tty"
	"github.com/wippyai/runtime/runtime/wasm/host/wippy/hosts/stdio"
	systemtty "github.com/wippyai/runtime/system/tty"
	"github.com/wippyai/wasm-runtime/wasi/preview2"
)

type testReceiver struct {
	data any
	err  error
}

type asyncResult struct {
	data any
	err  error
}

type asyncReceiver chan asyncResult

func (r asyncReceiver) CompleteYield(_ uint64, data any, err error) {
	r <- asyncResult{data: data, err: err}
}

func (r *testReceiver) CompleteYield(_ uint64, data any, err error) {
	r.data = data
	r.err = err
}

func TestDispatcherImageImportTransfersCleanupOwnership(t *testing.T) {
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, image.NewNRGBA(image.Rect(0, 0, 2, 2))); err != nil {
		t.Fatal(err)
	}

	for _, cancelCleanup := range []bool{false, true} {
		t.Run(map[bool]string{false: "frame_cleanup", true: "lua_ownership"}[cancelCleanup], func(t *testing.T) {
			ctx := ctxapi.WithAppContext(context.Background(), ctxapi.NewAppContext())
			ctx, frame := ctxapi.OpenFrameContext(ctx)
			defer frame.Close()
			resources := resource.NewStore()
			if err := resource.SetStore(ctx, resources); err != nil {
				t.Fatal(err)
			}
			service := systemtty.NewService()
			defer service.Close()
			ttyapi.WithService(ctx, service)

			receiver := make(asyncReceiver, 1)
			dispatcher := NewDispatcher()
			if err := dispatcher.handleViewportIO(ctx, ttyapi.ViewportIOCmd{
				Operation: "image_import",
				ImageData: encoded.Bytes(),
			}, 1, receiver); err != nil {
				t.Fatal(err)
			}

			var completed asyncResult
			select {
			case completed = <-receiver:
			case <-time.After(time.Second):
				t.Fatal("image import did not complete")
			}
			if completed.err != nil {
				t.Fatal(completed.err)
			}
			result, ok := completed.data.(ttyapi.ImageIOResult)
			if !ok || result.Image == nil || result.Cancel == nil {
				t.Fatalf("invalid image result: %#v", completed.data)
			}
			if cancelCleanup {
				result.Cancel()
			}
			if err := resources.Close(); err != nil {
				t.Fatal(err)
			}
			_, infoErr := result.Image.Info()
			if cancelCleanup {
				if infoErr != nil {
					t.Fatalf("transferred image was closed: %v", infoErr)
				}
				if err := result.Image.Close(); err != nil {
					t.Fatal(err)
				}
			} else if !errors.Is(infoErr, ttyapi.ErrImageClosed) {
				t.Fatalf("frame cleanup left image open: %v", infoErr)
			}
			if used := service.ImageStore().Used(); used != 0 {
				t.Fatalf("image budget leaked: %d", used)
			}
		})
	}
}

type stubRawController struct {
	enableCalls  int
	disableCalls int
}

func (s *stubRawController) Enable() error {
	s.enableCalls++
	return nil
}

func (s *stubRawController) Disable() error {
	s.disableCalls++
	return nil
}

func (s *stubRawController) Reset() error { return nil }

func (s *stubRawController) Enabled() bool {
	return s.enableCalls > s.disableCalls
}

func withTerminalContext(stdin string) context.Context {
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	tc := terminal.NewTerminalContext(bytes.NewBufferString(stdin), nil, nil)
	_ = terminal.WithTerminalContext(ctx, tc)
	return ctx
}

func TestDispatcherRead_NoTerminalContext(t *testing.T) {
	d := NewDispatcher()
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.ReadCmd{Size: 4}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error for missing terminal context")
	}
	if !errors.Is(receiver.err, errNoTerminalContext) {
		t.Errorf("expected errNoTerminalContext, got %v", receiver.err)
	}
}

func TestDispatcherRead(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("hello")
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.ReadCmd{Size: 5}, 1, receiver)
	if receiver.err != nil {
		t.Fatalf("unexpected error: %v", receiver.err)
	}
	data, ok := receiver.data.([]byte)
	if !ok {
		t.Fatalf("expected []byte, got %T", receiver.data)
	}
	if string(data) != "hello" {
		t.Errorf("expected 'hello', got %q", string(data))
	}
}

func TestDispatcherReadLine(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("line\n")
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.ReadLineCmd{}, 1, receiver)
	if receiver.err != nil {
		t.Fatalf("unexpected error: %v", receiver.err)
	}
	line, ok := receiver.data.(string)
	if !ok {
		t.Fatalf("expected string, got %T", receiver.data)
	}
	if line != "line" {
		t.Errorf("expected 'line', got %q", line)
	}
}

func TestDispatcherReadLine_Partial(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("partial")
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.ReadLineCmd{}, 1, receiver)
	if receiver.err != nil {
		t.Fatalf("unexpected error: %v", receiver.err)
	}
	line, ok := receiver.data.(string)
	if !ok {
		t.Fatalf("expected string, got %T", receiver.data)
	}
	if line != "partial" {
		t.Errorf("expected 'partial', got %q", line)
	}
}

func TestDispatcherRawEnable_NoController(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("input")
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.RawEnableCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error for missing raw controller")
	}
	if !errors.Is(receiver.err, errNoRawController) {
		t.Errorf("expected errNoRawController, got %v", receiver.err)
	}
}

type stubInputController struct {
	startErr   error
	stopErr    error
	sizeErr    error
	startCalls int
	stopCalls  int
	cols       int
	rows       int
}

func (s *stubInputController) Start() error {
	s.startCalls++
	return s.startErr
}

func (s *stubInputController) Stop() error {
	s.stopCalls++
	return s.stopErr
}

func (s *stubInputController) ScreenSize() (int, int, error) {
	return s.cols, s.rows, s.sizeErr
}

func (s *stubInputController) EnableMouse()  {}
func (s *stubInputController) DisableMouse() {}

func TestDispatcherStartInput(t *testing.T) {
	d := NewDispatcher()
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	tc := terminal.NewTerminalContext(bytes.NewBufferString(""), nil, nil)
	input := &stubInputController{cols: 80, rows: 24}
	tc.Input = input
	_ = terminal.WithTerminalContext(ctx, tc)

	receiver := &testReceiver{}
	_ = d.handle(ctx, ttyapi.StartInputCmd{}, 1, receiver)
	if receiver.err != nil {
		t.Fatalf("unexpected error: %v", receiver.err)
	}
	if input.startCalls != 1 {
		t.Fatalf("expected start called once, got %d", input.startCalls)
	}
	if receiver.data != true {
		t.Fatalf("expected true, got %v", receiver.data)
	}
}

func TestDispatcherStopInput(t *testing.T) {
	d := NewDispatcher()
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	tc := terminal.NewTerminalContext(bytes.NewBufferString(""), nil, nil)
	input := &stubInputController{}
	tc.Input = input
	_ = terminal.WithTerminalContext(ctx, tc)

	receiver := &testReceiver{}
	_ = d.handle(ctx, ttyapi.StopInputCmd{}, 1, receiver)
	if receiver.err != nil {
		t.Fatalf("unexpected error: %v", receiver.err)
	}
	if input.stopCalls != 1 {
		t.Fatalf("expected stop called once, got %d", input.stopCalls)
	}
}

func TestDispatcherScreenSize(t *testing.T) {
	d := NewDispatcher()
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	tc := terminal.NewTerminalContext(bytes.NewBufferString(""), nil, nil)
	input := &stubInputController{cols: 120, rows: 40}
	tc.Input = input
	_ = terminal.WithTerminalContext(ctx, tc)

	receiver := &testReceiver{}
	_ = d.handle(ctx, ttyapi.ScreenSizeCmd{}, 1, receiver)
	if receiver.err != nil {
		t.Fatalf("unexpected error: %v", receiver.err)
	}
	size, ok := receiver.data.([]int)
	if !ok {
		t.Fatalf("expected []int, got %T", receiver.data)
	}
	if size[0] != 120 || size[1] != 40 {
		t.Errorf("expected [120, 40], got %v", size)
	}
}

func TestDispatcherStartInput_NoController(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("input")
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.StartInputCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error for missing input controller")
	}
	if !errors.Is(receiver.err, errNoInputController) {
		t.Errorf("expected errNoInputController, got %v", receiver.err)
	}
}

func TestDispatcherScreenSize_Error(t *testing.T) {
	d := NewDispatcher()
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	tc := terminal.NewTerminalContext(bytes.NewBufferString(""), nil, nil)
	input := &stubInputController{sizeErr: errors.New("not a terminal")}
	tc.Input = input
	_ = terminal.WithTerminalContext(ctx, tc)

	receiver := &testReceiver{}
	_ = d.handle(ctx, ttyapi.ScreenSizeCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error")
	}
}

func TestDispatcherStopInput_NoController(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("input")
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.StopInputCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error for missing input controller")
	}
	if !errors.Is(receiver.err, errNoInputController) {
		t.Errorf("expected errNoInputController, got %v", receiver.err)
	}
}

func TestDispatcherStartInput_Error(t *testing.T) {
	d := NewDispatcher()
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	tc := terminal.NewTerminalContext(bytes.NewBufferString(""), nil, nil)
	tc.Input = &stubInputController{startErr: errors.New("start failed")}
	_ = terminal.WithTerminalContext(ctx, tc)

	receiver := &testReceiver{}
	_ = d.handle(ctx, ttyapi.StartInputCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error")
	}
	if receiver.err.Error() != "start failed" {
		t.Errorf("expected 'start failed', got %v", receiver.err)
	}
}

func TestDispatcherStopInput_Error(t *testing.T) {
	d := NewDispatcher()
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	tc := terminal.NewTerminalContext(bytes.NewBufferString(""), nil, nil)
	tc.Input = &stubInputController{stopErr: errors.New("stop failed")}
	_ = terminal.WithTerminalContext(ctx, tc)

	receiver := &testReceiver{}
	_ = d.handle(ctx, ttyapi.StopInputCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error")
	}
	if receiver.err.Error() != "stop failed" {
		t.Errorf("expected 'stop failed', got %v", receiver.err)
	}
}

func TestDispatcherScreenSize_NoController(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("input")
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.ScreenSizeCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error for missing input controller")
	}
	if !errors.Is(receiver.err, errNoInputController) {
		t.Errorf("expected errNoInputController, got %v", receiver.err)
	}
}

func TestDispatcherRawDisable_NoController(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("input")
	receiver := &testReceiver{}

	_ = d.handle(ctx, ttyapi.RawDisableCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error for missing raw controller")
	}
	if !errors.Is(receiver.err, errNoRawController) {
		t.Errorf("expected errNoRawController, got %v", receiver.err)
	}
}

type unknownCmd struct{}

func (unknownCmd) CmdID() dispatcher.CommandID { return 999 }

func TestDispatcherUnknownCommand(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("input")
	receiver := &testReceiver{}

	_ = d.handle(ctx, unknownCmd{}, 1, receiver)
	if receiver.err == nil {
		t.Fatal("expected error for unknown command")
	}
}

func TestDispatcherRawEnableDisable(t *testing.T) {
	d := NewDispatcher()
	ctx := ctxapi.NewRootContext()
	ctx, _ = ctxapi.OpenFrameContext(ctx)
	tc := terminal.NewTerminalContext(bytes.NewBufferString("input"), nil, nil)
	raw := &stubRawController{}
	tc.Raw = raw
	_ = terminal.WithTerminalContext(ctx, tc)

	enableReceiver := &testReceiver{}
	_ = d.handle(ctx, ttyapi.RawEnableCmd{}, 1, enableReceiver)
	if enableReceiver.err != nil {
		t.Fatalf("unexpected enable error: %v", enableReceiver.err)
	}
	if raw.enableCalls != 1 {
		t.Fatalf("expected enable to be called once, got %d", raw.enableCalls)
	}

	disableReceiver := &testReceiver{}
	_ = d.handle(ctx, ttyapi.RawDisableCmd{}, 2, disableReceiver)
	if disableReceiver.err != nil {
		t.Fatalf("unexpected disable error: %v", disableReceiver.err)
	}
	if raw.disableCalls != 1 {
		t.Fatalf("expected disable to be called once, got %d", raw.disableCalls)
	}
}

func TestDispatcherReadLineKeepsFollowingInput(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("first\r\n\nnext\nend")
	for _, want := range []string{"first", "", "next"} {
		r := &testReceiver{}
		if err := d.handle(ctx, ttyapi.ReadLineCmd{}, 1, r); err != nil || r.err != nil || r.data != want {
			t.Fatalf("line %q: got %#v, %v, %v", want, r.data, err, r.err)
		}
	}
	r := &testReceiver{}
	if err := d.handle(ctx, ttyapi.ReadCmd{Size: 3}, 1, r); err != nil || r.err != nil || string(r.data.([]byte)) != "end" {
		t.Fatalf("tail: got %#v, %v, %v", r.data, err, r.err)
	}
}

type terminalFinalRead struct{ err error }

func (r terminalFinalRead) Read(p []byte) (int, error) { return copy(p, "tail"), r.err }

func TestDispatcherReadBytesBeforeEOF(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("")
	terminal.GetTerminalContext(ctx).Stdin = iotest.DataErrReader(bytes.NewBufferString("tail"))
	r := &testReceiver{}
	d.handle(ctx, ttyapi.ReadCmd{Size: 4}, 1, r)
	if r.err != nil || !bytes.Equal(r.data.([]byte), []byte("tail")) {
		t.Fatalf("got %#v, %v", r.data, r.err)
	}
	d.handle(ctx, ttyapi.ReadLineCmd{}, 2, r)
	if !errors.Is(r.err, io.EOF) {
		t.Fatalf("expected deferred EOF, got %v", r.err)
	}
}

func TestDispatcherReadLinePartialFailure(t *testing.T) {
	d := NewDispatcher()
	ctx := withTerminalContext("")
	terminal.GetTerminalContext(ctx).Stdin = terminalFinalRead{io.ErrClosedPipe}
	r := &testReceiver{}
	d.handle(ctx, ttyapi.ReadLineCmd{}, 1, r)
	if !errors.Is(r.err, io.ErrClosedPipe) || r.data != nil {
		t.Fatalf("got %#v, %v", r.data, r.err)
	}
}

func TestReadLineReaderOnly(t *testing.T) {
	input := bytes.NewBufferString("first\ntail")
	line, err := readTerminalLine(struct{ io.Reader }{input})
	if err != nil || line != "first\n" || input.String() != "tail" {
		t.Fatalf("got %q, remaining %q, %v", line, input.String(), err)
	}
}

func TestReadLineLeavesInputForWASI(t *testing.T) {
	ctx := withTerminalContext("first\nsecond")
	receiver := &testReceiver{}
	if err := NewDispatcher().handle(ctx, ttyapi.ReadLineCmd{}, 1, receiver); err != nil || receiver.err != nil || receiver.data != "first" {
		t.Fatalf("first line = %#v, %v, %v", receiver.data, receiver.err, err)
	}
	resources := preview2.NewResourceTable()
	handle := stdio.NewHost(resources).GetStdin(ctx)
	stream, ok := resources.Get(handle)
	if !ok {
		t.Fatal("missing WASI stdin")
	}
	tail, err := stream.(interface{ Read(uint64) ([]byte, error) }).Read(6)
	if err != nil || string(tail) != "second" {
		t.Fatalf("WASI stdin after readline = %q, %v", tail, err)
	}
}

func TestReadLineUsesReplacementStdin(t *testing.T) {
	ctx := withTerminalContext("first\nold tail")
	port := terminal.GetTerminalContext(ctx)
	d := NewDispatcher()
	r := &testReceiver{}
	if err := d.handle(ctx, ttyapi.ReadLineCmd{}, 1, r); err != nil || r.err != nil || r.data != "first" {
		t.Fatalf("first line = %#v, %v, %v", r.data, r.err, err)
	}
	replacement := bytes.NewBufferString("new input\n")
	port.Stdin = replacement
	if err := d.handle(ctx, ttyapi.ReadLineCmd{}, 2, r); err != nil || r.err != nil || r.data != "new input" {
		t.Fatalf("replacement line = %#v, %v, %v", r.data, r.err, err)
	}
	if port.Reader() != replacement {
		t.Fatal("Reader did not return the supplied stdin")
	}
}
