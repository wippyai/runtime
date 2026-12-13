// SPDX-License-Identifier: MPL-2.0

package archive

import (
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	archiveapi "github.com/wippyai/runtime/api/archive"
	"github.com/wippyai/runtime/api/runtime/resource"
	streammod "github.com/wippyai/runtime/runtime/lua/modules/stream"
	streamsys "github.com/wippyai/runtime/system/stream"
)

func TestWalkMemberLifetime(t *testing.T) {
	for _, name := range []string{"advance", "explicit close", "extract remaining", "close walker", "borrow"} {
		t.Run(name, func(t *testing.T) {
			l, dir, _ := setupEngine(t)
			table := resource.GetTable(l.Context())
			run(t, l, `
				local w = assert(archive.create(appfs, "data.tar", { format = "tar" }))
				assert(w:add("a", "first"))
				assert(w:add("b", "second"))
				assert(w:close())
			`)
			raw, err := os.ReadFile(filepath.Join(dir, "data.tar"))
			require.NoError(t, err)
			l.SetGlobal("raw", lua.LString(raw))
			run(t, l, `
				walker = assert(archive.scan(raw, { format = "tar" }))
				step, state = walker:walk()
				a, first = step(state)
				assert(a.name == "a")
			`)
			id := func(key string) uint64 { return l.GetGlobal(key).(*lua.LUserData).Value.(*streammod.Stream).ID }
			first := id("first")
			source := l.GetGlobal("first").(*lua.LUserData).Value.(*streammod.Stream)
			reader, err := source.GetReader(l.Context())
			require.NoError(t, err)
			scanner, err := streamsys.CreateScanner(table, first, 0)
			require.NoError(t, err)
			checkRetired := func() {
				var buf [8]byte
				n, readErr := reader.Read(buf[:])
				require.Zero(t, n)
				require.ErrorIs(t, readErr, io.ErrClosedPipe)
				result, scanErr := streamsys.ScanNext(table, scanner)
				require.NoError(t, scanErr)
				require.False(t, result.HasToken)
				require.Equal(t, io.ErrClosedPipe.Error(), result.Error)
			}
			if name == "close walker" {
				run(t, l, `assert(walker:close()) assert(not pcall(step,state))`)
				checkRetired()
				return
			}
			if name == "borrow" {
				require.True(t, table.Borrow(resource.Handle(first)))
				run(t, l, `assert(not pcall(step,state)) assert(walker:close() == false)`)
				require.True(t, table.ReturnBorrow(resource.Handle(first)))
			}
			if name == "extract remaining" {
				run(t, l, `assert(walker:extract_all(appfs, { prefix = "remaining/" }) == 1)`)
				_, err = streamsys.Get(table, first)
				require.Error(t, err)
				checkRetired()
				data, err := os.ReadFile(filepath.Join(dir, "remaining", "b"))
				require.NoError(t, err)
				require.Equal(t, "second", string(data))
				run(t, l, `assert(walker:close())`)
				return
			}
			if name == "explicit close" {
				require.NoError(t, streamsys.Close(table, first))
				checkRetired()
				other := streamsys.Insert(table, io.NopCloser(strings.NewReader("independent")))
				defer func() { require.NoError(t, streamsys.Close(table, other)) }()
			}
			run(t, l, `b,second=step(state) assert(b.name=="b")`)
			_, err = streamsys.Get(table, first)
			require.Error(t, err)
			require.Error(t, streamsys.Close(table, first))
			checkRetired()
			body, err := streamsys.Read(table, id("second"), 16)
			require.NoError(t, err)
			require.Equal(t, "second", string(body))
			run(t, l, `assert(step(state)==nil) assert(walker:close())`)
			_, err = streamsys.Get(table, id("second"))
			require.Error(t, err)
		})
	}
}

type singleMemberWalker struct {
	first  io.Reader
	closed bool
}

func (w *singleMemberWalker) Next() (archiveapi.Entry, io.Reader, error) {
	if w.first == nil {
		return archiveapi.Entry{}, nil, io.EOF
	}
	r := w.first
	w.first = nil
	return archiveapi.Entry{Name: "a"}, r, nil
}

func (w *singleMemberWalker) Close() error { w.closed = true; return nil }

type gatedMemberReader struct {
	entered chan struct{}
	resume  chan struct{}
}

func (r *gatedMemberReader) Read(p []byte) (int, error) {
	close(r.entered)
	<-r.resume
	return copy(p, "a"), nil
}

func TestWalkAdvanceWaitsForMemberRead(t *testing.T) {
	r := &gatedMemberReader{entered: make(chan struct{}), resume: make(chan struct{})}
	table := resource.NewTable()
	defer table.Close()
	unblock := sync.OnceFunc(func() { close(r.resume) })
	defer unblock()
	walker := &luaWalker{w: &singleMemberWalker{first: r}}
	_, member, id, err := walker.next(table)
	require.NoError(t, err)
	read := make(chan error, 1)
	go func() {
		var buf [1]byte
		_, err := member.Read(buf[:])
		read <- err
	}()
	<-r.entered
	advanced := make(chan error, 1)
	go func() {
		_, _, _, err := walker.next(table)
		advanced <- err
	}()
	// The stream handle can be removed while a cached reader is still
	// active. The cursor must finish that read before changing members.
	require.NoError(t, streamsys.Close(table, id))
	select {
	case <-advanced:
		t.Fatal("advanced while a member read was in flight")
	case <-time.After(20 * time.Millisecond):
	}
	unblock()
	require.NoError(t, <-read)
	require.ErrorIs(t, <-advanced, io.EOF)
}

func TestWalkStoreCleanupRetiresBorrowedMember(t *testing.T) {
	store := resource.NewStore()
	table := store.Table()
	walker := &luaWalker{w: &singleMemberWalker{first: strings.NewReader("first")}}
	store.AddCleanup(func() error { return walker.close(true) })
	_, member, id, err := walker.next(table)
	require.NoError(t, err)
	require.True(t, table.Borrow(resource.Handle(id)))
	require.NoError(t, store.Close())
	var buf [1]byte
	n, err := member.Read(buf[:])
	require.Zero(t, n)
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestWalkStoreShutdownUnblocksMemberRead(t *testing.T) {
	store := resource.NewStore()
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	// The resource table owns the pipe. Store cleanup callbacks run before
	// resetting the table, which closes the pipe and wakes the reader.
	streamsys.Insert(store.Table(), r)
	codec := &singleMemberWalker{first: r}
	walker := &luaWalker{w: codec}
	store.AddCleanup(func() error { return walker.close(true) })
	_, member, _, err := walker.next(store.Table())
	require.NoError(t, err)
	read := make(chan error, 1)
	go func() { var b [1]byte; _, err := member.Read(b[:]); read <- err }()
	require.Eventually(t, func() bool {
		walker.mu.Lock()
		defer walker.mu.Unlock()
		return walker.active
	}, time.Second, time.Millisecond)
	closed := make(chan error, 1)
	go func() { closed <- store.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(1 * time.Second):
		w.Close()
		<-closed
		t.Fatal("store cleanup waited for the pipe that its own table must close")
	}
	require.Error(t, <-read)
	require.True(t, codec.closed)
}

func TestWalkStoreShutdownWithIdleZstdPipe(t *testing.T) {
	// The zstd decoder defaults to asynchronous input with multiple CPUs.
	previous := runtime.GOMAXPROCS(2)
	defer runtime.GOMAXPROCS(previous)

	store := resource.NewStore()
	r, w := io.Pipe()
	defer r.Close()
	defer w.Close()
	streamsys.Insert(store.Table(), r)
	codec, ok := archiveapi.Get("tar.zst")
	require.True(t, ok)
	walker, err := codec.(archiveapi.StreamReadable).OpenStream(r, archiveapi.Options{})
	require.NoError(t, err)
	lw := &luaWalker{w: walker}
	store.AddCleanup(func() error { return lw.close(true) })

	// No call to Next or Read has started. A decoder reading ahead may
	// still be waiting for the same pipe that shutdown must close.
	closed := make(chan error, 1)
	go func() { closed <- store.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(time.Second):
		_ = w.Close()
		select {
		case <-closed:
		case <-time.After(time.Second):
			t.Fatal("store did not close after releasing the pipe")
		}
		t.Fatal("store waited for an idle decoder's pipe")
	}
}

type gatedWalker struct {
	entered chan struct{}
	resume  chan struct{}
	closed  bool
}

func (w *gatedWalker) Next() (archiveapi.Entry, io.Reader, error) {
	close(w.entered)
	<-w.resume
	return archiveapi.Entry{Name: "late"}, strings.NewReader("late"), nil
}

func (w *gatedWalker) Close() error {
	w.closed = true
	return nil
}

func TestWalkShutdownDuringAdvance(t *testing.T) {
	store := resource.NewStore()
	table := store.Table()
	codec := &gatedWalker{entered: make(chan struct{}), resume: make(chan struct{})}
	walker := &luaWalker{w: codec}
	store.AddCleanup(func() error { return walker.close(true) })
	advanced := make(chan error, 1)
	go func() {
		_, _, _, err := walker.next(table)
		advanced <- err
	}()
	<-codec.entered
	// A completed next must never insert into a table after store shutdown.
	done := make(chan error, 1)
	go func() { done <- store.Close() }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		close(codec.resume)
		<-done
		t.Fatal("store shutdown waited for a pending advance")
	}
	close(codec.resume)
	require.ErrorIs(t, <-advanced, io.ErrClosedPipe)
	require.True(t, codec.closed)
}
