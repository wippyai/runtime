// SPDX-License-Identifier: MPL-2.0

//go:build cgo

package sqliteconn

import (
	"context"
	"database/sql/driver"
	"errors"
	"fmt"

	"github.com/rqlite/go-sqlite3"
)

// NewDriver returns a pool-owned driver with Wippy's connection policy.
func NewDriver() *sqlite3.SQLiteDriver {
	return newDriver(defaultAutoCheckpointPages)
}

func checkpointBusy(err error) bool {
	var native sqlite3.Error
	return errors.As(err, &native) && (native.Code == sqlite3.ErrBusy || native.Code == sqlite3.ErrLocked)
}

func checkpointReadOnly(err error) bool {
	var native sqlite3.Error
	return errors.As(err, &native) && native.Code == sqlite3.ErrReadonly
}

func newDriver(autocheckpointPages int) *sqlite3.SQLiteDriver {
	policy := fmt.Sprintf("PRAGMA wal_autocheckpoint=%d", autocheckpointPages)
	return &sqlite3.SQLiteDriver{ConnectHook: func(conn *sqlite3.SQLiteConn) error {
		// Apply the pool's policy to replacements too. Managed writable pools
		// use zero; other connections keep SQLite's normal policy, including
		// for writable databases attached to an in-memory or read-only main.
		if _, err := conn.Exec(policy, nil); err != nil {
			return fmt.Errorf("configure sqlite WAL autocheckpoint: %w", err)
		}
		return nil
	}}
}

// A managed writable pool has one application connection. A transaction
// already using it precedes the checkpointer's turn. A new read/write
// transaction racing that same pool's online truncate takes SQLite write
// intent before reading, so its later upgrade cannot fail on maintenance.
type checkpointConn struct {
	*sqlite3.SQLiteConn
	cp *checkpointer
}

func withCheckpointAdmission(conn driver.Conn, cp *checkpointer) driver.Conn {
	return &checkpointConn{conn.(*sqlite3.SQLiteConn), cp}
}

// PhysicalConn exposes the physical SQLite connection for observation hooks.
func PhysicalConn(conn driver.Conn) (*sqlite3.SQLiteConn, bool) {
	if managed, ok := conn.(*checkpointConn); ok {
		return managed.SQLiteConn, true
	}
	raw, ok := conn.(*sqlite3.SQLiteConn)
	return raw, ok
}

func (c *checkpointConn) Begin() (driver.Tx, error) {
	return c.BeginTx(context.Background(), driver.TxOptions{})
}

func (c *checkpointConn) BeginTx(ctx context.Context, opts driver.TxOptions) (driver.Tx, error) {
	if opts.ReadOnly || !c.cp.truncating.Load() {
		return c.SQLiteConn.BeginTx(ctx, opts)
	}
	if _, err := c.ExecContext(ctx, "BEGIN IMMEDIATE", nil); err != nil {
		return nil, err
	}
	return writeIntentTx{c.SQLiteConn}, nil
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
