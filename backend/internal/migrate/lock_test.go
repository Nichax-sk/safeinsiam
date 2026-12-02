package migrate

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"
)

func testLocker(try func(context.Context, *sql.Conn, int64) (bool, error)) *advisoryLocker {
	return &advisoryLocker{
		id:       LockID,
		interval: time.Millisecond,
		timeout:  20 * time.Millisecond,
		logger:   slog.New(slog.NewTextHandler(io.Discard, nil)),
		now:      time.Now,
		tryLock:  try,
	}
}

func TestSessionLockQueryErrorIsAmbiguous(t *testing.T) {
	cause := context.Canceled
	l := testLocker(func(context.Context, *sql.Conn, int64) (bool, error) { return false, cause })

	err := l.SessionLock(context.Background(), nil)
	var queryErr *lockQueryError
	if !errors.As(err, &queryErr) {
		t.Fatalf("err = %v, want *lockQueryError", err)
	}
	if !errors.Is(err, cause) {
		t.Error("the cause is not reachable through Unwrap")
	}
	if text := newError(opApply, err).Error(); text != "apply migrations: canceled" {
		t.Errorf("Error() = %q", text)
	}
}

func TestSessionLockClearRefusalIsNotAmbiguous(t *testing.T) {
	l := testLocker(func(context.Context, *sql.Conn, int64) (bool, error) { return false, nil })

	err := l.SessionLock(context.Background(), nil)
	var queryErr *lockQueryError
	if !errors.Is(err, ErrLockNotAcquired) || errors.As(err, &queryErr) {
		t.Errorf("err = %v, want ErrLockNotAcquired only", err)
	}
}

func TestSessionLockCancelWhileWaitingIsNotAmbiguous(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	l := testLocker(func(context.Context, *sql.Conn, int64) (bool, error) {
		cancel() // the answer was a clear "no"; cancellation hits the wait
		return false, nil
	})
	l.timeout = time.Minute
	l.interval = time.Minute

	err := l.SessionLock(ctx, nil)
	var queryErr *lockQueryError
	if !errors.Is(err, context.Canceled) || errors.As(err, &queryErr) {
		t.Errorf("err = %v, want context.Canceled only", err)
	}
}

func TestLockQueryErrorTextIsFixed(t *testing.T) {
	err := &lockQueryError{err: errors.New("sentinel driver text")}
	if strings.Contains(err.Error(), "sentinel") {
		t.Errorf("Error() discloses the cause: %q", err.Error())
	}
}

func TestSessionUnlockNotHeldHasFixedText(t *testing.T) {
	l := testLocker(nil)
	l.unlock = func(context.Context, *sql.Conn, int64) (bool, error) { return false, nil }

	err := l.SessionUnlock(context.Background(), nil)
	if !errors.Is(err, errLockNotHeld) {
		t.Fatalf("err = %v, want errLockNotHeld", err)
	}
	if want := "apply migrations: migration lock was not held by this session"; newError(opApply, err).Error() != want {
		t.Errorf("Error() = %q, want %q", newError(opApply, err).Error(), want)
	}
}

func TestSessionUnlockIsBounded(t *testing.T) {
	l := testLocker(nil)
	var deadline time.Time
	l.unlock = func(ctx context.Context, _ *sql.Conn, _ int64) (bool, error) {
		var ok bool
		deadline, ok = ctx.Deadline()
		if !ok {
			t.Error("unlock context has no deadline")
		}
		return true, nil
	}

	// Up passes a detached context, which has no deadline of its own.
	start := time.Now()
	if err := l.SessionUnlock(context.WithoutCancel(context.Background()), nil); err != nil {
		t.Fatalf("SessionUnlock: %v", err)
	}
	if d := deadline.Sub(start); d <= 0 || d > unlockTimeout+time.Second {
		t.Errorf("unlock deadline in %v, want about %v", d, unlockTimeout)
	}
}
