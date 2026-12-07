package pagination

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Nichax-sk/safeinsiam/internal/httpapi"
)

func assertValidation(t *testing.T, err error, field, code string) {
	t.Helper()
	var apiErr *httpapi.Error
	if !errors.As(err, &apiErr) {
		t.Fatalf("err = %v, want *httpapi.Error", err)
	}
	if apiErr.Code != httpapi.CodeValidationFailed || len(apiErr.Details) != 1 ||
		apiErr.Details[0].Field != field || apiErr.Details[0].Code != code {
		t.Errorf("err = %+v, want validation_failed %s/%s", apiErr, field, code)
	}
}

func TestParseLimit(t *testing.T) {
	if n, err := ParseLimit("", false); err != nil || n != DefaultLimit {
		t.Errorf("absent = %d, %v; want %d", n, err, DefaultLimit)
	}
	for raw, want := range map[string]int{"1": 1, "20": 20, "100": 100, "007": 7} {
		if n, err := ParseLimit(raw, true); err != nil || n != want {
			t.Errorf("ParseLimit(%q) = %d, %v; want %d", raw, n, err, want)
		}
	}
	for _, raw := range []string{"", "abc", "-1", "+5", "1.5", " 5", "1e2", "５"} {
		_, err := ParseLimit(raw, true)
		assertValidation(t, err, "limit", CodeInvalidValue)
	}
	for _, raw := range []string{"0", "101", "99999999999999999999999"} {
		_, err := ParseLimit(raw, true)
		assertValidation(t, err, "limit", CodeOutOfRange)
	}
}

func TestSlugCursorRoundTrip(t *testing.T) {
	for _, slug := range []string{"a", "example-health-plus", strings.Repeat("a", MaxSlugLen)} {
		cursor := EncodeSlugCursor(slug)
		if strings.ContainsAny(cursor, "+/=") {
			t.Errorf("cursor %q is not unpadded base64url", cursor)
		}
		got, err := DecodeSlugCursor(cursor)
		if err != nil || got != slug {
			t.Errorf("DecodeSlugCursor(EncodeSlugCursor(%q)) = %q, %v", slug, got, err)
		}
	}
}

func TestDecodeSlugCursorRejects(t *testing.T) {
	enc := func(s string) string { return base64.RawURLEncoding.EncodeToString([]byte(s)) }
	cases := map[string]string{
		"empty":           "",
		"not base64":      "!!!",
		"padded":          base64.URLEncoding.EncodeToString([]byte(`{"v":1,"slug":"ab"}`)),
		"std alphabet":    base64.StdEncoding.EncodeToString([]byte(`{"v":1,"slug":"a>?"}`)),
		"not json":        enc("hello"),
		"wrong version":   enc(`{"v":2,"slug":"abc"}`),
		"missing version": enc(`{"slug":"abc"}`),
		"bad slug":        enc(`{"v":1,"slug":"Not A Slug"}`),
		"empty slug":      enc(`{"v":1,"slug":""}`),
		"long slug":       enc(`{"v":1,"slug":"` + strings.Repeat("a", MaxSlugLen+1) + `"}`),
		"unknown member":  enc(`{"v":1,"slug":"abc","id":5}`),
		"other casing":    enc(`{"V":1,"SLUG":"abc"}`),
		"whitespace":      enc(`{"v": 1, "slug": "abc"}`),
		"trailing data":   enc(`{"v":1,"slug":"abc"}x`),
		"too long":        strings.Repeat("A", maxCursorLen+1),
	}
	for name, cursor := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := DecodeSlugCursor(cursor)
			assertValidation(t, err, "cursor", CodeInvalidValue)
		})
	}
}

func TestPageEncodesEmptyItemsAsArray(t *testing.T) {
	data, err := json.Marshal(NewPage[int](nil, nil))
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"items":[],"next_cursor":null}` {
		t.Errorf("empty page = %s", data)
	}
	next := "abc"
	data, _ = json.Marshal(NewPage([]int{1}, &next))
	if string(data) != `{"items":[1],"next_cursor":"abc"}` {
		t.Errorf("page = %s", data)
	}
}

func TestValidSlug(t *testing.T) {
	for _, s := range []string{"a", "a1", "example-health-plus", strings.Repeat("z", MaxSlugLen)} {
		if !ValidSlug(s) {
			t.Errorf("ValidSlug(%q) = false", s)
		}
	}
	for _, s := range []string{"", "-a", "a-", "a--b", "A", "a_b", "a b", "ก", strings.Repeat("z", MaxSlugLen+1)} {
		if ValidSlug(s) {
			t.Errorf("ValidSlug(%q) = true", s)
		}
	}
}
