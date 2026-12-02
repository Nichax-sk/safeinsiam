package migrate

import (
	"bufio"
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"io/fs"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// readmeFile is the only non-migration file allowed in the migrations
// directory.
const readmeFile = "README.md"

// fileNamePattern matches NNNNN_description.sql: a five-digit version, then
// lowercase words separated by single underscores.
var fileNamePattern = regexp.MustCompile(`^([0-9]{5})_([a-z0-9]+(?:_[a-z0-9]+)*)\.sql$`)

// Source is one validated migration file.
type Source struct {
	Version int64
	// File is the file name, e.g. "00001_create_providers.sql".
	File string
	// NoTransaction is true when the file opts out of the per-migration
	// transaction with "-- +goose NO TRANSACTION".
	NoTransaction bool
}

// LoadSources reads and validates the migration files at the root of fsys
// and returns them ordered by version. An empty directory (or one holding
// only README.md) is valid and returns no sources.
//
// The rules: only NNNNN_description.sql files and README.md; versions start
// at 1 with no gaps or duplicates; each file's annotations start with
// "-- +goose Up" exactly once, optionally preceded by one
// "-- +goose NO TRANSACTION" (and that is the only place it may appear);
// "-- +goose Down" (migrations are forward-only) and
// "-- +goose ENVSUB" (no environment values in SQL) are rejected. Every
// problem is reported at once. Error texts name files and rules only, never
// file content.
func LoadSources(fsys fs.FS) ([]Source, error) {
	entries, err := fs.ReadDir(fsys, ".")
	if err != nil {
		return nil, fmt.Errorf("read migrations directory: %w", err)
	}

	var (
		sources []Source
		errs    []error
	)
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() {
			errs = append(errs, fmt.Errorf("%s: subdirectories are not allowed", name))
			continue
		}
		if name == readmeFile {
			continue
		}

		match := fileNamePattern.FindStringSubmatch(name)
		if match == nil {
			errs = append(errs, fmt.Errorf(
				"%s: file name must match NNNNN_description.sql "+
					"(five digits, lowercase letters, digits and single underscores)",
				name,
			))
			continue
		}
		version, _ := strconv.ParseInt(match[1], 10, 64) // five digits always parse

		content, err := fs.ReadFile(fsys, name)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: read file: %w", name, err))
			continue
		}
		noTx, err := checkAnnotations(content)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}

		sources = append(sources, Source{Version: version, File: name, NoTransaction: noTx})
	}

	slices.SortFunc(sources, func(a, b Source) int {
		return cmp.Compare(a.Version, b.Version)
	})
	errs = append(errs, checkSequence(sources)...)

	if err := errors.Join(errs...); err != nil {
		return nil, fmt.Errorf("invalid migrations:\n%w", err)
	}
	return sources, nil
}

// checkSequence reports duplicate versions in sources (sorted by version),
// or, when there are none, the first gap in the sequence 1, 2, 3, ...
func checkSequence(sources []Source) []error {
	var errs []error
	for i := 1; i < len(sources); i++ {
		if sources[i].Version == sources[i-1].Version {
			errs = append(errs, fmt.Errorf(
				"%s: duplicate version %05d (also %s)",
				sources[i].File, sources[i].Version, sources[i-1].File,
			))
		}
	}
	if len(errs) > 0 {
		return errs
	}
	for i, source := range sources {
		if want := int64(i + 1); source.Version != want {
			return []error{fmt.Errorf(
				"%s: versions must be sequential from 00001 without gaps: expected %05d",
				source.File, want,
			)}
		}
	}
	return nil
}

// allowedAnnotations are the goose annotations migrations may use, in the
// only accepted spelling. goose matches annotations case-insensitively and
// tolerates extra spaces; the project accepts one exact form per annotation,
// so files read the same and grep alike.
var allowedAnnotations = []string{"Up", "NO TRANSACTION", "StatementBegin", "StatementEnd"}

// checkAnnotations enforces the project's goose annotation rules and reports
// whether the file opts out of its transaction. goose itself parses the
// statements when the migration runs; this check covers the rules goose
// doesn't enforce, plus annotation problems goose would reject anyway (an
// unsupported or indented annotation, a missing Up), so such a file fails
// before the database is touched.
func checkAnnotations(content []byte) (noTransaction bool, err error) {
	scanner := bufio.NewScanner(bytes.NewReader(content))
	scanner.Buffer(nil, 1<<20)

	seenUp := false
	for scanner.Scan() {
		line := scanner.Text()
		annotation, ok := parseAnnotation(line)
		if !ok {
			continue
		}

		// Forbidden annotations are rejected in any spelling.
		switch {
		case strings.EqualFold(annotation, "Down"):
			return false, errors.New(
				`"-- +goose Down" is not allowed: migrations are forward-only`,
			)
		case strings.HasPrefix(strings.ToUpper(annotation), "ENVSUB"):
			return false, errors.New(
				`"-- +goose ENVSUB" is not allowed: no environment values in SQL`,
			)
		}

		canonical, known := canonicalAnnotation(annotation)
		if !known {
			return false, fmt.Errorf(
				"unsupported goose annotation: only %s are allowed", annotationList(),
			)
		}
		if strings.TrimRight(line, " \t") != "-- +goose "+canonical {
			return false, fmt.Errorf(
				"annotation must be written exactly as %q "+
					"(case-sensitive, at the start of the line)",
				"-- +goose "+canonical,
			)
		}

		switch canonical {
		case "Up":
			if seenUp {
				return false, errors.New(`more than one "-- +goose Up" annotation`)
			}
			seenUp = true
		case "NO TRANSACTION":
			// One canonical form: the opt-out heads the file, before Up, so a
			// reviewer sees it first. goose accepts it anywhere.
			if seenUp {
				return false, errors.New(
					`"-- +goose NO TRANSACTION" must come before "-- +goose Up"`,
				)
			}
			if noTransaction {
				return false, errors.New(`more than one "-- +goose NO TRANSACTION" annotation`)
			}
			noTransaction = true
		default:
			if !seenUp {
				return false, errors.New(
					`the first annotation must be "-- +goose Up" ` +
						`(optionally preceded by "-- +goose NO TRANSACTION")`,
				)
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return false, fmt.Errorf("scan file: %w", err)
	}
	if !seenUp {
		return false, errors.New(`missing "-- +goose Up" annotation`)
	}
	return noTransaction, nil
}

// canonicalAnnotation returns the allowed annotation that annotation names,
// ignoring case and repeated inner spaces the way goose does.
func canonicalAnnotation(annotation string) (string, bool) {
	normalized := strings.Join(strings.Fields(annotation), " ")
	for _, allowed := range allowedAnnotations {
		if strings.EqualFold(normalized, allowed) {
			return allowed, true
		}
	}
	return "", false
}

func annotationList() string {
	quoted := make([]string, len(allowedAnnotations))
	for i, a := range allowedAnnotations {
		quoted[i] = fmt.Sprintf("%q", "-- +goose "+a)
	}
	return strings.Join(quoted, ", ")
}

// parseAnnotation returns the text after "+goose" on a goose annotation
// line ("-- +goose Up" gives "Up"), matching how goose recognizes them: a
// line that starts with "--" (after optional whitespace) and contains
// "+goose".
func parseAnnotation(line string) (string, bool) {
	trimmed := strings.TrimSpace(line)
	if !strings.HasPrefix(trimmed, "--") {
		return "", false
	}
	_, after, found := strings.Cut(trimmed, "+goose")
	if !found {
		return "", false
	}
	return strings.TrimSpace(after), true
}
