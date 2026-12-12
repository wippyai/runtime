<!-- SPDX-License-Identifier: MPL-2.0 -->

# Errors Specification

Lua modules use the Wippy Go Lua package and its `lua.Error` type.

## Error Kind Constants

Use `errors.*` constants instead of hardcoded strings for kind comparison:

| Constant | Value | Description |
|----------|-------|-------------|
| `errors.NOT_FOUND` | `"NotFound"` | Resource not found |
| `errors.ALREADY_EXISTS` | `"AlreadyExists"` | Resource already exists |
| `errors.INVALID` | `"Invalid"` | Invalid input or argument |
| `errors.PERMISSION_DENIED` | `"PermissionDenied"` | Access denied |
| `errors.UNAVAILABLE` | `"Unavailable"` | Service temporarily unavailable |
| `errors.INTERNAL` | `"Internal"` | Internal error |
| `errors.CANCELED` | `"Canceled"` | Operation canceled |
| `errors.CONFLICT` | `"Conflict"` | Resource conflict |
| `errors.TIMEOUT` | `"Timeout"` | Operation timed out |
| `errors.RATE_LIMITED` | `"RateLimited"` | Rate limit exceeded |
| `errors.UNKNOWN` | `""` | Unknown/unspecified error |

## Error Methods

Use these getters on structured errors. Supply metadata at construction time.

| Method | Returns | Description |
|--------|---------|-------------|
| `err:kind()` | `string` | Error category (use constants for comparison) |
| `err:retryable()` | `boolean` or `nil` | Retry advice, or nil when unspecified |
| `err:message()` | `string` | Error message |
| `err:details()` | `table\|nil` | Additional structured data |
| `err:stack()` | `string` | Formatted diagnostic stack with wrapping context |
| `tostring(err)` | `string` | Message text |

## Creating Errors in Lua

```lua
-- Create new error
local err = errors.new({
    message = "something failed",
    kind = errors.INVALID,
    retryable = false,
    details = {field = "name", reason = "too short"}
})

-- Wrap existing error with context
local wrapped = errors.wrap(err, "validation failed")

-- Check if error matches kind
if errors.is(err, errors.INVALID) then
    -- handle invalid input
end
```

## Creating Errors in Go Modules

```go
// Simple error
err := lua.NewLuaError(l, "string expected").
    WithKind(lua.Invalid).
    WithRetryable(false)
l.Push(lua.LNil)
l.Push(err)
return 2

// Wrap Go error
decoded, goErr := base64.StdEncoding.DecodeString(input)
if goErr != nil {
    err := lua.WrapErrorWithLua(l, goErr, "decode failed").
        WithKind(lua.Invalid).
        WithRetryable(false)
    l.Push(lua.LNil)
    l.Push(err)
    return 2
}
```

## Checking Error Kind (Correct)

```lua
local result, err = some_operation()
if err then
    if err:kind() == errors.INVALID then
        -- handle invalid input
    elseif err:kind() == errors.NOT_FOUND then
        -- handle not found
    elseif err:kind() == errors.TIMEOUT then
        -- handle timeout, maybe retry
    end
end
```

## Checking Error Kind (Wrong)

```lua
-- DO NOT hardcode strings
if err:kind() == "Invalid" then  -- wrong
    ...
end

-- Use constants instead
if err:kind() == errors.INVALID then  -- correct
    ...
end
```

## Return Convention

For an operation whose contract returns a result and an error, check the second value before using the first.

```lua
local result, err = module.operation(args)
if err then
    -- handle error
    return nil, err
end
-- use result
```

## Retryable Errors

Use explicit comparisons to preserve all three states.

```lua
local advice = err:retryable()
if advice == false then
    return nil, err
elseif advice == nil then
    -- This caller has no fallback policy for unspecified advice.
    return nil, err
end
-- The operation is a retry candidate. Check the caller's policy next.
```

An error kind alone cannot establish retryability. Before another attempt, check cancellation, the remaining deadline, the attempt limit and whether repeating the operation is safe. A timed-out write may have succeeded. Reconcile its outcome or rely on a documented idempotency guarantee before resending it.

## Error Details

Access structured error data:

```lua
local _, err = validate(data)
if err then
    local details = err:details()
    if details then
        print("Field:", details.field)
        print("Reason:", details.reason)
    end
end
```

## Go Module Implementation

Required imports:
```go
import lua "github.com/wippyai/go-lua"
```

Available Go constants:
- `lua.Unknown`
- `lua.NotFound`
- `lua.AlreadyExists`
- `lua.Invalid`
- `lua.PermissionDenied`
- `lua.Unavailable`
- `lua.Internal`
- `lua.Canceled`
- `lua.Conflict`
- `lua.Timeout`
- `lua.RateLimited`

Error creation functions:
- `lua.NewLuaError(l, message)` - Create new error with Lua stack (metatable set automatically)
- `lua.WrapErrorWithLua(l, err, context)` - Wrap Go error (metatable set automatically)
