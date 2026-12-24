// SPDX-License-Identifier: MPL-2.0

//go:build cgo

package sqliteconn

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRewriteDollarPlaceholders(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{name: "no dollar", in: "SELECT ?, ?", want: "SELECT ?, ?"},
		{name: "in order", in: "SELECT $1, $2", want: "SELECT $1, $2"},
		{name: "out of order", in: "SELECT $2 AS a, $1 AS b", want: "SELECT ?2 AS a, ?1 AS b"},
		{name: "repeated out of order", in: "SELECT $2 AS b, $1 AS a, $1 AS a2", want: "SELECT ?2 AS b, ?1 AS a, ?1 AS a2"},
		{name: "gap", in: "SELECT $1 AS a, $3 AS c", want: "SELECT ?1 AS a, ?3 AS c"},
		{name: "zero placeholder", in: "SELECT $0", want: "SELECT ?0"},
		{name: "single quoted string with escaped quote", in: "SELECT '$2', 'it''s $1', $2, $1", want: "SELECT '$2', 'it''s $1', ?2, ?1"},
		{name: "double quoted identifier with escaped quote", in: `SELECT "$1", "a""$2", $2, $1`, want: `SELECT "$1", "a""$2", ?2, ?1`},
		{name: "backtick identifier with escaped backtick", in: "SELECT `$1`, `a``$2`, $2", want: "SELECT `$1`, `a``$2`, ?2"},
		{name: "bracket identifier", in: "SELECT [$1], $2", want: "SELECT [$1], ?2"},
		{name: "line comment", in: "-- $2 before $1\nSELECT $2, $1", want: "-- $2 before $1\nSELECT ?2, ?1"},
		{name: "block comment", in: "/* $2 and $3 */ SELECT $2, $1", want: "/* $2 and $3 */ SELECT ?2, ?1"},
		{name: "identifier containing dollar", in: "SELECT foo$1, v$2, $2, $1 FROM t", want: "SELECT foo$1, v$2, ?2, ?1 FROM t"},
		{name: "named dollar parameter", in: "SELECT $name, $1foo, $1_a, $1(k), $1::ns, $2", want: "SELECT $name, $1foo, $1_a, $1(k), $1::ns, $2"},
		{name: "quoted markers", in: "SELECT '? : @', $2, $1 /* ? */", want: "SELECT '? : @', ?2, ?1 /* ? */"},
		{name: "late mixed parameter", in: "SELECT $2, $1, :name", want: "SELECT $2, $1, :name"},
		{name: "adjacent operators", in: "SELECT ($2+$1), $10-$2", want: "SELECT (?2+?1), ?10-?2"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, rewriteDollarPlaceholders(tc.in))
		})
	}
}

func TestDollarPlaceholdersBindByNumber(t *testing.T) {
	ctx := context.Background()
	db, err := Open(":memory:", defaultCheckpoint())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	t.Run("in order", func(t *testing.T) {
		var a, b string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT $1 AS a, $2 AS b", "x", "y").Scan(&a, &b))
		require.Equal(t, "x", a)
		require.Equal(t, "y", b)
	})

	t.Run("out of order two", func(t *testing.T) {
		var a, b string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT $2 AS a, $1 AS b", "x", "y").Scan(&a, &b))
		require.Equal(t, "y", a)
		require.Equal(t, "x", b)
	})

	t.Run("out of order three", func(t *testing.T) {
		var c, a, b string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT $3 AS c, $1 AS a, $2 AS b", "x", "y", "z").Scan(&c, &a, &b))
		require.Equal(t, "z", c)
		require.Equal(t, "x", a)
		require.Equal(t, "y", b)
	})

	t.Run("repeated in order", func(t *testing.T) {
		var a, a2, b string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT $1 AS a, $1 AS a2, $2 AS b", "x", "y").Scan(&a, &a2, &b))
		require.Equal(t, "x", a)
		require.Equal(t, "x", a2)
		require.Equal(t, "y", b)
	})

	t.Run("repeated out of order", func(t *testing.T) {
		var b, a, a2 string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT $2 AS b, $1 AS a, $1 AS a2", "x", "y").Scan(&b, &a, &a2))
		require.Equal(t, "y", b)
		require.Equal(t, "x", a)
		require.Equal(t, "x", a2)
	})

	t.Run("gap binds by number", func(t *testing.T) {
		var a, c string
		require.NoError(t, db.QueryRowContext(ctx, "SELECT $1 AS a, $3 AS c", "x", "y", "z").Scan(&a, &c))
		require.Equal(t, "x", a)
		require.Equal(t, "z", c)
	})

	t.Run("gap with missing value returns error", func(t *testing.T) {
		var a, c string
		err := db.QueryRowContext(ctx, "SELECT $1 AS a, $3 AS c", "x", "y").Scan(&a, &c)
		require.Error(t, err)
	})

	t.Run("zero placeholder returns error", func(t *testing.T) {
		var a string
		err := db.QueryRowContext(ctx, "SELECT $0 AS a", "x").Scan(&a)
		require.Error(t, err)
	})

	t.Run("where predicate out of order matches", func(t *testing.T) {
		var v string
		require.NoError(t, db.QueryRowContext(ctx,
			"SELECT v FROM (SELECT 'y' AS k, 'found' AS v) WHERE k = $2 AND $1 = $1", "x", "y").Scan(&v))
		require.Equal(t, "found", v)
	})

	t.Run("quoted strings and identifiers not mangled", func(t *testing.T) {
		_, err := db.ExecContext(ctx, `CREATE TABLE quoted ("$1" TEXT, foo$1 TEXT)`)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO quoted ("$1", foo$1) VALUES ($2, $1)`, "first", "second")
		require.NoError(t, err)
		var lit, col, ident, a, b string
		require.NoError(t, db.QueryRowContext(ctx,
			`SELECT '$2' AS lit, "$1" AS col, foo$1 AS ident, $2 AS a, $1 AS b FROM quoted -- $3`,
			"x", "y").Scan(&lit, &col, &ident, &a, &b))
		require.Equal(t, "$2", lit)
		require.Equal(t, "second", col)
		require.Equal(t, "first", ident)
		require.Equal(t, "y", a)
		require.Equal(t, "x", b)
	})

	t.Run("out of order update exec and prepared statement and tx", func(t *testing.T) {
		_, err := db.ExecContext(ctx, `CREATE TABLE records (id TEXT PRIMARY KEY, ctx TEXT, sec TEXT, inc INTEGER)`)
		require.NoError(t, err)
		_, err = db.ExecContext(ctx, `INSERT INTO records (id, ctx, sec, inc) VALUES ($1, $2, $3, $4)`, "comp-1", "c0", "s0", 1)
		require.NoError(t, err)

		res, err := db.ExecContext(ctx,
			`UPDATE records SET ctx = $1, sec = $2, inc = $4 WHERE id = $3`,
			"c1", "s1", "comp-1", 2)
		require.NoError(t, err)
		affected, err := res.RowsAffected()
		require.NoError(t, err)
		require.Equal(t, int64(1), affected)

		stmt, err := db.PrepareContext(ctx, `SELECT ctx, sec, inc FROM records WHERE inc = $2 AND id = $1`)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, stmt.Close()) })
		var gotCtx, gotSec string
		var gotInc int
		require.NoError(t, stmt.QueryRowContext(ctx, "comp-1", 2).Scan(&gotCtx, &gotSec, &gotInc))
		require.Equal(t, "c1", gotCtx)
		require.Equal(t, "s1", gotSec)
		require.Equal(t, 2, gotInc)

		tx, err := db.BeginTx(ctx, nil)
		require.NoError(t, err)
		var txA, txB string
		require.NoError(t, tx.QueryRowContext(ctx, `SELECT $2, $1`, "one", "two").Scan(&txA, &txB))
		require.Equal(t, "two", txA)
		require.Equal(t, "one", txB)
		require.NoError(t, tx.Rollback())
	})
}

func TestMixedSQLiteParameterSlots(t *testing.T) {
	db, err := Open(":memory:", defaultCheckpoint())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	for _, query := range []string{"SELECT ?, $1", "SELECT :value, $1", "SELECT @value, $1", "SELECT $name, $1", "SELECT ?1, $1", "SELECT $2, ?"} {
		t.Run(query, func(t *testing.T) {
			var a, b string
			require.NoError(t, db.QueryRowContext(t.Context(), query, "x", "y").Scan(&a, &b))
			require.Equal(t, "x", a)
			require.Equal(t, "y", b)
		})
	}
}

func TestDollarPlaceholdersPreserveExistingColumnNames(t *testing.T) {
	db, err := Open(":memory:", defaultCheckpoint())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	rows, err := db.QueryContext(t.Context(), "SELECT $1, $2, $1", "x", "y")
	require.NoError(t, err)
	defer rows.Close()
	names, err := rows.Columns()
	require.NoError(t, err)
	require.Equal(t, []string{"$1", "$2", "$1"}, names)
}
