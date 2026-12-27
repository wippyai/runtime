// SPDX-License-Identifier: MPL-2.0

//go:build sqlite_vec

package sqlite

import (
	sqlitevec "github.com/asg017/sqlite-vec-go-bindings/cgo"
)

// Every SQLite connection of a binary built with sqlite_vec has the vec0
// module, whichever command the binary was built from.
func init() { sqlitevec.Auto() }
