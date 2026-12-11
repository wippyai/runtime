// SPDX-License-Identifier: MPL-2.0

// Package supervisedstart carries local service registration through the process manager.
package supervisedstart

import "github.com/wippyai/runtime/api/attrs"

// LocalName marks a supervisor-owned start whose process.name must be claimed at admission.
// Ordinary named spawns may reuse an existing process.
type LocalName struct{ attrs.Bag }
