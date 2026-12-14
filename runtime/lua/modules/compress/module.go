// SPDX-License-Identifier: MPL-2.0

package compress

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"io"

	"github.com/andybalholm/brotli"
	"github.com/klauspost/compress/dict"
	"github.com/klauspost/compress/zstd"
	lua "github.com/wippyai/go-lua"
	luaapi "github.com/wippyai/runtime/api/runtime/lua"
	"github.com/wippyai/runtime/internal/workflowversion"
)

const (
	defaultLevel     = 6
	minLevel         = 1
	maxLevel         = 9
	brotliMaxLevel   = 11
	zstdMaxLevel     = 22
	brotliMinLevel   = 0
	zstdDefaultLevel = 3
	defaultMaxSize   = 128 * 1024 * 1024  // 128MB default decompression limit
	absoluteMaxSize  = 1024 * 1024 * 1024 // 1GB absolute maximum

	// Zstd dictionary training bounds.
	zstdDictMinSize     = 256
	zstdDictDefaultSize = 112 * 1024 // matches dict.BuildZstdDict default
	zstdDictMaxSize     = 1 << 20    // 1MB
	zstdDictHashBytes   = 6          // recommended default match length
)

// Module is the compress module definition.
var Module = &luaapi.ModuleDef{
	Name:        "compress",
	Description: "Data compression (gzip, deflate, zlib, brotli, zstd)",
	Class:       []string{luaapi.ClassEncoding, luaapi.ClassDeterministic},
	Build: func() (*lua.LTable, []luaapi.YieldType) {
		mod := lua.CreateTable(0, 5)

		gzipTable := lua.CreateTable(0, 2)
		gzipTable.RawSetString("encode", lua.LGoFunc(gzipEncode))
		gzipTable.RawSetString("decode", lua.LGoFunc(gzipDecode))
		gzipTable.Immutable = true
		mod.RawSetString("gzip", gzipTable)

		deflateTable := lua.CreateTable(0, 2)
		deflateTable.RawSetString("encode", lua.LGoFunc(deflateEncode))
		deflateTable.RawSetString("decode", lua.LGoFunc(deflateDecode))
		deflateTable.Immutable = true
		mod.RawSetString("deflate", deflateTable)

		zlibTable := lua.CreateTable(0, 2)
		zlibTable.RawSetString("encode", lua.LGoFunc(zlibEncode))
		zlibTable.RawSetString("decode", lua.LGoFunc(zlibDecode))
		zlibTable.Immutable = true
		mod.RawSetString("zlib", zlibTable)

		brotliTable := lua.CreateTable(0, 2)
		brotliTable.RawSetString("encode", lua.LGoFunc(brotliEncode))
		brotliTable.RawSetString("decode", lua.LGoFunc(brotliDecode))
		brotliTable.Immutable = true
		mod.RawSetString("brotli", brotliTable)

		zstdTable := lua.CreateTable(0, 4)
		zstdTable.RawSetString("encode", lua.LGoFunc(zstdEncode))
		zstdTable.RawSetString("decode", lua.LGoFunc(zstdDecode))
		zstdTable.RawSetString("train_dict", lua.LGoFunc(zstdTrainDict))
		zstdTable.RawSetString("inspect_dict", lua.LGoFunc(zstdInspectDict))
		zstdTable.Immutable = true
		mod.RawSetString("zstd", zstdTable)

		mod.Immutable = true
		return mod, nil
	},
	Types: ModuleTypes,
}

func invalidInputError(l *lua.LState, msg string) int {
	err := lua.NewLuaError(l, msg).
		WithKind(lua.Invalid).
		WithRetryable(false)
	l.Push(lua.LNil)
	l.Push(err)
	return 2
}

func internalError(l *lua.LState, goErr error, context string) int {
	err := lua.WrapErrorWithLua(l, goErr, context).
		WithKind(lua.Internal).
		WithRetryable(false)
	l.Push(lua.LNil)
	l.Push(err)
	return 2
}

// Only a previously accepted invalid option needs a workflow version decision.
// Omitted and exact in-range options use the same path for all callers.
func integerOption(l *lua.LState, key string, fallback, min, max int64) (int64, bool) {
	if l.GetTop() < 2 || l.Get(2).Type() == lua.LTNil {
		return fallback, true
	}
	if l.Get(2).Type() != lua.LTTable {
		return fallback, workflowversion.Legacy(l.Context(), "compress-options")
	}
	v := l.ToTable(2).RawGetString(key)
	switch v.Type() {
	case lua.LTNil:
		return fallback, true
	case lua.LTInteger, lua.LTNumber:
		n := lua.LVAsNumber(v)
		i := int64(n)
		if i >= min && i <= max && lua.LNumber(i) == n {
			return i, true
		}
		if !workflowversion.Legacy(l.Context(), "compress-options") {
			return 0, false
		}
		// The old decoder fell back to 128 MiB outside the allowed range.
		// Level and training size used the host's int width before validation.
		switch key {
		case "max_size":
			if i < min || i > max {
				return fallback, true
			}
		case "level", "size":
			i = int64(int(n))
		}
		return i, i >= min && i <= max
	default:
		return fallback, workflowversion.Legacy(l.Context(), "compress-options")
	}
}

func getMaxSize(l *lua.LState) (int64, bool) {
	return integerOption(l, "max_size", defaultMaxSize, 1, absoluteMaxSize)
}

func getLevel(l *lua.LState, defaultVal, minVal, maxVal int) int {
	level, ok := integerOption(l, "level", int64(defaultVal), int64(minVal), int64(maxVal))
	if !ok {
		return -1
	}
	return int(level)
}

// getDict reads opts.dict. Returns (nil, false) when absent, (bytes, false) when
// present and valid, or (nil, true) when present but not a non-empty string.
func getDict(l *lua.LState) ([]byte, bool) {
	if l.GetTop() < 2 || l.Get(2).Type() != lua.LTTable {
		return nil, false
	}
	opts := l.ToTable(2)
	v := opts.RawGetString("dict")
	if v.Type() == lua.LTNil {
		return nil, false
	}
	if v.Type() != lua.LTString {
		return nil, true
	}
	s := lua.LVAsString(v)
	if s == "" {
		return nil, true
	}
	return []byte(s), false
}

func limitedReadAll(r io.Reader, maxSize int64) ([]byte, error) {
	limited := io.LimitReader(r, maxSize+1)
	data, err := io.ReadAll(limited)
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxSize {
		return nil, errors.New("decompressed size exceeds limit")
	}
	return data, nil
}

func gzipEncode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	level := getLevel(l, defaultLevel, minLevel, maxLevel)
	if level < 0 {
		return invalidInputError(l, "compression level must be between 1 and 9")
	}

	var buf bytes.Buffer
	writer, err := gzip.NewWriterLevel(&buf, level)
	if err != nil {
		return internalError(l, err, "gzip encode failed")
	}

	if _, err := writer.Write([]byte(data)); err != nil {
		_ = writer.Close()
		return internalError(l, err, "gzip encode failed")
	}

	if err := writer.Close(); err != nil {
		return internalError(l, err, "gzip encode failed")
	}

	l.Push(lua.LString(buf.String()))
	l.Push(lua.LNil)
	return 2
}

func gzipDecode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	maxSize, ok := getMaxSize(l)
	if !ok {
		return invalidInputError(l, "max_size must be an integer between 1 and 1073741824")
	}

	reader, err := gzip.NewReader(bytes.NewReader([]byte(data)))
	if err != nil {
		return invalidInputError(l, "invalid gzip data")
	}
	defer func() { _ = reader.Close() }()

	decompressed, err := limitedReadAll(reader, maxSize)
	if err != nil {
		return internalError(l, err, "gzip decode failed")
	}

	l.Push(lua.LString(decompressed))
	l.Push(lua.LNil)
	return 2
}

func deflateEncode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	level := getLevel(l, defaultLevel, minLevel, maxLevel)
	if level < 0 {
		return invalidInputError(l, "compression level must be between 1 and 9")
	}

	var buf bytes.Buffer
	writer, err := flate.NewWriter(&buf, level)
	if err != nil {
		return internalError(l, err, "deflate encode failed")
	}

	if _, err := writer.Write([]byte(data)); err != nil {
		_ = writer.Close()
		return internalError(l, err, "deflate encode failed")
	}

	if err := writer.Close(); err != nil {
		return internalError(l, err, "deflate encode failed")
	}

	l.Push(lua.LString(buf.String()))
	l.Push(lua.LNil)
	return 2
}

func deflateDecode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	maxSize, ok := getMaxSize(l)
	if !ok {
		return invalidInputError(l, "max_size must be an integer between 1 and 1073741824")
	}

	reader := flate.NewReader(bytes.NewReader([]byte(data)))
	defer func() { _ = reader.Close() }()

	decompressed, err := limitedReadAll(reader, maxSize)
	if err != nil {
		return invalidInputError(l, "invalid deflate data")
	}

	l.Push(lua.LString(decompressed))
	l.Push(lua.LNil)
	return 2
}

func zlibEncode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	level := getLevel(l, defaultLevel, minLevel, maxLevel)
	if level < 0 {
		return invalidInputError(l, "compression level must be between 1 and 9")
	}

	var buf bytes.Buffer
	writer, err := zlib.NewWriterLevel(&buf, level)
	if err != nil {
		return internalError(l, err, "zlib encode failed")
	}

	if _, err := writer.Write([]byte(data)); err != nil {
		_ = writer.Close()
		return internalError(l, err, "zlib encode failed")
	}

	if err := writer.Close(); err != nil {
		return internalError(l, err, "zlib encode failed")
	}

	l.Push(lua.LString(buf.String()))
	l.Push(lua.LNil)
	return 2
}

func zlibDecode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	maxSize, ok := getMaxSize(l)
	if !ok {
		return invalidInputError(l, "max_size must be an integer between 1 and 1073741824")
	}

	reader, err := zlib.NewReader(bytes.NewReader([]byte(data)))
	if err != nil {
		return invalidInputError(l, "invalid zlib data")
	}
	defer func() { _ = reader.Close() }()

	decompressed, err := limitedReadAll(reader, maxSize)
	if err != nil {
		return internalError(l, err, "zlib decode failed")
	}

	l.Push(lua.LString(decompressed))
	l.Push(lua.LNil)
	return 2
}

func brotliEncode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	level := getLevel(l, defaultLevel, brotliMinLevel, brotliMaxLevel)
	if level < 0 {
		return invalidInputError(l, "brotli quality must be between 0 and 11")
	}

	var buf bytes.Buffer
	writer := brotli.NewWriterLevel(&buf, level)

	if _, err := writer.Write([]byte(data)); err != nil {
		_ = writer.Close()
		return internalError(l, err, "brotli encode failed")
	}

	if err := writer.Close(); err != nil {
		return internalError(l, err, "brotli encode failed")
	}

	l.Push(lua.LString(buf.String()))
	l.Push(lua.LNil)
	return 2
}

func brotliDecode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	maxSize, ok := getMaxSize(l)
	if !ok {
		return invalidInputError(l, "max_size must be an integer between 1 and 1073741824")
	}

	reader := brotli.NewReader(bytes.NewReader([]byte(data)))
	decompressed, err := limitedReadAll(reader, maxSize)
	if err != nil {
		return invalidInputError(l, "invalid brotli data")
	}

	l.Push(lua.LString(decompressed))
	l.Push(lua.LNil)
	return 2
}

func zstdLevel(level int) zstd.EncoderLevel {
	switch {
	case level <= 3:
		return zstd.SpeedFastest
	case level <= 6:
		return zstd.SpeedDefault
	case level <= 9:
		return zstd.SpeedBetterCompression
	default:
		return zstd.SpeedBestCompression
	}
}

func zstdEncode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	level := getLevel(l, zstdDefaultLevel, minLevel, zstdMaxLevel)
	if level < 0 {
		return invalidInputError(l, "zstd level must be between 1 and 22")
	}

	encoderLevel := zstdLevel(level)

	dict, invalidDict := getDict(l)
	if invalidDict {
		return invalidInputError(l, "dict must be a non-empty string")
	}

	encoderOpts := []zstd.EOption{zstd.WithEncoderLevel(encoderLevel)}
	if dict != nil {
		encoderOpts = append(encoderOpts, zstd.WithEncoderDict(dict))
	}

	var buf bytes.Buffer
	writer, err := zstd.NewWriter(&buf, encoderOpts...)
	if err != nil {
		return internalError(l, err, "zstd encode failed")
	}

	if _, err := writer.Write([]byte(data)); err != nil {
		_ = writer.Close()
		return internalError(l, err, "zstd encode failed")
	}

	if err := writer.Close(); err != nil {
		return internalError(l, err, "zstd encode failed")
	}

	l.Push(lua.LString(buf.String()))
	l.Push(lua.LNil)
	return 2
}

func zstdDecode(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "string expected")
	}

	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "input data cannot be empty")
	}

	maxSize, ok := getMaxSize(l)
	if !ok {
		return invalidInputError(l, "max_size must be an integer between 1 and 1073741824")
	}

	dict, invalidDict := getDict(l)
	if invalidDict {
		return invalidInputError(l, "dict must be a non-empty string")
	}

	var readerOpts []zstd.DOption
	if dict != nil {
		readerOpts = append(readerOpts, zstd.WithDecoderDicts(dict))
	}

	reader, err := zstd.NewReader(bytes.NewReader([]byte(data)), readerOpts...)
	if err != nil {
		return invalidInputError(l, "invalid zstd data")
	}
	defer reader.Close()

	decompressed, err := limitedReadAll(reader, maxSize)
	if err != nil {
		return internalError(l, err, "zstd decode failed")
	}

	l.Push(lua.LString(decompressed))
	l.Push(lua.LNil)
	return 2
}

func zstdTrainDict(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTTable {
		return invalidInputError(l, "samples must be a table of strings")
	}
	samples := l.ToTable(1)
	maxN := samples.MaxN()
	if maxN == 0 {
		return invalidInputError(l, "samples table cannot be empty")
	}

	input := make([][]byte, 0, maxN)
	hasLongEnough := false
	for i := 1; i <= maxN; i++ {
		v := samples.RawGetInt(i)
		if v.Type() != lua.LTString {
			return invalidInputError(l, "samples entries must be strings")
		}
		s := lua.LVAsString(v)
		if s == "" {
			return invalidInputError(l, "samples entries cannot be empty")
		}
		b := []byte(s)
		if len(b) >= 8 {
			hasLongEnough = true
		}
		input = append(input, b)
	}
	if !hasLongEnough {
		return invalidInputError(l, "at least one sample must be 8 bytes or longer")
	}

	size, ok := integerOption(l, "size", zstdDictDefaultSize, zstdDictMinSize, zstdDictMaxSize)
	if !ok {
		return invalidInputError(l, "dict size must be between 256 and 1048576")
	}
	id, ok := integerOption(l, "id", 0, 0, 0xFFFFFFFF)
	if !ok {
		return invalidInputError(l, "dict id must fit in uint32")
	}
	level, ok := integerOption(l, "level", 0, minLevel, zstdMaxLevel)
	if !ok {
		return invalidInputError(l, "level must be between 1 and 22")
	}
	opts := dict.Options{
		MaxDictSize:    int(size),
		ZstdDictID:     uint32(id),
		HashBytes:      zstdDictHashBytes,
		ZstdDictCompat: true,
	}
	if level != 0 {
		opts.ZstdLevel = zstdLevel(int(level))
	}

	out, err := dict.BuildZstdDict(input, opts)
	if err != nil {
		return internalError(l, err, "zstd dict training failed")
	}

	l.Push(lua.LString(out))
	l.Push(lua.LNil)
	return 2
}

func zstdInspectDict(l *lua.LState) int {
	if l.Get(1).Type() != lua.LTString {
		return invalidInputError(l, "dictionary must be a string")
	}
	data := l.ToString(1)
	if data == "" {
		return invalidInputError(l, "dictionary cannot be empty")
	}

	info, err := zstd.InspectDictionary([]byte(data))
	if err != nil {
		return invalidInputError(l, "invalid zstd dictionary")
	}

	result := lua.CreateTable(0, 2)
	result.RawSetString("id", lua.LNumber(info.ID()))
	result.RawSetString("content_size", lua.LNumber(info.ContentSize()))
	l.Push(result)
	l.Push(lua.LNil)
	return 2
}
