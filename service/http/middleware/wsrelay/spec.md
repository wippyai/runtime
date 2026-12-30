<!-- SPDX-License-Identifier: MPL-2.0 -->

# WebSocket Integration Guide for Wippy Runtime

## 1. Setup Overview

The Wippy Runtime WebSocket system consists of:
- Lua HTTP handler (authentication)
- Go WebSocket relay middleware
- Lua hub process (connection management)

## 2. Authentication Endpoint

Create a Lua HTTP handler (`ws_auth.lua`):

```lua
local http = require("http")
local json = require("json")

function handler()
    local req = http.request()
    local res = http.response()
    
    -- Look up hub process by name
    local hub_pid = process.registry.lookup("my_ws_hub")
    
    -- Create relay configuration
    local relay_config = {
        target_pid = hub_pid,
        message_topic = "ws.message",
        heartbeat_interval = "30s", -- Optional; "0s" disables heartbeats
        idle_timeout = "5m",        -- Optional; omitted or "0s" disables idle timeout
        hard_timeout = "1h",        -- Optional; omitted or "0s" disables hard lifetime cap
        metadata = {
            client_type = "web",
            version = "1.0"
        }
    }
    
    -- Set special header for relay middleware
    local config_json, err = json.encode(relay_config)
    if err then
        res:set_status(500)
        res:write_json({ error = "Failed to encode config" })
        return
    end
    
    res:set_header("X-WS-Relay", config_json)
end

return { handler = handler }
```

### `X-WS-Relay` Configuration Fields

| Field | Required | Default | Meaning |
|-------|----------|---------|---------|
| `target_pid` | **Yes** | — | PID of the actor that owns this connection and receives `ws.join`, `ws.message`, `ws.heartbeat`, and `ws.leave`. |
| `message_topic` | No | `"ws.message"` | Relay topic used for inbound client→server frames. |
| `heartbeat_interval` | No | `"30s"` | Go duration string for periodic `ws.heartbeat` notifications to `target_pid`. Set `"0s"` to disable heartbeats. Invalid or negative durations are rejected with HTTP `400 Bad Request` before upgrade. |
| `idle_timeout` | No | disabled (`"0s"`) | Go duration string for inactivity timeout. Resets on application traffic in either direction (inbound client frames or outbound payloads forwarded to the client). Periodic `ws.heartbeat` ticks and `ws.control` commands do **not** reset `idle_timeout`. On expiry, closes the socket with status `1000` (`idle timeout`) and emits `ws.leave` to `target_pid`. Invalid or negative durations are rejected with HTTP `400 Bad Request` before upgrade. |
| `hard_timeout` | No | disabled (`"0s"`) | Go duration measured from connection creation, including after a control update. Traffic does not extend it. Expiry emits `ws.leave` and normally closes the socket with status `1000` (`hard timeout`). If a write is blocked, the deadline interrupts it and the peer may see a disconnect without a close frame. Invalid or negative durations are rejected with HTTP `400 Bad Request` before upgrade. |
| `metadata` | No | `nil` | Arbitrary JSON object forwarded in `ws.join`, `ws.heartbeat`, and `ws.leave` payloads. |

### Why `target_pid` Is Required on `X-WS-Relay` (vs Optional on `X-SSE-Relay`)

`X-WS-Relay` and `X-SSE-Relay` share the same lifecycle and timeout configuration surface (`message_topic`, `heartbeat_interval`, `idle_timeout`, `hard_timeout`, `metadata`, origin allow-listing, and runtime `*.control` updates), while intentionally keeping `target_pid` semantics aligned with each transport's protocol physics:

- **`X-WS-Relay` (full-duplex):** Clients can immediately transmit inbound WebSocket frames as soon as the upgrade completes. Requiring `target_pid` on `X-WS-Relay` guarantees every inbound `ws.message` frame has a bound actor mailbox from the moment of upgrade. Connections can still be handed off to another actor later via `ws.control` with a new `target_pid` (with ordered `ws.leave` → `ws.join` handoff).
- **`X-SSE-Relay` (one-way server→client):** Clients cannot send frames over an SSE stream, so `X-SSE-Relay` allows omitting `target_pid` (detached mode) and emitting a `ready` event carrying `stream_pid` for late producer attachment via `sse.control`.

## 3. Hub Process Implementation

Create the hub process (`ws_hub_process.lua`):

```lua
local json = require("json")

function run()
    -- Register this process with a name for discovery
    process.registry.register("my_ws_hub")
    print("WebSocket hub started with PID:", process.pid())
    
    -- Store connected clients
    local clients = {}
    local client_count = 0
    
    -- Create message inbox
    local inbox = process.inbox()
    local events = process.events()
    
    -- Main event loop
    while true do
        local result = channel.select({
            inbox:case_receive(),
            events:case_receive()
        })
        
        if result.channel == inbox then
            local msg = result.value
            if not msg then goto continue end
            
            local topic = msg:topic()
            local payload = msg:payload() and msg:payload():data()
            local sender = msg:from() or "unknown"
            
            if topic == "ws.join" then
                -- Parse client info from JSON
                if type(payload) == "string" then
                    local client_info, err = json.decode(payload)
                    if err then
                        print("Error decoding join payload:", err)
                        goto continue
                    end
                    
                    local client_pid = client_info.client_pid
                    if not client_pid then
                        print("Missing client_pid in join payload")
                        goto continue
                    end
                    
                    print("Client joined:", client_pid)
                    
                    -- Store client with metadata
                    clients[client_pid] = {
                        connected_at = os.time(),
                        metadata = client_info.metadata or {}
                    }
                    client_count = client_count + 1
                    
                    -- Send welcome message
                    process.send(client_pid, "welcome", {
                        message = "Connected successfully",
                        client_count = client_count
                    })
                end
                
            elseif topic == "ws.leave" then
                -- Handle client disconnect
                if type(payload) == "string" then
                    local client_info, err = json.decode(payload)
                    if err then
                        print("Error decoding leave payload:", err)
                        goto continue
                    end
                    
                    local client_pid = client_info.client_pid
                    if not client_pid then
                        print("Missing client_pid in leave payload")
                        goto continue
                    end
                    
                    if clients[client_pid] then
                        clients[client_pid] = nil
                        client_count = client_count - 1
                        print("Client left:", client_pid)
                    end
                end
                
            elseif topic == "ws.message" then
                -- Process application messages
                if type(payload) == "string" then
                    local data, err = json.decode(payload)
                    if err then
                        print("Error decoding message payload:", err)
                        goto continue
                    end
                    
                    -- Handle different message types
                    if data.type == "command" then
                        processCommand(data, sender, clients)
                    elseif data.type == "chat" then
                        broadcastChat(data, sender, clients)
                    end
                end
                
            elseif topic == "ws.heartbeat" then
                -- Update client heartbeat information
                if type(payload) == "string" then
                    local heartbeat_info, err = json.decode(payload)
                    if err then
                        print("Error decoding heartbeat payload:", err)
                        goto continue
                    end
                    
                    local client_pid = heartbeat_info.client_pid
                    if client_pid and clients[client_pid] then
                        clients[client_pid].last_heartbeat = os.time()
                        clients[client_pid].uptime = heartbeat_info.uptime
                    end
                end
            end
        elseif result.channel == events then
            -- Handle process events
            local event = result.value
            if event.kind == process.event.CANCEL then
                break
            end
        end
        ::continue::
    end
    
    return { status = "shutdown", clients = client_count }
end

-- Example function for processing commands
function processCommand(data, sender, clients)
    if data.command == "broadcast" and data.message then
        -- Broadcast message to all clients
        for client_pid, _ in pairs(clients) do
            process.send(client_pid, "broadcast", {
                from = "system",
                message = data.message
            })
        end
    end
end

-- Example function for broadcasting chat messages
function broadcastChat(data, sender, clients)
    if data.message then
        -- Get sender nickname from metadata
        local nickname = "Anonymous"
        if clients[sender] and clients[sender].metadata.nickname then
            nickname = clients[sender].metadata.nickname
        end
        
        -- Broadcast to all clients
        for client_pid, _ in pairs(clients) do
            process.send(client_pid, "chat", {
                from = nickname,
                message = data.message,
                timestamp = os.time()
            })
        end
    end
end

return { run = run }
```

## 4. Application Configuration (in _index.yaml)

```yaml
version: "1.0"
namespace: app.websocket.myapp

entries:
  # Hub Process Service
  - name: ws_hub.service
    kind: process.service
    process: ws_hub.process
    host: system:processes
    lifecycle:
      auto_start: true
      
  # Process Implementation
  - name: ws_hub.process
    kind: process.lua
    source: file://ws_hub_process.lua
    method: run
    modules: [ time, json ]

  # Auth Function
  - name: ws_auth
    kind: function.lua
    source: file://ws_auth.lua
    method: handler
    modules: [ http, json ]

  # HTTP Endpoint
  - name: ws_auth.endpoint
    kind: http.endpoint
    method: GET
    path: /ws/connect
    func: ws_auth
```

### Router Options

The `websocket_relay` middleware reads these keys from the `options` of the router it is attached to:

| Option | Default | Meaning |
|--------|---------|---------|
| `wsrelay.allowed.origins` | same origin only | Comma-separated origin patterns accepted for the upgrade; falls back to `allow_origins`, then `allowed_origins` |
| `wsrelay.read.limit` | `32768` | Largest client message in bytes; a larger one closes the connection with status 1009 (message too big) and is logged at WARN |

Each client message is buffered whole, so a raised `wsrelay.read.limit` raises the worst-case memory to roughly the limit times the number of open connections.

Option values are strings, so quote numbers in YAML:

```yaml
  - name: ws.router
    kind: http.router
    meta:
      server: gateway
    prefix: /ws
    middleware:
      - websocket_relay
    options:
      wsrelay.allowed.origins: "*.example.com"
      wsrelay.read.limit: "8388608"
```

## 5. Client-Side Connection (JavaScript)

```javascript
// Connect to WebSocket endpoint
const socket = new WebSocket('ws://your-server.com/api/v1/ws/connect');

// Handle connection open
socket.addEventListener('open', (event) => {
    console.log('Connected to server');
    
    // Send metadata update
    socket.send(JSON.stringify({
        type: 'update_metadata',
        nickname: 'User123',
        avatar: 'default'
    }));
});

// Handle messages from server
socket.addEventListener('message', (event) => {
    const message = JSON.parse(event.data);
    
    // Handle message topics
    if (message.topic === 'welcome') {
        console.log('Welcome message:', message.data.message);
    } else if (message.topic === 'chat') {
        console.log(`${message.data.from}: ${message.data.message}`);
    } else if (message.topic === 'broadcast') {
        console.log(`BROADCAST: ${message.data.message}`);
    }
});

// Send a chat message
function sendChat(message) {
    socket.send(JSON.stringify({
        type: 'chat',
        message: message
    }));
}

// Close connection
function disconnect() {
    socket.close();
}
```

## 6. Reconfiguring WebSocket Connections

To hand off a WebSocket connection to a new `target_pid` or adjust routing/lifecycle timers at runtime, send a `ws.control` message to `client_pid`. Both structured Lua tables and JSON-encoded strings are accepted; omitted fields preserve their current values, while setting `idle_timeout` or `hard_timeout` to `""` or `"0s"` disables that timer and setting `heartbeat_interval` to `""` restores the 30s default (`"0s"` disables heartbeats). Note that `target_pid` cannot be cleared to `""` because full-duplex WebSocket relays always require an active target actor.

```lua
-- Send a control message to the WebSocket connection (Lua table or JSON string)
function reconfigureConnection(client_pid, new_target_pid)
    return process.send(client_pid, "ws.control", {
        target_pid = new_target_pid,
        message_topic = "ws.new_topic", -- Optional
        idle_timeout = "2m",            -- Optional; "" or "0s" disables
        hard_timeout = "30m",           -- Optional; "" or "0s" disables
        heartbeat_interval = "15s",     -- Optional; "0s" disables, "" restores 30s default
        metadata = {
            new_property = "value"
        }
    })
end
```

## 7. Key WebSocket Topics

- `ws.join`: Client connected to server
- `ws.leave`: Client disconnected from server
- `ws.message`: Application messages
- `ws.control`: Connection control commands
- `ws.heartbeat`: Regular connection status updates
- `ws.close`: Force close a connection