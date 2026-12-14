<!-- SPDX-License-Identifier: MPL-2.0 -->

# stream

Stream read/write operations. IO, nondeterministic.

## Types

Stream module does not export module-level functions. Stream objects are obtained from other modules (e.g., an HTTP request via `req:stream()`).

### Stream

Stream object for reading, writing, and seeking through data.

| Method | Signature | Returns | Notes |
|--------|-----------|---------|-------|
| read | (size?: integer) | string?, error? | At EOF both results are nil. size=0 selects the default chunk |
| write | (data: string) | integer, error | Yields. Returns bytes written |
| seek | (whence?: string, offset?: integer) | integer, error | Yields. Returns new position |
| flush | () | boolean, error | Yields. Returns true on success |
| stat | () | table, error | Yields. Returns stream info |
| close | () | boolean, error | Yields. Returns true on success |
| scanner | (split?: string) | Scanner?, error? | Check the creation error before using the scanner |

#### stream:read(size?: integer) → string?, error?

Reads one chunk. A short read can precede more data. The dispatcher currently caps one read at 64 KiB.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| size | integer | no | 0 | Bytes to read. 0 = default 32 KiB chunk |

**Returns:**
- Success: `string, nil` - data read (may be empty string)
- EOF: `nil, nil` - end of stream
- Error: `nil, error` - structured error

**Yields:** until data available or EOF

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| stream closed | errors.INTERNAL | no |
| read failure | errors.INTERNAL | no |

#### stream:write(data: string) → integer, error

Writes data to stream.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| data | string | yes | - | Data to write |

**Returns:**
- Success: `integer, nil` - number of bytes written
- Error: `0, error` - structured error

**Yields:** until write completes

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| stream closed | errors.INTERNAL | no |
| stream not writable | errors.INTERNAL | no |
| write failure | errors.INTERNAL | no |

#### stream:seek(whence?: string, offset?: integer) → integer, error

Seeks to position in stream. An invalid whence raises a Lua argument error.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| whence | string | no | "set" | "set" (from start), "cur" (from current), "end" (from end) |
| offset | integer | no | 0 | Offset in bytes |

**Returns:**
- Success: `integer, nil` - new position from start
- Error: `-1, error` - structured error

**Yields:** until seek completes

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| stream not seekable | errors.INTERNAL | no |
| seek failure | errors.INTERNAL | no |

#### stream:flush() → boolean, error

Asks the provider to flush if supported. A provider without a flusher returns success without work.

**Returns:**
- Success: `true, nil`
- Error: `false, error` - structured error

**Yields:** until flush completes

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| stream closed | errors.INTERNAL | no |
| flush failure | errors.INTERNAL | no |

#### stream:stat() → table, error

Returns stream metadata and capabilities.

**Returns:**
- Success: `table, nil` - info table with fields below
- Error: `nil, error` - structured error

**Info table fields:**

| Field | Type | Notes |
|-------|------|-------|
| size | integer | Total size in bytes (-1 if unknown) |
| position | integer | Current position in bytes (-1 when unavailable) |
| readable | boolean | Stream supports reading |
| writable | boolean | Stream supports writing |
| seekable | boolean | Stream supports seeking |

**Yields:** until stat completes

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| stream closed | errors.INTERNAL | no |
| stat failure | errors.INTERNAL | no |

#### stream:close() → boolean, error

Closes stream and releases resources.

**Returns:**
- Success: `true, nil`
- Error: `false, error` - structured error

**Yields:** until close completes

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| close failure | errors.INTERNAL | no |

**Notes:**
- Close once. A repeated close on the removed handle returns false and an error.
- Further operations after close will fail

#### stream:scanner(split?: string) → Scanner?, error?

Creates a scanner for tokenizing stream content. An invalid split mode raises a Lua argument error.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| split | string | no | "lines" | Split mode: "lines", "words", "bytes", "runes" |

**Returns:**
- Success: `Scanner, nil` - scanner object
- Error: `nil, error` - structured error

**Yields:** until scanner created

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| stream closed | errors.INTERNAL | no |
| scanner creation failure | errors.INTERNAL | no |

### Scanner

Scanner for tokenizing stream content. Returned by `stream:scanner()`.

| Method | Signature | Returns | Notes |
|--------|-----------|---------|-------|
| scan | () | boolean, error | Yields. Returns true if token available |
| text | () | string | Returns last scanned token text |
| err | () | string\|nil | Returns scanner error if any |

#### scanner:scan() → boolean, error

Scans for next token.

**Returns:**
- Success with token: `true, nil` - token available via `text()`
- Stopped: `false, nil` - check `scanner:err()` for a read or tokenization error before concluding EOF
- Error: `false, error` - structured error

**Yields:** until next token scanned or EOF

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| scanner closed | errors.INTERNAL | no |
| another scan is already in progress on this scanner | errors.INTERNAL | no |
| scan failure | errors.INTERNAL | no |

**Notes:**
- Use one consumer per scanner. A second scan that overlaps a pending read returns an error without consuming a token.
- Must call before `text()` to advance scanner
- Returns false at EOF without error
- Updates internal state for `text()` and `err()`

#### scanner:text() → string

Returns text of last scanned token.

**Returns:** `string` - token text (empty if no token scanned yet)

**Notes:**
- Non-yielding, synchronous operation
- Returns last token from previous `scan()` call
- Empty string if `scan()` not called or returned false

#### scanner:err() → string|nil

Returns scanner error if any occurred during scanning.

**Returns:** `string|nil` - error message or nil if no error

**Notes:**
- Non-yielding, synchronous operation
- Returns error from last `scan()` call
- Nil if no error occurred

## Example

This helper borrows a readable stream and a callback returning a result and optional error. The caller owns the stream. For example, obtain the body from an HTTP request with `req:stream()`. Filesystem volumes return a separate file type.

```lua
local function consume_lines(body, consume)
    local scanner, err = body:scanner("lines")
    if err then return nil, err end
    while true do
        local has_token, scan_err = scanner:scan()
        if scan_err then return nil, scan_err end
        if not has_token then
            local message = scanner:err()
            if message then return nil, message end
            return true, nil
        end
        local _, callback_err = consume(scanner:text())
        if callback_err then return nil, callback_err end
    end
end
```
