package database

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestBuildMigrationConnConfig(t *testing.T) {
	cfg := testDatabaseConfig()
	cfg.StatementTimeout = 30 * time.Second // the API's timeout must not apply

	connConfig, err := buildMigrationConnConfig(cfg)
	if err != nil {
		t.Fatalf("buildMigrationConnConfig: %v", err)
	}

	if connConfig.Host != cfg.Host || int(connConfig.Port) != cfg.Port ||
		connConfig.Database != cfg.Name || connConfig.User != cfg.User {
		t.Errorf("connection target = %s:%d/%s as %s, want the configured one",
			connConfig.Host, connConfig.Port, connConfig.Database, connConfig.User)
	}
	if connConfig.Password != cfg.Password {
		t.Error("password did not round-trip through the URL")
	}

	for param, want := range map[string]string{
		"application_name":  "safeinsiam-migrate",
		"lock_timeout":      "10000",
		"statement_timeout": "0",
		"timezone":          "UTC",
	} {
		if got := connConfig.RuntimeParams[param]; got != want {
			t.Errorf("RuntimeParams[%q] = %q, want %q", param, got, want)
		}
	}
}

func TestMigrationApplicationNameDiffersFromAPI(t *testing.T) {
	if migrationApplicationName == applicationName {
		t.Errorf("migration sessions must be distinguishable from API sessions in pg_stat_activity")
	}
}

func TestOpenMigrationDBStopsOnNonRetryableStartupError(t *testing.T) {
	server := newFakePostgres(t, startupFatal(sentinelFatal("28P01")))
	var logs bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := OpenMigrationDB(ctx, sentinelConfig(server.port), startupLogger(&logs))
	if db != nil {
		_ = db.Close()
		t.Fatal("OpenMigrationDB returned a handle")
	}
	if want := "connect to postgres: after 1 attempt: unavailable (sqlstate 28P01)"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if got := len(retryLogs(t, &logs)); got != 0 {
		t.Errorf("logged %d retries, want 0 for a non-retryable error", got)
	}
	var pgErr *pgconn.PgError
	if !errors.As(err, &pgErr) || pgErr.Code != "28P01" {
		t.Error("the driver's PgError is not reachable through Unwrap")
	}

	assertNoDisclosure(t, err, &logs)
}

func TestOpenMigrationDBRetriesRetryableStartupError(t *testing.T) {
	server := newFakePostgres(t, startupFatal(sentinelFatal("57P03")))
	var logs bytes.Buffer
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	db, err := OpenMigrationDB(ctx, sentinelConfig(server.port), startupLogger(&logs))
	if db != nil {
		_ = db.Close()
		t.Fatal("OpenMigrationDB returned a handle")
	}
	if want := "connect to postgres: after 5 attempts: unavailable (sqlstate 57P03)"; err == nil || err.Error() != want {
		t.Fatalf("err = %v, want %q", err, want)
	}
	if got := len(retryLogs(t, &logs)); got != connectAttempts-1 {
		t.Errorf("logged %d retries, want %d", got, connectAttempts-1)
	}

	assertNoDisclosure(t, err, &logs)
}

func TestOpenMigrationDBParseErrorIsSafe(t *testing.T) {
	cfg := sentinelConfig(5432)
	cfg.SSLMode = "sentinel_invalid_mode"
	var logs bytes.Buffer

	db, err := OpenMigrationDB(context.Background(), cfg, startupLogger(&logs))
	if db != nil {
		_ = db.Close()
		t.Fatal("OpenMigrationDB returned a handle")
	}
	if err == nil {
		t.Fatal("OpenMigrationDB succeeded with an invalid sslmode")
	}
	assertNoDisclosure(t, err, &logs)
}

func TestMigrationsEmbedsReadme(t *testing.T) {
	fsys := Migrations()
	if _, err := fs.Stat(fsys, "README.md"); err != nil {
		t.Fatalf("embedded migrations lack README.md: %v", err)
	}
}
