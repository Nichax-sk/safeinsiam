package migrate

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"time"
)

// LockID is the PostgreSQL advisory lock key held while migrations run.
// It is goose's default (lock.DefaultLockID), so a goose CLI pointed at the
// same database waits for this command and vice versa.
const LockID int64 = 4097083626

// ErrLockNotAcquired means another session held the migration lock for the
// whole lock timeout. Nothing was applied; run the command again later.
var ErrLockNotAcquired = errors.New("migration lock not acquired")

// errLockNotHeld means pg_advisory_unlock reported that the session didn't
// hold the migration lock when Up released it.
var errLockNotHeld = errors.New("migration lock was not held by this session")

// unlockTimeout bounds the lock release. It runs on a context detached from
// the command's (so a cancelled run still releases the lock), so without
// this bound a stalled server or network could hang the command past its
// -timeout.
const unlockTimeout = 15 * time.Second

// advisoryLocker takes a session-level advisory lock, polled with
// pg_try_advisory_lock so waiting is bounded and cancellable. Runner.Up
// holds it on a dedicated session for the whole run; PostgreSQL releases it
// if that session ends.
type advisoryLocker struct {
	id       int64
	interval time.Duration
	timeout  time.Duration
	logger   *slog.Logger
	now      func() time.Time
	// tryLock runs one lock attempt; nil means pg_try_advisory_lock on conn.
	// Tests replace it to simulate failures.
	tryLock func(ctx context.Context, conn *sql.Conn, id int64) (bool, error)
	// unlock runs the release query; nil means pg_advisory_unlock on conn.
	// Tests replace it to simulate failures.
	unlock func(ctx context.Context, conn *sql.Conn, id int64) (bool, error)
}

// lockQueryError is a failed lock attempt query. Its outcome is unknown:
// PostgreSQL may have granted the lock before the client saw the error (for
// example on cancellation or a dropped connection), so the session must not
// be reused. Unwrap keeps the cause for errors.Is, errors.As and Classify.
type lockQueryError struct {
	err error
}

func (e *lockQueryError) Error() string { return "migration lock query failed" }
func (e *lockQueryError) Unwrap() error { return e.err }

func tryAdvisoryLock(ctx context.Context, conn *sql.Conn, id int64) (bool, error) {
	var locked bool
	err := conn.QueryRowContext(ctx, "SELECT pg_try_advisory_lock($1)", id).Scan(&locked)
	return locked, err
}

func advisoryUnlock(ctx context.Context, conn *sql.Conn, id int64) (bool, error) {
	var unlocked bool
	err := conn.QueryRowContext(ctx, "SELECT pg_advisory_unlock($1)", id).Scan(&unlocked)
	return unlocked, err
}

// SessionLock takes the lock on conn, retrying until the lock timeout. A
// *lockQueryError means the session may hold the lock anyway; the caller
// must discard it. ErrLockNotAcquired and a ctx error while waiting between
// attempts follow a clear "not granted" answer, so the session holds no lock.
func (l *advisoryLocker) SessionLock(ctx context.Context, conn *sql.Conn) error {
	try := l.tryLock
	if try == nil {
		try = tryAdvisoryLock
	}
	deadline := l.now().Add(l.timeout)
	for attempt := 1; ; attempt++ {
		locked, err := try(ctx, conn, l.id)
		if err != nil {
			return &lockQueryError{err: err}
		}
		if locked {
			if attempt > 1 {
				l.logger.Info("migration lock acquired", "attempts", attempt)
			}
			return nil
		}

		remaining := deadline.Sub(l.now())
		if remaining <= 0 {
			return ErrLockNotAcquired
		}
		if attempt == 1 {
			l.logger.Info("waiting for migration lock held by another session",
				"lock_timeout", l.timeout)
		}

		timer := time.NewTimer(min(l.interval, remaining))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

// SessionUnlock releases the lock on conn, waiting at most unlockTimeout. An
// error means the session may still hold the lock; the caller must discard
// it.
func (l *advisoryLocker) SessionUnlock(ctx context.Context, conn *sql.Conn) error {
	unlock := l.unlock
	if unlock == nil {
		unlock = advisoryUnlock
	}
	ctx, cancel := context.WithTimeout(ctx, unlockTimeout)
	defer cancel()

	unlocked, err := unlock(ctx, conn, l.id)
	if err != nil {
		return err
	}
	if !unlocked {
		return errLockNotHeld
	}
	return nil
}
