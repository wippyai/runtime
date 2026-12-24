//go:build cgo

// SPDX-License-Identifier: MPL-2.0

package sql

import (
	"testing"

	"github.com/stretchr/testify/require"
	sqlapi "github.com/wippyai/runtime/api/service/sql"
	"github.com/wippyai/runtime/service/sql/engine/sqlite"
)

func TestSQLiteDollarPlaceholdersFromLua(t *testing.T) {
	opened, err := sqlite.NewDriver().Open(t.Context(), &sqlapi.SQLiteConfig{File: ":memory:"})
	require.NoError(t, err)
	t.Cleanup(func() {
		if opened.Observer != nil {
			_ = opened.Observer.Close()
		}
		require.NoError(t, opened.DB.Close())
	})

	newSQLEnv(t, opened.DB, sqlapi.SQLite).run(`
		local rows = check(db:query("SELECT $2 AS a, $1 AS b", {"x", "y"}))
		eq(#rows, 1)
		eq(rows[1].a, "y")
		eq(rows[1].b, "x")

		local rep = check(db:query("SELECT $2 AS b, $1 AS a, $1 AS a2", {"x", "y"}))
		eq(rep[1].b, "y")
		eq(rep[1].a, "x")
		eq(rep[1].a2, "x")

		local lit = check(db:query("SELECT '$2' AS lit, $2 AS a, $1 AS b", {"x", "y"}))
		eq(lit[1].lit, "$2")
		eq(lit[1].a, "y")
		eq(lit[1].b, "x")

		local matched = check(db:query("SELECT v FROM (SELECT 'y' AS k, 'found' AS v) WHERE k = $2 AND $1 = $1", {"x", "y"}))
		eq(#matched, 1)
		eq(matched[1].v, "found")

		local _, missing_err = db:query("SELECT $1 AS a, $3 AS c", {"x", "y"})
		assert(missing_err ~= nil, "expected error when $3 has no value")

		check(db:execute("CREATE TABLE items (id TEXT PRIMARY KEY, val TEXT, rev INTEGER)"))
		check(db:execute("INSERT INTO items (id, val, rev) VALUES ($1, $3, $2)", {"k1", 1, "v1"}))
		local upd = check(db:execute("UPDATE items SET val = $1, rev = $3 WHERE id = $2", {"v2", "k1", 2}))
		eq(upd.rows_affected, 1)

		local stmt = check(db:prepare("SELECT val, rev FROM items WHERE rev = $2 AND id = $1"))
		local srows = check(stmt:query({"k1", 2}))
		eq(#srows, 1)
		eq(srows[1].val, "v2")
		eq(srows[1].rev, 2)
		check(stmt:close())

		local tx = check(db:begin())
		local trows = check(tx:query("SELECT $3 AS c, $1 AS a, $2 AS b", {"x", "y", "z"}))
		eq(trows[1].c, "z")
		eq(trows[1].a, "x")
		eq(trows[1].b, "y")
		check(tx:rollback())
	`)
}
