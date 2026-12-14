// SPDX-License-Identifier: MPL-2.0

// Package sqlstream validates options shared by the built-in SQL CDC sources.
package sqlstream

import (
	"fmt"
	"strings"

	apierror "github.com/wippyai/runtime/api/error"
	"github.com/wippyai/runtime/api/service/cdc"
)

func Validate(opts cdc.StreamOptions) error {
	if err := opts.Validate(); err != nil {
		return err
	}
	for i, op := range opts.Ops {
		switch strings.ToLower(strings.TrimSpace(op)) {
		case "", "insert", "update", "delete", "truncate", "snapshot":
			// Empty entries have always been ignored by the SQL filters.
		default:
			return apierror.New(apierror.Invalid, fmt.Sprintf("ops[%d]: unknown SQL change operation %q", i+1, op)).
				WithRetryable(apierror.False)
		}
	}
	return nil
}
