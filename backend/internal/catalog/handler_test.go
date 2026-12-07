package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"

	"github.com/Nichax-sk/safeinsiam/internal/httpapi"
	"github.com/Nichax-sk/safeinsiam/internal/pagination"
)

func TestMain(m *testing.M) {
	gin.SetMode(gin.TestMode)
	os.Exit(m.Run())
}

// fakeReader records the calls it gets and returns canned results.
type fakeReader struct {
	categories []CategoryDTO
	records    []ProductRecord
	err        error

	gotFilter ProductFilter
	gotToday  string
	gotSlug   string
	calls     int
}

func (f *fakeReader) ListCategories(context.Context) ([]CategoryDTO, error) {
	f.calls++
	return f.categories, f.err
}

func (f *fakeReader) ListPublishedProducts(_ context.Context, filter ProductFilter, today string) ([]ProductRecord, error) {
	f.calls++
	f.gotFilter, f.gotToday = filter, today
	if f.err != nil {
		return nil, f.err
	}
	if len(f.records) > filter.Limit {
		return f.records[:filter.Limit], nil
	}
	return f.records, nil
}

func (f *fakeReader) GetPublishedProduct(_ context.Context, slug, today string) (ProductRecord, error) {
	f.calls++
	f.gotSlug, f.gotToday = slug, today
	if f.err != nil {
		return ProductRecord{}, f.err
	}
	for _, r := range f.records {
		if r.Slug == slug {
			return r, nil
		}
	}
	return ProductRecord{}, fmt.Errorf("get product: %w", pgx.ErrNoRows)
}

func newTestRouter(t *testing.T, reader Reader, now time.Time) http.Handler {
	t.Helper()
	router, err := httpapi.NewRouter(httpapi.Options{
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	h := NewHandler(reader)
	h.now = func() time.Time { return now }
	h.Register(router.V1)
	return router.Engine
}

func get(t *testing.T, handler http.Handler, target string) *httptest.ResponseRecorder {
	t.Helper()
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, target, nil))
	return rec
}

// Fictional example data only; no real insurer or product.
const exampleSnapshot = `{
  "schema_version": 1,
  "provider": {"name": {"th": "ตัวอย่างประกันชีวิต", "en": "Example Life"},
               "contact": {"phone": "000-000-0000", "url": "https://insurer.example/contact"}},
  "name": {"th": "สุขภาพตัวอย่าง", "en": "Example Health Plus"},
  "summary": {"th": "สรุป", "en": "Summary"},
  "is_en_translation": true,
  "policy_term_years": 1,
  "entry_age": {"min": 1, "max": 60, "basis": "last_birthday"},
  "waiting_period_days": 30,
  "payment_frequencies": ["annual"],
  "coverages": [{"code": "room_board", "name": {"th": "ค่าห้อง", "en": "Room"}, "unit": "amount_thb_per_day",
                 "limit_satang": 400000, "basis": "per_day", "notes": {"th": "", "en": ""}}],
  "exclusions": [{"summary": {"th": "ข้อยกเว้น", "en": "Exclusion"}, "is_summary": true}],
  "sources": [{"type": "brochure", "title": "Example brochure", "url": "https://insurer.example/b.pdf",
               "publisher": "Example Life", "document_date": "2026-01-15", "retrieved_at": "2026-02-01", "version": 3}],
  "future_member": {"ignored": true}
}`

func date(s string) time.Time {
	t, err := time.Parse(dateLayout, s)
	if err != nil {
		panic(err)
	}
	return t
}

func record(slug string) ProductRecord {
	return ProductRecord{
		Slug:           slug,
		CategoryCode:   "health",
		ProviderSlug:   "example-life",
		RevisionNumber: 2,
		EffectiveFrom:  date("2026-01-01"),
		LastUpdatedAt:  date("2026-10-01"),
		Snapshot:       []byte(exampleSnapshot),
	}
}

func decodeBody(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var body map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatalf("body is not JSON: %s", rec.Body)
	}
	return body
}

func assertError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string, details ...string) {
	t.Helper()
	if rec.Code != status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, status, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}
	var env struct {
		Error struct {
			Code    string           `json:"code"`
			Details []httpapi.Detail `json:"details"`
		} `json:"error"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &env); err != nil {
		t.Fatalf("not an error envelope: %s", rec.Body)
	}
	if env.Error.Code != code {
		t.Errorf("code = %q, want %q", env.Error.Code, code)
	}
	var got []string
	for _, d := range env.Error.Details {
		got = append(got, d.Field+"/"+d.Code)
	}
	if strings.Join(got, ",") != strings.Join(details, ",") {
		t.Errorf("details = %v, want %v", got, details)
	}
}

func TestListCategories(t *testing.T) {
	reader := &fakeReader{categories: []CategoryDTO{{
		Code: "life", Name: LocalizedText{TH: "ประกันชีวิต", EN: "Life Insurance"}, InputFields: []string{},
	}}}
	rec := get(t, newTestRouter(t, reader, time.Now()), "/api/v1/categories")

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d; body %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Errorf("Cache-Control = %q", got)
	}
	want := `{"items":[{"code":"life","name":{"th":"ประกันชีวิต","en":"Life Insurance"},"description":{"th":"","en":""},"input_fields":[]}],"next_cursor":null}`
	if rec.Body.String() != want {
		t.Errorf("body = %s\nwant   %s", rec.Body, want)
	}
}

func TestListCategoriesDatabaseError(t *testing.T) {
	reader := &fakeReader{err: context.DeadlineExceeded}
	rec := get(t, newTestRouter(t, reader, time.Now()), "/api/v1/categories")
	assertError(t, rec, http.StatusServiceUnavailable, "service_unavailable")
}

func TestListProductsEmpty(t *testing.T) {
	rec := get(t, newTestRouter(t, &fakeReader{}, time.Now()), "/api/v1/products")
	if rec.Code != http.StatusOK || rec.Body.String() != `{"items":[],"next_cursor":null}` {
		t.Errorf("got %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Errorf("Cache-Control = %q", got)
	}
}

func TestListProductsSummaryShape(t *testing.T) {
	reader := &fakeReader{records: []ProductRecord{record("example-health-plus")}}
	rec := get(t, newTestRouter(t, reader, time.Now()), "/api/v1/products")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	want := `{"items":[{"slug":"example-health-plus","category":"health","provider":{"slug":"example-life","name":{"th":"ตัวอย่างประกันชีวิต","en":"Example Life"}},"name":{"th":"สุขภาพตัวอย่าง","en":"Example Health Plus"},"summary":{"th":"สรุป","en":"Summary"},"last_updated_at":"2026-10-01","tax_eligibility":null}],"next_cursor":null}`
	if rec.Body.String() != want {
		t.Errorf("body = %s\nwant   %s", rec.Body, want)
	}
}

func TestListProductsPassesFilters(t *testing.T) {
	reader := &fakeReader{}
	cursor := pagination.EncodeSlugCursor("abc")
	rec := get(t, newTestRouter(t, reader, time.Now()),
		"/api/v1/products?category=critical_illness&provider=example-life&limit=5&cursor="+cursor+"&unknown=1")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	want := ProductFilter{Category: "critical_illness", Provider: "example-life", AfterSlug: "abc", Limit: 6}
	if reader.gotFilter != want {
		t.Errorf("filter = %+v, want %+v", reader.gotFilter, want)
	}
}

func TestListProductsPagination(t *testing.T) {
	reader := &fakeReader{records: []ProductRecord{record("a"), record("b"), record("c")}}
	handler := newTestRouter(t, reader, time.Now())

	rec := get(t, handler, "/api/v1/products?limit=2")
	var page struct {
		Items []struct {
			Slug string `json:"slug"`
		} `json:"items"`
		NextCursor *string `json:"next_cursor"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 2 || page.Items[1].Slug != "b" || page.NextCursor == nil {
		t.Fatalf("page = %+v", page)
	}
	if slug, err := pagination.DecodeSlugCursor(*page.NextCursor); err != nil || slug != "b" {
		t.Errorf("next cursor holds %q, %v; want b", slug, err)
	}

	// Exactly limit rows: no next page.
	reader.records = reader.records[:2]
	rec = get(t, handler, "/api/v1/products?limit=2")
	if !strings.HasSuffix(rec.Body.String(), `"next_cursor":null}`) {
		t.Errorf("body = %s, want next_cursor null", rec.Body)
	}
}

func TestListProductsValidation(t *testing.T) {
	cases := map[string][]string{
		"category=motor":                         {"category/invalid_value"},
		"category=":                              {"category/invalid_value"},
		"category=life&category=health":          {"category/invalid_value"},
		"category=Life":                          {"category/invalid_value"},
		"provider=Bad_Slug":                      {"provider/invalid_value"},
		"provider=":                              {"provider/invalid_value"},
		"limit=0":                                {"limit/out_of_range"},
		"limit=101":                              {"limit/out_of_range"},
		"limit=ten":                              {"limit/invalid_value"},
		"limit=1&limit=2":                        {"limit/invalid_value"},
		"cursor=garbage":                         {"cursor/invalid_value"},
		"cursor=":                                {"cursor/invalid_value"},
		"category=x&provider=-&limit=0&cursor=x": {"category/invalid_value", "provider/invalid_value", "limit/out_of_range", "cursor/invalid_value"},
	}
	for query, details := range cases {
		t.Run(query, func(t *testing.T) {
			reader := &fakeReader{}
			rec := get(t, newTestRouter(t, reader, time.Now()), "/api/v1/products?"+query)
			assertError(t, rec, http.StatusUnprocessableEntity, "validation_failed", details...)
			if reader.calls != 0 {
				t.Error("the database was queried for an invalid request")
			}
		})
	}
}

func TestListProductsInvalidSnapshotIs500(t *testing.T) {
	bad := record("a")
	bad.Snapshot = []byte(`{"schema_version":2,"secret":"do-not-leak"}`)
	rec := get(t, newTestRouter(t, &fakeReader{records: []ProductRecord{bad}}, time.Now()), "/api/v1/products")
	assertError(t, rec, http.StatusInternalServerError, "internal_error")
	if strings.Contains(rec.Body.String(), "do-not-leak") {
		t.Error("snapshot content leaked into the response")
	}
}

func TestGetProductDetail(t *testing.T) {
	r := record("example-health-plus")
	to := date("2027-12-31")
	r.EffectiveTo = &to
	reader := &fakeReader{records: []ProductRecord{r}}
	rec := get(t, newTestRouter(t, reader, time.Now()), "/api/v1/products/example-health-plus")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	if got := rec.Header().Get("Cache-Control"); got != "public, max-age=300" {
		t.Errorf("Cache-Control = %q", got)
	}
	body := decodeBody(t, rec)

	for key, want := range map[string]any{
		"slug":               "example-health-plus",
		"category":           "health",
		"published_revision": float64(2),
		"effective_from":     "2026-01-01",
		"effective_to":       "2027-12-31",
		"last_updated_at":    "2026-10-01",
		"tax_eligibility":    nil,
		"disclaimer":         nil,
		"is_en_translation":  true,
		"premium_term_years": nil,
	} {
		got, ok := body[key]
		if !ok {
			t.Errorf("key %q missing", key)
			continue
		}
		if fmt.Sprint(got) != fmt.Sprint(want) {
			t.Errorf("%s = %v, want %v", key, got, want)
		}
	}
	for _, key := range []string{"working_version", "future_member", "insurer_product_code", "max_renewal_age"} {
		if _, ok := body[key]; ok {
			t.Errorf("response has %q", key)
		}
	}
	if fmt.Sprint(body["conditions"]) != "[]" {
		t.Errorf("conditions = %v, want []", body["conditions"])
	}
	contact := body["contact"].(map[string]any)
	if contact["phone"] != "000-000-0000" || contact["url"] != "https://insurer.example/contact" {
		t.Errorf("contact = %v", contact)
	}
	sources := body["sources"].([]any)
	src := sources[0].(map[string]any)
	if src["document_date"] != "2026-01-15" || src["retrieved_at"] != "2026-02-01" || src["document_ref"] != nil {
		t.Errorf("source = %v", src)
	}
	if _, ok := src["version"]; ok {
		t.Error("source version is internal and must not be public")
	}
	cov := body["coverages"].([]any)[0].(map[string]any)
	limit := cov["limit"].(map[string]any)
	if limit["amount_satang"] != float64(400000) || limit["unit"] != "amount_thb_per_day" || cov["basis"] != "per_day" {
		t.Errorf("coverage = %v", cov)
	}
	if reader.gotSlug != "example-health-plus" {
		t.Errorf("slug = %q", reader.gotSlug)
	}
}

func TestGetProductEmptyCollectionsAreArrays(t *testing.T) {
	r := record("bare")
	r.Snapshot = []byte(`{"schema_version":1}`)
	rec := get(t, newTestRouter(t, &fakeReader{records: []ProductRecord{r}}, time.Now()), "/api/v1/products/bare")
	if rec.Code != http.StatusOK {
		t.Fatalf("status %d %s", rec.Code, rec.Body)
	}
	for _, key := range []string{"coverages", "exclusions", "conditions", "sources", "payment_frequencies"} {
		if !strings.Contains(rec.Body.String(), `"`+key+`":[]`) {
			t.Errorf("%s is not [] in %s", key, rec.Body)
		}
	}
}

func TestGetProductNotFound(t *testing.T) {
	reader := &fakeReader{}
	handler := newTestRouter(t, reader, time.Now())

	rec := get(t, handler, "/api/v1/products/unknown")
	assertError(t, rec, http.StatusNotFound, "not_found")

	// Malformed slugs are answered without a query.
	for _, slug := range []string{"Bad_Slug", "a--b", strings.Repeat("a", 129)} {
		reader.calls = 0
		rec = get(t, handler, "/api/v1/products/"+slug)
		assertError(t, rec, http.StatusNotFound, "not_found")
		if reader.calls != 0 {
			t.Errorf("%q: the database was queried", slug)
		}
	}
}

func TestGetProductDatabaseErrors(t *testing.T) {
	for err, status := range map[error]int{
		context.DeadlineExceeded: http.StatusServiceUnavailable,
		errors.New("boom"):       http.StatusInternalServerError,
	} {
		rec := get(t, newTestRouter(t, &fakeReader{err: err}, time.Now()), "/api/v1/products/abc")
		if rec.Code != status {
			t.Errorf("%v: status = %d, want %d", err, rec.Code, status)
		}
		if strings.Contains(rec.Body.String(), "boom") {
			t.Error("error text leaked")
		}
	}
}

func TestTodayUsesBangkokDate(t *testing.T) {
	cases := map[string]string{
		"2026-12-31T16:59:59Z": "2026-12-31", // 23:59:59 in Bangkok
		"2026-12-31T17:00:00Z": "2027-01-01", // midnight in Bangkok
		"2026-06-01T00:00:00Z": "2026-06-01",
	}
	for utc, want := range cases {
		now, _ := time.Parse(time.RFC3339, utc)
		reader := &fakeReader{}
		get(t, newTestRouter(t, reader, now), "/api/v1/products")
		if reader.gotToday != want {
			t.Errorf("at %s today = %q, want %q", utc, reader.gotToday, want)
		}
	}
}

func TestCatalogRoutesRejectOtherMethods(t *testing.T) {
	handler := newTestRouter(t, &fakeReader{}, time.Now())
	for _, target := range []string{"/api/v1/categories", "/api/v1/products", "/api/v1/products/abc"} {
		for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodHead} {
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(method, target, nil))
			if rec.Code != http.StatusMethodNotAllowed {
				t.Errorf("%s %s = %d, want 405", method, target, rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != "no-store" {
				t.Errorf("%s %s Cache-Control = %q, want no-store", method, target, got)
			}
			if got := rec.Header().Get("Allow"); got != "GET" {
				t.Errorf("%s %s Allow = %q, want GET", method, target, got)
			}
		}
	}
}

func TestQuoteRequestsRouteIsNotBuilt(t *testing.T) {
	rec := httptest.NewRecorder()
	newTestRouter(t, &fakeReader{}, time.Now()).ServeHTTP(rec,
		httptest.NewRequest(http.MethodPost, "/api/v1/quote-requests", strings.NewReader(`{}`)))
	if rec.Code != http.StatusNotFound {
		t.Errorf("POST /api/v1/quote-requests = %d, want 404 (blocked on OQ-03 and legal review)", rec.Code)
	}
	if got := rec.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("404 Cache-Control = %q, want no-store", got)
	}
}

func TestDecodeSnapshot(t *testing.T) {
	if _, err := decodeSnapshot([]byte(exampleSnapshot)); err != nil {
		t.Errorf("example snapshot: %v", err)
	}
	for name, data := range map[string]string{
		"not json":       `nope`,
		"array":          `[]`,
		"no version":     `{}`,
		"version 2":      `{"schema_version":2}`,
		"bad date":       `{"schema_version":1,"sources":[{"document_date":"15/01/2026","retrieved_at":"2026-02-01"}]}`,
		"wrong type":     `{"schema_version":1,"coverages":{}}`,
		"string version": `{"schema_version":"1"}`,
	} {
		if _, err := decodeSnapshot([]byte(data)); !errors.Is(err, errInvalidSnapshot) {
			t.Errorf("%s: err = %v, want errInvalidSnapshot", name, err)
		}
	}
}
