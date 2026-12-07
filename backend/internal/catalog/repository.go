package catalog

import (
	"context"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
)

// queryTimeout bounds every catalog query.
const queryTimeout = 5 * time.Second

// DB is the part of *pgxpool.Pool the repository uses.
type DB interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// ProductFilter selects published products. Empty strings mean no filter.
type ProductFilter struct {
	Category  string
	Provider  string
	AfterSlug string
	// Limit is the maximum number of rows returned.
	Limit int
}

// ProductRecord is one published revision as stored: the product's slug,
// the revision's frozen columns and its raw snapshot.
type ProductRecord struct {
	Slug           string
	CategoryCode   string
	ProviderSlug   string
	RevisionNumber int64
	EffectiveFrom  time.Time
	EffectiveTo    *time.Time
	LastUpdatedAt  time.Time
	Snapshot       []byte
}

// Reader is the catalog storage the handlers need.
type Reader interface {
	ListCategories(ctx context.Context) ([]CategoryDTO, error)
	// ListPublishedProducts returns up to filter.Limit products visible on
	// day today (YYYY-MM-DD, Asia/Bangkok), ordered by slug.
	ListPublishedProducts(ctx context.Context, filter ProductFilter, today string) ([]ProductRecord, error)
	// GetPublishedProduct returns the product visible on day today, or an
	// error matching pgx.ErrNoRows.
	GetPublishedProduct(ctx context.Context, slug, today string) (ProductRecord, error)
}

// Repository reads the catalog from PostgreSQL.
type Repository struct {
	db DB
}

// NewRepository returns a Repository using db (normally the API's
// *pgxpool.Pool).
func NewRepository(db DB) *Repository {
	return &Repository{db: db}
}

const listCategoriesSQL = `
SELECT code, name_th, name_en, description_th, description_en, input_fields
FROM insurance_categories
ORDER BY display_order, code`

// ListCategories returns all categories in display order.
func (r *Repository) ListCategories(ctx context.Context) ([]CategoryDTO, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	rows, err := r.db.Query(ctx, listCategoriesSQL)
	if err != nil {
		return nil, fmt.Errorf("list categories: %w", err)
	}
	defer rows.Close()

	items := []CategoryDTO{}
	for rows.Next() {
		var c CategoryDTO
		if err := rows.Scan(&c.Code, &c.Name.TH, &c.Name.EN,
			&c.Description.TH, &c.Description.EN, &c.InputFields); err != nil {
			return nil, fmt.Errorf("list categories: %w", err)
		}
		if c.InputFields == nil {
			c.InputFields = []string{}
		}
		items = append(items, c)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list categories: %w", err)
	}
	return items, nil
}

// publishedSelect reads only the product slug and the published revision.
// Visibility depends only on the revision: its status and effective dates
// (INS-19, INS-23). Live category, provider and source rows are never
// joined, so editing them can't change public data (INS-29, INS-30).
// Slugs are compared and ordered with the "C" collation so cursors are
// stable regardless of the database's default collation.
const publishedSelect = `
SELECT p.slug, r.category_code, r.provider_slug, r.revision_number,
       r.effective_from, r.effective_to, r.last_updated_at, r.snapshot
FROM insurance_products p
JOIN product_revisions r
  ON r.id = p.published_revision_id
 AND r.product_id = p.id
WHERE r.status = 'published'
  AND r.effective_from <= $1::date
  AND (r.effective_to IS NULL OR r.effective_to >= $1::date)`

const listProductsSQL = publishedSelect + `
  AND ($2::text = '' OR r.category_code = $2::text)
  AND ($3::text = '' OR r.provider_slug = $3::text)
  AND ($4::text = '' OR p.slug COLLATE "C" > $4::text COLLATE "C")
ORDER BY p.slug COLLATE "C"
LIMIT $5`

const getProductSQL = publishedSelect + `
  AND p.slug = $2::text`

// ListPublishedProducts implements Reader.
func (r *Repository) ListPublishedProducts(ctx context.Context, f ProductFilter, today string) ([]ProductRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	rows, err := r.db.Query(ctx, listProductsSQL, today, f.Category, f.Provider, f.AfterSlug, f.Limit)
	if err != nil {
		return nil, fmt.Errorf("list products: %w", err)
	}
	defer rows.Close()

	records := []ProductRecord{}
	for rows.Next() {
		rec, err := scanRecord(rows)
		if err != nil {
			return nil, fmt.Errorf("list products: %w", err)
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list products: %w", err)
	}
	return records, nil
}

// GetPublishedProduct implements Reader.
func (r *Repository) GetPublishedProduct(ctx context.Context, slug, today string) (ProductRecord, error) {
	ctx, cancel := context.WithTimeout(ctx, queryTimeout)
	defer cancel()

	rec, err := scanRecord(r.db.QueryRow(ctx, getProductSQL, today, slug))
	if err != nil {
		return ProductRecord{}, fmt.Errorf("get product: %w", err)
	}
	return rec, nil
}

func scanRecord(row pgx.Row) (ProductRecord, error) {
	var rec ProductRecord
	err := row.Scan(&rec.Slug, &rec.CategoryCode, &rec.ProviderSlug, &rec.RevisionNumber,
		&rec.EffectiveFrom, &rec.EffectiveTo, &rec.LastUpdatedAt, &rec.Snapshot)
	return rec, err
}
