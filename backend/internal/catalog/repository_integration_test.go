//go:build integration

package catalog

// Integration tests against a real PostgreSQL, configured only by the
// TEST_DB_* variables (see internal/database/postgres_integration_test.go).
// Run with:
//
//	go test -tags=integration ./...
//
// These tests write data, so each one runs in its own disposable database:
// created with a random safeinsiam_catalog_test_* name on the TEST_DB
// server, migrated with the embedded migrations, and dropped by that exact
// name when the test ends. The TEST_DB_NAME database is only used to issue
// CREATE DATABASE and DROP DATABASE. TEST_DB_USER needs CREATEDB.
//
// All fixtures are fictional examples; none is a real insurer or product.

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Nichax-sk/safeinsiam/internal/config"
	"github.com/Nichax-sk/safeinsiam/internal/database"
	"github.com/Nichax-sk/safeinsiam/internal/migrate"
	"github.com/Nichax-sk/safeinsiam/internal/pagination"
)

const (
	opTimeout        = 30 * time.Second
	disposablePrefix = "safeinsiam_catalog_test_"
)

// testNow is 2026-06-15 12:00 in Bangkok.
var testNow = time.Date(2026, 6, 15, 5, 0, 0, 0, time.UTC)

var requiredTestDBVars = []string{
	"TEST_DB_HOST", "TEST_DB_PORT", "TEST_DB_NAME", "TEST_DB_USER", "TEST_DB_PASSWORD",
}

func integrationConfig(t *testing.T) config.Database {
	t.Helper()
	var missing []string
	for _, name := range requiredTestDBVars {
		if os.Getenv(name) == "" {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		t.Fatalf("integration tests need %s", strings.Join(missing, ", "))
	}
	port, err := strconv.Atoi(os.Getenv("TEST_DB_PORT"))
	if err != nil || port < 1 || port > 65535 {
		t.Fatal("TEST_DB_PORT must be a port number (1-65535)")
	}
	sslMode := os.Getenv("TEST_DB_SSLMODE")
	if sslMode == "" {
		sslMode = "disable"
	}
	return config.Database{
		Host:     os.Getenv("TEST_DB_HOST"),
		Port:     port,
		Name:     os.Getenv("TEST_DB_NAME"),
		User:     os.Getenv("TEST_DB_USER"),
		Password: os.Getenv("TEST_DB_PASSWORD"),
		SSLMode:  sslMode,
		MaxConns: 2,
		MinConns: 0,
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func opContext(t *testing.T) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), opTimeout)
	t.Cleanup(cancel)
	return ctx
}

// migratedPool creates a disposable database, applies the embedded
// migrations to it and returns a pool on it. The database is dropped, by
// the exact name created, when the test ends.
func migratedPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	cfg := integrationConfig(t)
	ctx := opContext(t)

	admin, err := database.OpenMigrationDB(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatalf("connect to the TEST_DB server: %v", err)
	}
	t.Cleanup(func() { _ = admin.Close() })

	suffix := make([]byte, 8)
	if _, err := rand.Read(suffix); err != nil {
		t.Fatal(err)
	}
	name := disposablePrefix + hex.EncodeToString(suffix)
	ident := pgx.Identifier{name}.Sanitize()
	if _, err := admin.ExecContext(ctx, "CREATE DATABASE "+ident); err != nil {
		t.Fatalf("create disposable database (TEST_DB_USER needs CREATEDB): %v", err)
	}
	t.Cleanup(func() {
		if !strings.HasPrefix(name, disposablePrefix) {
			t.Fatalf("refusing to drop %q", name)
		}
		dropCtx, cancel := context.WithTimeout(context.Background(), opTimeout)
		defer cancel()
		if _, err := admin.ExecContext(dropCtx, "DROP DATABASE IF EXISTS "+ident+" WITH (FORCE)"); err != nil {
			t.Errorf("drop disposable database %s: %v", name, err)
		}
	})

	cfg.Name = name
	migDB, err := database.OpenMigrationDB(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatalf("OpenMigrationDB: %v", err)
	}
	runner, err := migrate.New(migDB, database.Migrations(), migrate.Options{})
	if err != nil {
		t.Fatalf("migrate.New: %v", err)
	}
	if _, err := runner.Up(ctx); err != nil {
		t.Fatalf("migrate up: %v", err)
	}
	_ = migDB.Close()

	pool, err := database.NewPostgresPool(ctx, cfg, discardLogger())
	if err != nil {
		t.Fatalf("NewPostgresPool: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func exec(t *testing.T, pool *pgxpool.Pool, sql string, args ...any) {
	t.Helper()
	if _, err := pool.Exec(opContext(t), sql, args...); err != nil {
		t.Fatalf("exec %q: %v", firstLine(sql), err)
	}
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// fixtures inserts fictional catalog rows and publishes them.
type fixtures struct {
	t    *testing.T
	pool *pgxpool.Pool
}

func (f fixtures) provider(slug string) int64 {
	var id int64
	err := f.pool.QueryRow(opContext(f.t), `
		INSERT INTO insurance_providers
		    (slug, legal_name_th, legal_name_en, display_name_th, display_name_en, insurer_type, contact_url)
		VALUES ($1, 'ตัวอย่าง', 'Example', 'ตัวอย่าง', 'Example', 'life', 'https://insurer.example/contact')
		RETURNING id`, slug).Scan(&id)
	if err != nil {
		f.t.Fatalf("insert provider: %v", err)
	}
	return id
}

func (f fixtures) source() int64 {
	var id int64
	err := f.pool.QueryRow(opContext(f.t), `
		INSERT INTO product_sources (source_type, title, url, publisher, document_date, retrieved_at)
		VALUES ('brochure', 'Example brochure v1', 'https://insurer.example/b.pdf', 'Example', '2026-01-15', '2026-02-01')
		RETURNING id`).Scan(&id)
	if err != nil {
		f.t.Fatalf("insert source: %v", err)
	}
	return id
}

// draft inserts a draft product in category and returns its id.
func (f fixtures) draft(slug, category string, providerID int64) int64 {
	var id int64
	err := f.pool.QueryRow(opContext(f.t), `
		INSERT INTO insurance_products (slug, category_id, provider_id, name_th, name_en)
		SELECT $1::text, c.id, $3::bigint, 'ร่าง', 'Draft name'
		FROM insurance_categories c WHERE c.code = $2::text
		RETURNING id`, slug, category, providerID).Scan(&id)
	if err != nil {
		f.t.Fatalf("insert product: %v", err)
	}
	return id
}

type revisionSpec struct {
	status        string
	category      string
	providerSlug  string
	effectiveFrom string
	effectiveTo   *string
	nameEN        string
}

// publish adds the next revision for productID and points the product at
// it, the way a publish or status transition does.
func (f fixtures) publish(productID int64, spec revisionSpec) int64 {
	f.t.Helper()
	snap, err := json.Marshal(map[string]any{
		"schema_version": 1,
		"provider": map[string]any{
			"name":    LocalizedText{TH: "ตัวอย่าง", EN: "Example (frozen)"},
			"contact": map[string]any{"phone": nil, "url": "https://insurer.example/contact"},
		},
		"name":                LocalizedText{TH: "ชื่อ", EN: spec.nameEN},
		"summary":             LocalizedText{TH: "สรุป", EN: "Summary"},
		"is_en_translation":   true,
		"entry_age":           map[string]any{"min": 1, "max": 60, "basis": "last_birthday"},
		"payment_frequencies": []string{"annual"},
		"sources": []map[string]any{{
			"type": "brochure", "title": "Example brochure v1", "url": "https://insurer.example/b.pdf",
			"publisher": "Example", "document_date": "2026-01-15", "retrieved_at": "2026-02-01", "version": 1,
		}},
	})
	if err != nil {
		f.t.Fatal(err)
	}
	var revID int64
	err = f.pool.QueryRow(opContext(f.t), `
		INSERT INTO product_revisions
		    (product_id, revision_number, source_working_version, status, category_code, provider_slug,
		     effective_from, effective_to, last_updated_at, snapshot, change_note)
		SELECT $1::bigint, COALESCE(MAX(revision_number), 0) + 1, 1, $2::text, $3::text, $4::text, $5::date, $6::date,
		       '2026-05-01', $7::jsonb, 'test fixture'
		FROM product_revisions WHERE product_id = $1::bigint
		RETURNING id`,
		productID, spec.status, spec.category, spec.providerSlug, spec.effectiveFrom, spec.effectiveTo, snap,
	).Scan(&revID)
	if err != nil {
		f.t.Fatalf("insert revision: %v", err)
	}
	exec(f.t, f.pool, `UPDATE insurance_products SET status = $2, published_revision_id = $3 WHERE id = $1`,
		productID, spec.status, revID)
	return revID
}

func ptr(s string) *string { return &s }

func published(category, provider string) revisionSpec {
	return revisionSpec{status: "published", category: category, providerSlug: provider,
		effectiveFrom: "2026-01-01", nameEN: "Published name"}
}

func TestIntegrationCatalogFreshDatabase(t *testing.T) {
	pool := migratedPool(t)
	handler := newTestRouter(t, NewRepository(pool), testNow)

	rec := get(t, handler, "/api/v1/categories")
	if rec.Code != http.StatusOK {
		t.Fatalf("categories: %d %s", rec.Code, rec.Body)
	}
	var page struct {
		Items []CategoryDTO `json:"items"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil {
		t.Fatal(err)
	}
	var codes []string
	for _, c := range page.Items {
		codes = append(codes, c.Code)
		if c.Name.TH == "" || c.Name.EN == "" || c.InputFields == nil || len(c.InputFields) != 0 {
			t.Errorf("category %+v", c)
		}
	}
	if strings.Join(codes, ",") != "life,health,personal_accident,critical_illness" {
		t.Errorf("category codes = %v", codes)
	}

	// Only the four categories are seeded: no insurers, products or sources.
	for _, table := range []string{"insurance_providers", "insurance_products", "product_revisions", "product_sources", "coverages"} {
		var n int
		if err := pool.QueryRow(opContext(t), "SELECT count(*) FROM "+table).Scan(&n); err != nil || n != 0 {
			t.Errorf("%s has %d rows (%v), want 0", table, n, err)
		}
	}

	rec = get(t, handler, "/api/v1/products")
	if rec.Code != http.StatusOK || rec.Body.String() != `{"items":[],"next_cursor":null}` {
		t.Errorf("products: %d %s", rec.Code, rec.Body)
	}
	rec = get(t, handler, "/api/v1/products/anything")
	if rec.Code != http.StatusNotFound {
		t.Errorf("product detail: %d", rec.Code)
	}
}

func TestIntegrationCatalogVisibility(t *testing.T) {
	pool := migratedPool(t)
	f := fixtures{t, pool}
	prov := f.provider("example-life")
	handler := newTestRouter(t, NewRepository(pool), testNow)

	visible := f.draft("visible", "health", prov)
	f.publish(visible, published("health", "example-life"))

	endsToday := f.draft("ends-today", "health", prov)
	spec := published("health", "example-life")
	spec.effectiveTo = ptr("2026-06-15")
	f.publish(endsToday, spec)

	f.draft("draft-only", "health", prov)

	suspended := f.draft("suspended", "health", prov)
	f.publish(suspended, published("health", "example-life"))
	spec = published("health", "example-life")
	spec.status = "suspended"
	f.publish(suspended, spec)

	retired := f.draft("retired", "health", prov)
	f.publish(retired, published("health", "example-life"))
	spec.status = "retired"
	f.publish(retired, spec)

	expired := f.draft("expired", "health", prov)
	spec = published("health", "example-life")
	spec.effectiveTo = ptr("2026-06-14")
	f.publish(expired, spec)

	future := f.draft("future", "health", prov)
	spec = published("health", "example-life")
	spec.effectiveFrom = "2026-06-16"
	f.publish(future, spec)

	rec := get(t, handler, "/api/v1/products")
	if got := slugsOf(t, rec); got != "ends-today,visible" {
		t.Errorf("listed %q, want ends-today,visible", got)
	}

	for slug, status := range map[string]int{
		"visible": 200, "ends-today": 200, "draft-only": 404, "suspended": 404,
		"retired": 404, "expired": 404, "future": 404, "missing": 404,
	} {
		if rec := get(t, handler, "/api/v1/products/"+slug); rec.Code != status {
			t.Errorf("GET %s = %d, want %d", slug, rec.Code, status)
		}
	}

	// The next Bangkok day the product ending today disappears (INS-23).
	nextDay := newTestRouter(t, NewRepository(pool), testNow.Add(24*time.Hour))
	if got := slugsOf(t, get(t, nextDay, "/api/v1/products")); got != "future,visible" {
		t.Errorf("next day listed %q, want future,visible", got)
	}
}

func TestIntegrationCatalogWorkingEditsStayPrivate(t *testing.T) {
	pool := migratedPool(t)
	f := fixtures{t, pool}
	prov := f.provider("example-life")
	src := f.source()
	id := f.draft("stable", "health", prov)
	exec(t, pool, `INSERT INTO product_source_links (product_id, source_id) VALUES ($1, $2)`, id, src)
	f.publish(id, published("health", "example-life"))
	handler := newTestRouter(t, NewRepository(pool), testNow)

	before := get(t, handler, "/api/v1/products/stable").Body.String()
	beforeList := get(t, handler, "/api/v1/products").Body.String()

	// Edit every live row the public data was derived from (INS-29,
	// INS-30, INS-32), including the provider's status and the category.
	exec(t, pool, `UPDATE insurance_products SET name_en = 'Unpublished edit', category_id =
		(SELECT id FROM insurance_categories WHERE code = 'life'), working_version = working_version + 1 WHERE id = $1`, id)
	exec(t, pool, `UPDATE insurance_providers SET display_name_en = 'Renamed', slug = 'renamed-life', status = 'inactive' WHERE id = $1`, prov)
	exec(t, pool, `UPDATE product_sources SET title = 'Edited source title', version = version + 1 WHERE id = $1`, src)
	exec(t, pool, `UPDATE insurance_categories SET name_en = 'Edited category' WHERE code = 'health'`)

	afterDetail := get(t, handler, "/api/v1/products/stable").Body.String()
	if afterDetail != before {
		t.Errorf("detail changed after working edits:\nbefore %s\nafter  %s", before, afterDetail)
	}
	afterList := get(t, handler, "/api/v1/products").Body.String()
	if afterList != beforeList {
		t.Errorf("list changed after working edits:\nbefore %s\nafter  %s", beforeList, afterList)
	}
	// Filters use the frozen revision values, not the live rows.
	if got := slugsOf(t, get(t, handler, "/api/v1/products?category=health&provider=example-life")); got != "stable" {
		t.Errorf("frozen filters listed %q", got)
	}
	if got := slugsOf(t, get(t, handler, "/api/v1/products?category=life")); got != "" {
		t.Errorf("live category leaked into filters: %q", got)
	}
	if got := slugsOf(t, get(t, handler, "/api/v1/products?provider=renamed-life")); got != "" {
		t.Errorf("live provider slug leaked into filters: %q", got)
	}
	// The responses after the edits must not show any edited value.
	for _, leak := range []string{"Unpublished edit", "Renamed", "renamed-life", "Edited source title", "Edited category", "working_version"} {
		if strings.Contains(afterDetail, leak) || strings.Contains(afterList, leak) {
			t.Errorf("response after working edits contains %q", leak)
		}
	}

	// A new published revision makes the new content public.
	spec := published("health", "example-life")
	spec.nameEN = "Republished name"
	f.publish(id, spec)
	after := get(t, handler, "/api/v1/products/stable").Body.String()
	if !strings.Contains(after, "Republished name") || !strings.Contains(after, `"published_revision":2`) {
		t.Errorf("republished detail = %s", after)
	}
}

func TestIntegrationCatalogFiltersAndPagination(t *testing.T) {
	pool := migratedPool(t)
	f := fixtures{t, pool}
	a := f.provider("provider-a")
	b := f.provider("provider-b")
	handler := newTestRouter(t, NewRepository(pool), testNow)

	// Slugs chosen so "C" collation order differs from many locales'.
	for _, p := range []struct {
		slug, category, provider string
		id                       int64
	}{
		{"a-b", "health", "provider-a", a},
		{"ab", "life", "provider-a", a},
		{"a1", "health", "provider-b", b},
		{"b", "critical_illness", "provider-b", b},
		{"z", "personal_accident", "provider-a", a},
	} {
		f.publish(f.draft(p.slug, p.category, p.id), published(p.category, p.provider))
	}

	var all []string
	cursor := ""
	for pages := 0; pages < 10; pages++ {
		target := "/api/v1/products?limit=2"
		if cursor != "" {
			target += "&cursor=" + cursor
		}
		rec := get(t, handler, target)
		var page struct {
			Items []struct {
				Slug string `json:"slug"`
			} `json:"items"`
			NextCursor *string `json:"next_cursor"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &page); err != nil || rec.Code != 200 {
			t.Fatalf("page: %d %s", rec.Code, rec.Body)
		}
		for _, it := range page.Items {
			all = append(all, it.Slug)
		}
		if page.NextCursor == nil {
			break
		}
		cursor = *page.NextCursor
	}
	if got := strings.Join(all, ","); got != "a-b,a1,ab,b,z" {
		t.Errorf("paged slugs = %q, want a-b,a1,ab,b,z (byte order)", got)
	}

	for query, want := range map[string]string{
		"category=health":                             "a-b,a1",
		"provider=provider-a":                         "a-b,ab,z",
		"category=health&provider=provider-b":         "a1",
		"provider=unknown-provider":                   "",
		"cursor=" + pagination.EncodeSlugCursor("ab"): "b,z",
	} {
		if got := slugsOf(t, get(t, handler, "/api/v1/products?"+query)); got != want {
			t.Errorf("%s listed %q, want %q", query, got, want)
		}
	}
}

func TestIntegrationCatalogConstraints(t *testing.T) {
	pool := migratedPool(t)
	f := fixtures{t, pool}
	prov := f.provider("example-life")
	p1 := f.draft("p-one", "health", prov)
	p2 := f.draft("p-two", "health", prov)
	rev2 := f.publish(p2, published("health", "example-life"))

	cases := map[string]struct {
		sql   string
		args  []any
		state string
	}{
		"product points at another product's revision": {
			`UPDATE insurance_products SET status = 'published', published_revision_id = $2 WHERE id = $1`,
			[]any{p1, rev2}, "23503"},
		"published without revision": {
			`UPDATE insurance_products SET status = 'published' WHERE id = $1`, []any{p1}, "23514"},
		"only one entry-age bound": {
			`UPDATE insurance_products SET entry_age_min = 5 WHERE id = $1`, []any{p1}, "23514"},
		"renewal age out of range without entry ages": {
			`UPDATE insurance_products SET max_renewal_age = 150 WHERE id = $1`, []any{p1}, "23514"},
		"negative renewal age": {
			`UPDATE insurance_products SET max_renewal_age = -1 WHERE id = $1`, []any{p1}, "23514"},
		"unknown payment frequency": {
			`UPDATE insurance_products SET payment_frequencies = '{weekly}' WHERE id = $1`, []any{p1}, "23514"},
		"fifth category": {
			`INSERT INTO insurance_categories (code, name_th, name_en) VALUES ('motor', 'x', 'x')`, nil, "23514"},
		"revision with unknown category": {
			`INSERT INTO product_revisions (product_id, revision_number, source_working_version, status, category_code,
			   provider_slug, effective_from, last_updated_at, snapshot, change_note)
			 VALUES ($1, 1, 1, 'published', 'motor', 'example-life', '2026-01-01', '2026-01-01', '{"schema_version":1}', 'x')`,
			[]any{p1}, "23503"},
		"snapshot not an object": {
			`INSERT INTO product_revisions (product_id, revision_number, source_working_version, status, category_code,
			   provider_slug, effective_from, last_updated_at, snapshot, change_note)
			 VALUES ($1, 1, 1, 'published', 'health', 'example-life', '2026-01-01', '2026-01-01', '[]', 'x')`,
			[]any{p1}, "23514"},
		"duplicate revision number": {
			`INSERT INTO product_revisions (product_id, revision_number, source_working_version, status, category_code,
			   provider_slug, effective_from, last_updated_at, snapshot, change_note)
			 VALUES ($1, 1, 1, 'published', 'health', 'example-life', '2026-01-01', '2026-01-01', '{"schema_version":1}', 'x')`,
			[]any{p2}, "23505"},
		"source without url or reference": {
			`INSERT INTO product_sources (source_type, title, publisher, document_date, retrieved_at)
			 VALUES ('brochure', 't', 'p', '2026-01-01', '2026-01-01')`, nil, "23514"},
		"bad provider slug": {
			`UPDATE insurance_providers SET slug = 'Bad Slug' WHERE id = $1`, []any{prov}, "23514"},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			_, err := pool.Exec(opContext(t), tc.sql, tc.args...)
			var pgErr *pgconn.PgError
			if !errors.As(err, &pgErr) || pgErr.Code != tc.state {
				t.Errorf("err = %v, want SQLSTATE %s", err, tc.state)
			}
		})
	}
}

func TestIntegrationCatalogDeferredTablesAbsent(t *testing.T) {
	pool := migratedPool(t)
	for _, table := range []string{"premium_rates", "premium_conditions", "admin_users", "tax_rules",
		"product_tax_eligibilities", "quote_requests", "tax_calculations", "comparison_sessions"} {
		var exists bool
		if err := pool.QueryRow(opContext(t), "SELECT to_regclass($1) IS NOT NULL", table).Scan(&exists); err != nil {
			t.Fatal(err)
		}
		if exists {
			t.Errorf("table %s exists; it is out of M13 scope", table)
		}
	}
}

func slugsOf(t *testing.T, rec interface {
	Result() *http.Response
}) string {
	t.Helper()
	res := rec.Result()
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(res.Body)
		t.Fatalf("status %d: %s", res.StatusCode, body)
	}
	var page struct {
		Items []struct {
			Slug string `json:"slug"`
		} `json:"items"`
	}
	if err := json.NewDecoder(res.Body).Decode(&page); err != nil {
		t.Fatal(err)
	}
	var slugs []string
	for _, it := range page.Items {
		slugs = append(slugs, it.Slug)
	}
	return strings.Join(slugs, ",")
}
