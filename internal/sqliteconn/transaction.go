// SPDX-License-Identifier: MPL-2.0

//go:build cgo

package sqliteconn

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"time"

	"github.com/rqlite/go-sqlite3"
)

// A managed writable pool has one application connection. A transaction
// already using it precedes the checkpointer's turn. A new read/write
// transaction racing that same pool's online truncate takes SQLite write
// intent before reading, so its later upgrade cannot fail on maintenance.
type managedConn struct {
	*sqlite3.SQLiteConn
	cp   *checkpointer
	inTx bool
}

func managedConnection(conn driver.Conn, cp *checkpointer) driver.Conn {
	return &managedConn{SQLiteConn: conn.(*sqlite3.SQLiteConn), cp: cp}
}

// PhysicalConn exposes the physical SQLite connection for observation hooks.
func PhysicalConn(conn driver.Conn) (*sqlite3.SQLiteConn, bool) {
	if managed, ok := conn.(*managedConn); ok {
		return managed.SQLiteConn, true
	}
	raw, ok := conn.(*sqlite3.SQLiteConn)
	return raw, ok
}

func (c *managedConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *managedConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	tx, err := c.begin(ctx, opts)
	if err != nil {
		return nil, err
	}
	c.inTx = true
	return &managedTx{Tx: tx, conn: c}, nil
}

func (c *managedConn) begin(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if c.cp == nil {
		return c.SQLiteConn.BeginTx(ctx, opts)
	}
	turn := c.cp.truncating.Load()
	if opts.ReadOnly || turn == nil {
		return c.SQLiteConn.BeginTx(ctx, opts)
	}
	tx, err := c.beginDuringTruncate(ctx, opts, turn)
	if canceled := ctx.Err(); canceled != nil {
		if tx != nil {
			_ = tx.Rollback()
		}
		return nil, errors.Join(canceled, err)
	}
	return tx, err
}

func (c *managedConn) beginDuringTruncate(ctx context.Context, opts driver.TxOptions, turn *truncateTurn) (driver.Tx, error) {
	// SQLite's native busy sleep may outlive a canceled context. Try to
	// establish write intent without sleeping. On conflict, wait for this
	// checkpoint or the application's busy timeout, whichever comes first.
	timeout, err := c.busyTimeout(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := c.ExecContext(context.Background(), "PRAGMA busy_timeout=0", nil); err != nil {
		return nil, errors.Join(driver.ErrBadConn, err)
	}
	_, beginErr := c.ExecContext(ctx, "BEGIN IMMEDIATE", nil)
	if _, err := c.ExecContext(context.Background(), fmt.Sprintf("PRAGMA busy_timeout=%d", timeout), nil); err != nil {
		// Never return a connection with an altered busy handler to the pool.
		return nil, errors.Join(driver.ErrBadConn, err)
	}
	if beginErr == nil {
		return writeIntentTx{c.SQLiteConn}, nil
	}
	if !checkpointBusy(beginErr) || timeout <= 0 {
		return nil, beginErr
	}
	timer := time.NewTimer(time.Duration(timeout) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-timer.C:
		return nil, beginErr
	case <-turn.done:
		// We still own the application connection, so another checkpoint
		// cannot reserve its next turn before this transaction finishes.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return c.SQLiteConn.BeginTx(ctx, opts)
	}
}

func (c *managedConn) busyTimeout(ctx context.Context) (int64, error) {
	rows, err := c.QueryContext(ctx, "PRAGMA busy_timeout", nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var row [1]driver.Value
	if err := rows.Next(row[:]); err != nil {
		return 0, err
	}
	timeout, ok := row[0].(int64)
	if !ok {
		return 0, fmt.Errorf("invalid SQLite busy timeout %v", row[0])
	}
	return timeout, nil
}

type writeIntentTx struct{ conn *sqlite3.SQLiteConn }

func (tx writeIntentTx) Commit() error {
	_, err := tx.conn.ExecContext(context.Background(), "COMMIT", nil)
	if err != nil {
		// database/sql considers the transaction done even if SQLite's COMMIT failed.
		_ = tx.Rollback()
	}
	return err
}

func (tx writeIntentTx) Rollback() error {
	_, err := tx.conn.ExecContext(context.Background(), "ROLLBACK", nil)
	return err
}
