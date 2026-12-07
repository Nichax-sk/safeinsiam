// Package catalog serves the public, read-only insurance catalog (M13):
// GET /api/v1/categories, GET /api/v1/products and
// GET /api/v1/products/{slug}.
//
// Public product data comes only from each product's latest published
// revision (product_revisions): its frozen category_code, provider_slug,
// dates and snapshot. The admin working rows are never read (INS-29, OQ-17),
// and neither are live provider or source records (INS-32).
package catalog

// LocalizedText is a text in both languages (OQ-16, v1-contract.md 1.2).
type LocalizedText struct {
	TH string `json:"th"`
	EN string `json:"en"`
}

// CategoryDTO is one item of GET /api/v1/categories.
type CategoryDTO struct {
	Code        string        `json:"code"`
	Name        LocalizedText `json:"name"`
	Description LocalizedText `json:"description"`
	// InputFields is empty until OQ-13 decides the rating factors (M14).
	InputFields []string `json:"input_fields"`
}

// ProviderRefDTO names a product's insurer, as frozen in the revision.
type ProviderRefDTO struct {
	Slug string        `json:"slug"`
	Name LocalizedText `json:"name"`
}

// TaxEligibilityDTO is a product's tax-eligibility summary. Products have
// no tax-eligibility data until M15 (TAX-02), so the API returns null.
type TaxEligibilityDTO struct {
	TaxYear                    int     `json:"tax_year"`
	Status                     string  `json:"status"`
	DeductionCategory          *string `json:"deduction_category"`
	VerifiedAgainstRuleVersion *string `json:"verified_against_rule_version"`
}

// ProductSummaryDTO is one item of GET /api/v1/products.
type ProductSummaryDTO struct {
	Slug          string         `json:"slug"`
	Category      string         `json:"category"`
	Provider      ProviderRefDTO `json:"provider"`
	Name          LocalizedText  `json:"name"`
	Summary       LocalizedText  `json:"summary"`
	LastUpdatedAt string         `json:"last_updated_at"`
	// TaxEligibility is object or null, never omitted.
	TaxEligibility *TaxEligibilityDTO `json:"tax_eligibility"`
}

// EntryAgeDTO is the entry-age range and how age is counted.
type EntryAgeDTO struct {
	Min   *int   `json:"min"`
	Max   *int   `json:"max"`
	Basis string `json:"basis"`
}

// CoverageLimitDTO is what a coverage pays. Money is integer satang.
type CoverageLimitDTO struct {
	Unit             string         `json:"unit"`
	AmountSatang     *int64         `json:"amount_satang"`
	Value            *string        `json:"value"`
	Text             *LocalizedText `json:"text"`
	SubLimitSatang   *int64         `json:"sub_limit_satang"`
	CopayBPS         *int           `json:"copay_bps"`
	DeductibleSatang *int64         `json:"deductible_satang"`
}

// CoverageDTO is one coverage row of a product.
type CoverageDTO struct {
	Code  string           `json:"code"`
	Name  LocalizedText    `json:"name"`
	Limit CoverageLimitDTO `json:"limit"`
	Basis *string          `json:"basis"`
	Notes LocalizedText    `json:"notes"`
}

// ExclusionDTO is one exclusion; IsSummary marks SafeInSiam summaries
// (INS-10).
type ExclusionDTO struct {
	Summary   LocalizedText `json:"summary"`
	IsSummary bool          `json:"is_summary"`
}

// ConditionDTO is a premium condition. Conditions arrive with the rate
// tables in M14, so the list is always empty in M13.
type ConditionDTO struct {
	Kind        string        `json:"kind"`
	Description LocalizedText `json:"description"`
}

// SourceDTO is source metadata as frozen in the revision (INS-32).
type SourceDTO struct {
	Type         string  `json:"type"`
	Title        string  `json:"title"`
	URL          *string `json:"url"`
	DocumentRef  *string `json:"document_ref"`
	Publisher    string  `json:"publisher"`
	DocumentDate string  `json:"document_date"`
	RetrievedAt  string  `json:"retrieved_at"`
}

// ContactDTO is the insurer's external contact channel, as frozen in the
// revision. SafeInSiam collects no contact data (OQ-03; quote requests stay
// blocked pending legal and PDPA review).
type ContactDTO struct {
	Phone *string `json:"phone"`
	URL   *string `json:"url"`
}

// DisclaimerDTO is a bilingual disclaimer (SEC-07).
type DisclaimerDTO struct {
	Code string `json:"code"`
	TH   string `json:"th"`
	EN   string `json:"en"`
}

// ProductDetailDTO is the body of GET /api/v1/products/{slug}.
type ProductDetailDTO struct {
	ProductSummaryDTO

	IsENTranslation    bool           `json:"is_en_translation"`
	Coverages          []CoverageDTO  `json:"coverages"`
	Exclusions         []ExclusionDTO `json:"exclusions"`
	Conditions         []ConditionDTO `json:"conditions"`
	PolicyTermYears    *int           `json:"policy_term_years"`
	PremiumTermYears   *int           `json:"premium_term_years"`
	EntryAge           EntryAgeDTO    `json:"entry_age"`
	WaitingPeriodDays  *int           `json:"waiting_period_days"`
	PaymentFrequencies []string       `json:"payment_frequencies"`
	EffectiveFrom      string         `json:"effective_from"`
	EffectiveTo        *string        `json:"effective_to"`
	Sources            []SourceDTO    `json:"sources"`
	Contact            ContactDTO     `json:"contact"`
	PublishedRevision  int64          `json:"published_revision"`
	// Disclaimer is null until the SEC-07 texts are finalised with legal
	// review. M13 responses carry no premium or tax figures.
	Disclaimer *DisclaimerDTO `json:"disclaimer"`
}
