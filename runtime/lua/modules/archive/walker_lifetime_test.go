// SPDX-License-Identifier: MPL-2.0

package archive

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
	"github.com/wippyai/runtime/api/runtime/resource"
	streammod "github.com/wippyai/runtime/runtime/lua/modules/stream"
	streamsys "github.com/wippyai/runtime/system/stream"
)

func TestWalkMemberLifetime(t *testing.T) {
	for _, name := range []string{"advance", "explicit close", "extract remaining"} {
		t.Run(name, func(t *testing.T) {
			l, dir, _ := setupEngine(t)
			table := resource.GetTable(l.Context())
			run(t, l, `
				local w = assert(archive.create(appfs, "data.tar", { format = "tar" }))
				assert(w:add("a", "first"))
				assert(w:add("b", "second"))
				assert(w:close())
			`)
			raw, err := os.ReadFile(filepath.Join(dir, "data.tar"))
			require.NoError(t, err)
			l.SetGlobal("raw", lua.LString(raw))
			run(t, l, `
				walker = assert(archive.scan(raw, { format = "tar" }))
				step, state = walker:walk()
				a, first = step(state)
				assert(a.name == "a")
			`)
			id := func(key string) uint64 { return l.GetGlobal(key).(*lua.LUserData).Value.(*streammod.Stream).ID }
			first := id("first")
			if name == "extract remaining" {
				run(t, l, `assert(walker:extract_all(appfs, { prefix = "remaining/" }) == 1)`)
				_, err = streamsys.Get(table, first)
				require.Error(t, err)
				data, err := os.ReadFile(filepath.Join(dir, "remaining", "b"))
				require.NoError(t, err)
				require.Equal(t, "second", string(data))
				run(t, l, `assert(walker:close())`)
				return
			}
			if name == "explicit close" {
				require.NoError(t, streamsys.Close(table, first))
				other := streamsys.Insert(table, io.NopCloser(strings.NewReader("independent")))
				defer func() { require.NoError(t, streamsys.Close(table, other)) }()
			}
			run(t, l, `b,second=step(state) assert(b.name=="b")`)
			_, err = streamsys.Get(table, first)
			require.Error(t, err)
			require.Error(t, streamsys.Close(table, first))
			body, err := streamsys.Read(table, id("second"), 16)
			require.NoError(t, err)
			require.Equal(t, "second", string(body))
			run(t, l, `assert(step(state)==nil) assert(walker:close())`)
			_, err = streamsys.Get(table, id("second"))
			require.Error(t, err)
		})
	}
}
