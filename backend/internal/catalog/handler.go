package catalog

import (
	"errors"
	"net/http"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/Nichax-sk/safeinsiam/internal/httpapi"
	"github.com/Nichax-sk/safeinsiam/internal/pagination"
)

// Route paths, relative to /api/v1.
const (
	PathCategories = "/categories"
	PathProducts   = "/products"
	PathProduct    = "/products/:slug"
)

// cachePublic is the Cache-Control of successful catalog reads (OQ-18):
// cacheable for five minutes, so a newly published change can take up to
// five minutes to appear. Error responses get no-store from
// httpapi.WriteError, including the router's 404 and 405.
const cachePublic = "public, max-age=300"

// categoryCodes are the four MVP categories (INS-01).
var categoryCodes = map[string]bool{
	"life": true, "health": true, "personal_accident": true, "critical_illness": true,
}

// bangkok is Thailand's time zone (UTC+7, no daylight saving time). A fixed
// zone avoids depending on the host's time zone database.
var bangkok = time.FixedZone("Asia/Bangkok", 7*60*60)

// Handler serves the public catalog routes.
type Handler struct {
	reader Reader
	now    func() time.Time
}

// NewHandler returns a Handler reading from reader.
func NewHandler(reader Reader) *Handler {
	return &Handler{reader: reader, now: time.Now}
}

// Register adds the catalog routes to the /api/v1 group.
func (h *Handler) Register(v1 gin.IRoutes) {
	v1.GET(PathCategories, h.listCategories)
	v1.GET(PathProducts, h.listProducts)
	v1.GET(PathProduct, h.getProduct)
}

// today is the current date in Asia/Bangkok, the day effective dates are
// compared against (INS-23).
func (h *Handler) today() string {
	return h.now().In(bangkok).Format(dateLayout)
}

func (h *Handler) listCategories(c *gin.Context) {
	items, err := h.reader.ListCategories(c.Request.Context())
	if err != nil {
		httpapi.WriteError(c, httpapi.DatabaseError(err))
		return
	}
	writeOK(c, pagination.NewPage(items, nil))
}

func (h *Handler) listProducts(c *gin.Context) {
	filter, err := parseProductQuery(c)
	if err != nil {
		httpapi.WriteError(c, err)
		return
	}
	limit := filter.Limit
	// One extra row tells whether another page exists.
	filter.Limit = limit + 1

	records, err := h.reader.ListPublishedProducts(c.Request.Context(), filter, h.today())
	if err != nil {
		httpapi.WriteError(c, httpapi.DatabaseError(err))
		return
	}

	var next *string
	if len(records) > limit {
		records = records[:limit]
		cursor := pagination.EncodeSlugCursor(records[limit-1].Slug)
		next = &cursor
	}

	items := make([]ProductSummaryDTO, 0, len(records))
	for _, rec := range records {
		snap, err := decodeSnapshot(rec.Snapshot)
		if err != nil {
			httpapi.WriteError(c, err)
			return
		}
		items = append(items, summaryDTO(rec, snap))
	}
	writeOK(c, pagination.NewPage(items, next))
}

func (h *Handler) getProduct(c *gin.Context) {
	slug := c.Param("slug")
	// No product can have a malformed slug; answer as for any unknown one.
	if !pagination.ValidSlug(slug) {
		httpapi.WriteError(c, httpapi.NewError(httpapi.CodeNotFound, ""))
		return
	}

	rec, err := h.reader.GetPublishedProduct(c.Request.Context(), slug, h.today())
	if err != nil {
		httpapi.WriteError(c, httpapi.DatabaseError(err))
		return
	}
	snap, err := decodeSnapshot(rec.Snapshot)
	if err != nil {
		httpapi.WriteError(c, err)
		return
	}
	writeOK(c, detailDTO(rec, snap))
}

// parseProductQuery validates the list query parameters and reports every
// invalid one. Unknown parameters are ignored.
func parseProductQuery(c *gin.Context) (ProductFilter, error) {
	query := c.Request.URL.Query()
	var (
		filter  ProductFilter
		details []httpapi.Detail
	)
	bad := func(field, code string) {
		details = append(details, httpapi.Detail{Field: field, Code: code})
	}

	// single returns the parameter's only value; ok is false when it was
	// sent more than once.
	single := func(name string) (value string, present, ok bool) {
		values, present := query[name]
		if !present {
			return "", false, true
		}
		if len(values) != 1 {
			return "", true, false
		}
		return values[0], true, true
	}

	if v, present, ok := single("category"); !ok || (present && !categoryCodes[v]) {
		bad("category", pagination.CodeInvalidValue)
	} else {
		filter.Category = v
	}

	if v, present, ok := single("provider"); !ok || (present && !pagination.ValidSlug(v)) {
		bad("provider", pagination.CodeInvalidValue)
	} else {
		filter.Provider = v
	}

	if v, present, ok := single("limit"); !ok {
		bad("limit", pagination.CodeInvalidValue)
	} else if n, err := pagination.ParseLimit(v, present); err != nil {
		details = append(details, detailsOf(err)...)
	} else {
		filter.Limit = n
	}

	if v, present, ok := single("cursor"); !ok {
		bad("cursor", pagination.CodeInvalidValue)
	} else if present {
		slug, err := pagination.DecodeSlugCursor(v)
		if err != nil {
			details = append(details, detailsOf(err)...)
		} else {
			filter.AfterSlug = slug
		}
	}

	if len(details) > 0 {
		return ProductFilter{}, httpapi.NewError(httpapi.CodeValidationFailed, "", details...)
	}
	return filter, nil
}

// detailsOf returns the details of a pagination validation error.
func detailsOf(err error) []httpapi.Detail {
	var apiErr *httpapi.Error
	if errors.As(err, &apiErr) && apiErr != nil {
		return apiErr.Details
	}
	return nil
}

func writeOK(c *gin.Context, body any) {
	c.Header("Cache-Control", cachePublic)
	httpapi.WriteJSON(c, http.StatusOK, body)
}

func summaryDTO(rec ProductRecord, s ProductSnapshotV1) ProductSummaryDTO {
	return ProductSummaryDTO{
		Slug:     rec.Slug,
		Category: rec.CategoryCode,
		Provider: ProviderRefDTO{Slug: rec.ProviderSlug, Name: s.Provider.Name},
		Name:     s.Name,
		Summary:  s.Summary,
		// Revision dates are scanned as midnight UTC; format them as-is.
		LastUpdatedAt: rec.LastUpdatedAt.UTC().Format(dateLayout),
		// No tax-eligibility data exists before M15 (TAX-02), and none is
		// inferred (INS-26).
		TaxEligibility: nil,
	}
}

func detailDTO(rec ProductRecord, s ProductSnapshotV1) ProductDetailDTO {
	d := ProductDetailDTO{
		ProductSummaryDTO:  summaryDTO(rec, s),
		IsENTranslation:    s.IsENTranslation,
		Coverages:          make([]CoverageDTO, 0, len(s.Coverages)),
		Exclusions:         make([]ExclusionDTO, 0, len(s.Exclusions)),
		Conditions:         []ConditionDTO{},
		PolicyTermYears:    s.PolicyTermYears,
		PremiumTermYears:   s.PremiumTermYears,
		EntryAge:           EntryAgeDTO{Min: s.EntryAge.Min, Max: s.EntryAge.Max, Basis: s.EntryAge.Basis},
		WaitingPeriodDays:  s.WaitingPeriodDays,
		PaymentFrequencies: s.PaymentFrequencies,
		EffectiveFrom:      rec.EffectiveFrom.UTC().Format(dateLayout),
		Sources:            make([]SourceDTO, 0, len(s.Sources)),
		Contact:            ContactDTO{Phone: s.Provider.Contact.Phone, URL: s.Provider.Contact.URL},
		PublishedRevision:  rec.RevisionNumber,
		Disclaimer:         nil,
	}
	if d.PaymentFrequencies == nil {
		d.PaymentFrequencies = []string{}
	}
	if rec.EffectiveTo != nil {
		to := rec.EffectiveTo.UTC().Format(dateLayout)
		d.EffectiveTo = &to
	}
	for _, cv := range s.Coverages {
		d.Coverages = append(d.Coverages, CoverageDTO{
			Code: cv.Code,
			Name: cv.Name,
			Limit: CoverageLimitDTO{
				Unit:             cv.Unit,
				AmountSatang:     cv.LimitSatang,
				Value:            cv.LimitValue,
				Text:             cv.LimitText,
				SubLimitSatang:   cv.SubLimitSatang,
				CopayBPS:         cv.CopayBPS,
				DeductibleSatang: cv.DeductibleSatang,
			},
			Basis: cv.Basis,
			Notes: cv.Notes,
		})
	}
	for _, ex := range s.Exclusions {
		d.Exclusions = append(d.Exclusions, ExclusionDTO{Summary: ex.Summary, IsSummary: ex.IsSummary})
	}
	for _, src := range s.Sources {
		d.Sources = append(d.Sources, SourceDTO{
			Type:         src.Type,
			Title:        src.Title,
			URL:          src.URL,
			DocumentRef:  src.DocumentRef,
			Publisher:    src.Publisher,
			DocumentDate: src.DocumentDate,
			RetrievedAt:  src.RetrievedAt,
		})
	}
	return d
}
