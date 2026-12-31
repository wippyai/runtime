// SPDX-License-Identifier: MPL-2.0

//go:build treesitter

package treesitter

import (
	"context"
	"fmt"
	"math"
	"sync/atomic"
	"time"

	treesitter "github.com/tree-sitter/go-tree-sitter"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/runtime/resource"
	"github.com/wippyai/runtime/runtime/lua/engine/value"
)

const typeParser = "treesitter.Parser"

// pushParser pushes a Parser userdata to the stack
func pushParser(l *lua.LState, p *ParserWrapper) {
	value.PushTypedUserData(l, p, typeParser)
}

// ParserWrapper wraps a Tree-sitter parser with language information
type ParserWrapper struct {
	parser        *treesitter.Parser
	lang          *LanguageInfo
	cancelCleanup func()
	timeout       time.Duration
	closed        bool
}

// NewParser creates a new parser wrapper with proper resource store integration
func NewParser(ctx context.Context, parser *treesitter.Parser) *ParserWrapper {
	wrapper := &ParserWrapper{
		parser: parser,
	}

	// Register cleanup with resource store
	store := resource.GetStore(ctx)
	if store != nil {
		wrapper.cancelCleanup = store.AddCleanup(func() error {
			if wrapper.parser != nil && !wrapper.closed {
				wrapper.parser.Close()
				wrapper.parser = nil
				wrapper.closed = true
			}
			return nil
		})
	}

	return wrapper
}

// SetIncludedRanges sets the ranges of text that should be included in parsing
func (p *ParserWrapper) SetIncludedRanges(ranges []treesitter.Range) error {
	if p.parser == nil {
		return fmt.Errorf("parser is closed")
	}
	return p.parser.SetIncludedRanges(ranges)
}

// Reset resets the parser to its initial state
func (p *ParserWrapper) Reset() {
	p.parser.Reset()
}

// Close frees the underlying C parser and cancels the registered store cleanup.
// Safe to call multiple times.
func (p *ParserWrapper) Close() {
	if p.closed {
		return
	}
	p.closed = true
	if p.parser != nil {
		p.parser.Close()
		p.parser = nil
	}
	if p.cancelCleanup != nil {
		p.cancelCleanup()
		p.cancelCleanup = nil
	}
}

func newParser(l *lua.LState) int {
	ctx := l.Context()
	if ctx == nil {
		err := lua.NewLuaError(l, "no context found").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	pushParser(l, NewParser(ctx, treesitter.NewParser()))
	return 1
}

func parseTree(ctx context.Context, parser *treesitter.Parser, code []byte, oldTree *treesitter.Tree, timeout time.Duration) *treesitter.Tree {
	if timeout > 0 {
		micros := timeout.Microseconds()
		if micros == 0 {
			micros = 1
		}
		parser.SetTimeoutMicros(uint64(micros))
	} else {
		parser.SetTimeoutMicros(0)
	}

	cancelled := new(uintptr)
	if ctx.Err() != nil {
		*cancelled = 1
	}
	parser.SetCancellationFlag(cancelled)
	defer parser.SetCancellationFlag(nil)

	stop := make(chan struct{})
	var done chan struct{}
	if *cancelled == 0 && ctx.Done() != nil {
		done = make(chan struct{})
		go func() {
			defer close(done)
			select {
			case <-ctx.Done():
				atomic.StoreUintptr(cancelled, 1)
			case <-stop:
			}
		}()
	}

	tree := parser.Parse(code, oldTree)
	if done != nil {
		close(stop)
		<-done
	}
	return tree
}

func (p *ParserWrapper) parseWithContext(ctx context.Context, code []byte, oldTree *TreeWrapper) (*treesitter.Tree, error) {
	var oldTreePtr *treesitter.Tree
	if oldTree != nil {
		oldTreePtr = oldTree.tree
	}

	tree := parseTree(ctx, p.parser, code, oldTreePtr, p.timeout)
	if tree == nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("failed to parse code")
	}

	return tree, nil
}

func parserSetLanguage(l *lua.LState) int {
	p := checkParser(l)
	if p == nil {
		return 0
	}
	langAlias := l.CheckString(2)

	langInfo := languages.GetLanguageInfo(langAlias)
	if langInfo == nil {
		err := lua.NewLuaError(l, fmt.Sprintf("language %s is not found", langAlias)).
			WithKind(lua.Invalid).
			WithRetryable(false)
		l.Push(lua.LFalse)
		l.Push(err)
		return 2
	}

	if langInfo.Language == nil {
		err := lua.NewLuaError(l, fmt.Sprintf("language %s does not have a Tree-sitter language binding", langAlias)).
			WithKind(lua.Invalid).
			WithRetryable(false)
		l.Push(lua.LFalse)
		l.Push(err)
		return 2
	}

	lang := langInfo.Language()
	if setErr := p.parser.SetLanguage(treesitter.NewLanguage(lang)); setErr != nil {
		err := lua.WrapErrorWithLua(l, setErr, "failed to set language").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LFalse)
		l.Push(err)
		return 2
	}
	p.lang = langInfo

	l.Push(lua.LTrue)
	return 1
}

func parserGetLanguage(l *lua.LState) int {
	p := checkParser(l)
	if p == nil {
		return 0
	}

	if p.lang == nil {
		err := lua.NewLuaError(l, "language is not set").
			WithKind(lua.Invalid).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	l.Push(lua.LString(p.lang.Name))
	return 1
}

func parserParse(l *lua.LState) int {
	parser := checkParser(l)
	if parser == nil {
		return 0
	}
	code := l.CheckString(2)

	if parser.parser.Language() == nil {
		err := lua.NewLuaError(l, "language is not set").
			WithKind(lua.Invalid).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	var oldTree *TreeWrapper
	if l.GetTop() > 2 {
		if ud := l.CheckUserData(3); ud != nil {
			if tw, ok := ud.Value.(*TreeWrapper); ok {
				oldTree = tw
			} else {
				err := lua.NewLuaError(l, "tree expected").
					WithKind(lua.Invalid).
					WithRetryable(false)
				l.Push(lua.LNil)
				l.Push(err)
				return 2
			}
		}
	}

	ctx := l.Context()
	if ctx == nil {
		err := lua.NewLuaError(l, "no context found").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	tree, parseErr := parser.parseWithContext(ctx, []byte(code), oldTree)
	if parseErr != nil {
		err := lua.WrapErrorWithLua(l, parseErr, "parse failed").
			WithKind(lua.Internal).
			WithRetryable(false)
		l.Push(lua.LNil)
		l.Push(err)
		return 2
	}

	tw := NewTree(ctx, tree, code)
	value.PushTypedUserData(l, tw, typeTree)
	return 1
}

func parserReset(l *lua.LState) int {
	p := checkParser(l)
	if p == nil {
		return 0
	}
	p.parser.Reset()
	return 0
}

func parserClose(l *lua.LState) int {
	ud := l.CheckUserData(1)
	if v, ok := ud.Value.(*ParserWrapper); ok {
		v.Close()
	}
	return 0
}

func parserSetTimeout(l *lua.LState) int {
	p := checkParser(l)
	if p == nil {
		return 0
	}
	duration, err := parseDuration(l, 2)
	if err != nil {
		l.ArgError(2, err.Error())
		return 0
	}
	p.timeout = duration
	return 0
}

func parserSetRanges(l *lua.LState) int {
	p := checkParser(l)
	if p == nil {
		return 0
	}
	rangesTable := l.CheckTable(2)

	invalid := func(err error) int {
		l.Push(lua.LFalse)
		l.Push(lua.NewLuaError(l, err.Error()).WithKind(lua.Invalid).WithRetryable(false))
		return 2
	}
	// Validate the whole list before replacing the previous selection. Passing
	// zero ranges to Tree-sitter explicitly restores whole-document parsing.
	count := 0
	rangesTable.ForEach(func(_, _ lua.LValue) { count++ })
	ranges := make([]treesitter.Range, 0, count)
	before := func(a, b treesitter.Point) bool { return a.Row < b.Row || (a.Row == b.Row && a.Column < b.Column) }
	var previous treesitter.Range
	for i := 1; i <= count; i++ {
		row, ok := rangesTable.RawGetInt(i).(*lua.LTable)
		if !ok {
			return invalid(fmt.Errorf("range %d: expected a table in a dense array", i))
		}
		r, err := readIncludedRange(row)
		if err != nil {
			return invalid(fmt.Errorf("range %d: %w", i, err))
		}
		if r.EndByte < r.StartByte || r.StartByte < previous.EndByte {
			return invalid(fmt.Errorf("range %d: byte ranges must be ordered and non-overlapping", i))
		}
		if before(r.EndPoint, r.StartPoint) || before(r.StartPoint, previous.EndPoint) {
			return invalid(fmt.Errorf("range %d: points must be ordered and non-overlapping", i))
		}
		previous = r
		ranges = append(ranges, r)
	}
	if err := p.SetIncludedRanges(ranges); err != nil {
		return invalid(err)
	}

	l.Push(lua.LTrue)
	return 1
}

// readIncludedRange accepts the original flat fields or the nested points
// returned by Tree:included_ranges. Do not silently choose between both.
func readIncludedRange(t *lua.LTable) (treesitter.Range, error) {
	var r treesitter.Range
	start, end := t.RawGetString("start_point"), t.RawGetString("end_point")
	if start != lua.LNil || end != lua.LNil {
		for _, name := range []string{"start_row", "start_col", "end_row", "end_col"} {
			if t.RawGetString(name) != lua.LNil {
				return r, fmt.Errorf("cannot mix flat and nested points")
			}
		}
	}
	read := func(t *lua.LTable, key string, dst *uint) error {
		n, ok := toNumber(t.RawGetString(key))
		if !ok || n < 0 || n > math.MaxUint32 || math.Trunc(n) != n {
			return fmt.Errorf("%s must be an integer between 0 and 4294967295", key)
		}
		*dst = uint(n)
		return nil
	}
	point := func(prefix string, raw lua.LValue, dst *treesitter.Point) error {
		if raw == lua.LNil {
			if err := read(t, prefix+"_row", &dst.Row); err != nil {
				return err
			}
			return read(t, prefix+"_col", &dst.Column)
		}
		pt, ok := raw.(*lua.LTable)
		if !ok {
			return fmt.Errorf("%s_point must be a table", prefix)
		}
		if err := read(pt, "row", &dst.Row); err != nil {
			return err
		}
		return read(pt, "column", &dst.Column)
	}
	if err := read(t, "start_byte", &r.StartByte); err != nil {
		return r, err
	}
	if err := read(t, "end_byte", &r.EndByte); err != nil {
		return r, err
	}
	if err := point("start", start, &r.StartPoint); err != nil {
		return r, err
	}
	if err := point("end", end, &r.EndPoint); err != nil {
		return r, err
	}
	return r, nil
}

func checkParser(l *lua.LState) *ParserWrapper {
	ud := l.CheckUserData(1)
	if v, ok := ud.Value.(*ParserWrapper); ok {
		if v.closed {
			l.ArgError(1, "parser already closed")
			return nil
		}
		return v
	}
	l.ArgError(1, "Parser expected")
	return nil
}
