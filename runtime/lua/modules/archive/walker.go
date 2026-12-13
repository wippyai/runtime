// SPDX-License-Identifier: MPL-2.0

package archive

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"strings"
	"sync"
	"sync/atomic"

	lua "github.com/wippyai/go-lua"
	archiveapi "github.com/wippyai/runtime/api/archive"
	"github.com/wippyai/runtime/api/runtime/resource"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
	fsmod "github.com/wippyai/runtime/runtime/lua/modules/fs"
	streammod "github.com/wippyai/runtime/runtime/lua/modules/stream"
	"github.com/wippyai/runtime/runtime/security"
	streamsys "github.com/wippyai/runtime/system/stream"
)

type luaWalker struct {
	w             archiveapi.Walker
	cancelCleanup func()
	member        *walkMember
	memberTable   *resource.Table
	opts          archiveapi.Options
	lastStreamID  uint64
	mu            sync.Mutex
	closed        bool
}

func newLuaWalker(ctx context.Context, w archiveapi.Walker, o archiveapi.Options) *luaWalker {
	lw := &luaWalker{w: w, opts: o}
	if store := resource.GetStore(ctx); store != nil {
		lw.cancelCleanup = store.AddCleanup(func() error { return lw.close(true) })
	}
	return lw
}

// walkMember wraps a codec reader that is valid only at one walker position.
type walkMember struct {
	reader io.Reader
	mu     sync.Mutex
	closed atomic.Bool
}

func (m *walkMember) Read(p []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.reader == nil || m.closed.Load() {
		return 0, io.ErrClosedPipe
	}
	return m.reader.Read(p)
}

func (m *walkMember) Close() error {
	// Resource removal calls Close under the table lock. In-flight reads
	// may use that table, so wait for them only when moving the cursor.
	m.closed.Store(true)
	return nil
}

// retireMember requires the walker lock. Readers returned to a scanner or a
// native consumer must lose access before the codec changes position.
func (lw *luaWalker) retireMember(storeClosing bool) error {
	if lw.member == nil {
		return nil
	}
	if lw.memberTable != nil {
		h := resource.Handle(lw.lastStreamID)
		if _, removed := lw.memberTable.Remove(h); !removed && !storeClosing {
			// A member closed explicitly has already gone. A live borrow
			// prevents removal and the caller can retry after returning it.
			if _, live := lw.memberTable.GetTyped(h, streamsys.TypeStream); live {
				return errors.New("archive member stream is borrowed")
			}
		}
		lw.memberTable = nil
		lw.lastStreamID = 0
	}
	lw.member.mu.Lock()
	lw.member.reader = nil
	lw.member.mu.Unlock()
	lw.member = nil
	return nil
}

func (lw *luaWalker) next(table *resource.Table) (archiveapi.Entry, *walkMember, uint64, error) {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if lw.closed {
		return archiveapi.Entry{}, nil, 0, io.ErrClosedPipe
	}
	if err := lw.retireMember(false); err != nil {
		return archiveapi.Entry{}, nil, 0, err
	}
	e, r, err := lw.w.Next()
	if err != nil || e.IsDir {
		return e, nil, 0, err
	}
	lw.member = &walkMember{reader: r}
	if table != nil {
		lw.lastStreamID = streamsys.InsertVersionedWithSize(table, lw.member, e.Size)
		if lw.lastStreamID == 0 {
			lw.member = nil
			return e, nil, 0, errors.New("cannot allocate member stream")
		}
		lw.memberTable = table
	}
	return e, lw.member, lw.lastStreamID, nil
}

func (lw *luaWalker) close(storeClosing bool) error {
	lw.mu.Lock()
	defer lw.mu.Unlock()
	if lw.closed {
		return nil
	}
	if err := lw.retireMember(storeClosing); err != nil {
		return err
	}
	lw.closed = true
	return lw.w.Close()
}

// streamReader pulls an io.Reader out of a Lua source value (a stream.Stream,
// an fs.File, or raw bytes).
func streamReader(l *lua.LState, idx int) (io.Reader, bool) {
	switch v := l.Get(idx).(type) {
	case lua.LString:
		return bytes.NewReader([]byte(string(v))), true
	case *lua.LUserData:
		if rp, ok := v.Value.(resource.ReaderProvider); ok {
			r, err := rp.GetReader(l.Context())
			if err == nil {
				return r, true
			}
		}
		if f, ok := v.Value.(*fsmod.File); ok {
			return f.Backend(), true
		}
		if r, ok := v.Value.(io.Reader); ok {
			return r, true
		}
	}
	return nil, false
}

func archiveScan(l *lua.LState) int {
	ctx := l.Context()
	if !security.IsAllowed(ctx, "archive.read", "", nil) {
		return permissionError(l, "not allowed to read archives")
	}
	r, ok := streamReader(l, 1)
	if !ok {
		return invalidError(l, "source must be a stream, an fs file, or bytes")
	}
	o := parseOptions(l, 2)

	br := bufio.NewReaderSize(r, 64<<10)
	header, _ := br.Peek(512)
	c, found := archiveapi.Resolve(o.Format, "", header)
	if !found {
		return invalidError(l, "unknown archive format (set opts.format)")
	}
	sc, ok := c.(archiveapi.StreamReadable)
	if !ok {
		return unavailableError(l, "format "+c.Name()+" has no streaming reader")
	}
	w, err := sc.OpenStream(br, o)
	if err != nil {
		return internalError(l, err, "open archive stream")
	}
	value.PushUserData(l, newLuaWalker(ctx, w, o), walkerMetatable)
	l.Push(lua.LNil)
	return 2
}

func checkWalker(l *lua.LState, idx int) *luaWalker {
	ud := l.CheckUserData(idx)
	if v, ok := ud.Value.(*luaWalker); ok {
		return v
	}
	l.ArgError(idx, "archive.Walker expected")
	return nil
}

func walkerToString(l *lua.LState) int {
	l.Push(lua.LString("archive.Walker{}"))
	return 1
}

var walkerMethods = map[string]lua.LGoFunc{
	"walk":        walkerWalk,
	"extract_all": walkerExtractAll,
	"close":       walkerClose,
}

func walkerWalk(l *lua.LState) int {
	lw := checkWalker(l, 1)
	if lw == nil {
		return 0
	}
	l.Push(lua.LGoFunc(walkerWalkNext))
	ud := l.NewUserData()
	ud.Value = lw
	l.Push(ud)
	return 2
}

func walkerWalkNext(l *lua.LState) int {
	ud := l.CheckUserData(1)
	lw, ok := ud.Value.(*luaWalker)
	if !ok {
		return 0
	}
	e, _, id, err := lw.next(resource.GetTable(l.Context()))
	if errors.Is(err, io.EOF) {
		l.Push(lua.LNil)
		return 1
	}
	if err != nil {
		l.RaiseError("archive walk: %v", err)
		return 0
	}
	l.Push(entryTable(l, e))
	if id != 0 {
		l.Push(streammod.NewStream(l, id))
	} else {
		l.Push(lua.LNil)
	}
	return 2
}

func walkerExtractAll(l *lua.LState) int {
	lw := checkWalker(l, 1)
	if lw == nil {
		return 0
	}
	dest, ok := checkFSArg(l, 2)
	if !ok {
		return invalidError(l, "destination must be an fs handle")
	}
	prefix, strip, filterFn := extractOptions(l, 3)
	maxTotal := maxTotalBytes(lw.opts)
	var total int64
	count := 0
	for {
		e, r, _, err := lw.next(nil)
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return internalError(l, err, "walk")
		}
		name := applyStrip(e.Name, strip)
		if name == "" {
			continue
		}
		if filterFn != nil {
			include, err := runFilter(l, filterFn, e)
			if err != nil {
				return internalError(l, err, "filter entry "+e.Name)
			}
			if !include {
				continue
			}
		}
		clean, ok := sysarchiveSanitize(prefix + name)
		if !ok {
			continue
		}
		if e.IsDir {
			mkdirAll(dest, strings.TrimSuffix(clean, "/"))
			continue
		}
		remaining := maxTotal - total
		if e.Size > remaining {
			return invalidError(l, "archive exceeds max_total_bytes")
		}
		n, err := writeToFSBounded(dest, clean, r, bufferSize(lw.opts), remaining)
		if errors.Is(err, errTotalLimitExceeded) {
			return invalidError(l, "archive exceeds max_total_bytes")
		}
		if err != nil {
			return internalError(l, err, "extract "+e.Name)
		}
		total += n
		count++
	}
	l.Push(lua.LNumber(count))
	l.Push(lua.LNil)
	return 2
}

func walkerClose(l *lua.LState) int {
	lw := checkWalker(l, 1)
	if lw == nil {
		return 0
	}
	if err := lw.close(false); err != nil {
		l.Push(lua.LFalse)
		l.Push(lua.WrapErrorWithLua(l, err, "close").WithKind(lua.Internal))
		return 2
	}
	if lw.cancelCleanup != nil {
		lw.cancelCleanup()
		lw.cancelCleanup = nil
	}
	l.Push(lua.LTrue)
	l.Push(lua.LNil)
	return 2
}
