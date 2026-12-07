package catalog

import (
	"encoding/json"
	"errors"
	"time"
)

// SnapshotSchemaVersion is the only snapshot layout this code reads. The
// database also enforces it (product_revisions.snapshot_schema_version).
const SnapshotSchemaVersion = 1

const dateLayout = "2006-01-02"

// errInvalidSnapshot is returned for a stored snapshot this code can't
// read. It is a fixed-text internal error: the snapshot bytes never reach a
// response or log.
var errInvalidSnapshot = errors.New("catalog: invalid product snapshot")

// ProductSnapshotV1 is the product content frozen in
// product_revisions.snapshot when a revision is published (INS-21). The
// category code and provider slug are frozen in their own revision columns,
// not here. Members unknown to this version are ignored, so later
// milestones can add members (M14 conditions, M15 tax eligibility) without
// breaking older readers.
type ProductSnapshotV1 struct {
	SchemaVersion      int                 `json:"schema_version"`
	Provider           SnapshotProvider    `json:"provider"`
	Name               LocalizedText       `json:"name"`
	Summary            LocalizedText       `json:"summary"`
	IsENTranslation    bool                `json:"is_en_translation"`
	InsurerProductCode *string             `json:"insurer_product_code"`
	PolicyTermYears    *int                `json:"policy_term_years"`
	PremiumTermYears   *int                `json:"premium_term_years"`
	EntryAge           SnapshotEntryAge    `json:"entry_age"`
	MaxRenewalAge      *int                `json:"max_renewal_age"`
	WaitingPeriodDays  *int                `json:"waiting_period_days"`
	PaymentFrequencies []string            `json:"payment_frequencies"`
	Coverages          []SnapshotCoverage  `json:"coverages"`
	Exclusions         []SnapshotExclusion `json:"exclusions"`
	Sources            []SnapshotSource    `json:"sources"`
}

// SnapshotProvider is the insurer as it was at publish time.
type SnapshotProvider struct {
	Name    LocalizedText   `json:"name"`
	Contact SnapshotContact `json:"contact"`
}

// SnapshotContact is the insurer's public contact channel at publish time.
type SnapshotContact struct {
	Phone *string `json:"phone"`
	URL   *string `json:"url"`
}

// SnapshotEntryAge is the entry-age range at publish time.
type SnapshotEntryAge struct {
	Min   *int   `json:"min"`
	Max   *int   `json:"max"`
	Basis string `json:"basis"`
}

// SnapshotCoverage is one product coverage row with its coverage type's
// code, name and unit copied in.
type SnapshotCoverage struct {
	Code             string         `json:"code"`
	Name             LocalizedText  `json:"name"`
	Unit             string         `json:"unit"`
	LimitSatang      *int64         `json:"limit_satang"`
	LimitValue       *string        `json:"limit_value"`
	LimitText        *LocalizedText `json:"limit_text"`
	Basis            *string        `json:"basis"`
	SubLimitSatang   *int64         `json:"sub_limit_satang"`
	CopayBPS         *int           `json:"copay_bps"`
	DeductibleSatang *int64         `json:"deductible_satang"`
	Notes            LocalizedText  `json:"notes"`
}

// SnapshotExclusion is one exclusion at publish time.
type SnapshotExclusion struct {
	StandardCode *string       `json:"standard_code"`
	Summary      LocalizedText `json:"summary"`
	IsSummary    bool          `json:"is_summary"`
}

// SnapshotSource is a copy of a cited source's master metadata and its
// version at publish time (INS-32).
type SnapshotSource struct {
	Type         string  `json:"type"`
	Title        string  `json:"title"`
	URL          *string `json:"url"`
	DocumentRef  *string `json:"document_ref"`
	Publisher    string  `json:"publisher"`
	DocumentDate string  `json:"document_date"`
	RetrievedAt  string  `json:"retrieved_at"`
	Version      int64   `json:"version"`
}

// decodeSnapshot parses and checks a stored snapshot. Any problem returns
// errInvalidSnapshot, which the API reports as 500 internal_error.
func decodeSnapshot(data []byte) (ProductSnapshotV1, error) {
	var s ProductSnapshotV1
	if err := json.Unmarshal(data, &s); err != nil {
		return ProductSnapshotV1{}, errInvalidSnapshot
	}
	if s.SchemaVersion != SnapshotSchemaVersion {
		return ProductSnapshotV1{}, errInvalidSnapshot
	}
	for _, src := range s.Sources {
		if !validDate(src.DocumentDate) || !validDate(src.RetrievedAt) {
			return ProductSnapshotV1{}, errInvalidSnapshot
		}
	}
	return s, nil
}

func validDate(s string) bool {
	_, err := time.Parse(dateLayout, s)
	return err == nil
}
