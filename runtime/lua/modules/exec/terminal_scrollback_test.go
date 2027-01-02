// SPDX-License-Identifier: MPL-2.0

package exec

import (
	"strconv"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/wippyai/go-lua/types/typ"
	ttyapi "github.com/wippyai/runtime/api/tty"
	"github.com/wippyai/runtime/service/terminal/proxy"
)

// scrollbackTestPort records the first row of every presented frame and
// counts surface leases.
type scrollbackTestPort struct {
	top    []string
	opened int
	mu     sync.Mutex
}

func (*scrollbackTestPort) InputController() ttyapi.InputController { return terminalTestInput{} }
func (p *scrollbackTestPort) OpenSurface(ttyapi.SurfaceOptions) (ttyapi.Surface, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.opened++
	return p, nil
}
func (p *scrollbackTestPort) Present(frame ttyapi.Frame) (ttyapi.PresentStats, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.top = append(p.top, frame.Rows[0])
	return ttyapi.PresentStats{Rows: len(frame.Rows)}, nil
}
func (*scrollbackTestPort) Invalidate()  {}
func (*scrollbackTestPort) Close() error { return nil }

func TestExecutorTerminalRejectsInvalidScrollback(t *testing.T) {
	port := &scrollbackTestPort{}
	out := runExecScriptWithPort(t, `
local function main()
    local rejected = 0
    for _, value in ipairs({-1, 1.5, `+strconv.Itoa(proxy.MaxScrollback+1)+`, "100", true}) do
        local terminal, err = executor:terminal("sh", {scrollback = value})
        if terminal == nil and err and err:kind() == errors.INVALID
            and err:message():find("scrollback", 1, true) then
            rejected = rejected + 1
        end
    end
    return {rejected = rejected}
end
return {main = main}
`, port)
	require.Equal(t, 5, luaInt(t, out, "rejected"))
	require.Zero(t, port.opened, "an invalid option must not lease the surface")
}

func TestExecutorTerminalTypesDeclareScrollback(t *testing.T) {
	method := func(name string) []string {
		face, ok := executorType.(*typ.Interface)
		require.True(t, ok)
		for _, candidate := range face.Methods {
			if candidate.Name != name {
				continue
			}
			options, ok := candidate.Type.Params[2].Type.(*typ.Record)
			require.True(t, ok)
			fields := make([]string, 0, len(options.Fields))
			for _, field := range options.Fields {
				fields = append(fields, field.Name)
			}
			return fields
		}
		t.Fatalf("no method %s", name)
		return nil
	}
	require.Contains(t, method("terminal"), "scrollback")
	require.NotContains(t, method("exec"), "scrollback")
	require.Subset(t, method("terminal"), method("exec"))
}
