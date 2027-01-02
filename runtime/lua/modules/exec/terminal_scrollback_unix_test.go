// SPDX-License-Identifier: MPL-2.0

//go:build unix

package exec

import (
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

// The child prints more lines than the default history holds, waits until the
// emulator has answered a status query, and reports that through a FIFO. The
// script then scrolls to the top and releases the child with a key; input
// events are handled in order, so every wheel event precedes the exit.
func TestExecutorTerminalKeepsRequestedScrollback(t *testing.T) {
	dir := t.TempDir()
	fifo, script := filepath.Join(dir, "ready"), filepath.Join(dir, "child.sh")
	require.NoError(t, syscall.Mkfifo(fifo, 0o600))
	require.NoError(t, os.WriteFile(script, []byte(`i=1
while [ $i -le 400 ]; do printf '\r\nline%d' $i; i=$((i+1)); done
stty raw -echo
printf '\033[5n'
dd bs=1 count=4 >/dev/null 2>&1
echo ready > "$1"
dd bs=1 count=1 >/dev/null 2>&1
`), 0o600))

	for _, test := range []struct {
		options string
		oldest  bool
	}{
		{options: `{scrollback = 500}`, oldest: true},
		{options: `{scrollback = 0}`},
		{options: `{}`},
	} {
		port := &scrollbackTestPort{}
		runExecScriptWithPort(t, `
local function main()
    local waiter = assert(executor:exec("cat '`+fifo+`'"))
    local ready = assert(waiter:stdout_stream())
    assert(waiter:start())
    local terminal = assert(executor:terminal("sh '`+script+`' '`+fifo+`'", `+test.options+`))
    assert(ready:read())
    for _ = 1, 140 do
        assert(terminal:send({type = "mouse", action = "wheel", button = "wheel_up", x = 1, y = 1}))
    end
    assert(terminal:send({type = "key", key = "x", key_type = "runes", action = "press"}))
    local finished = terminal:done():receive()
    if finished.terminal_error then error(finished.terminal_error) end
    waiter:wait()
    return {}
end
return {main = main}
`, port)
		// Three-line wheel steps from a live top of line377 reach line2, far
		// above the oldest line of the default history.
		require.Equal(t, test.oldest, slices.Contains(port.top, "line2"), test.options)
	}
}
