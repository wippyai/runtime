// SPDX-License-Identifier: MPL-2.0

package sql

import (
	"database/sql"
	"reflect"
	"testing"

	_ "github.com/rqlite/go-sqlite3"
	"github.com/stretchr/testify/require"
	ctxapi "github.com/wippyai/runtime/api/context"
	rtresource "github.com/wippyai/runtime/api/runtime/resource"
)

func resourceCleanupCount(store *rtresource.Store) int {
	return int(reflect.ValueOf(store).Elem().FieldByName("count").Int())
}

func TestStatementCloseCancelsResourceCleanup(t *testing.T) {
	ctx, fc := ctxapi.OpenFrameContext(ctxapi.NewRootContext())
	defer ctxapi.ReleaseFrameContext(fc)
	store := rtresource.NewStore()
	require.NoError(t, rtresource.SetStore(ctx, store))
	defer func() { require.NoError(t, store.Close()) }()

	db, err := sql.Open("sqlite3", ":memory:")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	stmt, err := db.Prepare("SELECT 1")
	require.NoError(t, err)

	wrapped := NewStatement(ctx, stmt, nil)
	require.Equal(t, 1, resourceCleanupCount(store))
	require.NoError(t, wrapped.Close())
	require.Zero(t, resourceCleanupCount(store))
}
