// SPDX-License-Identifier: MPL-2.0
//go:build !windows

package atomicfile

import "os"

// Rename renames from to to.
func Rename(from, to string) error {
	return os.Rename(from, to)
}
