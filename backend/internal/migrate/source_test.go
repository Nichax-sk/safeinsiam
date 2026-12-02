package migrate

import (
	"strings"
	"testing"
	"testing/fstest"

	"github.com/Nichax-sk/safeinsiam/internal/database"
)

const upOnly = "-- +goose Up\nCREATE TABLE t (id bigint);\n"

func file(content string) *fstest.MapFile {
	return &fstest.MapFile{Data: []byte(content)}
}

func TestLoadSourcesValid(t *testing.T) {
	fsys := fstest.MapFS{
		"README.md":              file("docs"),
		"00002_add_index.sql":    file("-- +goose NO TRANSACTION\n-- +goose Up\nCREATE INDEX CONCURRENTLY i ON t (id);\n"),
		"00001_create_table.sql": file(upOnly),
		"00003_function.sql": file("-- +goose Up\n-- +goose StatementBegin\n" +
			"CREATE FUNCTION f() RETURNS int AS $$ SELECT 1; $$ LANGUAGE sql;\n-- +goose StatementEnd\n"),
	}

	sources, err := LoadSources(fsys)
	if err != nil {
		t.Fatalf("LoadSources: %v", err)
	}
	want := []Source{
		{Version: 1, File: "00001_create_table.sql"},
		{Version: 2, File: "00002_add_index.sql", NoTransaction: true},
		{Version: 3, File: "00003_function.sql"},
	}
	if len(sources) != len(want) {
		t.Fatalf("got %d sources, want %d: %+v", len(sources), len(want), sources)
	}
	for i := range want {
		if sources[i] != want[i] {
			t.Errorf("sources[%d] = %+v, want %+v", i, sources[i], want[i])
		}
	}
}

// TestLoadSourcesNoTransactionHeader pins the one accepted form of the
// transaction opt-out: the first annotation, directly before Up, also with
// comments, blank lines and trailing spaces around it.
func TestLoadSourcesNoTransactionHeader(t *testing.T) {
	for name, content := range map[string]string{
		"canonical":          "-- +goose NO TRANSACTION\n-- +goose Up\nCREATE INDEX CONCURRENTLY i ON t (id);\n",
		"comment and blanks": "-- Build the index without locking writes.\n\n-- +goose NO TRANSACTION\n\n-- +goose Up\nCREATE INDEX CONCURRENTLY i ON t (id);\n",
		"trailing spaces":    "-- +goose NO TRANSACTION  \n-- +goose Up\t\nCREATE INDEX CONCURRENTLY i ON t (id);\n",
	} {
		t.Run(name, func(t *testing.T) {
			sources, err := LoadSources(fstest.MapFS{"00001_example.sql": file(content)})
			if err != nil {
				t.Fatalf("LoadSources: %v", err)
			}
			if len(sources) != 1 || !sources[0].NoTransaction {
				t.Errorf("sources = %+v, want one with NoTransaction", sources)
			}
		})
	}
}

func TestLoadSourcesEmpty(t *testing.T) {
	for name, fsys := range map[string]fstest.MapFS{
		"empty":       {},
		"readme only": {"README.md": file("docs")},
	} {
		t.Run(name, func(t *testing.T) {
			sources, err := LoadSources(fsys)
			if err != nil || len(sources) != 0 {
				t.Fatalf("LoadSources = %v, %v; want no sources and no error", sources, err)
			}
		})
	}
}

func TestLoadSourcesRejects(t *testing.T) {
	tests := map[string]struct {
		fsys fstest.MapFS
		want string
	}{
		"go migration": {
			fstest.MapFS{"00001_x.go": file("package migrations")},
			"must match NNNNN_description.sql",
		},
		"short version": {
			fstest.MapFS{"1_create.sql": file(upOnly)},
			"must match NNNNN_description.sql",
		},
		"timestamp version": {
			fstest.MapFS{"20261201120000_create.sql": file(upOnly)},
			"must match NNNNN_description.sql",
		},
		"uppercase name": {
			fstest.MapFS{"00001_Create.sql": file(upOnly)},
			"must match NNNNN_description.sql",
		},
		"uppercase extension": {
			fstest.MapFS{"00001_create.SQL": file(upOnly)},
			"must match NNNNN_description.sql",
		},
		"double underscore": {
			fstest.MapFS{"00001_create__t.sql": file(upOnly)},
			"must match NNNNN_description.sql",
		},
		"no description": {
			fstest.MapFS{"00001.sql": file(upOnly)},
			"must match NNNNN_description.sql",
		},
		"stray file": {
			fstest.MapFS{"notes.txt": file("x")},
			"must match NNNNN_description.sql",
		},
		"subdirectory": {
			fstest.MapFS{"old/00001_a.sql": file(upOnly)},
			"subdirectories are not allowed",
		},
		"not starting at 1": {
			fstest.MapFS{"00002_a.sql": file(upOnly)},
			"expected 00001",
		},
		"gap": {
			fstest.MapFS{"00001_a.sql": file(upOnly), "00003_c.sql": file(upOnly)},
			"00003_c.sql: versions must be sequential from 00001 without gaps: expected 00002",
		},
		"duplicate": {
			fstest.MapFS{"00001_a.sql": file(upOnly), "00001_b.sql": file(upOnly)},
			"duplicate version 00001",
		},
		"missing up": {
			fstest.MapFS{"00001_a.sql": file("CREATE TABLE t (id bigint);\n")},
			`missing "-- +goose Up"`,
		},
		"down section": {
			fstest.MapFS{"00001_a.sql": file(upOnly + "-- +goose Down\nDROP TABLE t;\n")},
			"forward-only",
		},
		"down section lowercase": {
			fstest.MapFS{"00001_a.sql": file(upOnly + "--   +goose down\nDROP TABLE t;\n")},
			"forward-only",
		},
		"envsub": {
			fstest.MapFS{"00001_a.sql": file("-- +goose Up\n-- +goose ENVSUB ON\nSELECT '${HOME}';\n")},
			"ENVSUB",
		},
		"two ups": {
			fstest.MapFS{"00001_a.sql": file(upOnly + "-- +goose Up\nSELECT 1;\n")},
			"more than one",
		},
		"statement before up": {
			fstest.MapFS{"00001_a.sql": file("-- +goose StatementBegin\n-- +goose Up\n")},
			`first annotation must be "-- +goose Up"`,
		},
		"no transaction after up": {
			fstest.MapFS{"00001_a.sql": file("-- +goose Up\n-- +goose NO TRANSACTION\nCREATE INDEX CONCURRENTLY i ON t (id);\n")},
			`"-- +goose NO TRANSACTION" must come before "-- +goose Up"`,
		},
		"no transaction twice": {
			fstest.MapFS{"00001_a.sql": file("-- +goose NO TRANSACTION\n-- +goose NO TRANSACTION\n-- +goose Up\nSELECT 1;\n")},
			`more than one "-- +goose NO TRANSACTION"`,
		},
		"lowercase up": {
			fstest.MapFS{"00001_a.sql": file("-- +goose up\nSELECT 1;\n")},
			`must be written exactly as "-- +goose Up"`,
		},
		"lowercase no transaction": {
			fstest.MapFS{"00001_a.sql": file("-- +goose no transaction\n-- +goose Up\nSELECT 1;\n")},
			`must be written exactly as "-- +goose NO TRANSACTION"`,
		},
		"mixed case statement begin": {
			fstest.MapFS{"00001_a.sql": file("-- +goose Up\n-- +goose statementbegin\nSELECT 1;\n-- +goose StatementEnd\n")},
			`must be written exactly as "-- +goose StatementBegin"`,
		},
		"indented annotation": {
			fstest.MapFS{"00001_a.sql": file("  -- +goose Up\nSELECT 1;\n")},
			`must be written exactly as "-- +goose Up"`,
		},
		"extra inner spaces": {
			fstest.MapFS{"00001_a.sql": file("-- +goose  NO  TRANSACTION\n-- +goose Up\nSELECT 1;\n")},
			`must be written exactly as "-- +goose NO TRANSACTION"`,
		},
		"no space after dashes": {
			fstest.MapFS{"00001_a.sql": file("--+goose Up\nSELECT 1;\n")},
			`must be written exactly as "-- +goose Up"`,
		},
		"unsupported annotation": {
			fstest.MapFS{"00001_a.sql": file("-- +goose Up\n-- +goose Sideways\nSELECT 1;\n")},
			"unsupported goose annotation",
		},
		"no transaction without up": {
			fstest.MapFS{"00001_a.sql": file("-- +goose NO TRANSACTION\nSELECT 1;\n")},
			`missing "-- +goose Up"`,
		},
	}
	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			sources, err := LoadSources(tt.fsys)
			if err == nil {
				t.Fatalf("LoadSources accepted it: %+v", sources)
			}
			if !strings.Contains(err.Error(), tt.want) {
				t.Errorf("error %q does not contain %q", err, tt.want)
			}
		})
	}
}

func TestLoadSourcesReportsEveryProblem(t *testing.T) {
	_, err := LoadSources(fstest.MapFS{
		"bad.sql":     file(upOnly),
		"00001_a.sql": file("SELECT 1;\n"),
	})
	if err == nil {
		t.Fatal("LoadSources accepted invalid files")
	}
	for _, want := range []string{"bad.sql:", "00001_a.sql:"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q does not mention %q", err, want)
		}
	}
}

func TestLoadSourcesNeverQuotesContent(t *testing.T) {
	_, err := LoadSources(fstest.MapFS{
		"00001_a.sql": file("-- +goose Up\nSELECT 'sentinel_secret';\n-- +goose Down\n"),
	})
	if err == nil {
		t.Fatal("LoadSources accepted a Down section")
	}
	if strings.Contains(err.Error(), "sentinel") {
		t.Errorf("error quotes file content: %q", err)
	}
}

// TestEmbeddedMigrationsAreValid checks the real migrations directory, so
// a badly named or annotated migration fails `go test ./...` and CI.
func TestEmbeddedMigrationsAreValid(t *testing.T) {
	if _, err := LoadSources(database.Migrations()); err != nil {
		t.Fatalf("embedded migrations are invalid: %v", err)
	}
}
