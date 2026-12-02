package database

import (
	"context"
	"database/sql"
	"log/slog"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/Nichax-sk/safeinsiam/internal/config"
)

const (
	// migrationApplicationName identifies migration sessions in
	// pg_stat_activity, separately from the API's sessions.
	migrationApplicationName = "safeinsiam-migrate"

	// migrationLockTimeout bounds how long one migration statement waits for
	// a table lock. Without it, an ALTER TABLE queued behind a long-running
	// query would block every later query on that table. When it expires the
	// migration fails with SQLSTATE 55P03, its transaction rolls back, and
	// running the command again is safe.
	migrationLockTimeout = 10 * time.Second

	// migrationMaxOpenConns: the migration runner holds the advisory lock
	// and runs the version checks on one session, and goose applies the
	// migrations on the other.
	migrationMaxOpenConns = 2
)

// OpenMigrationDB opens the database/sql handle used by the migration
// command. It is separate from the API's pgxpool: it has its own
// application_name, no statement timeout (DB_STATEMENT_TIMEOUT is meant for
// API requests; a migration is bounded by the command's own timeout), a
// lock timeout, and the UTC time zone. It pings with the same bounded retry
// as NewPostgresPool.
//
// Like NewPostgresPool, every error it returns has a fixed-form text that
// never includes the host, user, database, password or driver messages.
func OpenMigrationDB(
	ctx context.Context,
	cfg config.Database,
	logger *slog.Logger,
) (*sql.DB, error) {
	connConfig, err := buildMigrationConnConfig(cfg)
	if err != nil {
		return nil, newStartupError(opParseConfig, 0, err)
	}

	db := stdlib.OpenDB(*connConfig)
	db.SetMaxOpenConns(migrationMaxOpenConns)
	db.SetMaxIdleConns(migrationMaxOpenConns)

	ping := func(ctx context.Context) error {
		pingCtx, cancel := context.WithTimeout(ctx, pingTimeout)
		defer cancel()

		return db.PingContext(pingCtx)
	}

	attempts, err := retry(
		ctx, connectAttempts, retryInitialDelay, retryMaxDelay, ping, IsRetryable,
		retryLogger(logger),
	)
	if err != nil {
		_ = db.Close()
		return nil, newStartupError(opConnect, attempts, err)
	}

	return db, nil
}

// buildMigrationConnConfig builds the migration connection configuration.
// Its error's text holds the connection string; OpenMigrationDB wraps it in
// a startupError, which never shows that text.
func buildMigrationConnConfig(cfg config.Database) (*pgx.ConnConfig, error) {
	connConfig, err := pgx.ParseConfig(connString(cfg))
	if err != nil {
		return nil, err
	}

	runtimeParams := connConfig.RuntimeParams
	runtimeParams["application_name"] = migrationApplicationName
	runtimeParams["lock_timeout"] = strconv.FormatInt(migrationLockTimeout.Milliseconds(), 10)
	// Explicitly 0, so a role or database default can't cut a migration
	// short halfway through a transaction.
	runtimeParams["statement_timeout"] = "0"
	// goose records application times in a timestamp without time zone
	// column using now(), i.e. in the session time zone. UTC makes those
	// times unambiguous whatever the server's TimeZone setting is.
	runtimeParams["timezone"] = "UTC"

	return connConfig, nil
}
