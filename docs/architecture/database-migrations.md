# Database migrations (M12)

Status: **implemented (M12).** This describes the running code in
`backend/cmd/migrate`, `backend/internal/migrate` and
`backend/internal/database`. M12 adds the migration mechanism only: there are
**no migrations yet** and no domain tables. The first schema migration belongs
to a later milestone, following [domain-model.md](domain-model.md) once its
open questions are decided.

## Decisions

| # | Decision | Why |
|---|---|---|
| 1 | [goose v3](https://github.com/pressly/goose) (`github.com/pressly/goose/v3`), driven through its `Provider` API with pgx's `database/sql` driver (`pgx/v5/stdlib`). | Plain SQL files, PostgreSQL advisory locking, per-migration transactions, embeddable; works with the existing pgx/v5. Only goose's core package is imported (no other database drivers end up in the binary). |
| 2 | SQL files in `backend/internal/database/migrations/`, embedded with `//go:embed` (`database.Migrations()`). | The binary carries exactly the migrations it was built with; no files to ship or mount. |
| 3 | A separate command, `backend/cmd/migrate`, with `up` and `status` only. | Migrating is an explicit, reviewable deployment step. |
| 4 | `cmd/api` never migrates on startup. | Several API instances starting at once must not race on schema changes, and a failed migration must not crash-loop the API. |
| 5 | Forward-only: no `down` command; `-- +goose Down` sections are rejected. | Rolling back schema in production loses data. Fix a mistake with a new migration. |
| 6 | One transaction per migration (goose's default). `-- +goose NO TRANSACTION` only where PostgreSQL requires it. | A failed migration leaves no partial changes. |
| 7 | A PostgreSQL session-level advisory lock around `up`, key `4097083626` (goose's default, so a goose CLI and this command exclude each other). | Concurrent runs (e.g. two deploy jobs) apply each migration exactly once. |
| 8 | A migration connection separate from the API pool (`database.OpenMigrationDB`). | Its own session settings (below) and `application_name`; it never shares or exhausts the API pool. |
| 9 | Sequential five-digit versions: `00001_create_providers.sql`. | Readable order; a clash between two branches becomes a merge conflict or a failing check instead of an out-of-order migration. |
| 10 | `status` is read-only. | goose's own `Status` creates its version table; ours checks for it and only reads. |
| 11 | `up` refuses to run if the database has applied versions the binary doesn't contain. | That database was migrated by a newer binary; an older one must not continue as if nothing happened. goose alone doesn't check this. |
| 12 | No Go migrations; `-- +goose ENVSUB` rejected. | Migrations are reviewable SQL only, and no environment value (or secret) can be substituted into SQL. |

## Running it

From `backend/`. It reads the same configuration as the API: the process
environment and, outside production, `../.env` (or `ENV_FILE`). See
`CLAUDE.md` section 4.

```bash
cd backend
go run ./cmd/migrate status   # read-only
go run ./cmd/migrate up       # apply pending migrations
```

Or build it once: `go build -o bin/migrate ./cmd/migrate` (`/backend/bin/` is
gitignored).

| Flag | Default | Meaning |
|---|---|---|
| `-timeout` | `15m` | Maximum total run time; the command is cancelled after it. |
| `-lock-timeout` | `5m` | Maximum wait for the migration lock held by another run (`up` only). |

Exit codes: `0` success, `1` failure, `2` usage error. Logs go to stderr (same
format rules as the API: text in development/test, JSON in staging/production);
the `status` table goes to stdout:

```text
VERSION  STATE    APPLIED AT (UTC)      FILE
00001    applied  2026-12-01T17:07:35Z  00001_create_providers.sql
00002    pending  -                     00002_create_products.sql

applied: 1, pending: 1, unknown: 0
```

States: `applied`, `pending`, and `unknown` (applied in the database, missing
from this binary; `up` refuses to run).

Deployment order: run `migrate up` with the **new** binary, then roll out the
API. Migrations must therefore stay compatible with the API version that is
still running (expand first, contract in a later release).

## Behavior details

`up`:

1. Validates the embedded files (rules below) before connecting.
2. Takes the advisory lock on one dedicated session (polling
   `pg_try_advisory_lock` every 2s, up to `-lock-timeout`) and holds it for
   every step below, so no other run can change the applied versions between
   the check and the apply. If a lock query itself fails (an error or
   cancellation, where PostgreSQL may have granted the lock without the
   client seeing it), that session is discarded instead of returned to the
   pool, so PostgreSQL releases any lock it holds. A clear "not granted"
   answer (lock timeout) keeps the session.
3. On that session, reads the applied versions and stops with an error if any
   is unknown to the binary.
4. With no migrations in the binary, stops here: nothing is created, not even
   goose's version table.
5. Otherwise hands over to goose (without goose's own locker; ours already
   covers it): creates `goose_db_version` in the session's current schema if
   needed, and applies each pending migration in version order, each in its
   own transaction together with its version row. It stops at the first
   failure: earlier migrations stay applied, the failed one is rolled back,
   later ones are not attempted.
6. Releases the lock, also after a failure or cancellation, waiting at most
   15s for the release. If the release fails, the session is discarded, and
   PostgreSQL releases the lock when the session ends. If the migrations
   were applied but the release failed, `up` still logs each applied
   migration and then fails with
   `apply migrations: migration lock was not held by this session` (or the
   release error's kind).

Migration session settings (`database.OpenMigrationDB`):

| Setting | Value | Why |
|---|---|---|
| `application_name` | `safeinsiam-migrate` | Distinguishable from the API (`safeinsiam-api`) in `pg_stat_activity`. |
| `lock_timeout` | `10s` | A DDL statement queued behind a long query would block all later queries on that table. Failing fast (SQLSTATE `55P03`) rolls the migration back; just run `up` again. |
| `statement_timeout` | `0` | `DB_STATEMENT_TIMEOUT` is for API requests. A migration is bounded by `-timeout` instead. Set explicitly so a role default can't interrupt it. |
| `TimeZone` | `UTC` | goose stores application times with `now()` in a `timestamp` column, so they are recorded in UTC. |
| Max open connections | `2` | One session holds the lock and runs the version checks; goose uses the other to apply migrations. |

The connection is opened with the same bounded retry as the API pool (5
attempts, backoff 0.5s→4s, only for errors `database.IsRetryable` accepts).

## Migration file rules

Checked by `migrate.LoadSources` on every run and by `go test ./...`
(`TestEmbeddedMigrationsAreValid`), so CI fails on a bad file:

- Only `NNNNN_description.sql` files (five digits, then lowercase letters,
  digits and single underscores) and `README.md`. No subdirectories, no `.go`
  files.
- Versions start at `00001` with no gaps or duplicates.
- The first annotation is `-- +goose Up`, exactly once, optionally preceded by
  a single `-- +goose NO TRANSACTION`. That header is the only accepted place
  for `NO TRANSACTION` (goose itself accepts it anywhere):

  ```sql
  -- +goose NO TRANSACTION
  -- +goose Up
  CREATE INDEX CONCURRENTLY products_provider_idx ON products (provider_id);
  ```
- Allowed annotations, each on its own line written exactly as shown
  (case-sensitive, starting at column 1, single spaces): `-- +goose Up`,
  `-- +goose NO TRANSACTION`, `-- +goose StatementBegin`,
  `-- +goose StatementEnd`. goose itself also accepts other casings and
  spacing; the project allows one spelling so files read and grep alike.
- `-- +goose Down` and `-- +goose ENVSUB` are rejected.

Review rules (not checked by code):

- `-- +goose NO TRANSACTION` only for statements PostgreSQL can't run in a
  transaction (e.g. `CREATE INDEX CONCURRENTLY`), one statement per file.
- Never edit or rename a migration after it is merged to `main`.
- Follow [domain-model.md](domain-model.md) conventions (`text` with `CHECK`
  for enumerations, etc.). No secrets, personal data or production data.
- Long or locking changes on large tables (backfills, rewrites) need their
  own review of locks and run time.

## Errors and logging

Errors follow the project's disclosure rules (`CLAUDE.md`, Database errors):
no SQL, PostgreSQL messages, schema or constraint names, hosts, users or
passwords in logs or error texts. A failure is reported by its operation, the
migration file, its kind and SQLSTATE, e.g.:

```text
level=ERROR msg="migration command failed" command=up error="apply migrations: 00002_create_products.sql: unknown (sqlstate 42P01)"
```

Other fixed texts: `apply migrations: migration lock not acquired`,
`apply migrations: migration lock was not held by this session`,
`connect to postgres: after 1 attempt: unavailable (sqlstate 28P01)`, the
unknown-versions message, and `apply migrations: failed outside PostgreSQL
(for example a migration file goose can't parse)`. goose parses every pending
file before running any, so a file it can't parse (e.g. a statement without
its `;`) applies nothing; goose's own message quotes the SQL and is not shown.
CI catches such files before merge: `TestIntegrationEmbeddedMigrationsApply`
applies the real migrations to a disposable database. To see the PostgreSQL message for a failing
migration, reproduce it against a local database (for example with `psql`);
the SQLSTATE tells you where to look (PostgreSQL 17 Appendix A).

## Tests

- **Unit** (`go test ./...`): file validation, status merging, error texts
  (no disclosure), the session settings, startup retry and disclosure of
  `OpenMigrationDB` against the fake server, CLI argument parsing, output and
  exit codes.
- **Integration** (`go test -tags=integration -run '^TestIntegration' ./...`,
  `internal/migrate/migrate_integration_test.go`): each test creates its own
  database named `safeinsiam_migrate_test_<random>` on the `TEST_DB_*` server
  and drops exactly that database afterwards, so the shared test database
  stays untouched and the existing integration tests stay read-only.
  `TEST_DB_USER` needs `CREATEDB` (the CI and Docker Compose users are
  superusers). They cover: session settings, read-only `status`, ordered and
  idempotent `up`, rollback of a failed migration (and release of the lock),
  an unparseable file applying nothing,
  four concurrent `up` runs applying each migration once, an older binary's
  `up` waiting for the lock while a newer one applies an unknown version
  (deterministic; it must refuse), a lock query that fails after the server
  granted the lock (no lock may remain), a failed lock release after
  successful migrations (still reported; no lock may remain), lock timeout,
  refusal of unknown versions, the no-migrations case, and the real embedded
  migrations.
- **CI** additionally builds `cmd/migrate` and runs `status`, `up`, `up`,
  `status` against the CI service database.

## Not in M12

- Any schema or domain table, seed data, or a no-op "initial" migration.
- A `create` command: copy the naming rule above by hand.
- Running migrations in deployment pipelines (no deployment exists yet), and a
  separate, least-privilege migration database role. Both are needed before
  production; see [OQ-28](../product/open-questions.md).
