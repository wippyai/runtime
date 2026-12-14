//go:build cgo

// SPDX-License-Identifier: MPL-2.0

package sql

import "testing"

func TestInsertMappedRowsSQLite(t *testing.T) {
	newSQLiteTimeoutEnv(t).run(`
 local b = sql.builder
 check(db:execute("CREATE TABLE archive (id integer primary key, label text)"))
 local first = b.insert("archive"):set_map({label = sql.NULL, id = 33})
 local batch = first:values(34, "second"):values(35, "third")
 check(batch:run_with(db):exec())
 local rows = check(db:query("SELECT id, coalesce(label, 'missing') AS label FROM archive ORDER BY id"))
 eq(#rows, 3)
 eq(rows[1].id, 33)
 eq(rows[1].label, "missing")
 eq(rows[2].label, "second")
 eq(rows[3].label, "third")
 `)
}
