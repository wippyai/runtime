<!-- SPDX-License-Identifier: MPL-2.0 -->

# tty

Terminal input, styled text, physical presentation surfaces, and local virtual
viewports. IO, process-scoped, nondeterministic.

```lua
local tty = require("tty")
```

## Model

A `Surface` is one process's exclusive presentation lease on its terminal port.
It publishes complete row snapshots; the backend owns diffing and terminal
recovery. A `Canvas` is an in-process styled-cell composition buffer. A
`Viewport` is a local, structured terminal boundary that lets one process host
another process's surface without sharing byte streams or scheduler internals.

The shell decides where viewport content appears and translates input into the
child's one-based coordinates. The child sees an ordinary `tty` port and does
not know whether it is full-screen, tiled, tabbed, or hidden.

Viewports are local to one runtime node. They are opaque capabilities, not
serializable network references. A remote transport can implement the same Go
port contracts, but this module does not make local handles remotely valid.

## Module functions

| Function | Returns | Purpose |
|---|---|---|
| `start()` | `boolean, error?` | Start input delivery for the current port |
| `stop()` | `boolean, error?` | Stop input delivery |
| `screen_size()` | `width, height, error?` | Read current terminal dimensions |
| `events()` | `EventChannel, error?` | Subscribe once to canonical TTY events |
| `mouse(enable)` | `boolean, error?` | Enable or disable mouse reporting |
| `surface(options?)` | `Surface, error?` | Acquire the port's presentation lease |
| `canvas(width, height)` | `Canvas` | Allocate a bounded styled-cell buffer |
| `viewport(options?)` | `Viewport, error?` | Create a local virtual viewport |
| `attach(handle)` | `Viewport, error?` | Attach another viewer to a local viewport |
| `style()` | `Style` | Create a chainable text style |
| `bind(config)` | `KeyBinding` | Create a key matcher |

Call `events()` before or near `start()` so an interactive producer is ready to
consume input. On virtual ports, `start()` opens viewer-to-producer event
delivery and `stop()` closes it; `Viewport:send()` outside that interval fails
instead of silently losing input. Resize is independent of input state.

## Events

Every event is a record discriminated by `type`:

| Type | Fields |
|---|---|
| `key` | `key`, `key_type`, `action`, `alt`, `ctrl`, `shift` |
| `mouse` | `action`, `button`, `x`, `y`, `alt`, `ctrl`, `shift` |
| `resize` | `width`, `height` |
| `start` | `width`, `height` |
| `focus` | `focused` |
| `visibility` | `visible` |
| `paste` | `text` |
| `close` | none |

Coordinates are one-based. Focus reports keyboard ownership; visibility only
reports whether repainting is useful. Neither field prescribes application
lifecycle or background computation.

## Surface

```lua
local surface = assert(tty.surface({
    alternate_screen = true,
    hide_cursor = true,
    synchronized_output = true,
}))
```

Only one surface may be open on a port. `close()` is idempotent and releases the
lease; physical backends restore terminal modes. Garbage collection is a safety
net, not the preferred ownership boundary.

### `surface:present(rows, options?) -> stats, error?`

Publishes a complete array of row strings. `options.cursor` has one-based `x`
and `y` plus `visible`. Omitting the cursor preserves the last explicit cursor
state. The returned immutable stats record contains `rows`, `changed_rows`, and
`bytes_written`. An unchanged physical frame performs no write.

`options.width` and `options.height` state the size in cells the rows were drawn
for. Row strings carry no size, and the runtime does not derive one from them or
from the terminal, so pass the dimensions the frame was laid out with:

```lua
local width, height = event.width, event.height -- from "start" or "resize"
local canvas = tty.canvas(width, height)
-- ... draw ...
surface:present(canvas:rows(), {width = width, height = height})
```

Provide both or neither, within the viewport size limits. The size belongs to
that one frame: a later present without it has an unknown size. A virtual
viewport publishes an update when the size changes, even if rows, cursor, and
images are identical. A physical surface paints the rows regardless of it.
`executor:terminal()` states the PTY emulator's size itself.

### `surface:invalidate() -> boolean`

Forgets backend presentation state without erasing the logical frame. The next
present commits even when its rows are unchanged. Use this after an outer
terminal resize or another owner may have disturbed physical state.

### `surface:close() -> boolean, error?`

Releases the surface exactly once and returns the first close result on later
calls.

## Canvas

`tty.canvas(width, height)` creates a bounded ANSI-aware cell buffer. It clips
at cell boundaries, understands grapheme width and styles, and prevents clipped
escape sequences from leaking into neighboring content.

Drawing accepts styled text, not terminal commands. SGR colors and OSC 8 links
are preserved; terminal erase, cursor-motion, and other control-only output is
not emitted. Each placement is clipped independently. A newline ends a row;
use `put_rows` for multiple rows and paint shell borders separately from child
content.

| Method | Purpose |
|---|---|
| `clear(fill?)` | Clear all cells, optionally repeating a styled fill |
| `put(x, y, text, width?)` | Place and clip one styled row |
| `put_rows(x, y, rows, width?)` | Place multiple styled rows atomically after validation |
| `rows()` | Render the complete row array for a surface |

Canvas coordinates are one-based but may be negative for clipping. Canvas area
is capped at 262,144 cells.

## Viewport

```lua
local view = assert(tty.viewport({width = 80, height = 24}))
local child = assert(process.with_options({terminal = assert(view:grant())})
    :spawn("app:child", "app:workers"))
```

`grant()` returns the one-shot producer capability. Admission consumes it
transactionally: a rejected process start restores an unresolved grant, while
a process that has resolved the port consumes it permanently. Unsupported
hosts reject terminal attachments rather than dropping them.

When the producer exits, the viewport keeps its handle, viewers, mounts,
geometry, page, and last frame, and `grant()` returns a fresh grant for a
replacement producer. The exit is delivered to linked and monitoring processes
only after the producer's port has retired, so an exit handler can spawn the
replacement directly:

```lua
local child = assert(process.with_options({terminal = assert(view:grant())})
    :spawn("app:child-v2", "app:workers"))
```

While a producer is attached or its spawn is being admitted, `grant()` returns
an error. A retired producer's port cannot present frames or change input.

`handle()` returns a local viewport identifier. `tty.attach(handle)` adds a local
viewer; a non-owner requires `tty.observe`, with input and resize granted only
when permitted by its scope. The creating process attaching its own handle,
as after an in-place upgrade, keeps creator authority: it can issue grants,
mount the viewport and change its page. Handles do not grant authority by themselves and
do not cross nodes; use recipient-bound mounts for delegation.

| Method | Purpose |
|---|---|
| `grant()` | Return the creator's producer grant; a fresh one after each producer retires |
| `handle()` | Return the local viewer handle |
| `snapshot(after_revision?)` | Read current dimensions, rows, frame size, cursor, and revision; return `nil` when unchanged |
| `updates()` | Return a channel of coalesced revision watermarks |
| `send(event)` | Forward validated input to a started producer |
| `resize(width, height)` | Update geometry and notify producer/viewers when changed |
| `close()` | Detach only this viewer |
| `set_page(page?)` | Creator process only: replace opaque page defaults, or clear them with `nil` |

Updates are bounded hints, not an event log. A slow viewer receives the newest
available watermark and must call `snapshot()`. Presentation and resize never
block on slow viewers. Closing the last viewer does not kill a live producer;
closing the producer port does not destroy state while viewers remain.

`snapshot().width` and `height` are the viewport's current size.
`frame_width` and `frame_height` are the size the producer stated for the frame
in `rows`. They differ from the current size after a resize, until the producer
presents a frame for the new size. Both are `nil` when the producer stated no
size; treat that as unknown, not as matching the viewport. Captures and mounted
views, local or remote, report the same values.

```lua
local snapshot = view:snapshot()
local current = snapshot.frame_width == snapshot.width
    and snapshot.frame_height == snapshot.height
```

## Opaque viewport pages

A compositing shell can supply its page defaults once, without rewriting child
ANSI output or filling behind every child row:

```lua
local view = assert(tty.viewport({width = 80, height = 24,
    page = {foreground = "#102030", background = "#f0e0d0"}}))
-- When the shell changes palette; the producer need not repaint default cells.
assert(view:set_page({foreground = "#e0def4", background = "#191724"}))
```

Both colours must be opaque `#RRGGBB` strings. Only the creator process can change the page, including through a local handle
it reattaches after an in-process upgrade. Other viewers and delegated mounts
cannot change it, even with resize rights. `set_page(nil)` restores the
producer's original rows. Without a page, viewport output keeps its previous
terminal-default behaviour; ordinary PTY sessions keep emulator defaults.

A page resolves default foreground/background cells, SGR resets, unstyled spaces,
and omitted rows to explicit colours across the viewport width and height.
Explicit ANSI colours, attributes, hyperlinks, and painted blanks survive.
Wide glyphs clipped at the right edge become styled blanks. Frames are complete
row replacements, not terminal command streams; PTY cursor movement and erasure
are interpreted by the emulator before those rows reach the compositor.

Changed source rows are resolved once at presentation; unchanged rows reuse
cached strings. Snapshot reads do no parsing or recolouring. Page/size changes
rebuild resolved rows and advance the existing revision, waking local and mesh
observers even without producer output. Already published snapshots stay intact.
The existing mesh row format carries explicit resolved colours, so peers require
no page-policy support or protocol change. A versioned public cell-snapshot API
is separate work; this API still exports styled rows.

PTY OSC 10/11 colour queries use the viewport's page at query time. Explicit
program palettes are not automatically recoloured, and changing the page does
not force a third-party program to query again or rebuild its own palette.
Physical presentation clears old rows before painting, preserving full-width
coloured blanks and the bottom-right cell under delayed autowrap.

## Minimal composite example

```lua
local events = assert(tty.events())
assert(tty.start())
local output = assert(tty.surface({alternate_screen = true, hide_cursor = true}))
local width, height = tty.screen_size()
local child = assert(tty.viewport({width = width, height = height - 1}))
local updates = assert(child:updates())

-- Pass child:grant() through process options when spawning the producer.
-- The shell can place child:snapshot().rows into any canvas region.

assert(output:close())
assert(child:close())
assert(tty.stop())
```

For a byte-oriented PTY such as a shell, Codex, or Claude Code, use
`executor:terminal()` from the `exec` module. That adapter owns PTY emulation,
resize, input encoding, graceful termination, forced termination, and reaping;
the enclosing surface/viewport model stays the same for native and Docker
executors.

## Process-bound mounts over the mesh

See the [agent workflow guide](../../../../tests/tty-mesh/LUA_GUIDE.md) for
node/host identity, controller discovery, simulated input, and restart handling.
`tty.MountRights` names the grant options; `tty.InputEvent` describes synthetic
input (modifier flags default to false), while `tty.TTYEvent` describes received
events. Input channels support both `receive()` and `case_receive()`; a
`channel.select` result from `case_receive()` carries the corresponding event
type. Viewport update channels likewise carry an integer revision in select.

A viewport owner can delegate independent observation, input, and resize rights
using a mount reference. The reference is bound to an exact process PID,
including its node. It is not a reusable bearer credential: another process,
a different authenticated peer, or an already redeemed reference is rejected.

```lua
-- Owner, on the node hosting the viewport and producer.
local view = assert(tty.viewport({width = 100, height = 30}))
local observation = assert(view:mount(agent_pid, {observe = true}))
local control = assert(view:mount(agent_pid, {input = true, resize = true}))

-- Start the producer on this node with the existing terminal option.
local child = assert(process.with_options({terminal = view:grant()})
    :spawn("app:terminal_child", "app:workers"))
-- Pass observation/control to that exact agent through the application's
-- existing process messaging or orchestration. The child needs no mesh code.
```

```lua
-- Agent, potentially on another mesh node.
local observer = assert(tty.attach(observation))
local control = assert(tty.attach(control))
local changes = assert(observer:updates())
local snapshot = assert(observer:snapshot())

assert(control:send({type = "paste", text = "echo hello"}))
assert(control:send({
    type = "key", key = "enter", key_type = "enter", action = "press",
}))
assert(control:resize(120, 40))

-- Updates are coalesced revision hints. Read the current snapshot for state.
local revision, open = changes:receive()
if open then snapshot = observer:snapshot() end
```

`viewport:mount(recipient_pid, {observe?, input?, resize?}) -> reference, error`
requires `tty.mount` and each requested right (`tty.observe`, `tty.input`,
`tty.resize`) on the owner's viewport handle. Every right defaults to false;
an empty grant is rejected. Only the original owner can delegate, and mounted
views cannot issue producer grants or further mounts. Input does not imply
observation, and sending a resize event cannot bypass the resize right.

`viewport:revoke(reference) -> true, error` revokes an issued mount. Closing
its owner viewport or completing the owner process revokes its mounts too.
Snapshots and updates require observation rights; snapshots return `nil, error`
when access is denied or the mounted view has ended. Already delivered content
cannot be recalled by revocation.

A viewport's plain `handle()` is an address, not observation authority.
Attaching another process to that handle locally now requires `tty.observe`.
Input and resize are separately selected from the attaching process's scope.
The creator retains access to its own viewport. This intentionally tightens
older code that shared handles without assigning any observation permission.

Remote `tty.attach`, `send`, and `resize` yield through the dispatcher. Snapshot
reads use a local cache; update subscriptions retain the existing channel API.
Remote ports are not synthesized from OS file descriptors: producers keep
using their node-local terminal grant, `tty.surface`, or `executor:terminal()`.
This also preserves the existing VT interpretation of PTY output and cursor
state. Arbitrary process spawning across nodes remains the responsibility of
application orchestration; a surface mount does not grant process or exec
permissions.

Remote mounts use a 30-second lease, renewed every 10 seconds while attached.
Unused grants expire after 30 seconds; local redeemed mounts are process-owned.
Remote operations time out after 5 seconds. Re-attachment requires a fresh
mount; transport reconnection does not permit replaying terminal input.
Both nodes must advertise surface protocol version 1. Peers without that
capability are rejected before writing a new protocol class to their connection.

### Physical clipboard request

`surface:clipboard(text) -> (boolean, error?)` writes a bounded OSC52 clipboard
request on a physical surface. Text must be valid UTF-8 and at most 65,536 bytes.
The physical surface serializes it with frame writes and rejects a closed lease.
Success means the output accepted the request; terminal policy may still ignore
it. No clipboard read, operating-system acknowledgement, replay, or persistence
is provided. Virtual surfaces return unsupported; clients must route explicit
copy operations to their own physical output instead of putting them in frames.

### Retained images

`tty.image(png_bytes) -> Image, error?` validates and imports a PNG in the
asynchronous dispatcher. This is bounded ingress I/O, not pixel processing in
Lua. `image:info()` returns `{id, format, width, height, bytes}`;
`image:read()` explicitly exports its encoded PNG bytes; `image:close()` releases
its reference. Process resource cleanup closes forgotten handles.

`surface:present(rows, {images = {...}, cursor = ...})` accepts a complete image
set. Each item has `placement_id`, an `image` handle, one-based cell `x, y`,
positive `cols, rows`, optional signed `z`, source-pixel `src = {x, y, width,
height}`, and `alt`. Omit `src` to use the whole image. An explicit crop uses
zero-based pixel coordinates and requires positive width and height within the
image bounds. An invalid crop returns an error and keeps the previous frame.
Omitted `images` clears old placements. IDs are scoped to the producing surface.
The compositor must clip images before physical presentation.

`surface:capabilities()` returns `{images = "native" | "kitty" | "pending" |
"none"}`. Start terminal input before probing. The physical backend queries
through the existing input reader and times out after 250 ms. Polling before
first presentation probes before entering the alternate screen. Unsupported or
pending hosts display a dimmed text placeholder; virtual surfaces retain images.

Snapshots add `images`, `layers`, and `images_omitted`. Image metadata contains
`placement_id`, `image_id`, `kind`, destination and source geometry, `z`, `alt`,
and `resource` metadata. A plain snapshot does not retain bytes. Use yielding
`view:capture()` to atomically pin a revision and its resources, then
`capture:snapshot()` and `capture:image(image_id)`. The latter returns a new
owned Image reference. `capture:close()` releases the capture; already acquired
image references remain valid. Hashes alone never grant resource access.
