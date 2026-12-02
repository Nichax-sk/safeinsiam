package database

import (
	"embed"
	"io/fs"
)

// migrationFiles holds the SQL migrations compiled into the binary. The
// directory always contains README.md, so the embed pattern matches even
// before the first migration exists.
//
//go:embed migrations
var migrationFiles embed.FS

// Migrations returns the embedded migrations directory as the root of an
// fs.FS. See migrations/README.md and docs/architecture/database-migrations.md
// for the file rules.
func Migrations() fs.FS {
	sub, err := fs.Sub(migrationFiles, "migrations")
	if err != nil {
		// fs.Sub fails only for an invalid path, and "migrations" is valid.
		panic("database: embedded migrations: " + err.Error())
	}
	return sub
}
