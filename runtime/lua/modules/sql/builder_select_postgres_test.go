// SPDX-License-Identifier: MPL-2.0

package sql

import (
	"database/sql"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	sqlapi "github.com/wippyai/runtime/api/service/sql"
)

func TestInsertSelectPostgres(t *testing.T) {
	dsn := strings.TrimSpace(os.Getenv("WIPPY_SQL_POSTGRES_TEST_DSN"))
	if dsn == "" {
		t.Skip("WIPPY_SQL_POSTGRES_TEST_DSN is not set")
	}
	db, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })
	newSQLEnv(t, db, sqlapi.Postgres).run(`
 local b = sql.builder
 check(db:execute("CREATE TEMP TABLE archive (id integer)"))
 local source = b.select("id"):from("batch"):where("id = ? AND '{}'::jsonb ?? ? = false", 8, "done"):placeholder_format(b.dollar)
 local stmt = b.insert("archive"):columns("id")
    :prefix("WITH batch AS (SELECT ?::integer AS id)", 8)
    :select(source)
    :suffix("RETURNING id, ?::integer AS label", 17)
 local function run(conn)
    local rows = check(stmt:run_with(conn):query())
    eq(#rows, 1)
    eq(rows[1].id, 8)
    eq(rows[1].label, 17)
 end
 run(db)
 local tx = check(db:begin())
 run(tx)
 check(tx:rollback())
 local rows = check(db:query("SELECT id FROM archive"))
 eq(#rows, 1)
 eq(rows[1].id, 8)
 `)
}
