<!-- SPDX-License-Identifier: MPL-2.0 -->

# queue

Message queue operations for publishing and consuming messages. IO, nondeterministic.

## Loading

```lua
local queue = require("queue")
```

## SQS MessagePack bodies

Consumers on an `application/msgpack` queue accept legacy raw bytes and bodies beginning with `wippy:msgpack:v1:` followed by standard padded Base64. The driver decodes the envelope before delivering the message. An unknown envelope version, empty encoded body or invalid Base64 leaves the message on SQS for redelivery or the queue's configured dead-letter policy.

Publishers keep the legacy raw format by default. A MessagePack body that is invalid UTF-8 fails before sending because the SDK would change its bytes. Upgrade all consumers, including external readers, before setting `driver_options.sqs.msgpack_envelope` to `true` on an `application/msgpack` queue. This enables the envelope for single and batch sends. To roll back, disable framed writes and drain all framed messages before reverting readers.

The prefix, Base64 body and user attribute names, types and values count toward the SQS 1 MiB message and batch limits. Each message can include at most 10 user attributes, including the automatic timestamp when present. Delay, group ID and deduplication ID use separate SQS fields. A message over either service limit fails validation before any message in that publish call is sent. A queue can enforce a lower individual message limit.

Upgrade every reader of a shared queue before sending framed bodies. An older reader can interpret the first byte of the prefix as the integer `119` and acknowledge the wrong value.

## Functions

### publish(queue_id: string, data: any, headers?: table) → boolean, error

Publishes a message to a queue.

| Param | Type | Required | Default | Notes |
|-------|------|----------|---------|-------|
| queue_id | string | yes | - | Queue identifier (format: "namespace:name") |
| data | any | yes | - | Message data (converted to payload) |
| headers | table | no | nil | Optional message headers |

**headers fields:**

Headers can be any key-value pairs where keys are strings and values are string, integer, number, or boolean.
Those input types remain available internally so drivers can map broker-specific
properties correctly. On the consumer side, `Message:header()` and
`Message:headers()` normalize every value to a string; missing or nil values
are exposed as nil.

Neutral keys include `correlation_id`, `reply_to`, `content_type`, `message_type`,
`encoding`, `schema`, `source`, `traceparent` and `tracestate`. Driver-prefixed
keys such as `amqp.expiration` and `sqs.delay_seconds` set broker properties.
The selected driver determines which of those properties reach the consumer.

The keys `attempts`, `x_original_queue`, `x_dead_letter_reason` and
`x_dead_letter_time` are reserved for delivery bookkeeping. Omit headers
or supply nil when no metadata is needed. A malformed header or reserved
key rejects the entire publication before payload export or manager dispatch.

**Returns:**
- Success: `true, nil`
- Error: `nil, error` - error is structured (has `:kind()`, `:message()`)

**Errors (structured):**

| Condition | Kind | Retryable | Notes |
|-----------|------|-----------|-------|
| no context | errors.INVALID | no | |
| queue publishing not allowed | errors.PERMISSION_DENIED | no | Security check failed |
| queue manager not found | errors.INVALID | no | |
| queue ID empty | errors.INVALID | no | |
| not allowed to publish to queue | errors.PERMISSION_DENIED | no | Queue-specific security check |
| message data required | errors.INVALID | no | |
| message data cannot be empty | errors.INVALID | no | |
| invalid header container, key, value or reserved field | errors.INVALID | no | No message submitted |
| publish operation fails | errors.INTERNAL | no | Queue manager error |

**Example:**

```lua
local ok, err = queue.publish("app.queue:tasks", {
    action = "process_order",
    order_id = 12345
})
if err then error(err) end

-- With headers
ok, err = queue.publish("app.queue:tasks", "simple message", {
    priority = 5,
    correlation_id = "abc-123"
})
```

### message() → Message, error

Retrieves the current message from the delivery context. Only available when processing queue messages (in consumer context).

**Returns:**
- Success: `Message` - message object with methods
- Error: `nil, error` - error is structured

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| no context | errors.INVALID | no |
| no delivery found in context | errors.INVALID | no |

**Example:**

```lua
local msg, err = queue.message()
if err then error(err) end

local id = msg:id()
local correlation_id = msg:header("correlation_id")
```

### info(queue_id: string) → table, error

Returns operational stats for a declared queue.

| Param | Type | Required | Notes |
|-------|------|----------|-------|
| queue_id | string | yes | Queue identifier (format: "namespace:name") |

**Returns:** `table, nil` on success. Keep absent fields distinct from zero.

| Driver | `message_count` | Other fields |
| --- | --- | --- |
| Memory | Messages still in the driver queue | `ready` equals that count |
| AMQP | Ready messages from passive inspection | `ready` equals that count. `consumer_count` counts broker subscriptions |
| SQS | Approximate visible plus in-flight messages | `ready` is visible and `in_flight` is currently invisible. Delayed messages are excluded |

Driver attribute bags can also expose custom fields. For lookup-only attributes,
Lua probes the four standard keys. A zero count does not prove that handlers
finished or that any particular business operation succeeded.

**Errors (structured):**

| Condition | Kind | Retryable |
|-----------|------|-----------|
| no context | errors.INVALID | no |
| queue manager not found | errors.INVALID | no |
| queue ID empty | errors.INVALID | no |
| queue not found | errors.INTERNAL | no |
| driver not found | errors.INTERNAL | no |
| driver returns no statistics or conversion fails | errors.INTERNAL | no |
| driver get info fails | errors.INTERNAL | no |

## Types

### Message

Returned by `queue.message()`. Represents a queue message being processed.

**Lifetime:** a Message wrapper is only valid while the consumer handler is running. Once the handler returns, the underlying delivery is released back to the pool; subsequent method calls on a captured wrapper return an INVALID error (`queue.Message released`). Do not store references beyond handler scope.

**Settlement:** `ack` and `nack` are single-shot — whichever call lands first wins. The consumer runtime will also auto-ack on handler success and auto-nack on handler error, but will skip the implicit settle if the handler already claimed it. Subsequent settle attempts return an INVALID error (`queue.Message already settled`).

| Method | Signature | Returns | Notes |
|--------|-----------|---------|-------|
| id | () | string, error | Message unique identifier |
| header | (key: string) | string?, error | Get normalized string value, nil if not found |
| headers | () | table, error | Get all headers as table |
| ack | () | boolean, error | Acknowledge successful processing. Single-shot. |
| nack | () | boolean, error | Signal failure, request redelivery or dead-letter. Single-shot. |

#### msg:id() → string, error

Returns the message's unique identifier.

**Returns:** `string, nil` - message ID

**Example:**

```lua
local msg = queue.message()
local id = msg:id()
```

#### msg:header(key: string) → string?, error

Returns a single header value by key.

| Param | Type | Required | Notes |
|-------|------|----------|-------|
| key | string | yes | Header key to retrieve |

**Returns:**
- `value, nil` - header value normalized to string if it exists
- `nil, nil` - if header doesn't exist

**Example:**

```lua
local msg = queue.message()
local priority = msg:header("priority")
local correlation_id = msg:header("correlation_id")
```

#### msg:headers() → table, error

Returns all message headers as a string-valued table. Drivers retain typed
values internally for broker-specific publishing, but the Lua consumer API
normalizes strings, numbers, booleans, and binary attributes consistently.

**Returns:** `{[string]: string}, nil` - table with all headers (empty table if no headers)

**Example:**

```lua
local msg = queue.message()
local headers = msg:headers()
for k, v in pairs(headers) do
    print(k, v)
end
```

For an AMQP consumer with `auto_ack: true`, the broker settles before
invocation. The handler can still read metadata while the delivery is live.
Both manual methods return `nil, error` with kind `errors.INVALID`
and a later handler failure cannot request broker redelivery. Use the default
`auto_ack: false` when settlement must depend on the handler outcome.

#### msg:ack() → boolean, error

Acknowledges successful processing. Single-shot: only one of `ack`/`nack` (including the consumer's post-handler auto-settle) can take effect per delivery.

**Returns:**
- Success: `true, nil`
- Error: `nil, error` - error is structured

**Errors (structured):**

| Condition | Kind | Retryable | Notes |
|-----------|------|-----------|-------|
| queue.Message released | errors.INVALID | no | Called after the handler returned |
| no context | errors.INVALID | no | |
| queue.Message already settled | errors.INVALID | no | Prior manual or auto settle won |
| driver ack fails | errors.INTERNAL | no | Broker-side error, caller ctx error if cancelled |

**Example:**

```lua
local msg = queue.message()
local ok, err = msg:ack()
if err then error(err) end
```

#### msg:nack() → boolean, error

Signals processing failure. Redelivery or dead-letter routing is driver-dependent. Single-shot (see `msg:ack`).

**Returns:**
- Success: `true, nil`
- Error: `nil, error` - error is structured

**Errors (structured):** same table as `msg:ack`.

**Example:**

```lua
local msg = queue.message()
local ok, err = msg:nack()
if err then error(err) end
```

## Errors

This module returns structured errors. Check kind with `errors.*` constants:

```lua
local ok, err = queue.publish("app.queue:tasks", data)
if err then
    if err:kind() == errors.PERMISSION_DENIED then
        -- the security policy denies the publish
    elseif err:kind() == errors.INVALID then
        -- bad input
    elseif err:kind() == errors.INTERNAL then
        -- queue manager error
    end
end
```

**Possible kinds:** `errors.INVALID`, `errors.PERMISSION_DENIED`, `errors.INTERNAL`

## Example

```lua
local queue = require("queue")
local logger = require("logger")

-- Publishing a message
local ok, err = queue.publish("app.queue:tasks", {
    action = "send_email",
    user_id = 456,
    template = "welcome"
}, {
    priority = 10,
    correlation_id = "req-789"
})

if err then
    logger:error("publish failed", {error = tostring(err)})
    return
end

-- Consuming a message (in consumer context)
local msg, err = queue.message()
if err then
    logger:error("failed to get message", {error = tostring(err)})
    return
end

local msg_id = msg:id()
local priority = msg:header("priority")
local all_headers = msg:headers()

logger:info("processing message", {
    msg_id = msg_id,
    priority = priority,
    headers = all_headers
})
```
