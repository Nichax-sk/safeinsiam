// Package pagination implements the list conventions of
// docs/api/v1-contract.md section 1.2: the {"items": [...], "next_cursor": ...}
// envelope, the limit query parameter (default 20, 1-100) and opaque,
// versioned cursors keyed by slug.
package pagination

import (
	"encoding/base64"
	"encoding/json"
	"regexp"
	"strconv"

	"github.com/Nichax-sk/safeinsiam/internal/httpapi"
)

const (
	// DefaultLimit is used when the limit parameter is absent.
	DefaultLimit = 20
	// MaxLimit is the largest accepted limit.
	MaxLimit = 100

	// maxCursorLen bounds the encoded cursor accepted from clients. A cursor
	// for the longest slug (128 bytes) is well under it.
	maxCursorLen  = 512
	cursorVersion = 1
)

// Detail codes used with 422 validation_failed (v1-contract.md section 1.2).
const (
	CodeInvalidValue = "invalid_value"
	CodeOutOfRange   = "out_of_range"
)

// slugPattern is the slug format enforced by the database CHECK constraints.
var slugPattern = regexp.MustCompile(`^[a-z0-9]+(-[a-z0-9]+)*$`)

// MaxSlugLen is the longest slug the database accepts.
const MaxSlugLen = 128

// ValidSlug reports whether s has the slug format the database enforces.
func ValidSlug(s string) bool {
	return len(s) <= MaxSlugLen && slugPattern.MatchString(s)
}

// Page is the list envelope. Items is never nil, so an empty page encodes
// as "items":[]; NextCursor is null on the last page.
type Page[T any] struct {
	Items      []T     `json:"items"`
	NextCursor *string `json:"next_cursor"`
}

// NewPage returns a page holding items, replacing a nil slice with an empty
// one.
func NewPage[T any](items []T, nextCursor *string) Page[T] {
	if items == nil {
		items = []T{}
	}
	return Page[T]{Items: items, NextCursor: nextCursor}
}

// ParseLimit parses the limit query parameter. present reports whether the
// parameter was sent. The error is a 422 validation_failed *httpapi.Error.
func ParseLimit(raw string, present bool) (int, error) {
	if !present {
		return DefaultLimit, nil
	}
	if !isDigits(raw) {
		return 0, invalid("limit", CodeInvalidValue)
	}
	n, err := strconv.Atoi(raw)
	if err != nil || n < 1 || n > MaxLimit {
		// Atoi fails only on overflow here, which is out of range too.
		return 0, invalid("limit", CodeOutOfRange)
	}
	return n, nil
}

type cursorPayload struct {
	V    int    `json:"v"`
	Slug string `json:"slug"`
}

// EncodeSlugCursor returns the opaque cursor for the page after slug.
func EncodeSlugCursor(slug string) string {
	// Marshalling a struct of an int and a string cannot fail.
	data, _ := json.Marshal(cursorPayload{V: cursorVersion, Slug: slug})
	return base64.RawURLEncoding.EncodeToString(data)
}

// DecodeSlugCursor returns the slug held by a cursor from EncodeSlugCursor.
// Anything else, including a cursor of another version, is a 422
// validation_failed *httpapi.Error with detail cursor / invalid_value.
func DecodeSlugCursor(cursor string) (string, error) {
	if cursor == "" || len(cursor) > maxCursorLen {
		return "", invalid("cursor", CodeInvalidValue)
	}
	data, err := base64.RawURLEncoding.DecodeString(cursor)
	if err != nil {
		return "", invalid("cursor", CodeInvalidValue)
	}
	var p cursorPayload
	if err := json.Unmarshal(data, &p); err != nil {
		return "", invalid("cursor", CodeInvalidValue)
	}
	// Only the exact bytes EncodeSlugCursor produces are accepted, which
	// rules out unknown members, other casings, duplicates and padding.
	if p.V != cursorVersion || !ValidSlug(p.Slug) || EncodeSlugCursor(p.Slug) != cursor {
		return "", invalid("cursor", CodeInvalidValue)
	}
	return p.Slug, nil
}

func invalid(field, code string) error {
	return httpapi.NewError(httpapi.CodeValidationFailed, "", httpapi.Detail{Field: field, Code: code})
}

func isDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}
