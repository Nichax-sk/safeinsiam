package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Nichax-sk/safeinsiam/internal/migrate"
)

func TestParseArgs(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantOK   bool
		wantCode int
		want     options
	}{
		{"up", []string{"up"}, true, exitOK,
			options{command: "up", timeout: defaultTimeout, lockTimeout: defaultLockTimeout}},
		{"status with flags", []string{"-timeout", "30s", "-lock-timeout", "5s", "status"}, true, exitOK,
			options{command: "status", timeout: 30 * time.Second, lockTimeout: 5 * time.Second}},
		{"help", []string{"-h"}, false, exitOK, options{}},
		{"no command", nil, false, exitUsage, options{}},
		{"two commands", []string{"up", "status"}, false, exitUsage, options{}},
		{"down is not a command", []string{"down"}, false, exitUsage, options{}},
		{"unknown flag", []string{"-force", "up"}, false, exitUsage, options{}},
		{"zero timeout", []string{"-timeout", "0s", "up"}, false, exitUsage, options{}},
		{"negative lock timeout", []string{"-lock-timeout", "-1s", "up"}, false, exitUsage, options{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stderr bytes.Buffer
			got, ok, code := parseArgs(tt.args, &stderr)
			if ok != tt.wantOK || code != tt.wantCode {
				t.Fatalf("parseArgs = ok %v code %d, want ok %v code %d (stderr %q)",
					ok, code, tt.wantOK, tt.wantCode, stderr.String())
			}
			if ok && got != tt.want {
				t.Errorf("options = %+v, want %+v", got, tt.want)
			}
			if !ok && !strings.Contains(stderr.String(), "Usage: migrate") &&
				!strings.Contains(stderr.String(), "must be positive") {
				t.Errorf("no usage printed: %q", stderr.String())
			}
		})
	}
}

func TestRunUsageErrorDoesNotLoadConfig(t *testing.T) {
	// A required variable is missing, so loading the configuration would
	// fail with exit code 1; a usage error must return 2 first.
	t.Setenv("ENV_FILE", t.TempDir()+"/missing.env")
	t.Setenv("POSTGRES_DB", "")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"down"}, &stdout, &stderr); code != exitUsage {
		t.Errorf("run(down) = %d, want %d", code, exitUsage)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout = %q, want empty", stdout.String())
	}
}

func TestRunConfigErrorExitsOne(t *testing.T) {
	envFile := t.TempDir() + "/empty.env"
	if err := os.WriteFile(envFile, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("APP_ENV", "test")
	t.Setenv("ENV_FILE", envFile)
	t.Setenv("POSTGRES_DB", "")
	t.Setenv("POSTGRES_USER", "")
	t.Setenv("POSTGRES_PASSWORD", "")
	var stdout, stderr bytes.Buffer
	if code := run([]string{"status"}, &stdout, &stderr); code != exitError {
		t.Errorf("run(status) = %d, want %d", code, exitError)
	}
	if !strings.Contains(stderr.String(), "POSTGRES_DB is required") {
		t.Errorf("stderr = %q, want the configuration error", stderr.String())
	}
}

func TestWriteStatus(t *testing.T) {
	at := time.Date(2026, 12, 1, 3, 4, 5, 0, time.FixedZone("ICT", 7*3600))
	var out bytes.Buffer
	err := writeStatus(&out, []migrate.MigrationStatus{
		{Version: 1, File: "00001_a.sql", State: migrate.StateApplied, AppliedAt: at},
		{Version: 2, File: "00002_b.sql", State: migrate.StatePending},
		{Version: 3, State: migrate.StateUnknown, AppliedAt: at},
	})
	if err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{
		"VERSION  STATE    APPLIED AT (UTC)      FILE",
		"00001    applied  2026-11-30T20:04:05Z  00001_a.sql",
		"00002    pending  -                     00002_b.sql",
		"00003    unknown  2026-11-30T20:04:05Z  (not in this binary)",
		"applied: 1, pending: 1, unknown: 1",
		"up refuses to run",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("output lacks %q:\n%s", want, got)
		}
	}
}

func TestWriteStatusEmpty(t *testing.T) {
	var out bytes.Buffer
	if err := writeStatus(&out, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "No migrations in this binary") {
		t.Errorf("output = %q", out.String())
	}
}

type fakeMigrator struct {
	results  []migrate.Result
	statuses []migrate.MigrationStatus
	err      error
}

func (f fakeMigrator) Up(context.Context) ([]migrate.Result, error) {
	return f.results, f.err
}

func (f fakeMigrator) Status(context.Context) ([]migrate.MigrationStatus, error) {
	return f.statuses, f.err
}

func textLogger(buf *bytes.Buffer) *slog.Logger {
	return slog.New(slog.NewTextHandler(buf, &slog.HandlerOptions{
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey {
				return slog.Attr{}
			}
			return a
		},
	}))
}

func TestUpLogsAppliedMigrations(t *testing.T) {
	var logs bytes.Buffer
	err := up(context.Background(), fakeMigrator{results: []migrate.Result{
		{Version: 1, File: "00001_a.sql", Duration: 1500 * time.Microsecond},
	}}, textLogger(&logs))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		`msg="migration applied" version=1 file=00001_a.sql duration_ms=1.5`,
		`msg="migrations complete" applied=1`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	}
}

func TestUpNothingToDo(t *testing.T) {
	var logs bytes.Buffer
	if err := up(context.Background(), fakeMigrator{}, textLogger(&logs)); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), `msg="database is up to date" applied=0`) {
		t.Errorf("logs = %s", logs.String())
	}
}

func TestUpReportsPartialFailure(t *testing.T) {
	migrateErr := &migrate.Error{
		Op: "apply migrations", Version: 2, File: "00002_b.sql",
		Applied: []migrate.Result{{Version: 1, File: "00001_a.sql"}},
	}
	var logs bytes.Buffer
	err := up(context.Background(), fakeMigrator{err: migrateErr}, textLogger(&logs))
	if !errors.Is(err, migrateErr) {
		t.Fatalf("err = %v, want the migrate.Error", err)
	}
	for _, want := range []string{
		`msg="migration applied" version=1 file=00001_a.sql`,
		`version=2 file=00002_b.sql applied_before_failure=1`,
	} {
		if !strings.Contains(logs.String(), want) {
			t.Errorf("logs lack %q:\n%s", want, logs.String())
		}
	}
	if strings.Contains(logs.String(), "migrations complete") {
		t.Error("logged completion after a failure")
	}
}

func TestStatusPropagatesError(t *testing.T) {
	want := errors.New("boom")
	var out bytes.Buffer
	if err := status(context.Background(), fakeMigrator{err: want}, &out); !errors.Is(err, want) {
		t.Errorf("err = %v, want %v", err, want)
	}
	if out.Len() != 0 {
		t.Errorf("printed %q on error", out.String())
	}
}
