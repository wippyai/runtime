// SPDX-License-Identifier: MPL-2.0

package archive

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	lua "github.com/wippyai/go-lua"
)

func TestExtractAllFilterFailure(t *testing.T) {
	for _, method := range []string{"open", "scan"} {
		t.Run(method, func(t *testing.T) {
			l, dir, _ := setupEngine(t)
			lua.OpenErrors(l)
			l.SetGlobal("method", lua.LString(method))
			run(t, l, `
				local w = assert(archive.create(appfs, "input.tar"))
				for _, name in ipairs({"one","two","three"}) do assert(w:add(name,name)) end
				assert(w:close())
			`)
			data, err := os.ReadFile(filepath.Join(dir, "input.tar"))
			require.NoError(t, err)
			l.SetGlobal("data", lua.LString(data))
			run(t, l, `
				local src = assert(archive[method](data))
				local calls = 0
				local count, err = src:extract_all(appfs, {prefix="result/",filter=function(e)
					calls=calls+1
					if e.name=="two" then error("selection failed") end
					return true
				end})
				assert(count==nil and err~=nil,"callback failure was hidden")
				assert(tostring(err):find("selection failed",1,true))
				assert(calls==2)
				assert(src:close())
				local control=assert(archive[method](data))
				local n=assert(control:extract_all(appfs,{prefix="control/", filter=function(e)
					return e.name~="two"
				end}))
				assert(n==2)
				assert(control:close())
			`)
			require.FileExists(t, filepath.Join(dir, "result", "one"))
			require.NoFileExists(t, filepath.Join(dir, "result", "two"))
			require.NoFileExists(t, filepath.Join(dir, "result", "three"))
			require.FileExists(t, filepath.Join(dir, "control", "three"))
		})
	}
}
