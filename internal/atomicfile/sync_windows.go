// SPDX-License-Identifier: MPL-2.0
//go:build windows

package atomicfile

// SyncDir is a no-op on Windows, where directories cannot be opened and synced
// through os.File. The staged file itself is synced before publication.
func SyncDir(string) error {
	return nil
}
