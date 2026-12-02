# Database migrations

SQL migrations for SafeInSiam. They are embedded in the `cmd/migrate` binary
and applied with:

```bash
cd backend
go run ./cmd/migrate status   # read-only
go run ./cmd/migrate up       # apply pending migrations
```

The API (`cmd/api`) never runs migrations.

Rules (checked by `internal/migrate` before anything touches the database,
and by `go test ./...` for this directory):

- File names: `NNNNN_description.sql`, e.g. `00001_create_providers.sql`:
  a five-digit version, then lowercase letters, digits and single
  underscores. Versions start at `00001` and have no gaps or duplicates.
- Only `.sql` files and this README. No Go migrations, no subdirectories.
- Each file's first annotation is `-- +goose Up` (exactly once). The only
  exception is `-- +goose NO TRANSACTION`, which, when used, must be the
  single annotation directly before it; anywhere else it is rejected.
- Allowed annotations, each on its own line written exactly as shown
  (case-sensitive, starting at column 1, single spaces): `-- +goose Up`,
  `-- +goose NO TRANSACTION`, `-- +goose StatementBegin`,
  `-- +goose StatementEnd`. goose itself also accepts other casings and
  spacing; the project allows one spelling so files read and grep alike.
- `-- +goose Down` is rejected: migrations are forward-only. Fix a mistake
  with a new migration.
- `-- +goose ENVSUB ON` is rejected, so no environment value (and no secret)
  can be substituted into SQL.
- Each migration runs in its own transaction.

Review rules (not checked by code):

- Use `-- +goose NO TRANSACTION` only for statements PostgreSQL can't run in
  a transaction (e.g. `CREATE INDEX CONCURRENTLY`), and then put exactly one
  statement in the file: without a transaction, a failure halfway leaves
  the earlier statements applied.
- Never edit or rename a migration after it was merged to `main`.
- No secrets, personal data or production data in migrations.

See [`docs/architecture/database-migrations.md`](../../../../docs/architecture/database-migrations.md).
