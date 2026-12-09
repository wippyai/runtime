// SPDX-License-Identifier: MPL-2.0

// Package sqlite implements the file-backed SQLite SQL driver. It is explicitly
// constructed by the boot graph and owns the connector/connection lifecycle for
// each pool generation.
package sqlite

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/wippyai/runtime/api/payload"
	"github.com/wippyai/runtime/api/registry"
	config "github.com/wippyai/runtime/api/service/sql"
	sqlservice "github.com/wippyai/runtime/service/sql"
	entryutil "github.com/wippyai/runtime/system/entry"
)

// defaultDriver is retained for diagnostics and config validation. Physical
// opens use pool-owned drivers with shared connection initialization, so no
// process-global driver name is replaced.
const defaultDriver = "sqlite3"

type engine struct{}

// NewDriver returns a SQLite SQL driver. The concrete return keeps the
// connector-owned Open capability available to composition/integration code;
// it remains assignable to service/sql.Driver wherever only the base engine
// contract is needed.
func NewDriver() engine { return engine{} }

func (engine) Kind() registry.Kind {
	return config.SQLite
}

func (engine) DriverName() string {
	return defaultDriver
}

func (engine) DecodeConfig(ctx context.Context, dtt payload.Transcoder, entry registry.Entry) (config.EngineConfig, error) {
	cfg, err := entryutil.DecodeEntryConfig[config.SQLiteConfig](ctx, dtt, entry)
	if err != nil {
		return nil, err
	}

	return cfg, nil
}

func (engine) ResolveEnv(context.Context, sqlservice.EngineDeps, config.EngineConfig) error {
	return nil
}

func (engine) Open(ctx context.Context, ec config.EngineConfig) (sqlservice.OpenedDB, error) {
	dsn, err := engine{}.BuildDSN(ec)
	if err != nil {
		return sqlservice.OpenedDB{}, err
	}

	cfg, ok := ec.(*config.SQLiteConfig)
	if !ok {
		return sqlservice.OpenedDB{}, sqlservice.NewInvalidConfigTypeError(fmt.Sprintf("%T", ec), config.SQLite)
	}
	checkpoint := cfg.Checkpoint
	checkpoint.InitDefaults()
	db, observer, err := openSQLite(ctx, dsn, checkpoint, cfg.MaxMutationChanges, cfg.MaxMutationBytes)
	if err != nil {
		return sqlservice.OpenedDB{}, sqlservice.NewConnectionPoolCreationError(err)
	}

	return sqlservice.OpenedDB{DB: db, Observer: observer}, nil
}

func (engine) BuildDSN(ec config.EngineConfig) (string, error) {
	cfg, ok := ec.(*config.SQLiteConfig)
	if !ok {
		return "", sqlservice.NewInvalidConfigTypeError(fmt.Sprintf("%T", ec), config.SQLite)
	}

	if cfg.File == ":memory:" {
		if cfg.ForeignKeys {
			return "file::memory:?mode=memory&_foreign_keys=1", nil
		}
		return ":memory:", nil
	}

	// Application transactions take the write lock at BEGIN, where SQLite
	// applies the busy timeout. A deferred transaction that has read is
	// refused at once when it later writes while another connection, such as
	// the checkpointer's TRUNCATE, holds the write lock.
	if cfg.ForeignKeys {
		return "file:" + cfg.File + "?mode=rwc&_foreign_keys=1&_txlock=immediate", nil
	}
	return "file:" + cfg.File + "?mode=rwc&_txlock=immediate", nil
}

func (engine) Prepare(ctx context.Context, db *sql.DB, _ config.EngineConfig) error {
	if _, err := db.ExecContext(ctx, "PRAGMA journal_mode=WAL;"); err != nil {
		return sqlservice.NewWALModeError(err)
	}

	return nil
}

func (engine) Tune(db *sql.DB, ec config.EngineConfig) {
	cfg, ok := ec.(*config.SQLiteConfig)
	if !ok {
		return
	}

	// Serialize application operations for the full lifetime of a transaction.
	// Multiple deferred read/write transactions can otherwise fail to upgrade
	// their WAL snapshot even with a busy timeout. CDC snapshots own a separate
	// read-only pool and must not widen this application pool.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	db.SetConnMaxLifetime(cfg.Pool.MaxLifetime)
}

func (engine) ValidateConfigType(ec config.EngineConfig) error {
	if _, ok := ec.(*config.SQLiteConfig); !ok {
		return sqlservice.NewInvalidConfigTypeError(fmt.Sprintf("%T", ec), config.SQLite)
	}

	return nil
}
