// Package migrate applies and reports the SQL schema migrations embedded in
// the binary, using goose v3 against PostgreSQL.
//
// On top of goose it adds the project's policy:
//
//   - The migration files are validated (see LoadSources) before the
//     database is touched.
//   - Up holds a PostgreSQL session-level advisory lock (LockID) for its
//     whole run, including the version checks, so concurrent runs apply
//     each migration exactly once and an older binary can't slip past the
//     unknown-version check.
//   - Each migration runs in its own transaction unless it opts out.
//   - Forward-only: there is no down, and Up refuses to run when the
//     database has applied versions this binary doesn't know (a newer
//     binary migrated it).
//   - Status is read-only: it never creates goose's version table and
//     takes no lock.
//   - Errors have fixed-form texts with no SQL or driver messages (see Error).
package migrate

import (
	"cmp"
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"path"
	"slices"
	"time"

	"github.com/pressly/goose/v3"
	goosedb "github.com/pressly/goose/v3/database"
)

// VersionTable is goose's version table, in the connection's current schema.
const VersionTable = goose.DefaultTablename

const (
	defaultLockTimeout       = 5 * time.Minute
	defaultLockRetryInterval = 2 * time.Second
)

// Options configures a Runner. The zero value uses the defaults.
type Options struct {
	// LockTimeout bounds how long Up waits for another session's migration
	// lock. Default 5 minutes.
	LockTimeout time.Duration
	// LockRetryInterval is how often Up retries the lock. Default 2 seconds.
	LockRetryInterval time.Duration
	// Logger receives progress messages. Default: discarded.
	Logger *slog.Logger
}

// Runner applies and reports the migrations in one fs.FS.
type Runner struct {
	db      *sql.DB
	fsys    fs.FS
	sources []Source
	store   goosedb.StoreExtender
	locker  *advisoryLocker
	logger  *slog.Logger
}

// New validates the migration files in fsys and returns a Runner that uses
// db. It doesn't touch the database. db must be a PostgreSQL database/sql
// handle (pgx's stdlib driver) that allows at least two open connections.
func New(db *sql.DB, fsys fs.FS, opts Options) (*Runner, error) {
	if db == nil {
		return nil, errors.New("migrate: db must not be nil")
	}
	if opts.LockTimeout < 0 || opts.LockRetryInterval < 0 {
		return nil, errors.New("migrate: lock durations must not be negative")
	}

	sources, err := LoadSources(fsys)
	if err != nil {
		return nil, err
	}

	baseStore, err := goosedb.NewStore(goose.DialectPostgres, VersionTable)
	if err != nil {
		return nil, fmt.Errorf("migrate: create version store: %w", err)
	}
	// Status must check for the version table without creating it.
	store, ok := baseStore.(goosedb.StoreExtender)
	if !ok {
		return nil, errors.New("migrate: version store can't check whether its table exists")
	}

	logger := opts.Logger
	if logger == nil {
		logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}

	return &Runner{
		db:      db,
		fsys:    fsys,
		sources: sources,
		store:   store,
		locker: &advisoryLocker{
			id:       LockID,
			interval: cmp.Or(opts.LockRetryInterval, defaultLockRetryInterval),
			timeout:  cmp.Or(opts.LockTimeout, defaultLockTimeout),
			logger:   logger,
			now:      time.Now,
		},
		logger: logger,
	}, nil
}

// Sources returns the validated migration files, ordered by version.
func (r *Runner) Sources() []Source {
	return slices.Clone(r.sources)
}

// State is a migration's state in the database.
type State string

const (
	// StateApplied: the migration is in the binary and applied.
	StateApplied State = "applied"
	// StatePending: the migration is in the binary and not applied yet.
	StatePending State = "pending"
	// StateUnknown: the database records this version as applied, but the
	// binary has no migration for it. Up refuses to run.
	StateUnknown State = "unknown"
)

// MigrationStatus is one row of Status.
type MigrationStatus struct {
	Version int64
	// File is empty for StateUnknown.
	File  string
	State State
	// AppliedAt is zero unless State is StateApplied or StateUnknown.
	AppliedAt time.Time
}

// Result is one migration that Up applied.
type Result struct {
	Version  int64
	File     string
	Duration time.Duration
}

// Status reports every migration in the binary and every version the
// database records as applied, ordered by version. It only reads: when
// goose's version table doesn't exist, every migration is pending and the
// table is not created.
func (r *Runner) Status(ctx context.Context) ([]MigrationStatus, error) {
	applied, err := r.appliedVersions(ctx, r.db)
	if err != nil {
		return nil, newError(opReadStatus, err)
	}
	return mergeStatus(r.sources, applied), nil
}

// Up applies every pending migration in version order, each in its own
// transaction unless it opts out, while holding the migration advisory
// lock. It returns the migrations it applied, which is empty when there was
// nothing to do. With no migrations in the binary it changes nothing,
// not even creating goose's version table.
//
// The lock is taken first, on a dedicated session, and held across the
// whole run: the unknown-version check, goose's pending check and every
// migration. So no other run can apply a migration between the check and
// the apply (goose's own locker would only cover the apply, not its
// pending check).
//
// On failure the error is an *Error: earlier migrations stay applied (see
// Error.Applied), the failed one's transaction is rolled back, and later
// ones are not attempted. If every migration applied but releasing the lock
// failed, Up returns the results together with an *Error whose Applied
// lists them too.
func (r *Runner) Up(ctx context.Context) (results []Result, retErr error) {
	conn, err := r.db.Conn(ctx)
	if err != nil {
		return nil, newError(opApply, err)
	}
	defer conn.Close()

	if err := r.locker.SessionLock(ctx, conn); err != nil {
		var queryErr *lockQueryError
		if errors.As(err, &queryErr) {
			// The session may hold the lock: end it rather than return it
			// to the pool, and PostgreSQL releases any lock it holds.
			discardConn(conn)
		}
		return nil, newError(opApply, err)
	}
	defer func() {
		// Detached, so a cancelled ctx still releases the lock; SessionUnlock
		// bounds the wait itself.
		unlockErr := r.locker.SessionUnlock(context.WithoutCancel(ctx), conn)
		if unlockErr == nil {
			return
		}
		// Don't return a session that may still hold the lock to the pool:
		// ending it makes PostgreSQL release the lock.
		discardConn(conn)
		if retErr == nil {
			e := newError(opApply, unlockErr)
			// The migrations were committed; report them.
			e.Applied = results
			retErr = e
		}
	}()

	return r.upLocked(ctx, conn)
}

// discardConn makes database/sql close conn's session instead of returning
// it to the pool when conn is closed.
func discardConn(conn *sql.Conn) {
	_ = conn.Raw(func(any) error { return driver.ErrBadConn })
}

// upLocked is Up's work once the caller holds the migration lock on conn.
// goose runs without its own locker: the caller's lock already excludes
// every other run.
func (r *Runner) upLocked(ctx context.Context, conn *sql.Conn) ([]Result, error) {
	applied, err := r.appliedVersions(ctx, conn)
	if err != nil {
		return nil, newError(opReadStatus, err)
	}
	if unknown := unknownVersions(r.sources, applied); len(unknown) > 0 {
		return nil, &UnknownVersionsError{Versions: unknown}
	}
	if len(r.sources) == 0 {
		r.logger.Info("no migrations in this binary; nothing to apply")
		return nil, nil
	}

	provider, err := goose.NewProvider(goose.DialectPostgres, r.db, r.fsys,
		goose.WithDisableGlobalRegistry(true),
		goose.WithVerbose(false),
	)
	if err != nil {
		return nil, newError(opApply, err)
	}

	results, err := provider.Up(ctx)
	if err != nil {
		var partial *goose.PartialError
		if errors.As(err, &partial) {
			e := newError(opApply, partial.Err)
			e.Applied = toResults(partial.Applied)
			if partial.Failed != nil && partial.Failed.Source != nil {
				e.Version = partial.Failed.Source.Version
				e.File = path.Base(partial.Failed.Source.Path)
			}
			return nil, e
		}
		return nil, newError(opApply, err)
	}
	return toResults(results), nil
}

// appliedVersions returns the versions the database records as applied,
// with their application time, excluding goose's version 0 row. It returns
// an empty map without creating anything when the version table is absent.
func (r *Runner) appliedVersions(ctx context.Context, db goosedb.DBTxConn) (map[int64]time.Time, error) {
	exists, err := r.store.TableExists(ctx, db)
	if err != nil {
		return nil, err
	}
	applied := make(map[int64]time.Time)
	if !exists {
		return applied, nil
	}

	rows, err := r.store.ListMigrations(ctx, db)
	if err != nil {
		return nil, err
	}
	// Rows are newest first; a version's newest row decides its state.
	seen := make(map[int64]bool, len(rows))
	for _, row := range rows {
		if row.Version == 0 || seen[row.Version] {
			continue
		}
		seen[row.Version] = true
		if !row.IsApplied {
			continue
		}
		m, err := r.store.GetMigration(ctx, db, row.Version)
		if err != nil {
			return nil, err
		}
		applied[row.Version] = m.Timestamp
	}
	return applied, nil
}

// mergeStatus combines the binary's sources with the database's applied
// versions, ordered by version.
func mergeStatus(sources []Source, applied map[int64]time.Time) []MigrationStatus {
	statuses := make([]MigrationStatus, 0, len(sources))
	known := make(map[int64]bool, len(sources))
	for _, source := range sources {
		known[source.Version] = true
		status := MigrationStatus{Version: source.Version, File: source.File, State: StatePending}
		if at, ok := applied[source.Version]; ok {
			status.State = StateApplied
			status.AppliedAt = at
		}
		statuses = append(statuses, status)
	}
	for version, at := range applied {
		if !known[version] {
			statuses = append(statuses, MigrationStatus{
				Version: version, State: StateUnknown, AppliedAt: at,
			})
		}
	}
	slices.SortFunc(statuses, func(a, b MigrationStatus) int {
		return cmp.Compare(a.Version, b.Version)
	})
	return statuses
}

// unknownVersions returns the applied versions with no source, ascending.
func unknownVersions(sources []Source, applied map[int64]time.Time) []int64 {
	var unknown []int64
	for _, status := range mergeStatus(sources, applied) {
		if status.State == StateUnknown {
			unknown = append(unknown, status.Version)
		}
	}
	return unknown
}

func toResults(in []*goose.MigrationResult) []Result {
	out := make([]Result, 0, len(in))
	for _, result := range in {
		if result == nil || result.Source == nil {
			continue
		}
		out = append(out, Result{
			Version:  result.Source.Version,
			File:     path.Base(result.Source.Path),
			Duration: result.Duration,
		})
	}
	return out
}
