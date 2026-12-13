// SPDX-License-Identifier: MPL-2.0

//go:build cgo

package sqliteconn

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	sqlapi "github.com/wippyai/runtime/api/service/sql"
)

func TestTimestampWithTimeZoneRetainsStoredValues(t *testing.T) {
	db, err := Open(":memory:", sqlapi.SQLiteCheckpointConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	_, err = db.ExecContext(t.Context(), "CREATE TABLE events (value TIMESTAMP WITH TIME ZONE, created TIMESTAMP)")
	require.NoError(t, err)
	const stamp = "2026-12-09 10:00:00+02:00"
	for _, want := range []any{int64(1700000000), stamp, "pending", nil} {
		t.Run(fmt.Sprintf("%v", want), func(t *testing.T) {
			var value any
			var created time.Time
			err := db.QueryRowContext(t.Context(), "INSERT INTO events VALUES (?, ?) RETURNING value, created", want, stamp).Scan(&value, &created)
			require.NoError(t, err)
			require.Equal(t, want, value)
			require.Equal(t, time.Date(2026, 12, 9, 8, 0, 0, 0, time.UTC), created.UTC())
		})
	}
}
