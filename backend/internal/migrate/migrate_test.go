package migrate

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/fstest"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/stdlib"
)

// unusedDB returns a handle that New accepts. It never connects: New
// doesn't touch the database.
func unusedDB(t *testing.T) *sql.DB {
	t.Helper()
	connConfig, err := pgx.ParseConfig("postgres://unused@127.0.0.1:1/unused?sslmode=disable")
	if err != nil {
		t.Fatal(err)
	}
	db := stdlib.OpenDB(*connConfig)
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func TestNewValidatesBeforeTouchingDatabase(t *testing.T) {
	db := unusedDB(t)

	if _, err := New(nil, fstest.MapFS{}, Options{}); err == nil {
		t.Error("New accepted a nil db")
	}
	if _, err := New(db, fstest.MapFS{}, Options{LockTimeout: -time.Second}); err == nil {
		t.Error("New accepted a negative lock timeout")
	}
	if _, err := New(db, fstest.MapFS{"bad.sql": file(upOnly)}, Options{}); err == nil {
		t.Error("New accepted invalid migration files")
	}

	r, err := New(db, fstest.MapFS{"00001_a.sql": file(upOnly)}, Options{})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if r.locker.timeout != defaultLockTimeout || r.locker.interval != defaultLockRetryInterval {
		t.Errorf("lock defaults = %v/%v, want %v/%v",
			r.locker.timeout, r.locker.interval, defaultLockTimeout, defaultLockRetryInterval)
	}
	if r.locker.id != LockID {
		t.Errorf("lock id = %d, want %d", r.locker.id, LockID)
	}
	if got := r.Sources(); len(got) != 1 || got[0].File != "00001_a.sql" {
		t.Errorf("Sources() = %+v", got)
	}
}

func TestLockIDMatchesGooseDefault(t *testing.T) {
	// goose's lock.DefaultLockID; sharing it makes a goose CLI and this
	// command exclude each other.
	if LockID != 4097083626 {
		t.Errorf("LockID = %d", LockID)
	}
}

func TestMergeStatus(t *testing.T) {
	t1 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	t2 := t1.Add(time.Minute)
	sources := []Source{
		{Version: 1, File: "00001_a.sql"},
		{Version: 2, File: "00002_b.sql"},
	}

	got := mergeStatus(sources, map[int64]time.Time{1: t1, 5: t2, 3: t2})
	want := []MigrationStatus{
		{Version: 1, File: "00001_a.sql", State: StateApplied, AppliedAt: t1},
		{Version: 2, File: "00002_b.sql", State: StatePending},
		{Version: 3, State: StateUnknown, AppliedAt: t2},
		{Version: 5, State: StateUnknown, AppliedAt: t2},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("mergeStatus =\n%+v\nwant\n%+v", got, want)
	}

	if unknown := unknownVersions(sources, map[int64]time.Time{1: t1, 5: t2, 3: t2}); fmt.Sprint(unknown) != "[3 5]" {
		t.Errorf("unknownVersions = %v, want [3 5]", unknown)
	}
	if unknown := unknownVersions(sources, map[int64]time.Time{1: t1}); len(unknown) != 0 {
		t.Errorf("unknownVersions = %v, want none", unknown)
	}
	if got := mergeStatus(nil, nil); len(got) != 0 {
		t.Errorf("mergeStatus(nil, nil) = %v", got)
	}
}

func TestErrorTextIsFixedForm(t *testing.T) {
	pgErr := &pgconn.PgError{
		Severity:       "ERROR",
		Code:           "42P07",
		Message:        `relation "sentinel_table" already exists`,
		Detail:         "sentinel_detail",
		InternalQuery:  "CREATE TABLE sentinel_table",
		SchemaName:     "sentinel_schema",
		ConstraintName: "sentinel_constraint",
	}
	wrapped := fmt.Errorf("failed to run SQL migration: CREATE TABLE sentinel_table (): %w", pgErr)

	e := newError(opApply, wrapped)
	e.Version, e.File = 2, "00002_b.sql"

	if want := "apply migrations: 00002_b.sql: unknown (sqlstate 42P07)"; e.Error() != want {
		t.Errorf("Error() = %q, want %q", e.Error(), want)
	}
	for _, text := range []string{e.Error(), fmt.Sprintf("%v", e), fmt.Sprintf("%+v", e)} {
		if strings.Contains(text, "sentinel") || strings.Contains(text, "CREATE") {
			t.Errorf("error text discloses SQL or driver text: %q", text)
		}
	}
	var got *pgconn.PgError
	if !errors.As(e, &got) || got.Code != "42P07" {
		t.Error("PgError is not reachable through Unwrap")
	}
	if e.Classification().SQLState != "42P07" {
		t.Errorf("Classification = %+v", e.Classification())
	}
}

func TestErrorTextForLockAndContext(t *testing.T) {
	lockErr := newError(opApply, fmt.Errorf("failed to initialize: %w", ErrLockNotAcquired))
	if want := "apply migrations: migration lock not acquired"; lockErr.Error() != want {
		t.Errorf("Error() = %q, want %q", lockErr.Error(), want)
	}
	if !errors.Is(lockErr, ErrLockNotAcquired) {
		t.Error("errors.Is(ErrLockNotAcquired) = false")
	}

	parseErr := newError(opApply, errors.New("failed to parse migration: SELECT sentinel"))
	if want := "apply migrations: failed outside PostgreSQL (for example a migration file goose can't parse)"; parseErr.Error() != want {
		t.Errorf("Error() = %q, want %q", parseErr.Error(), want)
	}

	ctxErr := newError(opReadStatus, context.DeadlineExceeded)
	if want := "read migration status: timeout"; ctxErr.Error() != want {
		t.Errorf("Error() = %q, want %q", ctxErr.Error(), want)
	}
}

func TestUnknownVersionsErrorText(t *testing.T) {
	err := &UnknownVersionsError{Versions: []int64{3, 12}}
	want := "database has applied migration versions this binary doesn't contain: " +
		"00003, 00012; run a binary that includes them"
	if err.Error() != want {
		t.Errorf("Error() = %q, want %q", err.Error(), want)
	}
}
