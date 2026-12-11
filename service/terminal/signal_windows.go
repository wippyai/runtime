// SPDX-License-Identifier: MPL-2.0

//go:build windows

package terminal

import "context"

// sigwinchLoop has no signal to watch on Windows: the console delivers resizes
// as window buffer size records through the input reader.
func (r *InputReader) sigwinchLoop(ctx context.Context) {
	defer r.wg.Done()
	<-ctx.Done()
}
