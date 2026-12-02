// Command migrate applies and reports SafeInSiam's database migrations,
// which are embedded in the binary. The API never migrates on startup.
//
// Usage, from backend/ (it reads ../.env like the API):
//
//	go run ./cmd/migrate [flags] up       apply pending migrations
//	go run ./cmd/migrate [flags] status   show migration status (read-only)
//
// Exit codes: 0 success, 1 failure, 2 usage error.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/Nichax-sk/safeinsiam/internal/config"
	"github.com/Nichax-sk/safeinsiam/internal/database"
	"github.com/Nichax-sk/safeinsiam/internal/logging"
	"github.com/Nichax-sk/safeinsiam/internal/migrate"
)

const (
	exitOK    = 0
	exitError = 1
	exitUsage = 2

	defaultTimeout     = 15 * time.Minute
	defaultLockTimeout = 5 * time.Minute
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}

// options are the parsed command line.
type options struct {
	command     string
	timeout     time.Duration
	lockTimeout time.Duration
}

// parseArgs parses the command line. It returns exitOK with ok=false for
// -h/-help and exitUsage for any other problem, having written the usage.
func parseArgs(args []string, stderr io.Writer) (opts options, ok bool, code int) {
	flags := flag.NewFlagSet("migrate", flag.ContinueOnError)
	flags.SetOutput(stderr)
	flags.DurationVar(&opts.timeout, "timeout", defaultTimeout,
		"maximum total run time of the command")
	flags.DurationVar(&opts.lockTimeout, "lock-timeout", defaultLockTimeout,
		"maximum wait for the migration lock held by another run (up only)")
	flags.Usage = func() {
		fmt.Fprint(stderr, `Usage: migrate [flags] <command>

Commands:
  up      apply all pending migrations, each in its own transaction
  status  show the status of every migration (read-only)

Run from backend/: configuration comes from the same environment variables
and ../.env file as the API (POSTGRES_*, DB_HOST, DB_SSLMODE, APP_ENV, ...).

Flags:
`)
		flags.PrintDefaults()
	}

	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return opts, false, exitOK
		}
		return opts, false, exitUsage
	}
	if flags.NArg() != 1 {
		fmt.Fprintln(stderr, "migrate: expected exactly one command")
		flags.Usage()
		return opts, false, exitUsage
	}
	opts.command = flags.Arg(0)
	if opts.command != "up" && opts.command != "status" {
		fmt.Fprintf(stderr, "migrate: unknown command %q\n", opts.command)
		flags.Usage()
		return opts, false, exitUsage
	}
	if opts.timeout <= 0 || opts.lockTimeout <= 0 {
		fmt.Fprintln(stderr, "migrate: -timeout and -lock-timeout must be positive")
		return opts, false, exitUsage
	}
	return opts, true, exitOK
}

func run(args []string, stdout, stderr io.Writer) int {
	opts, ok, code := parseArgs(args, stderr)
	if !ok {
		return code
	}

	cfg, err := config.Load()
	if err != nil {
		// Configuration errors never include POSTGRES_PASSWORD.
		fmt.Fprintf(stderr, "migrate: load configuration: %v\n", err)
		return exitError
	}

	// Logs go to stderr so stdout holds only the status table.
	logger := logging.New(stderr, cfg.Env, cfg.LogLevel)
	if cfg.EnvFile != "" {
		logger.Info("environment file loaded", "path", cfg.EnvFile)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	if err := execute(ctx, opts, cfg, logger, stdout); err != nil {
		// Every error here has a fixed-form text without SQL, driver
		// messages or connection details (see database.OpenMigrationDB and
		// migrate.Error).
		logger.Error("migration command failed", "command", opts.command, "error", err)
		return exitError
	}
	return exitOK
}

func execute(
	ctx context.Context,
	opts options,
	cfg *config.Config,
	logger *slog.Logger,
	stdout io.Writer,
) error {
	// Reject invalid migration files before connecting.
	if _, err := migrate.LoadSources(database.Migrations()); err != nil {
		return err
	}

	db, err := database.OpenMigrationDB(ctx, cfg.Database, logger)
	if err != nil {
		return err
	}
	defer db.Close()

	runner, err := migrate.New(db, database.Migrations(), migrate.Options{
		LockTimeout: opts.lockTimeout,
		Logger:      logger,
	})
	if err != nil {
		return err
	}

	switch opts.command {
	case "up":
		return up(ctx, runner, logger)
	default:
		return status(ctx, runner, stdout)
	}
}

// migrator is the part of *migrate.Runner the commands use.
type migrator interface {
	Up(ctx context.Context) ([]migrate.Result, error)
	Status(ctx context.Context) ([]migrate.MigrationStatus, error)
}

func up(ctx context.Context, m migrator, logger *slog.Logger) error {
	results, err := m.Up(ctx)

	var applied []migrate.Result
	var migrateErr *migrate.Error
	if errors.As(err, &migrateErr) {
		applied = migrateErr.Applied
	} else {
		applied = results
	}
	for _, result := range applied {
		logger.Info("migration applied",
			"version", result.Version,
			"file", result.File,
			"duration_ms", float64(result.Duration.Microseconds())/1000,
		)
	}
	if err != nil {
		if migrateErr != nil && migrateErr.File != "" {
			logger.Error("migration failed; its transaction was rolled back "+
				"unless it uses NO TRANSACTION",
				"version", migrateErr.Version,
				"file", migrateErr.File,
				"applied_before_failure", len(applied),
			)
		}
		return err
	}

	if len(results) == 0 {
		logger.Info("database is up to date", "applied", 0)
	} else {
		logger.Info("migrations complete", "applied", len(results))
	}
	return nil
}

func status(ctx context.Context, m migrator, stdout io.Writer) error {
	statuses, err := m.Status(ctx)
	if err != nil {
		return err
	}
	return writeStatus(stdout, statuses)
}

// writeStatus prints statuses as a table followed by a summary line.
func writeStatus(w io.Writer, statuses []migrate.MigrationStatus) error {
	if len(statuses) == 0 {
		_, err := fmt.Fprintln(w, "No migrations in this binary and none recorded in the database.")
		return err
	}

	counts := map[migrate.State]int{}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "VERSION\tSTATE\tAPPLIED AT (UTC)\tFILE")
	for _, s := range statuses {
		counts[s.State]++
		appliedAt := "-"
		if !s.AppliedAt.IsZero() {
			appliedAt = s.AppliedAt.UTC().Format(time.RFC3339)
		}
		file := s.File
		if file == "" {
			file = "(not in this binary)"
		}
		fmt.Fprintf(tw, "%05d\t%s\t%s\t%s\n", s.Version, s.State, appliedAt, file)
	}
	if err := tw.Flush(); err != nil {
		return err
	}

	_, err := fmt.Fprintf(w, "\napplied: %d, pending: %d, unknown: %d\n",
		counts[migrate.StateApplied], counts[migrate.StatePending], counts[migrate.StateUnknown])
	if err == nil && counts[migrate.StateUnknown] > 0 {
		_, err = fmt.Fprintln(w, "Unknown versions were applied by a newer binary; "+
			"up refuses to run until you use a binary that contains them.")
	}
	return err
}
