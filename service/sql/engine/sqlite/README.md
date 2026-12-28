# SQLite driver and observation

Wippy imports `github.com/rqlite/go-sqlite3` directly; `go.mod` pins the tested
version. SQL pools and registry history share physical connection initialization
through `internal/sqliteconn`, without replacing the global driver registration.
This is a SQLite driver dependency, not the rqlite server or Raft subsystem.

## WAL checkpoints and durability

Managed writable-file connections use `wal_autocheckpoint=0`, including
replacements, so their main database commits leave checkpointing to the worker.
An automatic checkpoint runs inline on the committing connection,
copying dirty WAL pages and performing storage synchronization; with the
single-writer application pool that work delays the next transaction too.

Checkpointing belongs to a background checkpointer owned by the connector of
each writable database file (SQL pools and registry history). It runs on its
own connection, stops when the pool closes and attempts a final TRUNCATE
checkpoint before closing:

- every `checkpoint.interval` (default `1s`) it runs a PASSIVE checkpoint for main,
  which never blocks readers or writers;
- when the WAL file exceeds `checkpoint.max_wal_pages` pages
  (default 16384), the worker borrows the single application connection for
  bounded backfill turns and checks the remaining frame count. If a write
  adds new frames after a completed pass, the worker makes one more PASSIVE
  pass within the same schedule of writer turns. It releases
  the connection before running TRUNCATE on its maintenance connection. A
  writer can commit in that interval. TRUNCATE can then copy the new frames
  as well as reclaim the WAL file.
  While that truncate is in flight, a default read/write transaction admitted
  by the same managed pool takes SQLite write intent before its first read.
  If SQLite already holds the write lock, admission waits for checkpoint
  completion subject to context cancellation and the connection's busy timeout.
  Declared read-only transactions and explicit DSN transaction modes retain
  their driver behavior. Other pools and raw SQL transaction-control commands
  follow SQLite's ordinary locking rules.
  The worker retries on later intervals. The threshold is not a hard disk-space
  limit: a continuously pinned reader can still prevent truncation.

```yaml
kind: db.sql.sqlite
file: data/app.db
checkpoint:
  interval: 500ms
  max_wal_pages: 8192
```

Each interval also borrows the application connection to discover attached
databases and identify writable WAL files. The worker releases that connection,
then temporarily attaches each eligible file to its maintenance connection,
runs PASSIVE and detaches it. Pinned readers can defer backfill. The worker
skips read-only attachments and retries busy or locked checkpoints on a later
interval. Other failures remain visible on close.

In-memory and read-only main databases have no worker and retain the ordinary
1000-page automatic policy, which also covers writable attached databases.

Synchronization is unchanged. Application SQLite and registry history use the
driver's default `synchronous=NORMAL` in WAL mode: commits survive a process
crash, but recent acknowledged commits can be lost after a power loss or OS
crash. `synchronous=FULL` is a separate durability policy with a sync cost per
commit; the initializer preserves explicit DSN synchronization settings.

See [SQLite WAL](https://www.sqlite.org/wal.html) and
[synchronous](https://www.sqlite.org/pragma.html#pragma_synchronous) for the
storage guarantees and checkpoint behavior.

## Foreign keys

Set `foreign_keys: true` on a `db.sql.sqlite` entry to enforce foreign key
constraints, including `ON DELETE CASCADE`, on every physical connection.
The option defaults to `false` for compatibility with existing databases.
It works with file databases and `file: ":memory:"`; enforcement is a SQLite
connection setting and does not change other clients that open the same file.

## Value contract

The fork preserves SQLite storage types in pre-update row images: TEXT is a
Go string, BLOB is bytes, INTEGER is int64, REAL is float64, and NULL is nil.
Text conversion is length-aware, including embedded NULs. Column affinity and
UTF-8 validity must not be used to guess a value's type.

Physical rowids are private to capture. Every signed rowid, including zero,
is valid. Coalescing emits initial/final images per physical row address in
first-touch order. Moving a rowid removes the old address and adds the new one;
reusing an address cannot alias a different surviving row. This is net-state
observation, not an audit trail of every statement.

## Compatibility boundaries

- Public SQL/Lua entry points are unchanged by the driver update.
- Wippy still gates its observer on `sqlite_preupdate_hook`; ordinary builds
  expose SQL without that optional observation capability.
- The fork enables FTS5, DBSTAT, Session and pre-update support by default and
  omits shared cache. Shared-cache-dependent applications are not equivalent;
  private in-memory resources must retain one physical connection.
- The runtime does not create SQLite Sessions. Explicit connection initialization
  applies the runtime's checkpoint policy on every physical connection.
- Native observation remains local to the observed connection pool, bounded,
  and non-durable. A driver replacement does not add replay or external-writer
  capture.
- Downstream custom runtimes use the same rqlite import and shared initializer
  to retain the tested value and connection contracts.

## Extensions

The `sqlite_vec` build tag gives every SQLite connection the `vec0` module.
The engine registers it, so any binary built with the tag has it: the stock
`wippy` command and an application binary that names the tag in its build
manifest alike. A binary built without the tag has no vector module.

## Verification

Run the SQL/CDC race suite and native SQLite integration suite:

```sh
go test -race -tags sqlite_preupdate_hook ./service/sql/... ./service/cdc/...
go test -race -tags 'integration sqlite_preupdate_hook' ./service/cdc/sqlite ./service/sql/engine/sqlite
go test -race -tags 'fts5 sqlite_vec sqlite_preupdate_hook' ./service/sql/... ./runtime/lua/modules/sql
go test ./service/sql/... ./service/cdc/sqlite ./runtime/lua/modules/sql
go test -race ./internal/sqliteconn ./system/registry/history/sqlite
```

The extension test executes vector-distance, FTS5 and JSON queries through the
connector-owned driver. Type tests compare snapshots with both live row images.
The reducer model test checks 500 deterministic generated transaction histories.

`BenchmarkObserverCommit` measures plain-driver, idle-observer and subscribed
commit delivery separately. It is an in-memory microbenchmark, not disk or
multi-subscriber throughput evidence.

Checkpoint regressions cover physical connection replacement, commits that
leave checkpointing to the background checkpointer, WAL truncation after a
pinned snapshot releases its frames, checkpoint progress during sustained writes, the
final checkpoint on close, unchanged synchronization and read-only opens. CI runs the SQL/history tests
with and without observation on Linux, macOS and Windows.
