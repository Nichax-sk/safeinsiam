-- +goose Up

-- M13: catalog foundation. Decisions: OQ-12 (bigint identity keys, public
-- slugs, admin public_id uuid), OQ-16 (paired *_th/*_en columns), OQ-17
-- (public reads only from product_revisions). Premium rates and conditions
-- are added in M14 (OQ-13), tax tables in M15 (TAX-02) and admin users in
-- M17 (OQ-07). See docs/architecture/catalog.md.

-- Reference data: exactly the four MVP categories (INS-01).
CREATE TABLE insurance_categories (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    code            text NOT NULL UNIQUE
                    CHECK (code IN ('life', 'health', 'personal_accident', 'critical_illness')),
    name_th         text NOT NULL CHECK (btrim(name_th) <> ''),
    name_en         text NOT NULL CHECK (btrim(name_en) <> ''),
    description_th  text NOT NULL DEFAULT '',
    description_en  text NOT NULL DEFAULT '',
    -- Rating-factor inputs; empty until OQ-13 is decided (M14).
    input_fields    text[] NOT NULL DEFAULT '{}',
    display_order   integer NOT NULL DEFAULT 0,
    version         bigint NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now()
);

-- Names as listed in docs/product/insurance-data.md section 1. Descriptions
-- stay empty until the product owner supplies approved copy.
INSERT INTO insurance_categories (code, name_th, name_en, display_order) VALUES
    ('life', 'ประกันชีวิต', 'Life Insurance', 1),
    ('health', 'ประกันสุขภาพ', 'Health Insurance', 2),
    ('personal_accident', 'ประกันอุบัติเหตุ', 'Personal Accident', 3),
    ('critical_illness', 'ประกันโรคร้ายแรง', 'Critical Illness', 4);

-- Insurers (INS-03). No rows are seeded: real insurer data needs verified
-- usage rights first (OQ-11).
CREATE TABLE insurance_providers (
    id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    public_id           uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    slug                text NOT NULL UNIQUE
                        CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) <= 128),
    legal_name_th       text NOT NULL CHECK (btrim(legal_name_th) <> ''),
    legal_name_en       text NOT NULL CHECK (btrim(legal_name_en) <> ''),
    display_name_th     text NOT NULL CHECK (btrim(display_name_th) <> ''),
    display_name_en     text NOT NULL CHECK (btrim(display_name_en) <> ''),
    insurer_type        text NOT NULL CHECK (insurer_type IN ('life', 'non_life')),
    licence_ref         text, -- [VERIFY: official] OIC licence reference format
    website_url         text,
    contact_phone       text,
    contact_url         text,
    status              text NOT NULL DEFAULT 'active' CHECK (status IN ('active', 'inactive')),
    version             bigint NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_at          timestamptz NOT NULL DEFAULT now(),
    updated_at          timestamptz NOT NULL DEFAULT now()
);

-- Shared coverage types per category (INS-07, INS-09).
CREATE TABLE coverages (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    public_id       uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    category_id     bigint NOT NULL REFERENCES insurance_categories (id) ON DELETE RESTRICT,
    code            text NOT NULL CHECK (code ~ '^[a-z0-9_]+$' AND char_length(code) <= 64),
    name_th         text NOT NULL CHECK (btrim(name_th) <> ''),
    name_en         text NOT NULL CHECK (btrim(name_en) <> ''),
    explanation_th  text NOT NULL DEFAULT '',
    explanation_en  text NOT NULL DEFAULT '',
    unit            text NOT NULL
                    CHECK (unit IN ('amount_thb', 'amount_thb_per_day', 'count', 'percent', 'text')),
    display_order   integer NOT NULL DEFAULT 0,
    version         bigint NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    UNIQUE (category_id, code)
);

-- Master source records (INS-16, INS-32). Never read by public endpoints.
CREATE TABLE product_sources (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    public_id       uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    source_type     text NOT NULL
                    CHECK (source_type IN ('brochure', 'policy_wording', 'rate_table', 'insurer_website', 'oic_document')),
    title           text NOT NULL CHECK (btrim(title) <> ''),
    url             text,
    document_ref    text,
    publisher       text NOT NULL CHECK (btrim(publisher) <> ''),
    document_date   date NOT NULL,
    retrieved_at    date NOT NULL,
    stored_copy_ref text, -- OQ-14
    version         bigint NOT NULL DEFAULT 1 CHECK (version >= 1),
    created_at      timestamptz NOT NULL DEFAULT now(),
    updated_at      timestamptz NOT NULL DEFAULT now(),
    CHECK (url IS NOT NULL OR document_ref IS NOT NULL)
);

-- Admin working state of a product. Public endpoints read only slug and
-- published_revision_id from this table (INS-29).
CREATE TABLE insurance_products (
    id                      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    public_id               uuid NOT NULL DEFAULT gen_random_uuid() UNIQUE,
    slug                    text NOT NULL UNIQUE
                            CHECK (slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(slug) <= 128),
    category_id             bigint NOT NULL REFERENCES insurance_categories (id) ON DELETE RESTRICT,
    provider_id             bigint NOT NULL REFERENCES insurance_providers (id) ON DELETE RESTRICT,
    name_th                 text NOT NULL DEFAULT '',
    name_en                 text NOT NULL DEFAULT '',
    summary_th              text NOT NULL DEFAULT '',
    summary_en              text NOT NULL DEFAULT '',
    is_en_translation       boolean NOT NULL DEFAULT true, -- INS-28
    insurer_product_code    text,
    policy_term_years       integer CHECK (policy_term_years IS NULL OR policy_term_years > 0),
    premium_term_years      integer CHECK (premium_term_years IS NULL OR premium_term_years > 0),
    entry_age_min           integer CHECK (entry_age_min IS NULL OR entry_age_min BETWEEN 0 AND 120),
    entry_age_max           integer CHECK (entry_age_max IS NULL OR entry_age_max BETWEEN 0 AND 120),
    age_basis               text NOT NULL DEFAULT 'last_birthday'
                            CHECK (age_basis IN ('last_birthday', 'next_birthday')),
    max_renewal_age         integer,
    waiting_period_days     integer CHECK (waiting_period_days IS NULL OR waiting_period_days >= 0),
    payment_frequencies     text[] NOT NULL DEFAULT '{annual}'
                            CHECK (payment_frequencies <@ ARRAY['annual', 'semi_annual', 'quarterly', 'monthly']::text[]),
    status                  text NOT NULL DEFAULT 'draft'
                            CHECK (status IN ('draft', 'published', 'suspended', 'retired')),
    effective_from          date,
    effective_to            date CHECK (effective_to IS NULL OR effective_to >= effective_from),
    -- Changes only when published content changes (INS-20).
    last_updated_at         date,
    working_version         bigint NOT NULL DEFAULT 1 CHECK (working_version >= 1),
    published_revision_id   bigint,
    created_at              timestamptz NOT NULL DEFAULT now(),
    updated_at              timestamptz NOT NULL DEFAULT now(),
    -- Both entry-age bounds are set, or neither.
    CHECK ((entry_age_min IS NULL) = (entry_age_max IS NULL)),
    CHECK (entry_age_max IS NULL OR entry_age_max >= entry_age_min),
    -- Range-checked even when entry_age_max is NULL (three-valued logic).
    CHECK (max_renewal_age IS NULL OR (
        max_renewal_age BETWEEN 0 AND 120
        AND (entry_age_max IS NULL OR max_renewal_age >= entry_age_max)
    )),
    CHECK (status = 'draft' OR published_revision_id IS NOT NULL)
);

-- Immutable published revisions (INS-21). snapshot holds everything public
-- endpoints show; category_code and provider_slug are frozen copies so that
-- public filters never read live category or provider rows.
CREATE TABLE product_revisions (
    id                      bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    product_id              bigint NOT NULL REFERENCES insurance_products (id) ON DELETE RESTRICT,
    revision_number         bigint NOT NULL CHECK (revision_number >= 1),
    source_working_version  bigint NOT NULL CHECK (source_working_version >= 1),
    status                  text NOT NULL CHECK (status IN ('published', 'suspended', 'retired')),
    category_code           text NOT NULL REFERENCES insurance_categories (code) ON DELETE RESTRICT,
    provider_slug           text NOT NULL
                            CHECK (provider_slug ~ '^[a-z0-9]+(-[a-z0-9]+)*$' AND char_length(provider_slug) <= 128),
    effective_from          date NOT NULL,
    effective_to            date CHECK (effective_to IS NULL OR effective_to >= effective_from),
    last_updated_at         date NOT NULL,
    snapshot_schema_version integer NOT NULL DEFAULT 1 CHECK (snapshot_schema_version = 1),
    snapshot                jsonb NOT NULL CHECK (jsonb_typeof(snapshot) = 'object'),
    change_note             text NOT NULL CHECK (btrim(change_note) <> ''),
    -- Nullable until the admin_users table and its foreign key arrive with
    -- OQ-07 (M17).
    admin_user_id           bigint,
    created_at              timestamptz NOT NULL DEFAULT now(),
    UNIQUE (product_id, revision_number),
    UNIQUE (id, product_id)
);

-- A product can only point at one of its own revisions.
ALTER TABLE insurance_products
    ADD CONSTRAINT fk_insurance_products_published_revision
    FOREIGN KEY (published_revision_id, id)
    REFERENCES product_revisions (id, product_id) ON DELETE RESTRICT;

CREATE INDEX idx_product_revisions_category_code ON product_revisions (category_code);
CREATE INDEX idx_product_revisions_provider_slug ON product_revisions (provider_slug);

-- Working child tables: admin-only, copied into a revision snapshot on
-- publish.
CREATE TABLE product_source_links (
    product_id  bigint NOT NULL REFERENCES insurance_products (id) ON DELETE CASCADE,
    source_id   bigint NOT NULL REFERENCES product_sources (id) ON DELETE RESTRICT,
    PRIMARY KEY (product_id, source_id)
);
CREATE INDEX idx_product_source_links_source ON product_source_links (source_id);

CREATE TABLE product_coverages (
    id                  bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    product_id          bigint NOT NULL REFERENCES insurance_products (id) ON DELETE CASCADE,
    coverage_id         bigint NOT NULL REFERENCES coverages (id) ON DELETE RESTRICT,
    limit_satang        bigint CHECK (limit_satang IS NULL OR limit_satang >= 0),
    limit_value         numeric(12, 2), -- 'count' or 'percent' units only; never money
    limit_text_th       text,
    limit_text_en       text,
    basis               text CHECK (basis IS NULL OR basis IN ('per_event', 'per_year', 'per_day', 'lifetime')),
    sub_limit_satang    bigint CHECK (sub_limit_satang IS NULL OR sub_limit_satang >= 0),
    copay_bps           integer CHECK (copay_bps IS NULL OR copay_bps BETWEEN 0 AND 10000),
    deductible_satang   bigint CHECK (deductible_satang IS NULL OR deductible_satang >= 0),
    source_id           bigint NOT NULL REFERENCES product_sources (id) ON DELETE RESTRICT,
    notes_th            text NOT NULL DEFAULT '',
    notes_en            text NOT NULL DEFAULT '',
    UNIQUE (product_id, coverage_id)
);
CREATE INDEX idx_product_coverages_source ON product_coverages (source_id);

CREATE TABLE product_exclusions (
    id              bigint GENERATED ALWAYS AS IDENTITY PRIMARY KEY,
    product_id      bigint NOT NULL REFERENCES insurance_products (id) ON DELETE CASCADE,
    standard_code   text,
    summary_th      text NOT NULL CHECK (btrim(summary_th) <> ''),
    summary_en      text NOT NULL CHECK (btrim(summary_en) <> ''),
    is_summary      boolean NOT NULL DEFAULT true,
    source_id       bigint NOT NULL REFERENCES product_sources (id) ON DELETE RESTRICT,
    display_order   integer NOT NULL DEFAULT 0
);
CREATE INDEX idx_product_exclusions_product ON product_exclusions (product_id);
CREATE INDEX idx_product_exclusions_source ON product_exclusions (source_id);
