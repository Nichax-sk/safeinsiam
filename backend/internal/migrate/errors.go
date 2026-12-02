package migrate

import (
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Nichax-sk/safeinsiam/internal/database"
)

// Operations reported in errors.
const (
	opReadStatus = "read migration status"
	opApply      = "apply migrations"
)

// Error is a failed Status or Up. Its text is built only from the
// operation, the failed migration's file name, the error's kind and its
// SQLSTATE: never from the wrapped error's text, which can carry SQL,
// schema names, server messages or connection details. The wrapped error
// stays available to errors.Is, errors.As and database.Classify.
type Error struct {
	Op string
	// Version and File identify the migration that failed; zero and empty
	// when the failure wasn't inside one migration (e.g. connecting or
	// taking the lock).
	Version int64
	File    string
	// Applied lists the migrations Up applied before the failure.
	Applied []Result

	class database.Classification
	err   error
}

func newError(op string, err error) *Error {
	return &Error{Op: op, class: database.Classify(err), err: err}
}

// Error returns, for example,
// "apply migrations: 00002_create_providers.sql: unknown (sqlstate 42P07)"
// or "apply migrations: migration lock not acquired".
func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString(e.Op)
	b.WriteString(": ")
	if e.File != "" {
		b.WriteString(e.File)
		b.WriteString(": ")
	}
	// The lock's own errors have fixed texts.
	for _, fixed := range []error{ErrLockNotAcquired, errLockNotHeld} {
		if errors.Is(e.err, fixed) {
			b.WriteString(fixed.Error())
			return b.String()
		}
	}
	var pgErr *pgconn.PgError
	if e.class.Kind == database.KindUnknown && !errors.As(e.err, &pgErr) {
		// Not from PostgreSQL. goose reports invalid migration files (for
		// example a statement without its terminating semicolon) this way;
		// its text quotes the SQL, so it isn't shown.
		b.WriteString("failed outside PostgreSQL (for example a migration file goose can't parse)")
		return b.String()
	}
	b.WriteString(e.class.Kind.String())
	if e.class.SQLState != "" {
		b.WriteString(" (sqlstate ")
		b.WriteString(e.class.SQLState)
		b.WriteString(")")
	}
	return b.String()
}

func (e *Error) Unwrap() error {
	return e.err
}

// Classification returns the database classification of the cause.
func (e *Error) Classification() database.Classification {
	return e.class
}

// UnknownVersionsError means the database has applied migration versions
// that this binary doesn't contain, so it was migrated by a newer binary.
// Up refuses to run; deploy a binary that contains those migrations.
type UnknownVersionsError struct {
	Versions []int64
}

func (e *UnknownVersionsError) Error() string {
	versions := make([]string, len(e.Versions))
	for i, v := range e.Versions {
		versions[i] = fmt.Sprintf("%05d", v)
	}
	return "database has applied migration versions this binary doesn't contain: " +
		strings.Join(versions, ", ") + "; run a binary that includes them"
}
