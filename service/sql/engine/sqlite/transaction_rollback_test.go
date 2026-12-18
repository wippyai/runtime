// SPDX-License-Identifier: MPL-2.0

//go:build cgo

package sqlite

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	config "github.com/wippyai/runtime/api/service/sql"
)

func TestImplicitRollbackStopsTransactionWork(t *testing.T) {
	for _, file := range []string{":memory:", "pool.db"} {
		for _, reason := range []string{"conflict", "interrupt"} {
			t.Run(file+"/"+reason, func(t *testing.T) { checkImplicitRollback(t, file, reason) })
		}
	}
}

func checkImplicitRollback(t *testing.T, file, reason string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	path := file
	if file != ":memory:" {
		path = filepath.Join(t.TempDir(), file)
	}
	cfg := &config.SQLiteConfig{File: path}
	driver := NewDriver()
	opened, err := driver.Open(ctx, cfg)
	require.NoError(t, err)
	db := opened.DB
	defer db.Close()
	if opened.Observer != nil {
		defer opened.Observer.Close()
	}
	driver.Tune(db, cfg)
	require.NoError(t, driver.Prepare(ctx, db, cfg))
	_, err = db.ExecContext(ctx, "CREATE TABLE sink(n INTEGER PRIMARY KEY)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "INSERT INTO sink VALUES(7)")
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	stmt, err := tx.PrepareContext(ctx, "INSERT INTO sink VALUES(?)")
	require.NoError(t, err)
	defer stmt.Close()
	_, err = stmt.ExecContext(ctx, 12)
	require.NoError(t, err)
	// An ordinary constraint violation leaves the transaction usable.
	_, err = tx.ExecContext(ctx, "INSERT INTO sink VALUES(7)")
	require.Error(t, err)
	var n int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM sink").Scan(&n))
	require.Equal(t, 2, n)
	if reason == "interrupt" {
		short, stop := context.WithTimeout(ctx, 100*time.Millisecond)
		defer stop()
		_, err = tx.ExecContext(short, "INSERT INTO sink WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c) SELECT max(x) FROM c")
		require.ErrorIs(t, err, context.DeadlineExceeded)
	} else {
		_, err = tx.ExecContext(ctx, "INSERT OR ROLLBACK INTO sink VALUES(7)")
		require.Error(t, err)
	}
	_, err = tx.ExecContext(ctx, "INSERT INTO sink VALUES(99)")
	require.ErrorIs(t, err, sql.ErrTxDone)
	_, err = stmt.ExecContext(ctx, 98)
	require.ErrorIs(t, err, sql.ErrTxDone)
	require.ErrorIs(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM sink").Scan(&n), sql.ErrTxDone)
	require.ErrorIs(t, stmt.QueryRowContext(ctx, 97).Scan(&n), sql.ErrTxDone)
	_, err = tx.PrepareContext(ctx, "SELECT 1")
	require.ErrorIs(t, err, sql.ErrTxDone)
	_ = tx.Rollback()
	require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM sink").Scan(&n))
	require.Equal(t, 1, n)
	require.NoError(t, db.QueryRowContext(ctx, "SELECT n FROM sink").Scan(&n))
	require.Equal(t, 7, n)
	next, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer func() { _ = next.Rollback() }()
	_, err = next.ExecContext(ctx, "INSERT INTO sink VALUES(12)")
	require.NoError(t, err)
	require.NoError(t, next.Rollback())
}
