// SPDX-License-Identifier: MPL-2.0

//go:build cgo

package sqliteconn

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime/pprof"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rqlite/go-sqlite3"
	"github.com/stretchr/testify/require"
	sqlapi "github.com/wippyai/runtime/api/service/sql"
)

const testPageSize = 4096

func openCheckpointed(t *testing.T, cfg sqlapi.SQLiteCheckpointConfig) (*sql.DB, string) {
	t.Helper()
	file := filepath.Join(t.TempDir(), "app.db")
	db, err := Open("file:"+file+"?_journal_mode=WAL&_busy_timeout=5000", cfg)
	require.NoError(t, err)
	db.SetMaxOpenConns(1)
	_, err = db.ExecContext(context.Background(), "CREATE TABLE items (id INTEGER PRIMARY KEY, value BLOB)")
	require.NoError(t, err)
	return db, file
}

// insertRows commits rows of one page each in a single transaction.
func insertRows(t *testing.T, db *sql.DB, rows int) {
	t.Helper()
	require.NoError(t, writeCheckpointRows(db, rows))
}

func sizeOf(t *testing.T, path string) int64 {
	t.Helper()
	info, err := os.Stat(path)
	if os.IsNotExist(err) {
		return 0
	}
	require.NoError(t, err)
	return info.Size()
}

// pinReader opens a read transaction that holds its WAL snapshot until the
// returned function runs.
func pinReader(t *testing.T, file string) func() {
	t.Helper()
	reader, err := Open("file:"+file+"?mode=ro", defaultCheckpoint())
	require.NoError(t, err)
	tx, err := reader.BeginTx(context.Background(), nil)
	require.NoError(t, err)
	var count int
	require.NoError(t, tx.QueryRowContext(context.Background(), "SELECT count(*) FROM items").Scan(&count))
	return func() {
		require.NoError(t, tx.Rollback())
		require.NoError(t, reader.Close())
	}
}

func TestCommitLeavesCheckpointToCheckpointer(t *testing.T) {
	db, file := openCheckpointed(t, sqlapi.SQLiteCheckpointConfig{Interval: time.Hour, MaxWALPages: 1 << 20})

	// One transaction well over SQLite's default 1000-page autocheckpoint.
	insertRows(t, db, 2000)
	require.Less(t, sizeOf(t, file), int64(64*testPageSize), "commit must not checkpoint inline")
	require.Greater(t, sizeOf(t, file+"-wal"), int64(2000*testPageSize))

	// Close runs the final checkpoint.
	require.NoError(t, db.Close())
	require.Greater(t, sizeOf(t, file), int64(2000*testPageSize))
	require.Zero(t, sizeOf(t, file+"-wal"))
}

func TestCheckpointerDrainsWALWhileOpen(t *testing.T) {
	db, file := openCheckpointed(t, sqlapi.SQLiteCheckpointConfig{Interval: 10 * time.Millisecond, MaxWALPages: 1 << 20})
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	insertRows(t, db, 2000)
	require.Eventually(t, func() bool {
		return sizeOf(t, file) > 2000*testPageSize
	}, 10*time.Second, 10*time.Millisecond)
}

func TestCheckpointerTruncatesWALOverBoundAfterReaderReleases(t *testing.T) {
	db, file := openCheckpointed(t, sqlapi.SQLiteCheckpointConfig{Interval: 10 * time.Millisecond, MaxWALPages: 256})
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	release := pinReader(t, file)
	insertRows(t, db, 1000)
	walPinned := sizeOf(t, file+"-wal")
	require.Greater(t, walPinned, int64(1000*testPageSize))
	release()

	// PASSIVE never shrinks the WAL file; only the TRUNCATE escalation does.
	require.Eventually(t, func() bool {
		return sizeOf(t, file+"-wal") == 0
	}, 10*time.Second, 10*time.Millisecond, "WAL over the bound must be truncated")
	require.Greater(t, sizeOf(t, file), int64(1000*testPageSize))
}

func TestCheckpointerBoundsWALUnderSustainedWrites(t *testing.T) {
	const maxPages, seedRows, batchRows = 512, 1024, 64
	file := filepath.Join(t.TempDir(), "app.db")
	c, err := NewConnector("file:"+file+"?_journal_mode=WAL&_busy_timeout=5000", sqlapi.SQLiteCheckpointConfig{Interval: 5 * time.Millisecond, MaxWALPages: maxPages})
	require.NoError(t, err)
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(context.Background(), "CREATE TABLE items (id INTEGER PRIMARY KEY, value BLOB)")
	require.NoError(t, err)
	// Establish an oversized WAL before starting the worker. The later
	// below-threshold observation must therefore demonstrate actual progress.
	insertRows(t, db, seedRows)
	threshold := int64(walHeaderSize + maxPages*(walFrameHeaderSize+testPageSize))
	require.Greater(t, sizeOf(t, file+"-wal"), threshold)
	stop := make(chan struct{})
	var active atomic.Bool
	var commits atomic.Int64
	var wg sync.WaitGroup
	active.Store(true)
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer active.Store(false)
		// Keep the load active until reclamation is observed, including when
		// storage is slow enough to outlast an arbitrary transaction count.
		for {
			select {
			case <-stop:
				return
			default:
			}
			if err := writeCheckpointRows(db, batchRows); err != nil {
				t.Errorf("write batch: %v", err)
				return
			}
			commits.Add(1)
		}
	}()
	stopWriter := sync.OnceFunc(func() { close(stop); wg.Wait() })
	t.Cleanup(stopWriter)
	c.Attach(db)
	defer func() {
		if t.Failed() {
			t.Logf("committed batches: %d; writer active: %t; WAL bytes: %d; threshold: %d", commits.Load(), active.Load(), sizeOf(t, file+"-wal"), threshold)
			t.Logf("maintenance pool: %+v; writer pool: %+v; truncating: %t",
				c.checkpointer.own.Stats(), db.Stats(), c.checkpointer.truncating.Load() != nil)
			// Capture the worker before collecting the SQLite snapshot.
			var stacks bytes.Buffer
			if err := pprof.Lookup("goroutine").WriteTo(&stacks, 2); err == nil {
				for stack := range strings.SplitSeq(stacks.String(), "\n\n") {
					if strings.Contains(stack, "sqliteconn.(*checkpointer)") || strings.Contains(stack, "sqliteconn.(*Connector).Connect") {
						t.Logf("checkpoint goroutine:\n%s", stack)
					}
				}
			}
			// The worker may be occupying its sole connection. An independent
			// read-only connection can inspect the WAL without backfilling it.
			observer, err := sql.Open("sqlite3", "file:"+file+"?mode=ro&_busy_timeout=0")
			if err != nil {
				t.Logf("checkpoint snapshot unavailable: %v", err)
				return
			}
			defer observer.Close()
			snapshot := func(phase string) {
				ctx, cancel := context.WithTimeout(context.Background(), time.Second)
				defer cancel()
				before := commits.Load()
				var busy, frames, backfilled int
				err := observer.QueryRowContext(ctx, "PRAGMA main.wal_checkpoint(NOOP)").Scan(&busy, &frames, &backfilled)
				t.Logf("%s: batches %d..%d, writer active: %t, WAL bytes: %d",
					phase, before, commits.Load(), active.Load(), sizeOf(t, file+"-wal"))
				if err != nil {
					t.Logf("%s: checkpoint snapshot unavailable: %v", phase, err)
				} else {
					t.Logf("%s: checkpoint snapshot: busy=%d frames=%d backfilled=%d", phase, busy, frames, backfilled)
				}
			}
			snapshot("at failure")
			if active.Load() {
				stopWriter()
				// Let the existing worker run without new commits. Physical WAL
				// length can exceed the threshold even after all frames are reclaimed.
				time.Sleep(time.Second)
				snapshot("after one second without writes")
			}
		}
	}()
	// The workload includes 128 durable commits as well as reclamation.
	// Leave headroom for slower storage and race-enabled Windows runners;
	// writer acquisition latency has its own independently bounded tests.
	require.Eventually(t, func() bool {
		return commits.Load() >= 128 && active.Load() && sizeOf(t, file+"-wal") <= threshold
	}, 30*time.Second, time.Millisecond, "checkpoint must make progress while the writer is still committing")
	stopWriter()
	var rows int64
	require.NoError(t, db.QueryRowContext(context.Background(), "SELECT count(*) FROM items").Scan(&rows))
	require.Equal(t, int64(seedRows)+commits.Load()*batchRows, rows)
}

func writeCheckpointRows(db *sql.DB, rows int) error {
	tx, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for range rows {
		if _, err := tx.ExecContext(context.Background(), "INSERT INTO items (value) VALUES (zeroblob(3000))"); err != nil {
			return err
		}
	}
	return tx.Commit()
}

func TestCheckpointerRecoversAfterRepeatedSnapshots(t *testing.T) {
	const (
		maxPages = 512
		txRows   = 64
		commits  = 300
	)
	db, file := openCheckpointed(t, sqlapi.SQLiteCheckpointConfig{Interval: 5 * time.Millisecond, MaxWALPages: maxPages})
	t.Cleanup(func() { require.NoError(t, db.Close()) })

	// Readers keep pinning WAL snapshots, so the writer can rarely restart the
	// WAL from its beginning and PASSIVE checkpoints alone cannot bound it.
	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		reader, err := Open("file:"+file+"?mode=ro&_busy_timeout=5000", defaultCheckpoint())
		if err != nil {
			t.Error(err)
			return
		}
		defer reader.Close()
		ctx := context.Background()
		for {
			select {
			case <-stop:
				return
			default:
			}
			tx, err := reader.BeginTx(ctx, nil)
			if err != nil {
				t.Error(err)
				return
			}
			var count int
			if err := tx.QueryRowContext(context.Background(), "SELECT count(*) FROM items").Scan(&count); err != nil {
				t.Error(err)
				_ = tx.Rollback()
				return
			}
			time.Sleep(10 * time.Millisecond)
			_ = tx.Rollback()
			time.Sleep(2 * time.Millisecond)
		}
	}()
	stopReaders := sync.OnceFunc(func() {
		close(stop)
		wg.Wait()
	})
	t.Cleanup(stopReaders)

	var peak int64
	for i := 0; i < commits; i++ {
		insertRows(t, db, txRows)
		peak = max(peak, sizeOf(t, file+"-wal"))
	}
	stopReaders()

	written := int64(commits * txRows * testPageSize)
	var rows int
	require.NoError(t, db.QueryRowContext(context.Background(), "SELECT count(*) FROM items").Scan(&rows))
	require.Equal(t, commits*txRows, rows, "all writes survive checkpoint contention")
	// Reader churn can repeatedly defer a bounded checkpoint attempt.
	// Once readers leave, the worker must return below its threshold without
	// another write. PASSIVE can retain a non-empty WAL below the threshold.
	t.Logf("peak WAL with readers %d bytes, %d bytes written", peak, written)
	threshold := int64(walHeaderSize + maxPages*(walFrameHeaderSize+testPageSize))
	require.Eventually(t, func() bool { return sizeOf(t, file+"-wal") <= threshold }, 10*time.Second, 10*time.Millisecond)
}

func TestCloseStopsCheckpointerWaitingForWriter(t *testing.T) {
	db, file := openCheckpointed(t, sqlapi.SQLiteCheckpointConfig{Interval: time.Millisecond, MaxWALPages: 1})
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	// Hold the only writer connection while the worker requests its turn.
	conn, err := db.Conn(context.Background())
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, conn.Close()) })
	require.Eventually(t, func() bool { return db.Stats().WaitCount > 0 }, 5*time.Second, time.Millisecond)
	closed := make(chan error, 1)
	go func() { closed <- db.Close() }()
	select {
	case err := <-closed:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("Close did not stop the checkpointer waiting for the writer")
	}
	require.Zero(t, sizeOf(t, file+"-wal"), "shutdown checkpoints on the dedicated connection")
}

func TestCheckpointDefersForPinnedReaderWithoutHoldingWriter(t *testing.T) {
	file := filepath.Join(t.TempDir(), "app.db")
	c, err := NewConnector("file:"+file+"?_journal_mode=WAL&_busy_timeout=5000&_timeout=5000", sqlapi.SQLiteCheckpointConfig{Interval: time.Hour, MaxWALPages: 1})
	require.NoError(t, err)
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	c.Attach(db)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	ctx := context.Background()
	_, err = db.ExecContext(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, value BLOB)")
	require.NoError(t, err)
	insertRows(t, db, 1)
	release := sync.OnceFunc(pinReader(t, file))
	t.Cleanup(release)
	insertRows(t, db, 100)
	done := make(chan error, 1)
	go func() { done <- c.checkpointer.checkpoint(ctx) }()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		release()
		<-done
		t.Fatal("checkpoint held the writer while waiting for a pinned reader")
	}
	// A busy checkpoint must release the writer turn and preserve its normal
	// busy policy for application queries.
	var busyTimeout int
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout))
	require.Equal(t, 5000, busyTimeout)
	insertRows(t, db, 1)
	release()
	require.NoError(t, c.checkpointer.checkpoint(ctx))
	require.Zero(t, sizeOf(t, file+"-wal"), "checkpoint retries after the reader releases")
}

func TestCheckpointWriteAcquisitionWithLargeWAL(t *testing.T) {
	for _, scenario := range []string{"reader_released_after_passive", "commit_after_passive", "cancel_during_backfill"} {
		t.Run(scenario, func(t *testing.T) {
			const rows = 8192 // About 32 MiB, independent of machine speed.
			appCtx := context.Background()
			ctx, cancel := context.WithCancel(appCtx)
			defer cancel()
			file := filepath.Join(t.TempDir(), "app.db")
			c, err := NewConnector("file:"+file+"?_journal_mode=WAL", sqlapi.SQLiteCheckpointConfig{Interval: time.Hour, MaxWALPages: 256})
			require.NoError(t, err)
			db := sql.OpenDB(c)
			db.SetMaxOpenConns(1)
			c.Attach(db)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, err = db.ExecContext(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, value BLOB)")
			require.NoError(t, err)
			insertRows(t, db, rows)
			releaseReader := sync.OnceFunc(pinReader(t, file))
			t.Cleanup(releaseReader)
			if scenario != "commit_after_passive" {
				insertRows(t, db, rows)
			}

			// Delay backfill at SQLite's authorizer boundary to represent slow
			// storage deterministically, rather than relying on disk throughput.
			// PASSIVE and the actual checkpoint SQL still run against the real WAL.
			checkpointing := make(chan struct{}, 1)
			resume := make(chan struct{})
			resumeCheckpoint := sync.OnceFunc(func() { close(resume) })
			t.Cleanup(resumeCheckpoint)
			var slow atomic.Bool
			require.NoError(t, c.checkpointer.own.Close())
			maintenance := newDriver(0)
			hook := maintenance.ConnectHook
			maintenance.ConnectHook = func(conn *sqlite3.SQLiteConn) error {
				if err := hook(conn); err != nil {
					return err
				}
				conn.RegisterAuthorizer(func(op int, pragma, mode, _ string) int {
					if op == sqlite3.SQLITE_PRAGMA && pragma == "wal_checkpoint" && (mode == "PASSIVE" || mode == "TRUNCATE") && slow.CompareAndSwap(true, false) {
						checkpointing <- struct{}{}
						<-resume
					}
					return sqlite3.SQLITE_OK
				})
				return nil
			}
			c.checkpointer.own = sql.OpenDB(&Connector{driver: maintenance, dsn: c.dsn})
			c.checkpointer.own.SetMaxOpenConns(1)

			// Queue maintenance behind an application turn. The old code has
			// already run PASSIVE here; a large tail can remain or arrive before
			// it borrows the connection for TRUNCATE.
			conn, err := db.Conn(ctx)
			require.NoError(t, err)
			t.Cleanup(func() { _ = conn.Close() })
			waits := db.Stats().WaitCount
			done := make(chan error, 1)
			go func() { done <- c.checkpointer.checkpoint(ctx) }()
			require.Eventually(t, func() bool { return db.Stats().WaitCount > waits }, 5*time.Second, time.Millisecond)
			if scenario == "commit_after_passive" {
				tx, err := conn.BeginTx(ctx, nil)
				require.NoError(t, err)
				_, err = tx.ExecContext(ctx, "WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < ?) INSERT INTO items(value) SELECT zeroblob(3000) FROM n", rows)
				require.NoError(t, err)
				require.NoError(t, tx.Commit())
			}
			walSize := sizeOf(t, file+"-wal")
			require.Greater(t, walSize, int64(rows*testPageSize))
			require.Less(t, walSize, int64(80<<20), "fixture must remain bounded")
			releaseReader()
			slow.Store(true)
			require.NoError(t, conn.Close())
			select {
			case <-checkpointing:
				time.AfterFunc(500*time.Millisecond, resumeCheckpoint)
			case err := <-done:
				t.Fatalf("checkpoint finished before backfilling the tail: %v", err)
			case <-time.After(5 * time.Second):
				t.Fatal("checkpoint did not start backfilling the tail")
			}
			if scenario == "cancel_during_backfill" {
				cancel()
			}

			start := time.Now()
			tx, err := db.BeginTx(appCtx, nil)
			acquisition := time.Since(start)
			require.NoError(t, err)
			_, err = tx.ExecContext(appCtx, "INSERT INTO items(value) VALUES ('foreground')")
			require.NoError(t, err)
			require.NoError(t, tx.Commit())
			if scenario == "cancel_during_backfill" {
				require.ErrorIs(t, <-done, context.Canceled)
			} else {
				require.NoError(t, <-done)
			}
			slow.Store(false)
			t.Logf("WAL %d bytes; application BeginTx acquisition %s", walSize, acquisition)
			require.Less(t, acquisition, 250*time.Millisecond, "checkpoint must not reserve the writer for backlog storage work")
			require.NoError(t, c.checkpointer.checkpoint(appCtx))
			require.Zero(t, sizeOf(t, file+"-wal"), "later PASSIVE and reset must reclaim the WAL")
		})
	}
}

func TestCheckpointReleasesWriterBeforeDelayedTruncate(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "app.db")
	c, err := NewConnector("file:"+file+"?_journal_mode=WAL", sqlapi.SQLiteCheckpointConfig{Interval: time.Hour, MaxWALPages: 256})
	require.NoError(t, err)
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	c.Attach(db)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, value BLOB)")
	require.NoError(t, err)

	// Backfill the oversized WAL while its physical tail is pinned. Once the
	// reader releases, PASSIVE and NOOP have no frames left, so the next
	// checkpoint takes only the TRUNCATE path.
	releaseReader := pinReader(t, file)
	insertRows(t, db, 8192)
	require.Greater(t, sizeOf(t, file+"-wal"), int64(32<<20))
	require.NoError(t, exec(ctx, c.checkpointer.own, "PASSIVE"))
	releaseReader()

	truncating := make(chan struct{}, 1)
	resume := make(chan struct{})
	resumeTruncate := sync.OnceFunc(func() { close(resume) })
	t.Cleanup(resumeTruncate)
	var delayed atomic.Bool
	require.NoError(t, c.checkpointer.own.Close())
	maintenance := newDriver(0)
	hook := maintenance.ConnectHook
	maintenance.ConnectHook = func(conn *sqlite3.SQLiteConn) error {
		if err := hook(conn); err != nil {
			return err
		}
		conn.RegisterAuthorizer(func(op int, pragma, mode, _ string) int {
			if op == sqlite3.SQLITE_PRAGMA && pragma == "wal_checkpoint" && mode == "TRUNCATE" && delayed.CompareAndSwap(false, true) {
				truncating <- struct{}{}
				<-resume
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}
	c.checkpointer.own = sql.OpenDB(&Connector{driver: maintenance, dsn: c.dsn})
	c.checkpointer.own.SetMaxOpenConns(1)

	done := make(chan error, 1)
	go func() { done <- c.checkpointer.checkpoint(ctx) }()
	select {
	case <-truncating:
		time.AfterFunc(500*time.Millisecond, resumeTruncate)
	case <-time.After(5 * time.Second):
		t.Fatal("checkpoint did not reach TRUNCATE")
	}

	start := time.Now()
	tx, err := db.BeginTx(ctx, nil)
	acquisition := time.Since(start)
	require.NoError(t, err)
	// The authorizer runs while SQLite prepares the checkpoint, before it has
	// acquired the physical truncate lock. A deferred transaction remains free
	// to upgrade in that interval. Keeping this write out of the eventual
	// checkpoint also makes the following zero-WAL assertion about TRUNCATE
	// rather than a later foreground commit.
	_, err = tx.ExecContext(ctx, "INSERT INTO items(value) VALUES (zeroblob(1))")
	require.NoError(t, err)
	require.NoError(t, tx.Rollback())
	require.NoError(t, <-done)
	t.Logf("application BeginTx acquisition during delayed TRUNCATE: %s", acquisition)
	require.Less(t, acquisition, 250*time.Millisecond, "TRUNCATE must not reserve the application writer connection")
	require.Zero(t, sizeOf(t, file+"-wal"), "TRUNCATE must reclaim an already-backfilled WAL")
}

func TestAttachedCheckpointWriteAcquisitionWithLargeWAL(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	c, err := NewConnector("file:"+filepath.Join(dir, "app.db")+"?_journal_mode=WAL", sqlapi.SQLiteCheckpointConfig{Interval: time.Hour, MaxWALPages: 1 << 20})
	require.NoError(t, err)
	checkpointing := make(chan struct{}, 1)
	resume := make(chan struct{})
	resumeCheckpoint := sync.OnceFunc(func() { close(resume) })
	hook := c.driver.ConnectHook
	c.driver.ConnectHook = func(conn *sqlite3.SQLiteConn) error {
		if err := hook(conn); err != nil {
			return err
		}
		conn.RegisterAuthorizer(func(op int, pragma, mode, schema string) int {
			if op == sqlite3.SQLITE_PRAGMA && pragma == "wal_checkpoint" && mode == "PASSIVE" && schema == "aux" {
				checkpointing <- struct{}{}
				<-resume
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	c.Attach(db)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	t.Cleanup(resumeCheckpoint)
	_, err = db.ExecContext(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, value BLOB)")
	require.NoError(t, err)
	file := filepath.Join(dir, "aux #.db")
	_, err = db.ExecContext(ctx, "ATTACH DATABASE ? AS aux", file)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "PRAGMA aux.journal_mode=WAL")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "CREATE TABLE aux.items (value BLOB)")
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, "WITH RECURSIVE n(i) AS (VALUES(1) UNION ALL SELECT i+1 FROM n WHERE i < 8192) INSERT INTO aux.items SELECT zeroblob(3000) FROM n")
	require.NoError(t, err)
	require.Greater(t, sizeOf(t, file+"-wal"), int64(32<<20))
	require.Less(t, sizeOf(t, file+"-wal"), int64(40<<20))
	done := make(chan error, 1)
	go func() { done <- c.checkpointer.checkpoint(ctx) }()
	select {
	case <-checkpointing:
	case <-time.After(5 * time.Second):
		t.Fatal("attached checkpoint did not start")
	}
	time.AfterFunc(500*time.Millisecond, resumeCheckpoint)
	start := time.Now()
	tx, err := db.BeginTx(ctx, nil)
	acquisition := time.Since(start)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO items(value) VALUES ('foreground')")
	require.NoError(t, err)
	require.NoError(t, tx.Commit())
	require.NoError(t, <-done)
	t.Logf("application BeginTx acquisition during attached backfill: %s", acquisition)
	require.Less(t, acquisition, 250*time.Millisecond, "attached storage work must run outside the application writer turn")
	require.Greater(t, sizeOf(t, file), int64(32<<20))
}

func TestReadThenWriteWhileCheckpointOwnsWALLock(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	file := filepath.Join(t.TempDir(), "app.sqlite")
	dsn := "file:" + file + "?_journal_mode=WAL&_busy_timeout=3000"
	c, err := NewConnector(dsn, sqlapi.SQLiteCheckpointConfig{Interval: time.Hour, MaxWALPages: 1})
	require.NoError(t, err)
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	c.Attach(db)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, "CREATE TABLE items (id INTEGER PRIMARY KEY, value BLOB)")
	require.NoError(t, err)
	insertRows(t, db, 16)
	require.NoError(t, exec(ctx, c.checkpointer.own, "PASSIVE"))
	release := sync.OnceFunc(pinReader(t, file))
	t.Cleanup(release)

	// Commit a new frame after the zero-backlog check. The older reader
	// then keeps TRUNCATE waiting inside SQLite while holding WAL_WRITE_LOCK.
	require.NoError(t, c.checkpointer.own.Close())
	entered := make(chan error, 1)
	var injected atomic.Bool
	maintenance := newDriver(0)
	hook := maintenance.ConnectHook
	maintenance.ConnectHook = func(conn *sqlite3.SQLiteConn) error {
		if err := hook(conn); err != nil {
			return err
		}
		conn.RegisterAuthorizer(func(op int, pragma, mode, _ string) int {
			if op == sqlite3.SQLITE_PRAGMA && pragma == "wal_checkpoint" && mode == "TRUNCATE" && injected.CompareAndSwap(false, true) {
				_, err := db.ExecContext(ctx, "INSERT INTO items(value) VALUES ('new frame')")
				entered <- err
			}
			return sqlite3.SQLITE_OK
		})
		return nil
	}
	c.checkpointer.own = sql.OpenDB(&Connector{driver: maintenance, dsn: "file:" + file + "?_busy_timeout=750"})
	c.checkpointer.own.SetMaxOpenConns(1)
	done := make(chan error, 1)
	go func() { done <- c.checkpointer.checkpoint(ctx) }()
	select {
	case err := <-entered:
		require.NoError(t, err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	// A zero-timeout probe establishes lock ownership independently of
	// goroutine scheduling or the authorizer callback.
	probe := sql.OpenDB(&Connector{driver: newDriver(0), dsn: "file:" + file + "?_txlock=immediate&_busy_timeout=0"})
	defer probe.Close()
	require.Eventually(t, func() bool {
		tx, err := probe.BeginTx(ctx, nil)
		if err != nil {
			return checkpointBusy(err)
		}
		require.NoError(t, tx.Rollback())
		return false
	}, time.Second, time.Millisecond)
	// A declared read-only transaction remains able to read through the lock.
	read, err := db.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	require.NoError(t, err)
	var existing int
	require.NoError(t, read.QueryRowContext(ctx, "SELECT count(*) FROM items").Scan(&existing))
	require.Positive(t, existing)
	require.NoError(t, read.Rollback())
	select {
	case err := <-done:
		t.Fatalf("read-only operation waited for checkpoint completion: %v", err)
	default:
	}
	short, stop := context.WithTimeout(ctx, 20*time.Millisecond)
	defer stop()
	_, err = db.BeginTx(short, nil)
	require.ErrorIs(t, err, context.DeadlineExceeded)
	select {
	case err := <-done:
		t.Fatalf("canceled admission waited for checkpoint completion: %v", err)
	default:
	}
	var busyTimeout int
	require.NoError(t, db.QueryRowContext(ctx, "PRAGMA busy_timeout").Scan(&busyTimeout))
	require.Equal(t, 3000, busyTimeout)
	_, err = db.ExecContext(ctx, "PRAGMA busy_timeout=0")
	require.NoError(t, err)
	_, err = db.BeginTx(ctx, nil)
	require.True(t, checkpointBusy(err), "zero application busy timeout must be honored: %v", err)
	_, err = db.ExecContext(ctx, "PRAGMA busy_timeout=3000")
	require.NoError(t, err)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	defer tx.Rollback()
	var count int
	require.NoError(t, tx.QueryRowContext(ctx, "SELECT count(*) FROM items").Scan(&count))
	_, err = tx.ExecContext(ctx, "UPDATE items SET value='changed' WHERE id=1")
	require.NoError(t, err, "a maintenance checkpoint must not invalidate a managed transaction's write upgrade")
	require.NoError(t, tx.Commit())
	release()
	require.NoError(t, <-done)
}

func TestCheckpointWriteIntentRollsBackFailedCommit(t *testing.T) {
	ctx := context.Background()
	file := filepath.Join(t.TempDir(), "app.db")
	c, err := NewConnector("file:"+file+"?_foreign_keys=on", defaultCheckpoint())
	require.NoError(t, err)
	db := sql.OpenDB(c)
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, "CREATE TABLE parent(x INTEGER PRIMARY KEY); CREATE TABLE child(x REFERENCES parent(x) DEFERRABLE INITIALLY DEFERRED)")
	require.NoError(t, err)
	c.checkpointer.truncating.Store(&truncateTurn{done: make(chan struct{})})
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, "INSERT INTO child VALUES(1)")
	require.NoError(t, err)
	require.ErrorContains(t, tx.Commit(), "FOREIGN KEY")
	c.checkpointer.truncating.Store(nil)
	next, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	var count int
	require.NoError(t, next.QueryRowContext(ctx, "SELECT COUNT(*) FROM child").Scan(&count))
	require.Zero(t, count)
	require.NoError(t, next.Rollback())
}

func TestCheckpointCommitAfterPassiveSnapshot(t *testing.T) {
	for _, tc := range []struct {
		name        string
		lateCommits int
	}{
		{"one_late_commit", 1},
		{"each_pass_gets_a_late_commit", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			file := filepath.Join(t.TempDir(), "app.db")
			c, err := NewConnector("file:"+file+"?_journal_mode=WAL", sqlapi.SQLiteCheckpointConfig{Interval: time.Hour, MaxWALPages: 1})
			require.NoError(t, err)
			db := sql.OpenDB(c)
			db.SetMaxOpenConns(1)
			c.Attach(db)
			t.Cleanup(func() { require.NoError(t, db.Close()) })
			_, err = db.ExecContext(ctx, "CREATE TABLE items (value BLOB)")
			require.NoError(t, err)
			insertRows(t, db, 16)

			// Issue a real application write after SQLite backfills its snapshot,
			// before PASSIVE returns its frame counts. The maintenance worker
			// must yield the single application connection for this write.
			require.NoError(t, c.checkpointer.own.Close())
			d := newDriver(0)
			hook := d.ConnectHook
			var passes int
			var writeErr error
			d.ConnectHook = func(conn *sqlite3.SQLiteConn) error {
				if err := hook(conn); err != nil {
					return err
				}
				var passive uintptr
				return conn.SetTrace(&sqlite3.TraceConfig{
					EventMask: sqlite3.TraceStmt | sqlite3.TraceProfile,
					Callback: func(info sqlite3.TraceInfo) int {
						switch {
						case info.EventCode == sqlite3.TraceStmt && info.StmtOrTrigger == `PRAGMA "main".wal_checkpoint(PASSIVE)`:
							passive = info.StmtHandle
						case info.EventCode == sqlite3.TraceProfile && info.StmtHandle == passive:
							passive = 0
							passes++
							if passes <= tc.lateCommits && writeErr == nil {
								_, writeErr = db.ExecContext(ctx, "INSERT INTO items VALUES ('late')")
							}
						}
						return 0
					},
				})
			}
			c.checkpointer.own = sql.OpenDB(&Connector{driver: d, dsn: c.dsn})
			c.checkpointer.own.SetMaxOpenConns(1)
			require.NoError(t, c.checkpointer.checkpoint(ctx))
			require.NoError(t, writeErr)
			if tc.lateCommits == 2 {
				require.Equal(t, 2, passes)
				// Continuous arrivals must still return control to the periodic worker.
				require.Positive(t, sizeOf(t, file+"-wal"))
				require.NoError(t, c.checkpointer.checkpoint(ctx))
			}
			require.Zero(t, sizeOf(t, file+"-wal"))
			var rows int
			require.NoError(t, db.QueryRowContext(ctx, "SELECT count(*) FROM items").Scan(&rows))
			require.Equal(t, 16+tc.lateCommits, rows)
		})
	}
}
