// SPDX-License-Identifier: MPL-2.0

//go:build cgo

package sqliteconn

import (
	"context"
	"database/sql"
	"database/sql/driver"

	"github.com/rqlite/go-sqlite3"
)

// database/sql serializes driver operations on a connection. SQLite can
// roll back on its own (e.g. interrupted DML or ON CONFLICT ROLLBACK).
// Until the owner ends the Go transaction, another statement would run
// outside it. Check the physical state before each new operation, including
// statements prepared before the rollback.
func (c *managedConn) lostTransaction() bool {
	return c.inTx && c.AutoCommit()
}

type managedTx struct {
	driver.Tx
	conn *managedConn
}

func (t *managedTx) Commit() error {
	t.conn.inTx = false
	return t.Tx.Commit()
}

func (t *managedTx) Rollback() error {
	t.conn.inTx = false
	return t.Tx.Rollback()
}

func (c *managedConn) ExecContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Result, error) {
	if c.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	return c.SQLiteConn.ExecContext(ctx, rewriteDollarPlaceholders(query), args)
}

func (c *managedConn) QueryContext(ctx context.Context, query string, args []driver.NamedValue) (driver.Rows, error) {
	if c.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	return c.SQLiteConn.QueryContext(ctx, rewriteDollarPlaceholders(query), args)
}

func (c *managedConn) Prepare(query string) (driver.Stmt, error) {
	return c.PrepareContext(context.Background(), query)
}

func (c *managedConn) PrepareContext(ctx context.Context, query string) (driver.Stmt, error) {
	if c.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	stmt, err := c.SQLiteConn.PrepareContext(ctx, rewriteDollarPlaceholders(query))
	if err != nil {
		return nil, err
	}
	return &managedStmt{SQLiteStmt: stmt.(*sqlite3.SQLiteStmt), conn: c}, nil
}

type managedStmt struct {
	*sqlite3.SQLiteStmt
	conn *managedConn
}

func (s *managedStmt) ExecContext(ctx context.Context, args []driver.NamedValue) (driver.Result, error) {
	if s.conn.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	return s.SQLiteStmt.ExecContext(ctx, args)
}

func (s *managedStmt) QueryContext(ctx context.Context, args []driver.NamedValue) (driver.Rows, error) {
	if s.conn.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	return s.SQLiteStmt.QueryContext(ctx, args)
}

// Keep the legacy driver entry points under the same guard as the context
// methods. In particular a prepared handle may be used via driver.Stmt.
func (c *managedConn) Exec(query string, args []driver.Value) (driver.Result, error) {
	if c.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	return c.SQLiteConn.Exec(rewriteDollarPlaceholders(query), args)
}

func (c *managedConn) Query(query string, args []driver.Value) (driver.Rows, error) {
	if c.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	return c.SQLiteConn.Query(rewriteDollarPlaceholders(query), args)
}

func (s *managedStmt) Exec(args []driver.Value) (driver.Result, error) {
	if s.conn.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	return s.SQLiteStmt.Exec(args)
}

func (s *managedStmt) Query(args []driver.Value) (driver.Rows, error) {
	if s.conn.lostTransaction() {
		return nil, sql.ErrTxDone
	}
	return s.SQLiteStmt.Query(args)
}
