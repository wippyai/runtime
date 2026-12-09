// SPDX-License-Identifier: MPL-2.0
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

func TestApplicationReadWriteTransactionSerializesCompetingWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cfg := &config.SQLiteConfig{File: filepath.Join(t.TempDir(), "app.db"), Pool: config.PoolConfig{MaxOpen: 8, MaxIdle: 8, MaxLifetime: time.Hour}}
	opened, err := (engine{}).Open(ctx, cfg)
	require.NoError(t, err)
	defer opened.DB.Close()
	if opened.Observer != nil {
		defer opened.Observer.Close()
	}
	(engine{}).Tune(opened.DB, cfg)
	require.NoError(t, (engine{}).Prepare(ctx, opened.DB, cfg))
	_, err = opened.DB.ExecContext(ctx, "CREATE TABLE counts(id INTEGER PRIMARY KEY, n INTEGER); INSERT INTO counts VALUES(1,0)")
	require.NoError(t, err)
	tx, err := opened.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var n int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT n FROM counts WHERE id=1").Scan(&n))
	done := make(chan error, 1)
	go func() { _, err := opened.DB.ExecContext(ctx, "UPDATE counts SET n=n+1 WHERE id=1"); done <- err }()
	// The competing operation must enter database/sql's connection wait queue,
	// rather than commit against the first transaction's established read view.
	require.Eventually(t, func() bool { return opened.DB.Stats().WaitCount > 0 }, time.Second, time.Millisecond, "competing writer escaped application transaction serialization")
	_, err = tx.ExecContext(ctx, "UPDATE counts SET n=? WHERE id=1", n+1)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, <-done)
	require.NoError(t, opened.DB.QueryRowContext(ctx, "SELECT n FROM counts WHERE id=1").Scan(&n))
	require.Equal(t, 2, n)
}

// A connection outside the application pool, such as the checkpointer running
// TRUNCATE, can hold the write lock while an application transaction runs.
// The application's read-then-write transaction waits for its busy timeout and
// commits; it is not refused at the write.
func TestApplicationReadWriteTransactionWaitsForOutsideWriter(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	file := filepath.Join(t.TempDir(), "app.db")
	cfg := &config.SQLiteConfig{File: file, Pool: config.PoolConfig{MaxOpen: 1, MaxIdle: 1, MaxLifetime: time.Hour}}
	opened, err := (engine{}).Open(ctx, cfg)
	require.NoError(t, err)
	defer opened.DB.Close()
	if opened.Observer != nil {
		defer opened.Observer.Close()
	}
	(engine{}).Tune(opened.DB, cfg)
	require.NoError(t, (engine{}).Prepare(ctx, opened.DB, cfg))
	_, err = opened.DB.ExecContext(ctx, "CREATE TABLE counts(id INTEGER PRIMARY KEY, n INTEGER); INSERT INTO counts VALUES(1,0)")
	require.NoError(t, err)
	outside, err := sql.Open("sqlite3", "file:"+file+"?mode=rw&_busy_timeout=50&_txlock=immediate")
	require.NoError(t, err)
	defer outside.Close()
	holder, err := outside.BeginTx(ctx, nil)
	require.NoError(t, err)
	// The outside writer keeps the lock well past the transaction's read.
	release := time.AfterFunc(200*time.Millisecond, func() { _ = holder.Rollback() })
	defer release.Stop()
	tx, err := opened.DB.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var n int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT n FROM counts WHERE id=1").Scan(&n))
	_, err = tx.ExecContext(ctx, "UPDATE counts SET n=? WHERE id=1", n+1)
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, opened.DB.QueryRowContext(ctx, "SELECT n FROM counts WHERE id=1").Scan(&n))
	require.Equal(t, 1, n)
}
