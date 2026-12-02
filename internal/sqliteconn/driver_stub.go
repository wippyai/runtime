// SPDX-License-Identifier: MPL-2.0

//go:build !cgo

package sqliteconn

import (
	"database/sql/driver"

	"github.com/rqlite/go-sqlite3"
)

// NewDriver retains the driver's explicit unsupported-open error without CGO.
func NewDriver() *sqlite3.SQLiteDriver { return &sqlite3.SQLiteDriver{} }

func newDriver(int) *sqlite3.SQLiteDriver { return NewDriver() }

func checkpointBusy(error) bool     { return false }
func checkpointReadOnly(error) bool { return false }

func withCheckpointAdmission(c driver.Conn, _ *checkpointer) driver.Conn { return c }
