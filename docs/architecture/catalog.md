# Catalog foundation and read API (M13)

Status: **implemented (M13).** This describes the running code in
`backend/internal/database/migrations/00001_catalog_foundation.sql`,
`backend/internal/catalog` and `backend/internal/pagination`. Decisions were
approved by the project owner on 2026-12-03 (see
[open-questions.md](../product/open-questions.md)).

## Scope

In M13:

- Migration `00001_catalog_foundation.sql`: `insurance_categories` (the four
  MVP categories seeded), `insurance_providers`, `coverages`,
  `product_sources`, `insurance_products`, `product_revisions`,
  `product_source_links`, `product_coverages`, `product_exclusions`.
- Public, read-only `GET /api/v1/categories`, `GET /api/v1/products` and
  `GET /api/v1/products/{slug}` ([v1-contract.md](../api/v1-contract.md)
  section 2.1 and 2.2).

Not in M13 (deferred, each to its own forward-only migration):

| Item | Milestone | Waiting for |
|---|---|---|
| `premium_rates`, `premium_conditions`, category `input_fields` | M14 | OQ-13 rating factors, incl. sex `[VERIFY: legal]` |
| `tax_rules`, `product_tax_eligibilities`, `tax_eligibility` values | M15 | TAX-02 official Revenue Department verification |
| `admin_users`, the `product_revisions.admin_user_id` foreign key, every `/admin` route, any way to publish | M17 | OQ-07 authentication and roles |
| `POST /api/v1/quote-requests`, `quote_requests` | Blocked | OQ-03, SEC-01/SEC-02 legal and PDPA review |
| Disclaimer texts (`disclaimer` is `null`) | Before launch | SEC-07 legal review |

## Data

- **No real insurer data.** The migration seeds only the four categories
  with the names in [insurance-data.md](../product/insurance-data.md)
  section 1; their descriptions are empty until approved copy exists. No
  insurer, product, logo or source is seeded, and none may be added until
  its usage rights are verified (OQ-11). The public product list is
  therefore empty (`{"items":[],"next_cursor":null}`). Tests use only
  fictional example data.
- **IDs (OQ-12).** `bigint GENERATED ALWAYS AS IDENTITY` keys internally;
  public catalog URLs use the immutable `slug`; admin resources get a
  `public_id uuid` for later admin URLs. Internal IDs never appear in the API
  or in cursors.
- **Bilingual text (OQ-16).** Paired `*_th` / `*_en` columns, returned as
  `{"th": …, "en": …}`.

## Published data isolation (OQ-17, INS-29)

Public endpoints read only the product's `slug` and its latest published
revision; the admin working rows, live provider rows, live category rows and
master source records are never read for products.

- `product_revisions` holds, per revision: `status`, `effective_from`,
  `effective_to`, `last_updated_at`, the frozen `category_code` and
  `provider_slug` (used for the `category` and `provider` filters), and
  `snapshot` (`jsonb`, `snapshot_schema_version = 1`) with everything else.
- The composite foreign key `(published_revision_id, id) → product_revisions
  (id, product_id)` makes it impossible for a product to point at another
  product's revision.
- A product is public when its current revision has `status = 'published'`
  and today (Asia/Bangkok, UTC+7) is inside `[effective_from, effective_to]`.
  Otherwise `GET /products/{slug}` returns 404 exactly as for an unknown
  slug: draft, suspended, retired, not yet effective, and expired (INS-19,
  INS-23).
- Live provider status is not consulted: an inactive provider's products
  stay public until each product gets a `suspended`/`retired` revision, so
  every public change has a revision (INS-21, INS-30). Enforcing that is an
  admin workflow rule for M17.
- `admin_user_id` is nullable with no foreign key until M17 adds
  `admin_users`. M17 must backfill it before adding `NOT NULL`; with no write
  path before then, only test fixtures create revisions.

### Snapshot schema v1

Written at publish time (M17), read by `catalog.decodeSnapshot`.
Unknown members are ignored so later milestones can add members (for example
M14 `conditions`, M15 `tax_eligibilities`) without breaking older readers. A
snapshot that doesn't parse, has another `schema_version` or a bad source
date is a 500 `internal_error`; its content never reaches a response or log.

```json
{
  "schema_version": 1,
  "provider": {"name": {"th": "…", "en": "…"}, "contact": {"phone": "…|null", "url": "…|null"}},
  "name": {"th": "…", "en": "…"},
  "summary": {"th": "…", "en": "…"},
  "is_en_translation": true,
  "insurer_product_code": null,
  "policy_term_years": null, "premium_term_years": null,
  "entry_age": {"min": null, "max": null, "basis": "last_birthday"},
  "max_renewal_age": null, "waiting_period_days": null,
  "payment_frequencies": ["annual"],
  "coverages": [{"code": "…", "name": {}, "unit": "amount_thb", "limit_satang": 0, "limit_value": null,
                 "limit_text": null, "basis": null, "sub_limit_satang": null, "copay_bps": null,
                 "deductible_satang": null, "notes": {}}],
  "exclusions": [{"standard_code": null, "summary": {}, "is_summary": true}],
  "sources": [{"type": "brochure", "title": "…", "url": null, "document_ref": "…", "publisher": "…",
               "document_date": "YYYY-MM-DD", "retrieved_at": "YYYY-MM-DD", "version": 1}]
}
```

## API behaviour

- **Caching (OQ-18).** Successful catalog responses: `Cache-Control: public,
  max-age=300`, so a newly published change can take up to five minutes to
  appear. Every error response is `no-store`: `httpapi.WriteError` sets it,
  so it also covers the router's 404 and 405 (for example `POST` on a catalog
  path) and recovered panics. Health routes unchanged.
- **Lists.** `limit` default 20, 1–100. `cursor` is unpadded base64url of
  `{"v":1,"slug":"…"}`; only the exact encoding the server produces is
  accepted. Products are ordered by slug in byte order (`COLLATE "C"`).
- **Query validation** (422 `validation_failed`, every invalid parameter
  reported, no database query): `category` not one of the four codes,
  `provider` not a slug, `limit` not digits (`invalid_value`) or outside
  1–100 (`out_of_range`), invalid `cursor`, or any of them repeated. Empty
  values are invalid. Unknown parameters are ignored. A filter matching
  nothing returns an empty page.
- **Detail.** A malformed slug is 404 without a query. `tax_eligibility` is
  always present and `null` until M15. `conditions` is `[]` until M14.
  `contact` is the insurer's external phone/URL frozen in the snapshot;
  SafeInSiam collects no contact data. `disclaimer` is `null` until SEC-07.
  Responses never include `working_version`, internal IDs or source
  `version`.
- Every query has a 5 s timeout. Database errors go through
  `httpapi.DatabaseError` (no rows → 404, timeouts → 503, others → 500).

## Tests

- Unit (`go test ./...`): `internal/pagination` (limit, cursor tampering,
  empty pages), `internal/catalog` (response shapes, `null`/`[]` handling,
  validation, Cache-Control, Bangkok date rollover, snapshot errors without
  leaks, methods, quote-requests not routed), `internal/app` (route wiring).
- Integration (`-tags=integration`, `TestIntegrationCatalog…`): each test
  creates its own `safeinsiam_catalog_test_<random>` database, migrates it,
  and drops it. Covers the fresh-database state (four categories, empty
  product list), visibility by status and effective dates, working and
  master-data edits not reaching public responses, frozen filters,
  pagination, database constraints, and the absence of deferred tables.
