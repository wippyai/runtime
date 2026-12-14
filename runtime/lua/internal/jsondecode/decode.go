// SPDX-License-Identifier: MPL-2.0

// Package jsondecode shares the Lua JSON reader between the JSON and contract modules.
package jsondecode

import (
	"bytes"
	"errors"

	"github.com/go-json-experiment/json/jsontext"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/internal/workflowversion"
)

// MaxNestingDepth limits JSON nesting to prevent stack overflow attacks.
const MaxNestingDepth = 128

// ErrMaxDepthExceeded is returned when JSON nesting exceeds the limit.
var ErrMaxDepthExceeded = errors.New("json: maximum nesting depth exceeded")

// Decode reads one document. A nil state selects current behavior for Go callers.
func Decode(l *lua.LState, data []byte, null lua.LValue) (lua.LValue, error) {
	// jsontext reads a bytes.Buffer directly without copying its input.
	dec := jsontext.NewDecoder(bytes.NewBuffer(data))
	v, err := decodeValueWithDepth(dec, null, 0)
	if err != nil {
		return nil, err
	}
	// One JSON text permits only JSON whitespace after the value.
	if tail := data[dec.InputOffset():]; len(bytes.TrimLeft(tail, " \t\r\n")) != 0 &&
		(l == nil || !workflowversion.Legacy(l.Context(), "json-document")) {
		return nil, errors.New("json: unexpected input after document")
	}
	return v, nil
}

// decodeValueWithDepth decodes the next JSON value with depth tracking. null
// is the Lua value a JSON null decodes to.
func decodeValueWithDepth(dec *jsontext.Decoder, null lua.LValue, depth int) (lua.LValue, error) {
	if depth > MaxNestingDepth {
		return nil, ErrMaxDepthExceeded
	}
	return decodeValue(dec, null, depth)
}

// decodeValue decodes the next JSON value from the decoder.
func decodeValue(dec *jsontext.Decoder, null lua.LValue, depth int) (lua.LValue, error) {
	kind := dec.PeekKind()

	switch kind {
	case 'n': // null
		if _, err := dec.ReadToken(); err != nil {
			return nil, err
		}
		return null, nil

	case 't', 'f': // true, false
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		return lua.LBool(tok.Bool()), nil

	case '"': // string
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		return lua.LString(tok.String()), nil

	case '0': // number
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		return decodeNumber(tok)

	case '[': // array
		return decodeArray(dec, null, depth)

	case '{': // object
		return decodeObject(dec, null, depth)

	default:
		// Handle negative numbers and other cases
		tok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		if tok.Kind() == '0' {
			return decodeNumber(tok)
		}
		return lua.LNil, nil
	}
}

// decodeNumber returns LInteger for integers, LNumber for floats.
// Uses byte scanning instead of strings.ContainsAny for speed.
func decodeNumber(tok jsontext.Token) (lua.LValue, error) {
	raw := tok.String()
	// Check for decimal point or exponent - if present, use float
	for i := 0; i < len(raw); i++ {
		c := raw[i]
		if c == '.' || c == 'e' || c == 'E' {
			value, err := tok.Float()
			return lua.LNumber(value), err
		}
	}

	// Preserve integral values exactly when they fit. JSON integers outside the
	// int64 range still fit Lua's numeric representation in the common case.
	value, err := tok.Int()
	if err == nil {
		return lua.LInteger(value), nil
	}
	floatValue, floatErr := tok.Float()
	return lua.LNumber(floatValue), floatErr
}

// decodeArray decodes a JSON array directly to a Lua table.
// Writes directly to Array slice, bypassing RawSetInt overhead.
func decodeArray(dec *jsontext.Decoder, null lua.LValue, depth int) (lua.LValue, error) {
	// Read opening '['
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}

	// Create table with direct field access
	tb := &lua.LTable{
		Metatable: lua.LNil,
		Array:     make([]lua.LValue, 0, 8),
	}

	for dec.PeekKind() != ']' {
		val, err := decodeValueWithDepth(dec, null, depth+1)
		if err != nil {
			return nil, err
		}
		tb.Array = append(tb.Array, val)
	}

	// Read closing ']'
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}

	return tb, nil
}

// decodeObject decodes a JSON object directly to a Lua table.
// Writes directly to Strdict map, bypassing RawSetString overhead.
func decodeObject(dec *jsontext.Decoder, null lua.LValue, depth int) (lua.LValue, error) {
	// Read opening '{'
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}

	// Create table with direct field access
	tb := &lua.LTable{
		Metatable: lua.LNil,
		Strdict:   make(map[string]lua.LValue, 8),
	}

	for dec.PeekKind() != '}' {
		// Read key
		keyTok, err := dec.ReadToken()
		if err != nil {
			return nil, err
		}
		key := keyTok.String()

		// Read value
		val, err := decodeValueWithDepth(dec, null, depth+1)
		if err != nil {
			return nil, err
		}

		// Direct map write - no RawSetString overhead
		tb.Strdict[key] = val
	}

	// Read closing '}'
	if _, err := dec.ReadToken(); err != nil {
		return nil, err
	}

	return tb, nil
}
