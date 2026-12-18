<!-- SPDX-License-Identifier: MPL-2.0 -->

# ctx

Read-only context value access. Nondeterministic.

## Loading

```lua
local ctx = require("ctx")
```

## Functions

### get(key: string | number | error) → any, error

Retrieves a single value from the execution context by key.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| key | string, number or error | yes | - | Numbers and errors use their Lua string representation. |

**Returns:** Value of any type (string, number, boolean, table) and nil error on success, or `nil, error` on failure

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| key is empty string | errors.INVALID | no |
| key not found in context | errors.NOT_FOUND | no |
| no context available | errors.INTERNAL | no |

**Notes:**
- Check the returned value against the application contract before using it.
- Maps and arrays are recursively copied into Lua tables. Local function and process contexts preserve Go `int` and `int64` values as exact Lua integers.
- Use decimal strings for large identifiers passed to Temporal workflows and activities. Temporal decodes numbers in context headers as floating-point values. For example, the number `9007199254740993` can become `9007199254740992`, while the string `"9007199254740993"` reaches both unchanged.
- Context values are read-only; use this to access values passed from parent processes or functions

### all() → table, error

Retrieves all context values as a table.

**Returns:** Table with all context key-value pairs, or empty table if no values exist. A missing execution context returns `nil, errors.INTERNAL`.

**Notes:**
- Returns empty table `{}` when no context values are set
- Table keys are strings, values can be any type
- Useful for inspecting all available context data

## Errors

This module returns structured errors. Check kind with `errors.*` constants:

```lua
local val, err = ctx.get("request_id")
if err then
    if err:kind() == errors.NOT_FOUND then
        -- key doesn't exist in context
    elseif err:kind() == errors.INVALID then
        -- empty key provided
    end
end
```

**Possible kinds:** `errors.INVALID`, `errors.NOT_FOUND`, `errors.INTERNAL`

## Example

```lua
local ctx = require("ctx")

-- Get single value
local request_id, err = ctx.get("request_id")
if err then
    if err:kind() == errors.NOT_FOUND then
        print("No request_id in context")
    else
        error(err)
    end
end

-- Get complex value (table)
local config, err = ctx.get("config")
if not err then
    print(config.max_retries, config.timeout)
end

-- Get all context values
local all, err = ctx.all()
if err then
    error(err)
end
for key, value in pairs(all) do
    print(key, value)
end
```
