//go:build integration

package migrate

// Integration tests against a real PostgreSQL, configured only by the
// TEST_DB_* variables (see internal/database/postgres_integration_test.go).
// Run with:
//
//	go test -tags=integration ./...
//
// Unlike the read-only integration tests elsewhere, these create tables, so
// every test runs in its own disposable database: created with a random
// safeinsiam_migrate_test_* name on the TEST_DB server and dropped by that
// exact name when the test ends. The TEST_DB_NAME database itself is only
// used to issue CREATE DATABASE and DROP DATABASE. TEST_DB_USER needs the
// CREATEDB privilege (the CI service user is the superuser).

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"io"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Nichax-sk/safeinsiam/internal/config"
	"github.com/Nichax-sk/safeinsiam/internal/database"
)

const (
	opTimeout          = 30 * time.Second
	disposablePrefix   = "safeinsiam_migrate_test_"
	shortLockTimeout   = 2 * time.Second
	shortRetryInterval = 100 * time.Millisecond
)

var requiredTestDBVars = []string{
	"TEST_DB_HOST", "TEST_DB_PORT", "TEST_DB_NAME", "TEST_DB_USER", "TEST_DB_PASSWORD",
}

// integrationConfig returns the TEST_DB_* configuration. It fails the test,
// naming the variables but never their values, when one is missing.
func integrationConfig(t *testing.T) config.Database {
	t.Helper()

	var missing []string
	for _, name := range requiredTestDBVars {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("integration tests need %s", strings.Join(missing, ", "))
	}
	port, err := strconv.Atoi(os.Getenv("TEST_DB_PORT"))
	if err != nil || port < 1 || port > 65535 {
		t.Fatal("TEST_DB_PORT must be a port number (1-65535)")
	}
	sslMode := os.Getenv("TEST_DB_SSLMODE")
	if sslMode == "" {
		sslMode = "disable"
	}
	return config.Database{
		Host:     os.Getenv("TEST_DB_HOST"),
		Port:     port,
		Name:     os.Getenv("TEST_DB_NAME"),
		User:     os.Getenv("TEST_DB_USER"),
		Password: os.Getenv("TEST_DB_PASSWORD"),
		SSLMode:  sslMode,
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func opContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	t.Cleanup(cancel)
	return ctx
}

// disposableDatabase creates an empty database for this test and returns
// its configuration. It drops the database, by the exact name it created,
// when the test ends.
func disposableDatabase(t *testing.T) config.Database {
	t.Helper()
	cfg := integrationConfig(t)
	ctx := opContext(t)

	admin, err := database.OpenMigrationDB(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatalf("connect to the TEST_DB server: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := disposablePrefix + hex.EncodeToString(suffix)
	ident := pgx.Identifier{name}.Sanitize()

	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+ident); err != nil {
		t.Fatalf("create disposable database (TEST_DB_USER needs CREATEDB): %v", err)
	}
	t.Cleanup(func() {
		if !strings.HasPrefix(name, disposablePrefix) {
			t.Fatalf("refusing to drop %q", name)
		}
		dropCtx, cancel := context.WithTimeout(context.Background(), opTimeout)
		defer cancel()
		// WITH (FORCE) ends sessions a failed test may have left open.
		if _, err := admin.ExecContext(dropCtx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)"); err != nil {
			t.Errorf("drop disposable database %s: %v", name, err)
		}
	})

	cfg.Name = name
	return cfg
}

// openDB opens a migration handle on cfg's database.
func openDB(t *testing.T, cfg config.Database) *sql.DB {
	t.Helper()
	db, err := database.OpenMigrationDB(opContext(t), cfg, discardLogger())
	if err != nil {
		t.Fatalf("OpenMigrationDB: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newRunner(t *testing.T, db *sql.DB, fsys fstest.MapFS) *Runner {
	t.Helper()
	r, err := New(db, fsys, Options{
		LockTimeout:       shortLockTimeout,
		LockRetryInterval: shortRetryInterval,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return r
}

func tableExists(t *testing.T, db *sql.DB, table string) bool {
	t.Helper()
	var exists bool
	if err := db.QueryRowContext(opContext(t),
		"SELECT to_regclass($1) IS NOT NULL", table,
	).Scan(&exists); err != nil {
		t.Fatalf("check table %s: %v", table, err)
	}
	return exists
}

func versionRows(t *testing.T, db *sql.DB) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(opContext(t),
		"SELECT count(*) FROM "+VersionTable+" WHERE version_id > 0",
	).Scan(&n); err != nil {
		t.Fatalf("count version rows: %v", err)
	}
	return n
}

// migrationLockHeld reports whether any session holds the migration advisory
// lock in db's database. Advisory locks are per database, so other
// databases on the server (other tests, a local migrate run) don't count.
func migrationLockHeld(t *testing.T, db *sql.DB) bool {
	t.Helper()
	var held bool
	if err := db.QueryRowContext(opContext(t),
		`SELECT EXISTS (
			SELECT 1 FROM pg_locks
			WHERE locktype = 'advisory'
			  AND database = (SELECT oid FROM pg_database WHERE datname = current_database())
			  AND classid = ($1::bigint >> 32)::oid
			  AND objid = ($1::bigint & 4294967295)::oid
			  AND objsubid = 1
		)`,
		LockID,
	).Scan(&held); err != nil {
		t.Fatalf("query pg_locks: %v", err)
	}
	return held
}

var twoMigrations = fstest.MapFS{
	"00001_create_widgets.sql": file("-- +goose Up\n" +
		"CREATE TABLE widgets (id bigint PRIMARY KEY);\n"),
	"00002_add_widget_name.sql": file("-- +goose Up\n" +
		"ALTER TABLE widgets ADD COLUMN name text NOT NULL DEFAULT '';\n" +
		"INSERT INTO widgets (id, name) VALUES (1, 'one');\n"),
}

func TestIntegrationOpenMigrationDBSessionSettings(t *testing.T) {
	db := openDB(t, integrationConfig(t))
	ctx := opContext(t)

	for setting, want := range map[string]string{
		"application_name":  "safeinsiam-migrate",
		"lock_timeout":      "10s",
		"statement_timeout": "0",
		"TimeZone":          "UTC",
	} {
		var got string
		if err := db.QueryRowContext(ctx, "SELECT current_setting($1)", setting).Scan(&got); err != nil {
			t.Fatalf("read %s: %v", setting, err)
		}
		if got != want {
			t.Errorf("%s = %q, want %q", setting, got, want)
		}
	}
	if max := db.Stats().MaxOpenConnections; max != 2 {
		t.Errorf("MaxOpenConnections = %d, want 2", max)
	}
}

func TestIntegrationStatusIsReadOnly(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	r := newRunner(t, db, twoMigrations)

	statuses, err := r.Status(opContext(t))
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(statuses) != 2 || statuses[0].State != StatePending || statuses[1].State != StatePending {
		t.Errorf("Status = %+v, want two pending", statuses)
	}
	if tableExists(t, db, VersionTable) {
		t.Error("Status created the version table")
	}
}

func TestIntegrationUpAppliesInOrderAndIsIdempotent(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	r := newRunner(t, db, twoMigrations)
	ctx := opContext(t)

	before := time.Now().Add(-time.Minute)
	results, err := r.Up(ctx)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if len(results) != 2 || results[0].Version != 1 || results[1].Version != 2 ||
		results[0].File != "00001_create_widgets.sql" {
		t.Fatalf("Up results = %+v, want versions 1 and 2", results)
	}

	var name string
	if err := db.QueryRowContext(ctx, "SELECT name FROM widgets WHERE id = 1").Scan(&name); err != nil || name != "one" {
		t.Errorf("widgets row = %q, %v; want the migrated data", name, err)
	}

	again, err := r.Up(ctx)
	if err != nil || len(again) != 0 {
		t.Errorf("second Up = %+v, %v; want nothing applied", again, err)
	}
	if n := versionRows(t, db); n != 2 {
		t.Errorf("version rows = %d, want 2", n)
	}

	statuses, err := r.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, s := range statuses {
		if s.State != StateApplied || s.AppliedAt.Before(before) {
			t.Errorf("status %+v, want applied with a recent timestamp", s)
		}
	}

	// A later binary with one more migration applies only the new one.
	three := fstest.MapFS{"00003_add_widget_index.sql": file("-- +goose Up\n" +
		"CREATE INDEX widgets_name_idx ON widgets (name);\n")}
	for k, v := range twoMigrations {
		three[k] = v
	}
	results, err = newRunner(t, db, three).Up(ctx)
	if err != nil || len(results) != 1 || results[0].Version != 3 {
		t.Errorf("Up with a new migration = %+v, %v; want only version 3", results, err)
	}
}

func TestIntegrationFailedMigrationRollsBack(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	r := newRunner(t, db, fstest.MapFS{
		"00001_create_widgets.sql": twoMigrations["00001_create_widgets.sql"],
		// The CREATE succeeds, then the INSERT fails: the transaction must
		// roll the CREATE back too.
		"00002_broken.sql": file("-- +goose Up\n" +
			"CREATE TABLE sentinel_partial (id bigint);\n" +
			"INSERT INTO sentinel_missing_table VALUES (1);\n"),
		"00003_never_run.sql": file("-- +goose Up\nCREATE TABLE never_run (id bigint);\n"),
	})
	ctx := opContext(t)

	results, err := r.Up(ctx)
	if err == nil {
		t.Fatalf("Up succeeded: %+v", results)
	}
	var migrateErr *Error
	if !errors.As(err, &migrateErr) {
		t.Fatalf("err = %T %v, want *Error", err, err)
	}
	if want := "apply migrations: 00002_broken.sql: unknown (sqlstate 42P01)"; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	if strings.Contains(err.Error(), "sentinel") {
		t.Errorf("error discloses SQL: %q", err)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "42P01" {
		t.Error("the PgError is not reachable through Unwrap")
	}
	if migrateErr.Version != 2 || len(migrateErr.Applied) != 1 || migrateErr.Applied[0].Version != 1 {
		t.Errorf("Error = version %d applied %+v, want failure at 2 after 1",
			migrateErr.Version, migrateErr.Applied)
	}

	if !tableExists(t, db, "widgets") {
		t.Error("migration 1 was not kept")
	}
	if tableExists(t, db, "sentinel_partial") {
		t.Error("the failed migration's CREATE TABLE was not rolled back")
	}
	if tableExists(t, db, "never_run") {
		t.Error("a migration after the failure ran")
	}
	if n := versionRows(t, db); n != 1 {
		t.Errorf("version rows = %d, want 1", n)
	}

	if migrationLockHeld(t, db) {
		t.Error("the migration lock is still held after a failed Up")
	}
}

func TestIntegrationUnparseableMigrationAppliesNothing(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	r := newRunner(t, db, fstest.MapFS{
		"00001_create_widgets.sql": twoMigrations["00001_create_widgets.sql"],
		// No terminating semicolon: goose rejects the file when it parses
		// the pending migrations, before running any of them.
		"00002_unterminated.sql": file("-- +goose Up\nCREATE TABLE sentinel_unterminated (id bigint)\n"),
	})

	_, err := r.Up(opContext(t))
	if want := "apply migrations: failed outside PostgreSQL (for example a migration file goose can't parse)"; err == nil || err.Error() != want {
		t.Fatalf("Up = %v, want %q", err, want)
	}
	if tableExists(t, db, "widgets") {
		t.Error("a migration ran although a later one can't be parsed")
	}
}

// TestIntegrationNoTransactionHeaderRunsOutsideTransaction applies the one
// accepted NO TRANSACTION form with a statement PostgreSQL refuses inside a
// transaction block (SQLSTATE 25001), proving goose honors the header.
func TestIntegrationNoTransactionHeaderRunsOutsideTransaction(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	r := newRunner(t, db, fstest.MapFS{
		"00001_create_widgets.sql": twoMigrations["00001_create_widgets.sql"],
		"00002_index_widgets.sql": file("-- +goose NO TRANSACTION\n-- +goose Up\n" +
			"CREATE INDEX CONCURRENTLY widgets_id_idx ON widgets (id);\n"),
	})
	if got := r.Sources(); !got[1].NoTransaction {
		t.Fatalf("Sources = %+v, want 00002 without a transaction", got)
	}

	results, err := r.Up(opContext(t))
	if err != nil || len(results) != 2 {
		t.Fatalf("Up = %+v, %v; want both applied", results, err)
	}
	if !tableExists(t, db, "widgets_id_idx") {
		t.Error("the concurrent index was not created")
	}
	if n := versionRows(t, db); n != 2 {
		t.Errorf("version rows = %d, want 2", n)
	}
}

func TestIntegrationConcurrentUpAppliesOnce(t *testing.T) {
	cfg := disposableDatabase(t)
	fsys := fstest.MapFS{
		// pg_sleep keeps the first runner inside the lock long enough for
		// the others to contend for it.
		"00001_slow.sql": file("-- +goose Up\nSELECT pg_sleep(1);\nCREATE TABLE slow (id bigint);\n"),
		"00002_more.sql": file("-- +goose Up\nCREATE TABLE more (id bigint);\n"),
	}

	const runners = 4
	var (
		wg      sync.WaitGroup
		mu      sync.Mutex
		applied []Result
		errs    []error
	)
	for range runners {
		db := openDB(t, cfg)
		r, err := New(db, fsys, Options{LockTimeout: 30 * time.Second, LockRetryInterval: shortRetryInterval})
		if err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			results, err := r.Up(opContext(t))
			mu.Lock()
			defer mu.Unlock()
			applied = append(applied, results...)
			if err != nil {
				errs = append(errs, err)
			}
		})
	}
	wg.Wait()

	if len(errs) > 0 {
		t.Fatalf("concurrent Up failed: %v", errors.Join(errs...))
	}
	if len(applied) != 2 {
		t.Errorf("applied %d migrations across %d runners, want each of 2 exactly once: %+v",
			len(applied), runners, applied)
	}
	if n := versionRows(t, openDB(t, cfg)); n != 2 {
		t.Errorf("version rows = %d, want 2", n)
	}
}

func TestIntegrationUpTimesOutWaitingForLock(t *testing.T) {
	cfg := disposableDatabase(t)
	ctx := opContext(t)

	// Another session holds the migration lock for the whole test.
	holder, err := openDB(t, cfg).Conn(ctx)
	if err != nil {
		t.Fatalf("connect lock holder: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	if _, err := holder.ExecContext(ctx, "SELECT pg_advisory_lock($1)", LockID); err != nil {
		t.Fatalf("take advisory lock: %v", err)
	}

	db := openDB(t, cfg)
	r, err := New(db, twoMigrations, Options{LockTimeout: 500 * time.Millisecond, LockRetryInterval: 100 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	results, err := r.Up(ctx)
	if !errors.Is(err, ErrLockNotAcquired) {
		t.Fatalf("Up = %+v, %v; want ErrLockNotAcquired", results, err)
	}
	if want := "apply migrations: migration lock not acquired"; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("Up waited %v; the lock timeout is 500ms", elapsed)
	}
	if tableExists(t, db, "widgets") {
		t.Error("a migration ran without the lock")
	}
}

// signalWriter closes ch the first time a write contains match.
type signalWriter struct {
	match string
	once  sync.Once
	ch    chan struct{}
}

func (w *signalWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.match) {
		w.once.Do(func() { close(w.ch) })
	}
	return len(p), nil
}

// TestIntegrationUnknownVersionCheckIsUnderLock reproduces, deterministically,
// an older binary's up racing a newer binary's up: the older run starts
// first and waits for the lock; the newer run applies a migration the older
// binary doesn't know; then the older run gets the lock. Because the check
// runs under the lock, it must see the new version and refuse, applying
// nothing and releasing the lock.
func TestIntegrationUnknownVersionCheckIsUnderLock(t *testing.T) {
	cfg := disposableDatabase(t)
	ctx := opContext(t)

	// The newer binary's run, paused while holding the lock: its session
	// takes the lock first, exactly as Up does.
	newer := newRunner(t, openDB(t, cfg), twoMigrations)
	holder, err := newer.db.Conn(ctx)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = holder.Close() })
	if err := newer.locker.SessionLock(ctx, holder); err != nil {
		t.Fatalf("take lock: %v", err)
	}

	// The older binary's run starts and blocks on the lock.
	waiting := &signalWriter{match: "waiting for migration lock", ch: make(chan struct{})}
	olderDB := openDB(t, cfg)
	older, err := New(olderDB, fstest.MapFS{
		"00001_create_widgets.sql": twoMigrations["00001_create_widgets.sql"],
	}, Options{
		LockTimeout:       30 * time.Second,
		LockRetryInterval: shortRetryInterval,
		Logger:            slog.New(slog.NewTextHandler(waiting, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	type outcome struct {
		results []Result
		err     error
	}
	done := make(chan outcome, 1)
	go func() {
		results, err := older.Up(ctx)
		done <- outcome{results, err}
	}()

	select {
	case <-waiting.ch:
	case <-ctx.Done():
		t.Fatal("the older run never waited for the lock")
	}

	// While the older run waits, the newer run applies 00001 and 00002.
	results, err := newer.upLocked(ctx, holder)
	if err != nil || len(results) != 2 {
		t.Fatalf("newer upLocked = %+v, %v; want 2 applied", results, err)
	}
	if err := newer.locker.SessionUnlock(ctx, holder); err != nil {
		t.Fatalf("release lock: %v", err)
	}

	got := <-done
	var unknownErr *UnknownVersionsError
	if !errors.As(got.err, &unknownErr) || len(unknownErr.Versions) != 1 || unknownErr.Versions[0] != 2 {
		t.Fatalf("older Up = %+v, %v; want UnknownVersionsError for 00002", got.results, got.err)
	}
	if len(got.results) != 0 {
		t.Errorf("older Up applied %+v", got.results)
	}
	if n := versionRows(t, olderDB); n != 2 {
		t.Errorf("version rows = %d, want 2", n)
	}

	if migrationLockHeld(t, olderDB) {
		t.Error("the migration lock is still held after the refused Up")
	}
}

// TestIntegrationAmbiguousLockFailureLeavesNoLock simulates the worst case
// of a failed lock query: PostgreSQL granted the lock, but the client got an
// error (as on a cancellation racing the reply). Up must discard that
// session so the lock doesn't survive in the pool, and a later run must get
// the lock at once.
func TestIntegrationAmbiguousLockFailureLeavesNoLock(t *testing.T) {
	cfg := disposableDatabase(t)
	ctx := opContext(t)
	db := openDB(t, cfg)

	r := newRunner(t, db, twoMigrations)
	r.locker.tryLock = func(_ context.Context, conn *sql.Conn, id int64) (bool, error) {
		if _, err := tryAdvisoryLock(context.Background(), conn, id); err != nil {
			t.Errorf("take the lock for the simulation: %v", err)
		}
		return false, context.Canceled
	}

	_, err := r.Up(ctx)
	var queryErr *lockQueryError
	if !errors.As(err, &queryErr) || !errors.Is(err, context.Canceled) {
		t.Fatalf("Up = %v, want the ambiguous lock error", err)
	}

	// Ending the session is asynchronous on the server; wait for it.
	observer := openDB(t, cfg)
	deadline := time.Now().Add(10 * time.Second)
	for {
		if !migrationLockHeld(t, observer) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the migration lock is still held: the session went back to the pool")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// The same handle (whose pool would hold the session) migrates normally.
	results, err := newRunner(t, db, twoMigrations).Up(ctx)
	if err != nil || len(results) != 2 {
		t.Fatalf("Up after the failure = %+v, %v; want both applied", results, err)
	}
}

// TestIntegrationFailedUnlockReportsAppliedMigrations: when every migration
// commits but the lock release fails, Up must still report what it applied
// (in the results and in Error.Applied) and discard the session, so no lock
// survives in the pool.
func TestIntegrationFailedUnlockReportsAppliedMigrations(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	ctx := opContext(t)

	r := newRunner(t, db, twoMigrations)
	r.locker.unlock = func(context.Context, *sql.Conn, int64) (bool, error) {
		return false, nil // the lock stays held: as if the release failed
	}

	results, err := r.Up(ctx)
	var migrateErr *Error
	if !errors.As(err, &migrateErr) || !errors.Is(err, errLockNotHeld) {
		t.Fatalf("Up = %+v, %v; want an *Error for the failed release", results, err)
	}
	if want := "apply migrations: migration lock was not held by this session"; err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
	if len(results) != 2 || len(migrateErr.Applied) != 2 {
		t.Errorf("results %+v, Error.Applied %+v; want both migrations reported", results, migrateErr.Applied)
	}
	if n := versionRows(t, db); n != 2 {
		t.Errorf("version rows = %d, want 2", n)
	}

	// The session holding the lock was discarded; the server ends it
	// asynchronously.
	deadline := time.Now().Add(10 * time.Second)
	for migrationLockHeld(t, db) {
		if time.Now().After(deadline) {
			t.Fatal("the migration lock is still held: the session went back to the pool")
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestIntegrationUpRefusesUnknownVersions(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	ctx := opContext(t)

	if _, err := newRunner(t, db, twoMigrations).Up(ctx); err != nil {
		t.Fatalf("Up: %v", err)
	}

	older := newRunner(t, db, fstest.MapFS{
		"00001_create_widgets.sql": twoMigrations["00001_create_widgets.sql"],
	})
	_, err := older.Up(ctx)
	var unknownErr *UnknownVersionsError
	if !errors.As(err, &unknownErr) || len(unknownErr.Versions) != 1 || unknownErr.Versions[0] != 2 {
		t.Fatalf("Up with an older binary = %v, want UnknownVersionsError for 00002", err)
	}

	statuses, err := older.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if len(statuses) != 2 || statuses[1].State != StateUnknown || statuses[1].Version != 2 {
		t.Errorf("Status = %+v, want version 2 unknown", statuses)
	}
}

func TestIntegrationNoMigrationsChangesNothing(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	r := newRunner(t, db, fstest.MapFS{"README.md": file("docs")})

	results, err := r.Up(opContext(t))
	if err != nil || len(results) != 0 {
		t.Fatalf("Up = %+v, %v; want nothing and no error", results, err)
	}
	if tableExists(t, db, VersionTable) {
		t.Error("Up with no migrations created the version table")
	}
	statuses, err := r.Status(opContext(t))
	if err != nil || len(statuses) != 0 {
		t.Errorf("Status = %+v, %v; want empty", statuses, err)
	}
}

// TestIntegrationEmbeddedMigrationsApply runs the real embedded migrations
// on an empty database, twice.
func TestIntegrationEmbeddedMigrationsApply(t *testing.T) {
	db := openDB(t, disposableDatabase(t))
	r, err := New(db, database.Migrations(), Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ctx := opContext(t)

	results, err := r.Up(ctx)
	if err != nil {
		t.Fatalf("Up: %v", err)
	}
	if len(results) != len(r.Sources()) {
		t.Errorf("applied %d of %d embedded migrations", len(results), len(r.Sources()))
	}
	if again, err := r.Up(ctx); err != nil || len(again) != 0 {
		t.Errorf("second Up = %+v, %v; want nothing", again, err)
	}
	statuses, err := r.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	for _, s := range statuses {
		if s.State != StateApplied {
			t.Errorf("status %+v, want applied", s)
		}
	}
}
