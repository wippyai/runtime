// SPDX-License-Identifier: MPL-2.0

package sql

import (
	"testing"

	lua "github.com/wippyai/go-lua"
)

func TestInsertValuesAfterSetMap(t *testing.T) {
	l := lua.NewState()
	defer l.Close()
	mod, _ := Module.Build()
	l.SetGlobal("sql", mod)
	if err := l.DoString(`
local b = sql.builder
local original = b.insert("archive"):columns("legacy"):values("old")
local mapped = original:set_map({label = "first", id = 33})
local batch = mapped:values(34, "second"):values(35, "third")
local query, args = batch:to_sql()
assert(query == "INSERT INTO archive (id,label) VALUES (?,?),(?,?),(?,?)", query)
assert(#args == 6 and args[1] == 33 and args[2] == "first")
assert(args[3] == 34 and args[4] == "second" and args[5] == 35 and args[6] == "third")
local single, values = mapped:to_sql()
assert(single == "INSERT INTO archive (id,label) VALUES (?,?)", single)
assert(#values == 2 and values[1] == 33 and values[2] == "first")
local earlier, old = original:to_sql()
assert(earlier == "INSERT INTO archive (legacy) VALUES (?)" and old[1] == "old")
local reset, last = batch:set_map({id = 40}):to_sql()
assert(reset == "INSERT INTO archive (id) VALUES (?)" and #last == 1 and last[1] == 40)
`); err != nil {
		t.Fatal(err)
	}
}
