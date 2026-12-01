package compat

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"go.uber.org/zap"
	"sml-api-bybos/internal/api"
	"sml-api-bybos/internal/db"
	"sml-api-bybos/internal/middleware"
	"sml-api-bybos/internal/models"
	"sml-api-bybos/internal/setproducts"
	"sml-api-bybos/internal/smlactor"
)

const (
	documentProfileV1             = "sml-document-v1"
	salesProfileContractRevision  = "sml-sales-document-profile-v2-20260903"
	maxDocumentRequestBytes       = int64(2 << 20)
	maxDocumentItems              = 500
	maxProfileTextRunes           = 255
	sourceDocumentLockWaitSeconds = 3
)

type tenantERPOptions struct {
	GLProcessRealtime    int `json:"gl_process_realtime"`
	InventoryGLPost      int `json:"inventory_gl_post"`
	DisableICCostProcess int `json:"disable_ic_cost_process"`
}

type WriteHandler struct {
	dbm            *db.Manager
	log            *zap.Logger
	logCacheMu     sync.Mutex
	logCache       map[string]erpLogCacheEntry
	loadERPOptions func(context.Context, string) (*tenantERPOptions, error)
}

func NewWriteHandler(dbm *db.Manager, log *zap.Logger) *WriteHandler {
	return &WriteHandler{
		dbm:      dbm,
		log:      log,
		logCache: make(map[string]erpLogCacheEntry),
	}
}

type docRoute struct {
	name      string
	transFlag int
	transType int
	itemKey   string
	partyKind string
	// menuTitle is the Thai SML menu title; menu_name is written as
	// smlactor.MenuName(app, menuTitle), e.g. "NEXFLOW - ใบสั่งขาย".
	menuTitle string
}

var (
	routeSaleOrder = docRoute{
		name: "saleorder", transFlag: models.TransFlagSaleOrder,
		transType: models.TransTypeSale, itemKey: "items", partyKind: "customer",
		menuTitle: "ใบสั่งขาย",
	}
	routeSaleOrderCancel = docRoute{
		name: "saleordercancel", transFlag: models.TransFlagSaleOrderCancel,
		transType: models.TransTypeSale, itemKey: "details", partyKind: "customer",
		menuTitle: "",
	}
	routeSaleInvoice = docRoute{
		name: "saleinvoice", transFlag: models.TransFlagSaleInvoice,
		transType: models.TransTypeSale, itemKey: "details", partyKind: "customer",
		menuTitle: "ขายสินค้าและบริการ",
	}
	routeSaleInvoiceCancel = docRoute{
		name: "saleinvoicecancel", transFlag: models.TransFlagSaleInvoiceCancel,
		transType: models.TransTypeSale, itemKey: "", partyKind: "customer",
		menuTitle: "ยกเลิกขายสินค้าและบริการ",
	}
	routeCreditNote = docRoute{
		name: "creditnote", transFlag: models.TransFlagCreditNote,
		transType: models.TransTypeSale, itemKey: "details", partyKind: "customer",
		menuTitle: "รับคืนสินค้า/ลดหนี้",
	}
	routePurchaseOrder = docRoute{
		name: "purchaseorder", transFlag: models.TransFlagPurchaseOrder,
		transType: models.TransTypePurchase, itemKey: "items", partyKind: "supplier",
		menuTitle: "ใบสั่งซื้อ",
	}
)

type erpLogCacheEntry struct {
	checkedAt time.Time
	available bool
	message   string
}

type erpLogResult struct {
	Status  string `json:"log_status"`
	Warning string `json:"log_warning,omitempty"`
}

type docPayload struct {
	DocumentProfileVersion   string       `json:"document_profile_version"`
	CancelType               int          `json:"cancel_type,omitempty"`
	MarketplacePhysicalGoods bool         `json:"marketplace_physical_goods"`
	ShipmentApplicability    string       `json:"shipment_applicability"`
	Shipment                 *docShipment `json:"shipment,omitempty"`
	CreatorCode              string       `json:"creator_code"`
	CashierCode              string       `json:"cashier_code"`
	CurrencyCode             string       `json:"currency_code"`
	ExchangeRateDecimal      string       `json:"exchange_rate_decimal"`
	DocNo                    string       `json:"doc_no"`
	DocDate                  string       `json:"doc_date"`
	DocTime                  string       `json:"doc_time"`
	DocRef                   string       `json:"doc_ref"`
	DocRefDate               string       `json:"doc_ref_date"`
	DocFormatCode            string       `json:"doc_format_code"`
	CustCode                 string       `json:"cust_code"`
	SupplierName             string       `json:"supplier_name"`
	SaleCode                 string       `json:"sale_code"`
	BranchCode               string       `json:"branch_code"`
	WHCode                   string       `json:"wh_code"`
	ShelfCode                string       `json:"shelf_code"`
	WHFrom                   string       `json:"wh_from"`
	LocationFrom             string       `json:"location_from"`
	SaleType                 int          `json:"sale_type"`
	BuyType                  int          `json:"buy_type"`
	VATType                  int          `json:"vat_type"`
	VATRate                  float64      `json:"vat_rate"`
	VATRateDecimal           string       `json:"vat_rate_decimal"`
	TotalValue               float64      `json:"total_value"`
	TotalDiscount            float64      `json:"total_discount"`
	TotalBeforeVAT           float64      `json:"total_before_vat"`
	TotalVATValue            float64      `json:"total_vat_value"`
	TotalExceptVAT           float64      `json:"total_except_vat"`
	TotalAfterVAT            float64      `json:"total_after_vat"`
	TotalAmount              float64      `json:"total_amount"`
	TotalValueDecimal        string       `json:"total_value_decimal"`
	TotalDiscountDecimal     string       `json:"total_discount_decimal"`
	TotalBeforeVATDecimal    string       `json:"total_before_vat_decimal"`
	TotalVATValueDecimal     string       `json:"total_vat_value_decimal"`
	TotalExceptVATDecimal    string       `json:"total_except_vat_decimal"`
	TotalAfterVATDecimal     string       `json:"total_after_vat_decimal"`
	TotalAmountDecimal       string       `json:"total_amount_decimal"`
	InquiryType              int          `json:"inquiry_type"`
	Remark                   string       `json:"remark"`
	Remark2                  string       `json:"remark_2"`
	Remark5                  string       `json:"remark_5"`
	UserRequest              string       `json:"user_request"`
	ActorEmail               string       `json:"actor_email,omitempty"`
	SourceApp                string       `json:"source_app,omitempty"`
	ExpandSetItems           bool         `json:"expand_set_items"`
	Items                    []docItem    `json:"items"`
	Details                  []docItem    `json:"details"`
	ProfilePayloadHash       string       `json:"-"`
}

type updateCreditorPayload struct {
	CustCode            string `json:"cust_code"`
	SupplierName        string `json:"supplier_name"`
	ExpectedOldCustCode string `json:"expected_old_cust_code"`
}

type updateCreditorResult struct {
	DocNo             string `json:"doc_no"`
	OldCustCode       string `json:"old_cust_code"`
	NewCustCode       string `json:"new_cust_code"`
	SupplierName      string `json:"supplier_name,omitempty"`
	UpdatedDetailRows int64  `json:"updated_detail_rows"`
	Changed           bool   `json:"changed"`
	LogStatus         string `json:"log_status,omitempty"`
	LogWarning        string `json:"log_warning,omitempty"`
}

type updateDocRefPayload struct {
	DocRef            string `json:"doc_ref"`
	ExpectedOldDocRef string `json:"expected_old_doc_ref"`
	ExpectedRemark5   string `json:"expected_remark_5"`
	DryRun            bool   `json:"dry_run"`
}

type updateDocRefResult struct {
	DocNo             string `json:"doc_no"`
	OldDocRef         string `json:"old_doc_ref"`
	NewDocRef         string `json:"new_doc_ref"`
	OldRemark5        string `json:"old_remark_5,omitempty"`
	UpdatedDetailRows int64  `json:"updated_detail_rows"`
	Changed           bool   `json:"changed"`
	DryRun            bool   `json:"dry_run"`
	LogStatus         string `json:"log_status,omitempty"`
	LogWarning        string `json:"log_warning,omitempty"`
}

type docItem struct {
	DocRef                  string  `json:"doc_ref"`
	RefDocNo                string  `json:"ref_doc_no,omitempty"`
	RefLineNumber           int     `json:"ref_line_number,omitempty"`
	RefRow                  *int    `json:"ref_row,omitempty"`
	DocRefType              int     `json:"doc_ref_type,omitempty"`
	BranchCode              string  `json:"branch_code,omitempty"`
	ItemCode                string  `json:"item_code"`
	ItemName                string  `json:"item_name"`
	LineNumber              int     `json:"line_number"`
	IsPremium               int     `json:"is_permium"`
	IsGetPrice              int     `json:"is_get_price"`
	UnitCode                string  `json:"unit_code"`
	WHCode                  string  `json:"wh_code"`
	ShelfCode               string  `json:"shelf_code"`
	WHCode2                 string  `json:"wh_code_2"`
	ShelfCode2              string  `json:"shelf_code_2"`
	Qty                     float64 `json:"qty"`
	Price                   float64 `json:"price"`
	PriceExcludeVAT         float64 `json:"price_exclude_vat"`
	DiscountAmount          float64 `json:"discount_amount"`
	SumAmount               float64 `json:"sum_amount"`
	VATAmount               float64 `json:"vat_amount"`
	TotalVATValue           float64 `json:"total_vat_value"`
	TaxType                 int     `json:"tax_type"`
	VATType                 int     `json:"vat_type"`
	SumAmountExclVAT        float64 `json:"sum_amount_exclude_vat"`
	QtyDecimal              string  `json:"qty_decimal"`
	PriceDecimal            string  `json:"price_decimal"`
	PriceExcludeVATDecimal  string  `json:"price_exclude_vat_decimal"`
	DiscountAmountDecimal   string  `json:"discount_amount_decimal"`
	SumAmountDecimal        string  `json:"sum_amount_decimal"`
	VATAmountDecimal        string  `json:"vat_amount_decimal"`
	SumAmountExclVATDecimal string  `json:"sum_amount_exclude_vat_decimal"`
}

type docShipment struct {
	TransportName      string `json:"transport_name"`
	TransportAddress   string `json:"transport_address"`
	TransportTelephone string `json:"transport_telephone"`
}

type createProductUnit struct {
	UnitCode    string  `json:"unit_code"`
	UnitName    string  `json:"unit_name"`
	StandValue  float64 `json:"stand_value"`
	DivideValue float64 `json:"divide_value"`
}

type createProductPriceFormula struct {
	UnitCode      string `json:"unit_code"`
	SaleType      int    `json:"sale_type"`
	Price0        string `json:"price_0"`
	TaxType       int    `json:"tax_type"`
	PriceCurrency int    `json:"price_currency"`
}

type productWarehouseShelf struct {
	WHCode    string `json:"wh_code"`
	ShelfCode string `json:"shelf_code"`
}

const maxProductWarehouseShelves = 50

func parseProductWarehouseShelves(raw json.RawMessage) ([]productWarehouseShelf, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	var pairs []productWarehouseShelf
	if err := json.Unmarshal(raw, &pairs); err != nil || pairs == nil {
		return nil, fmt.Errorf("warehouse_shelves must be an array of warehouse and shelf codes")
	}
	if len(pairs) > maxProductWarehouseShelves {
		return nil, fmt.Errorf("warehouse_shelves supports at most %d pairs", maxProductWarehouseShelves)
	}
	seen := make(map[productWarehouseShelf]struct{}, len(pairs))
	for i, pair := range pairs {
		pair.WHCode = strings.TrimSpace(pair.WHCode)
		pair.ShelfCode = strings.TrimSpace(pair.ShelfCode)
		for _, code := range []string{pair.WHCode, pair.ShelfCode} {
			if code == "" || utf8.RuneCountInString(code) > 100 || strings.IndexFunc(code, unicode.IsControl) >= 0 {
				return nil, fmt.Errorf("warehouse_shelves[%d] requires valid wh_code and shelf_code", i)
			}
		}
		if _, exists := seen[pair]; exists {
			return nil, fmt.Errorf("warehouse_shelves[%d] duplicates another warehouse and shelf pair", i)
		}
		seen[pair] = struct{}{}
		pairs[i] = pair
	}
	return pairs, nil
}

type createProductPayload struct {
	Code             string                      `json:"code"`
	Name             string                      `json:"name"`
	NameEng          string                      `json:"name_eng"`
	NameEng2         string                      `json:"name_eng_2"`
	TaxType          int                         `json:"tax_type"`
	ItemType         int                         `json:"item_type"`
	UnitType         int                         `json:"unit_type"`
	UnitCost         string                      `json:"unit_cost"`
	UnitStandard     string                      `json:"unit_standard"`
	ItemCategory     string                      `json:"item_category"`
	CategoryName     string                      `json:"category_name"`
	GroupMain        string                      `json:"group_main"`
	GroupMainName    string                      `json:"group_main_name"`
	GroupSub         string                      `json:"group_sub"`
	PurchasePoint    int                         `json:"purchase_point"`
	Units            []createProductUnit         `json:"units"`
	PriceFormulas    []createProductPriceFormula `json:"price_formulas"`
	WarehouseShelves json.RawMessage             `json:"warehouse_shelves"`
}

func (h *WriteHandler) CreateSaleOrder(c *gin.Context) {
	h.createDocument(c, routeSaleOrder)
}

func (h *WriteHandler) CreateSaleInvoice(c *gin.Context) {
	h.createDocument(c, routeSaleInvoice)
}

func (h *WriteHandler) CreatePurchaseOrder(c *gin.Context) {
	h.createDocument(c, routePurchaseOrder)
}

func (h *WriteHandler) DocumentProfileCapabilities(c *gin.Context) {
	api.OK(c, gin.H{
		"capability":          "sml_document_profile",
		"contract_revision":   salesProfileContractRevision,
		"versions":            []string{documentProfileV1},
		"routes":              salesDocumentProfileRoutes(),
		"max_request_bytes":   maxDocumentRequestBytes,
		"max_items":           maxDocumentItems,
		"max_text_characters": maxProfileTextRunes,
		"profile_statuses":    []string{"pending", "complete", "needs_reconciliation", "terminal_failure"},
		"correlation_header":  middleware.CorrelationIDHeader,
	})
}

func salesDocumentProfileRoutes() []string {
	return []string{"creditnote", "saleinvoice", "saleinvoicecancel", "saleorder", "saleordercancel"}
}

// Capabilities is the single handshake used by Nexflow before Preview or
// automation Enable. It is intentionally tenant-independent: authentication
// still selects the tenant database on each document request.
func (h *WriteHandler) Capabilities(c *gin.Context) {
	data := gin.H{
		"contract_revision": salesProfileContractRevision,
		"document_profile": gin.H{
			"versions":            []string{documentProfileV1},
			"routes":              salesDocumentProfileRoutes(),
			"max_request_bytes":   maxDocumentRequestBytes,
			"max_input_items":     maxDocumentItems,
			"max_expanded_items":  maxDocumentItems,
			"max_expanded_bytes":  maxDocumentRequestBytes,
			"max_text_characters": maxProfileTextRunes,
		},
		"cancellation": gin.H{
			"full_document_only":       true,
			"source_lock_wait_seconds": sourceDocumentLockWaitSeconds,
		},
		"correlation_header": middleware.CorrelationIDHeader,
	}
	if tenant := strings.TrimSpace(c.GetString(middleware.TenantKey)); tenant != "" {
		reqCtx := context.Background()
		if c.Request != nil {
			reqCtx = c.Request.Context()
		}
		opts, err := h.fetchTenantERPOptions(reqCtx, tenant)
		if err != nil {
			if h.log != nil {
				h.log.Warn("load_erp_option_failed", zap.String("tenant", tenant), zap.Error(err))
			}
		} else if opts != nil {
			data["gl_process_realtime"] = opts.GLProcessRealtime
			data["inventory_gl_post"] = opts.InventoryGLPost
			data["disable_ic_cost_process"] = opts.DisableICCostProcess
		}
	}
	api.OK(c, data)
}

func (h *WriteHandler) fetchTenantERPOptions(ctx context.Context, tenant string) (*tenantERPOptions, error) {
	if h == nil || strings.TrimSpace(tenant) == "" {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	if h.loadERPOptions != nil {
		return h.loadERPOptions(ctx, tenant)
	}
	if h.dbm == nil {
		return nil, nil
	}
	pool, err := h.dbm.Get(ctx, tenant)
	if err != nil {
		return nil, err
	}
	var opts tenantERPOptions
	err = pool.QueryRow(ctx, `SELECT COALESCE(gl_process_realtime,0)::int, COALESCE(inventory_gl_post,0)::int, COALESCE(disable_ic_cost_process,0)::int FROM erp_option LIMIT 1`).Scan(
		&opts.GLProcessRealtime,
		&opts.InventoryGLPost,
		&opts.DisableICCostProcess,
	)
	if err != nil {
		return nil, err
	}
	return &opts, nil
}

func (h *WriteHandler) UpdatePurchaseOrderCreditor(c *gin.Context) {
	start := time.Now()
	docNo := strings.TrimSpace(c.Param("doc_no"))
	var p updateCreditorPayload
	if err := c.ShouldBindJSON(&p); err != nil {
		api.BadRequest(c, "invalid_json", "invalid creditor update payload", err.Error())
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "invalid_json")
		return
	}
	p.CustCode = strings.TrimSpace(p.CustCode)
	p.SupplierName = strings.TrimSpace(p.SupplierName)
	p.ExpectedOldCustCode = strings.TrimSpace(p.ExpectedOldCustCode)
	if docNo == "" {
		api.BadRequest(c, "validation_failed", "doc_no is required", nil)
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "validation_failed")
		return
	}
	if p.CustCode == "" {
		api.BadRequest(c, "validation_failed", "supplier code (cust_code) is required", nil)
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "validation_failed")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	pool := getPool(c, h.dbm)
	if pool == nil {
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "db_pool_error")
		return
	}

	result, err := updatePurchaseOrderCreditor(ctx, pool, docNo, p)
	if err != nil {
		var ae *appError
		if errors.As(err, &ae) {
			writeAppError(c, ae)
			h.logWrite(c, routePurchaseOrder, docNo, 0, start, ae.Code)
			return
		}
		api.Internal(c, "purchase_order_creditor_update_failed", "update purchase order creditor failed", err.Error())
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "purchase_order_creditor_update_failed")
		return
	}

	logResult := h.updateERPLogCreditor(c, docNo, routePurchaseOrder, p.CustCode, result.Changed)
	result.LogStatus = logResult.Status
	result.LogWarning = logResult.Warning
	api.OK(c, result)
	h.logWrite(c, routePurchaseOrder, docNo, int(result.UpdatedDetailRows)+1, start, "")
}

func (h *WriteHandler) createDocument(c *gin.Context, route docRoute) {
	start := time.Now()
	var p docPayload
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDocumentRequestBytes)
	if err := c.ShouldBindJSON(&p); err != nil {
		code := writeDocumentJSONError(c, "invalid request body", err)
		h.logWrite(c, route, p.DocNo, 0, start, code)
		return
	}
	items := p.Items
	if route.itemKey == "details" {
		items = p.Details
	}
	if err := normalizeAndValidate(&p, items, route); err != nil {
		api.BadRequest(c, "validation_failed", err.Error(), nil)
		h.logWrite(c, route, p.DocNo, 0, start, "validation_failed")
		return
	}
	if p.DocumentProfileVersion != "" {
		tenant := strings.TrimSpace(c.GetString(middleware.TenantKey))
		if tenant == "" {
			api.BadRequest(c, "tenant_required", "authenticated tenant context is required for document profile", nil)
			h.logWrite(c, route, p.DocNo, 0, start, "tenant_required")
			return
		}
		payloadHash, err := canonicalProfileHash(tenant, p, items, route)
		if err != nil {
			api.BadRequest(c, "profile_hash_failed", "canonical document profile could not be built", nil)
			h.logWrite(c, route, p.DocNo, 0, start, "profile_hash_failed")
			return
		}
		p.ProfilePayloadHash = payloadHash
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	pool := getPool(c, h.dbm)
	if pool == nil {
		h.logWrite(c, route, p.DocNo, 0, start, "db_pool_error")
		return
	}

	rows, existing, err := h.insertDocument(ctx, pool, c.GetString(middleware.TenantKey), p, items, route)
	if err != nil {
		var ae *appError
		if errors.As(err, &ae) {
			writeAppError(c, ae)
			h.logWrite(c, route, p.DocNo, rows, start, ae.Code)
			return
		}
		api.Internal(c, "document_write_failed", "write SML document failed", err.Error())
		h.logWrite(c, route, p.DocNo, rows, start, "document_write_failed")
		return
	}
	if existing && p.DocumentProfileVersion == "" {
		api.OK(c, documentWriteResponse(p, route, true, rows, erpLogResult{Status: "skipped"}))
		h.logWrite(c, route, p.DocNo, rows, start, "already_exists")
		return
	}
	logResult := h.writeERPLog(c, p, route, p.DocumentProfileVersion != "")
	if existing {
		api.OK(c, documentWriteResponse(p, route, true, rows, logResult))
		h.logWrite(c, route, p.DocNo, rows, start, "already_exists_reconciled")
		return
	}
	api.Created(c, documentWriteResponse(p, route, false, rows, logResult))
	h.logWrite(c, route, p.DocNo, rows, start, "")
}

func normalizeAndValidate(p *docPayload, items []docItem, route docRoute) error {
	p.DocumentProfileVersion = strings.TrimSpace(p.DocumentProfileVersion)
	if p.DocumentProfileVersion != "" && p.DocumentProfileVersion != documentProfileV1 {
		return fmt.Errorf("document_profile_version must be %q", documentProfileV1)
	}
	if p.DocumentProfileVersion != "" && route.name != routeSaleInvoice.name && route.name != routeSaleOrder.name {
		return fmt.Errorf("document_profile_version is not supported for route %s", route.name)
	}
	app, err := resolveDocumentApp(p.SourceApp, p.UserRequest, p.CreatorCode, p.DocumentProfileVersion != "")
	if err != nil {
		return err
	}
	p.SourceApp = app
	p.ActorEmail = smlactor.SanitizeEmail(p.ActorEmail)
	p.DocNo = strings.TrimSpace(p.DocNo)
	p.DocDate = strings.TrimSpace(p.DocDate)
	p.DocTime = strings.TrimSpace(p.DocTime)
	p.DocFormatCode = strings.TrimSpace(p.DocFormatCode)
	p.CustCode = strings.TrimSpace(p.CustCode)
	p.BranchCode = strings.TrimSpace(p.BranchCode)
	p.WHCode = firstNonEmpty(p.WHCode, p.WHFrom)
	p.ShelfCode = firstNonEmpty(p.ShelfCode, p.LocationFrom)
	if p.DocNo == "" {
		return fmt.Errorf("doc_no is required")
	}
	if _, err := time.Parse("2006-01-02", p.DocDate); err != nil {
		return fmt.Errorf("doc_date format must be YYYY-MM-DD")
	}
	if p.DocTime == "" {
		return fmt.Errorf("doc_time is required")
	}
	if len(p.DocTime) > 5 {
		return fmt.Errorf("doc_time format must be HH:MM")
	}
	if p.DocFormatCode == "" {
		return fmt.Errorf("doc_format_code is required")
	}
	if p.CustCode == "" {
		if route.partyKind == "supplier" {
			return fmt.Errorf("supplier code (cust_code) is required")
		}
		return fmt.Errorf("customer code (cust_code) is required")
	}
	if p.VATRate < 0 {
		return fmt.Errorf("vat_rate must be >= 0")
	}
	if p.VATType < 0 || p.VATType > 2 {
		return fmt.Errorf("vat_type must be 0, 1, or 2")
	}
	if route.name == routeSaleInvoice.name && (p.InquiryType == 1 || p.InquiryType == 3) {
		return fmt.Errorf("inquiry_type %d (cash sale) is not supported: cb_trans cash/bank creation is not implemented", p.InquiryType)
	}
	if err := validateProfileText("remark", p.Remark); err != nil {
		return err
	}
	if err := validateProfileText("remark_2", p.Remark2); err != nil {
		return err
	}
	headerMoney := []struct {
		name  string
		value float64
	}{
		{"total_value", p.TotalValue}, {"total_discount", p.TotalDiscount},
		{"total_before_vat", p.TotalBeforeVAT}, {"total_vat_value", p.TotalVATValue},
		{"total_except_vat", p.TotalExceptVAT}, {"total_after_vat", p.TotalAfterVAT},
		{"total_amount", p.TotalAmount},
	}
	for _, field := range headerMoney {
		if !validDocumentMoney(field.value) {
			return fmt.Errorf("%s is outside the supported money range", field.name)
		}
	}
	if len(items) == 0 {
		return fmt.Errorf("%s must contain at least one item", route.itemKey)
	}
	if len(items) > maxDocumentItems {
		return fmt.Errorf("%s must not contain more than %d items", route.itemKey, maxDocumentItems)
	}
	if err := normalizeAndValidateProfile(p, items, route); err != nil {
		return err
	}
	for i := range items {
		if strings.TrimSpace(items[i].ItemCode) == "" {
			return fmt.Errorf("item %d item_code is required", i)
		}
		if strings.TrimSpace(items[i].UnitCode) == "" {
			return fmt.Errorf("item %d unit_code is required", i)
		}
		if items[i].Qty <= 0 || math.IsNaN(items[i].Qty) || math.IsInf(items[i].Qty, 0) {
			return fmt.Errorf("item %d qty must be > 0", i)
		}
		if items[i].Price < 0 || math.IsNaN(items[i].Price) || math.IsInf(items[i].Price, 0) {
			return fmt.Errorf("item %d price must be >= 0", i)
		}
		itemMoney := []float64{
			items[i].Price, items[i].PriceExcludeVAT, items[i].DiscountAmount,
			items[i].VATAmount, items[i].TotalVATValue, items[i].SumAmount,
			items[i].SumAmountExclVAT,
		}
		for _, value := range itemMoney {
			if !validDocumentMoney(value) {
				return fmt.Errorf("item %d contains a value outside the supported money range", i)
			}
		}
		if !validDocumentMoney(items[i].Qty * items[i].Price) {
			return fmt.Errorf("item %d quantity multiplied by price is outside the supported money range", i)
		}
	}
	return nil
}

func validateProfileText(field, value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("%s must be valid UTF-8", field)
	}
	if utf8.RuneCountInString(value) > maxProfileTextRunes {
		return fmt.Errorf("%s must not exceed %d Unicode characters", field, maxProfileTextRunes)
	}
	for _, r := range value {
		if unicode.IsControl(r) {
			return fmt.Errorf("%s must not contain control characters", field)
		}
	}
	return nil
}

func documentWriteResponse(p docPayload, route docRoute, existing bool, rows int, logResult erpLogResult) gin.H {
	status := "created"
	if existing {
		status = "already_exists"
	}
	response := gin.H{
		"doc_no":     p.DocNo,
		"status":     status,
		"log_status": logResult.Status,
	}
	if !existing {
		response["rows_written"] = rows
	}
	if logResult.Warning != "" {
		response["log_warning"] = logResult.Warning
	}
	if p.DocumentProfileVersion == "" {
		return response
	}
	response["payload_hash"] = p.ProfilePayloadHash
	response["core_status"] = status
	required := []string{"core"}
	if saleVATRegisterApplicable(p, route) {
		required = append(required, "vat")
	}
	if route.name == routeCreditNote.name {
		required = append(required, "ap_ar")
	}
	if p.ShipmentApplicability == "required" {
		required = append(required, "shipment")
	}
	required = append(required, "main_log", "erp_log")
	completed := []string{"core"}
	profileStatus := "needs_reconciliation"
	if saleVATRegisterApplicable(p, route) {
		completed = append(completed, "vat")
	}
	if route.name == routeCreditNote.name {
		completed = append(completed, "ap_ar")
	}
	if p.ShipmentApplicability == "required" {
		completed = append(completed, "shipment")
	}
	completed = append(completed, "main_log")
	if logResult.Status == "created" || logResult.Status == "skipped" || logResult.Status == "updated" {
		completed = append(completed, "erp_log")
		profileStatus = "complete"
	}
	sort.Strings(required)
	sort.Strings(completed)
	response["profile_status"] = profileStatus
	response["required_checks"] = required
	response["completed_checks"] = completed
	response["reconciliation_required"] = profileStatus != "complete"
	return response
}

func validDocumentMoney(value float64) bool {
	const maxAbsoluteMoney = 9_000_000_000_000_000.0
	return !math.IsNaN(value) && !math.IsInf(value, 0) && math.Abs(value) <= maxAbsoluteMoney
}

type erpLogPool interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func (h *WriteHandler) writeERPLog(c *gin.Context, p docPayload, route docRoute, explicitReconciliation bool) erpLogResult {
	tenant := strings.TrimSpace(c.GetString(middleware.TenantKey))
	if tenant == "" {
		return erpLogResult{Status: "warning", Warning: "บันทึก SML erp_logs ไม่สำเร็จ: ไม่พบ tenant ของร้าน"}
	}
	logDB := tenant + "_logs"
	if cached, ok := h.cachedERPLogAvailability(logDB); ok && !cached.available && !explicitReconciliation {
		return erpLogResult{Status: "warning", Warning: cached.message}
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	pool, err := h.dbm.Get(ctx, logDB)
	if err != nil {
		msg := erpLogWarningMessage(logDB, err)
		h.setERPLogAvailability(logDB, false, msg)
		if h.log != nil {
			h.log.Warn("sml_erp_log_pool_unavailable",
				zap.String("tenant", tenant),
				zap.String("logs_db", logDB),
				zap.Error(err),
			)
		}
		return erpLogResult{Status: "warning", Warning: msg}
	}
	tx, err := pool.Begin(ctx)
	if err == nil {
		_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
			fmt.Sprintf("%s:%d:%s", tenant, route.transFlag, p.DocNo))
	}
	status := "warning"
	if err == nil {
		status, err = insertERPLog(ctx, tx, p, route)
	}
	if err == nil {
		err = tx.Commit(ctx)
	} else if tx != nil {
		_ = tx.Rollback(ctx)
	}
	if err != nil {
		msg := erpLogWarningMessage(logDB, err)
		h.setERPLogAvailability(logDB, false, msg)
		if h.log != nil {
			h.log.Warn("sml_erp_log_write_failed",
				zap.String("tenant", tenant),
				zap.String("logs_db", logDB),
				zap.String("doc_no", p.DocNo),
				zap.Int("trans_flag", route.transFlag),
				zap.Error(err),
			)
		}
		return erpLogResult{Status: "warning", Warning: msg}
	}
	h.setERPLogAvailability(logDB, true, "")
	return erpLogResult{Status: status}
}

func insertERPLog(ctx context.Context, pool erpLogPool, p docPayload, route docRoute) (string, error) {
	docDate, err := time.Parse("2006-01-02", p.DocDate)
	if err != nil {
		return "warning", fmt.Errorf("parse doc_date for erp_logs: %w", err)
	}
	app := documentApp(p)
	var exists bool
	duplicateCondition := `doc_no=$1 AND trans_flag=$2 AND function_code=1
			  AND ` + smlactor.OwnedLogRowSQL
	if p.DocumentProfileVersion == documentProfileV1 {
		duplicateCondition = `doc_no=$1 AND trans_flag=$2 AND function_code=1
			  AND ` + smlactor.OwnedLogRowSQL + `
			  AND data_new IS NOT NULL AND octet_length(data_new)>0`
	}
	if err := pool.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM erp_logs
			WHERE `+duplicateCondition+`
			LIMIT 1
		)`, p.DocNo, route.transFlag).Scan(&exists); err != nil {
		return "warning", fmt.Errorf("check duplicate erp_logs: %w", err)
	}
	if exists {
		return "skipped", nil
	}
	if p.DocumentProfileVersion == documentProfileV1 {
		dataNew, err := buildERPLogDataNew(p, route)
		if err != nil {
			return "warning", fmt.Errorf("build erp_logs data_new: %w", err)
		}
		tag, err := pool.Exec(ctx, `
			UPDATE erp_logs SET
				data_new=$1, cust_code=$2, user_code=$6, computer_name=$7,
				doc_amount=$3, date_time=NOW()
			WHERE roworder=(
				SELECT roworder FROM erp_logs
				 WHERE doc_no=$4 AND trans_flag=$5 AND function_code=1
				   AND `+smlactor.OwnedLogRowSQL+`
				 ORDER BY roworder LIMIT 1
			) AND (data_new IS NULL OR octet_length(data_new)=0)`,
			dataNew, p.CustCode, p.TotalAmountDecimal, p.DocNo, route.transFlag,
			smlactor.ERPLogUserCode(app, p.ActorEmail), smlactor.ERPLogComputerName(app))
		if err != nil {
			return "warning", fmt.Errorf("update profile erp_logs: %w", err)
		}
		if tag.RowsAffected() > 0 {
			return "updated", nil
		}
		_, err = pool.Exec(ctx, `
			INSERT INTO erp_logs (
				doc_no, doc_date, doc_time, cust_code, user_code, date_time,
				trans_flag, trans_type, computer_name, function_code, menu_name,
				doc_amount, data_new
			) VALUES (
				$1,$2,$3,$4,$5,NOW(),
				$6,$7,$8,$9,$10,
				$11,$12
			)`,
			p.DocNo, docDate, p.DocTime, p.CustCode, smlactor.ERPLogUserCode(app, p.ActorEmail),
			route.transFlag, route.transType, smlactor.ERPLogComputerName(app), 1, profileERPLogMenu(route, app),
			p.TotalAmountDecimal, dataNew,
		)
		if err != nil {
			return "warning", fmt.Errorf("insert profile erp_logs: %w", err)
		}
		return "created", nil
	}
	_, err = pool.Exec(ctx, `
		INSERT INTO erp_logs (
			doc_no, doc_date, doc_time, cust_code, user_code, date_time,
			trans_flag, trans_type, computer_name, function_code, menu_name,
			doc_amount
		) VALUES (
			$1,$2,$3,$4,$5,NOW(),
			$6,$7,$8,$9,$10,
			$11
		)`,
		p.DocNo, docDate, p.DocTime, p.CustCode, smlactor.ERPLogUserCode(app, p.ActorEmail),
		route.transFlag, route.transType, smlactor.ERPLogComputerName(app), 1, smlactor.MenuName(app, route.menuTitle),
		p.TotalAmount,
	)
	if err != nil {
		return "warning", fmt.Errorf("insert erp_logs: %w", err)
	}
	return "created", nil
}

func profileERPLogMenu(route docRoute, app string) string {
	switch route.name {
	case routeSaleOrderCancel.name, routeSaleInvoiceCancel.name, routeCreditNote.name:
		return profileMainLogMenu(route)
	default:
		return smlactor.MenuName(app, route.menuTitle)
	}
}

func (h *WriteHandler) cachedERPLogAvailability(logDB string) (erpLogCacheEntry, bool) {
	h.logCacheMu.Lock()
	defer h.logCacheMu.Unlock()
	entry, ok := h.logCache[logDB]
	if !ok || time.Since(entry.checkedAt) > time.Minute {
		return erpLogCacheEntry{}, false
	}
	return entry, true
}

func (h *WriteHandler) setERPLogAvailability(logDB string, available bool, message string) {
	h.logCacheMu.Lock()
	defer h.logCacheMu.Unlock()
	h.logCache[logDB] = erpLogCacheEntry{
		checkedAt: time.Now(),
		available: available,
		message:   message,
	}
}

func erpLogWarningMessage(logDB string, err error) string {
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "does not exist"):
		return fmt.Sprintf("บันทึก SML erp_logs ไม่สำเร็จ: ไม่พบฐานข้อมูล %s", logDB)
	case strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "timeout"):
		return "บันทึก SML erp_logs ไม่สำเร็จ: ฐานข้อมูล logs ตอบช้าเกินกำหนด"
	case strings.Contains(lower, "connection refused") || strings.Contains(lower, "no route to host"):
		return "บันทึก SML erp_logs ไม่สำเร็จ: เชื่อมต่อฐานข้อมูล logs ไม่ได้"
	default:
		return "บันทึก SML erp_logs ไม่สำเร็จ: ตรวจฐานข้อมูล logs ของร้านนี้"
	}
}

type preparedDocItem struct {
	docItem
	ItemType      int
	RefGUID       string
	SetRefPrice   float64
	SetRefQty     float64
	ItemCodeMain  string
	SetRefLine    string
	PriceSetRatio float64
}

func (h *WriteHandler) insertDocument(ctx context.Context, pool txBeginner, tenant string, p docPayload, items []docItem, route docRoute) (int, bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := configureDocumentTransaction(ctx, tx); err != nil {
		return 0, false, err
	}

	exists, err := docExists(ctx, tx, p.DocNo, route.transFlag)
	if err != nil {
		return 0, false, err
	}
	if exists {
		matches, err := existingDocumentMatches(ctx, tx, p, items, route)
		if err != nil {
			return 0, false, err
		}
		if !matches {
			return 0, false, newAppError(http.StatusConflict, "doc_no_payload_mismatch", "doc_no already exists with a different customer, item, quantity, or total", gin.H{"doc_no": p.DocNo})
		}
		if p.DocumentProfileVersion == documentProfileV1 {
			storedHash, err := storedProfileHash(ctx, tx, p.DocNo, route.transFlag)
			if err != nil {
				return 0, false, fmt.Errorf("load existing profile hash: %w", err)
			}
			if err := validateStoredProfileHash(storedHash, p.ProfilePayloadHash, p.DocNo); err != nil {
				return 0, false, err
			}
			rows, err := writeProfileRelations(ctx, tx, p, route, p.ProfilePayloadHash)
			if err != nil {
				return rows, false, err
			}
			if err := tx.Commit(ctx); err != nil {
				return rows, false, fmt.Errorf("commit existing profile reconciliation: %w", err)
			}
			return rows, true, nil
		}
		return 0, true, nil
	}
	products, err := validateRefs(ctx, tx, tenant, p, items, route)
	if err != nil {
		return 0, false, err
	}
	preparedItems, err := prepareDocumentItems(p, items, route, products)
	if err != nil {
		return 0, false, err
	}
	if p.DocumentProfileVersion == documentProfileV1 {
		ensurePreparedProfileDecimals(preparedItems)
	}
	if err := validateExpandedDocumentSize(p, preparedItems); err != nil {
		return 0, false, err
	}

	docDate, _ := time.Parse("2006-01-02", p.DocDate)
	var docRefDate interface{}
	if strings.TrimSpace(p.DocRefDate) != "" {
		d, err := time.Parse("2006-01-02", p.DocRefDate)
		if err != nil {
			return 0, false, newAppError(http.StatusBadRequest, "invalid_doc_ref_date", "doc_ref_date format must be YYYY-MM-DD", nil)
		}
		docRefDate = d
	}
	var taxDocNo, currencyCode, creatorCode, cashierCode string
	var taxDocDate, sendDate, creditDate any
	var exchangeRate any = float64(0)
	if p.DocumentProfileVersion == documentProfileV1 {
		taxDocNo, taxDocDate = profileHeaderTaxDocument(route, p, docDate)
		sendDate = docDate
		creditDate = docDate
		currencyCode = p.CurrencyCode
		exchangeRate = p.ExchangeRateDecimal
		creatorCode = p.CreatorCode
		cashierCode = p.CashierCode
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO ic_trans (
			trans_type, trans_flag, doc_date, doc_no, doc_time, doc_format_code,
			tax_doc_no, tax_doc_date, send_date, credit_date,
			currency_code, exchange_rate, creator_code, cashier_code,
			cust_code, branch_code, sale_code,
			wh_from, location_from,
			vat_type, vat_rate,
			total_value, total_vat_value, total_after_vat, total_amount,
			total_before_vat, total_discount, discount_word, total_except_vat,
			doc_ref, doc_ref_date, inquiry_type, remark, remark_2, remark_5, user_request, last_status
		) VALUES (
			$1,$2,$3,$4,$5,$6,
			$7,$8,$9,$10,
			$11,$12,$13,$14,
			$15,$16,$17,
			$18,$19,
			$20,$21,
			$22,$23,$24,$25,
			$26,$27,$28,$29,
			$30,$31,$32,$33,$34,$35,$36,0
		)`,
		route.transType, route.transFlag, docDate, p.DocNo, p.DocTime, p.DocFormatCode,
		taxDocNo, taxDocDate, sendDate, creditDate,
		currencyCode, exchangeRate, creatorCode, cashierCode,
		p.CustCode, p.BranchCode, p.SaleCode,
		p.WHCode, p.ShelfCode,
		p.VATType, profileDecimalArg(p.DocumentProfileVersion, p.VATRateDecimal, p.VATRate),
		profileDecimalArg(p.DocumentProfileVersion, p.TotalValueDecimal, p.TotalValue),
		profileDecimalArg(p.DocumentProfileVersion, p.TotalVATValueDecimal, p.TotalVATValue),
		profileDecimalArg(p.DocumentProfileVersion, p.TotalAfterVATDecimal, p.TotalAfterVAT),
		profileDecimalArg(p.DocumentProfileVersion, p.TotalAmountDecimal, p.TotalAmount),
		profileDecimalArg(p.DocumentProfileVersion, p.TotalBeforeVATDecimal, p.TotalBeforeVAT),
		profileDecimalArg(p.DocumentProfileVersion, p.TotalDiscountDecimal, p.TotalDiscount),
		headerDiscountWord(p.TotalDiscount),
		profileDecimalArg(p.DocumentProfileVersion, p.TotalExceptVATDecimal, p.TotalExceptVAT),
		p.DocRef, docRefDate, p.InquiryType, p.Remark, p.Remark2, p.Remark5, p.UserRequest,
	)
	if err != nil {
		if isUniqueViolation(err) {
			// A concurrent request may have committed the same document after this
			// repeatable-read transaction took its snapshot. Start a fresh
			// transaction before comparing so an identical retry is idempotent.
			_ = tx.Rollback(ctx)
			return compareDocumentAfterUniqueConflict(ctx, pool, p, items, route)
		}
		return 0, false, fmt.Errorf("insert header: %w", err)
	}
	rowsWritten := 1

	var detailBatch pgx.Batch
	for i, prepared := range preparedItems {
		detailSQL, detailArgs := buildDocumentDetailInsert(route, docDate, p, i, prepared)
		detailBatch.Queue(detailSQL, detailArgs...)
	}
	detailResults := tx.SendBatch(ctx, &detailBatch)
	for i := range preparedItems {
		tag, execErr := detailResults.Exec()
		if execErr != nil {
			_ = detailResults.Close()
			return rowsWritten, false, fmt.Errorf("insert item %d: %w", i, execErr)
		}
		rowsWritten += int(tag.RowsAffected())
	}
	if err := detailResults.Close(); err != nil {
		return rowsWritten, false, fmt.Errorf("close detail insert batch: %w", err)
	}

	if err := normalizeInsertedDocument(ctx, tx, p.DocNo, route.transFlag); err != nil {
		return rowsWritten, false, err
	}
	if p.DocumentProfileVersion == documentProfileV1 {
		profileRows, err := writeProfileRelations(ctx, tx, p, route, p.ProfilePayloadHash)
		if err != nil {
			return rowsWritten, false, err
		}
		rowsWritten += profileRows
	}
	if err := tx.Commit(ctx); err != nil {
		return rowsWritten, false, fmt.Errorf("commit: %w", err)
	}
	h.logSetExpansion(tenant, p.DocNo, items, products)
	return rowsWritten, false, nil
}

func detailRefFields(it docItem) (string, int, int) {
	refDocNo := strings.TrimSpace(it.RefDocNo)
	refRow := -1
	if it.RefRow != nil {
		refRow = *it.RefRow
	} else if refDocNo != "" {
		refRow = it.RefLineNumber
	}
	return refDocNo, refRow, it.DocRefType
}

func buildDocumentDetailInsert(route docRoute, docDate time.Time, p docPayload, index int, prepared preparedDocItem) (string, []any) {
	it := prepared.docItem
	lineNo := it.LineNumber
	if p.ExpandSetItems || lineNo == 0 {
		lineNo = index
	}
	wh := firstNonEmpty(it.WHCode, p.WHCode)
	shelf := firstNonEmpty(it.ShelfCode, p.ShelfCode)
	wh2 := firstNonEmpty(it.WHCode2, wh)
	shelf2 := firstNonEmpty(it.ShelfCode2, shelf)
	vatValue := it.TotalVATValue
	if vatValue == 0 {
		vatValue = it.VATAmount
	}
	sumAmount := it.SumAmount
	if sumAmount == 0 {
		sumAmount = round2(it.Qty * it.Price)
	}
	sumExc := it.SumAmountExclVAT
	if sumExc == 0 {
		sumExc = sumAmount
	}
	priceExc := it.PriceExcludeVAT
	if priceExc == 0 {
		priceExc = it.Price
	}
	docRef := firstNonEmpty(it.DocRef, p.DocRef)
	isGetPrice := it.IsGetPrice
	if isGetPrice == 0 {
		isGetPrice = 1
	}

	calcFlag := documentDetailCalcFlag(route)
	refDocNo, refRow, docRefType := detailRefFields(it)

	sqlStr := `
			INSERT INTO ic_trans_detail (
				trans_type, trans_flag, doc_date, doc_no, line_number,
				cust_code, doc_time, calc_flag, inquiry_type,
				item_code, item_name, unit_code, is_permium, is_get_price,
				wh_code, shelf_code, wh_code_2, shelf_code_2,
				qty, price, price_exclude_vat,
				discount_amount, discount, total_vat_value,
				sum_amount, sum_amount_exclude_vat,
				tax_type, vat_type,
				doc_ref, branch_code,
				item_type, ref_guid, set_ref_price, set_ref_qty,
				item_code_main, set_ref_line, price_set_ratio,
				ref_doc_no, ref_row, doc_ref_type,
				last_status
			) VALUES (
				$1,$2,$3,$4,$5,
				$6,$7,$8,$9,
				$10,$11,$12,$13,$14,
				$15,$16,$17,$18,
				$19,$20,$21,
				$22,$23,$24,
				$25,$26,
				$27,$28,
				$29,$30,
				$31,$32,$33,$34,
				$35,$36,$37,
				$38,$39,$40,
				0
			)`
	args := []any{
		route.transType, route.transFlag, docDate, p.DocNo, lineNo,
		p.CustCode, p.DocTime, calcFlag, p.InquiryType,
		strings.TrimSpace(it.ItemCode), it.ItemName, strings.TrimSpace(it.UnitCode), it.IsPremium, isGetPrice,
		wh, shelf, wh2, shelf2,
		profileDecimalArg(p.DocumentProfileVersion, it.QtyDecimal, it.Qty),
		profileDecimalArg(p.DocumentProfileVersion, it.PriceDecimal, it.Price),
		profileDecimalArg(p.DocumentProfileVersion, it.PriceExcludeVATDecimal, priceExc),
		profileDecimalArg(p.DocumentProfileVersion, it.DiscountAmountDecimal, it.DiscountAmount),
		firstNonEmpty(it.DiscountAmountDecimal, fmt.Sprintf("%v", it.DiscountAmount)),
		profileDecimalArg(p.DocumentProfileVersion, it.VATAmountDecimal, vatValue),
		profileDecimalArg(p.DocumentProfileVersion, it.SumAmountDecimal, sumAmount),
		profileDecimalArg(p.DocumentProfileVersion, it.SumAmountExclVATDecimal, sumExc),
		it.TaxType, p.VATType,
		docRef, p.BranchCode,
		prepared.ItemType, prepared.RefGUID, prepared.SetRefPrice, prepared.SetRefQty,
		prepared.ItemCodeMain, prepared.SetRefLine, prepared.PriceSetRatio,
		refDocNo, refRow, docRefType,
	}
	return sqlStr, args
}

func configureDocumentTransaction(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, "SET TRANSACTION ISOLATION LEVEL REPEATABLE READ"); err != nil {
		return fmt.Errorf("set repeatable-read isolation: %w", err)
	}
	if _, err := tx.Exec(ctx, `SET LOCAL statement_timeout = '20s'`); err != nil {
		return fmt.Errorf("set document statement timeout: %w", err)
	}
	return nil
}

func writeDocumentJSONError(c *gin.Context, message string, err error) string {
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		api.Error(c, http.StatusRequestEntityTooLarge, "request_too_large", message+" exceeds 2 MiB", gin.H{
			"max_request_bytes": maxDocumentRequestBytes,
		})
		return "request_too_large"
	}
	api.BadRequest(c, "invalid_json", message, nil)
	return "invalid_json"
}

func validateExpandedDocumentSize(p docPayload, items []preparedDocItem) error {
	document := p
	document.Items = nil
	document.Details = nil
	body, err := json.Marshal(struct {
		Document docPayload        `json:"document"`
		Items    []preparedDocItem `json:"items"`
	}{Document: document, Items: items})
	if err != nil {
		return fmt.Errorf("marshal expanded document for limit validation: %w", err)
	}
	if int64(len(body)) > maxDocumentRequestBytes {
		return newAppError(http.StatusRequestEntityTooLarge, "expanded_payload_too_large",
			fmt.Sprintf("set-product expansion produced %d bytes; maximum is %d", len(body), maxDocumentRequestBytes),
			gin.H{"expanded_bytes": len(body), "max_expanded_bytes": maxDocumentRequestBytes})
	}
	return nil
}

func profileHeaderTaxDocument(route docRoute, p docPayload, docDate time.Time) (string, any) {
	if route.name == routeSaleInvoice.name || route.name == routeCreditNote.name {
		return p.DocNo, docDate
	}
	return "", nil
}

func (h *WriteHandler) logSetExpansion(tenant, docNo string, items []docItem, products map[string]setproducts.Product) {
	if h == nil || h.log == nil {
		return
	}
	setCount := 0
	hashSet := map[string]struct{}{}
	for _, item := range items {
		product := products[strings.TrimSpace(item.ItemCode)]
		if product.ItemType != 3 {
			continue
		}
		setCount++
		if product.Definition != nil && strings.TrimSpace(product.Definition.Hash) != "" {
			hashSet[product.Definition.Hash] = struct{}{}
		}
	}
	if setCount == 0 {
		return
	}
	hashes := make([]string, 0, len(hashSet))
	for hash := range hashSet {
		hashes = append(hashes, hash)
	}
	sort.Strings(hashes)
	h.log.Info("sml_set_product_expansion",
		zap.String("tenant", tenant),
		zap.String("doc_no", docNo),
		zap.Int("set_count", setCount),
		zap.Strings("definition_hashes", hashes),
	)
}

func compareDocumentAfterUniqueConflict(ctx context.Context, pool txBeginner, p docPayload, items []docItem, route docRoute) (int, bool, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return 0, false, fmt.Errorf("begin duplicate comparison tx: %w", err)
	}
	defer tx.Rollback(ctx)

	exists, err := docExists(ctx, tx, p.DocNo, route.transFlag)
	if err != nil {
		return 0, false, fmt.Errorf("reload duplicate document: %w", err)
	}
	if !exists {
		return 0, false, newAppError(http.StatusConflict, "duplicate_doc_no", fmt.Sprintf("doc_no '%s' already exists", p.DocNo), nil)
	}
	matches, err := existingDocumentMatches(ctx, tx, p, items, route)
	if err != nil {
		return 0, false, err
	}
	if !matches {
		return 0, false, newAppError(http.StatusConflict, "doc_no_payload_mismatch", "doc_no already exists with a different customer, item, quantity, or total", gin.H{"doc_no": p.DocNo})
	}
	if p.DocumentProfileVersion == documentProfileV1 {
		storedHash, err := storedProfileHash(ctx, tx, p.DocNo, route.transFlag)
		if err != nil {
			return 0, false, fmt.Errorf("load concurrent profile hash: %w", err)
		}
		if err := validateStoredProfileHash(storedHash, p.ProfilePayloadHash, p.DocNo); err != nil {
			return 0, false, err
		}
		rows, err := writeProfileRelations(ctx, tx, p, route, p.ProfilePayloadHash)
		if err != nil {
			return rows, false, err
		}
		if err := tx.Commit(ctx); err != nil {
			return rows, false, fmt.Errorf("commit concurrent profile reconciliation: %w", err)
		}
		return rows, true, nil
	}
	return 0, true, nil
}

func prepareDocumentItems(p docPayload, items []docItem, route docRoute, products map[string]setproducts.Product) ([]preparedDocItem, error) {
	prepared := make([]preparedDocItem, 0, len(items))
	hasSet := false
	var parentTotal int64
	for _, raw := range items {
		item := normalizeDocItem(raw)
		product := products[strings.TrimSpace(item.ItemCode)]
		parentTotal += setproducts.MoneyToCents(item.SumAmount)
		if product.ItemType == 3 && !p.ExpandSetItems {
			return nil, newAppError(http.StatusConflict, "set_product_expansion_disabled", "set product expansion must be enabled before creating a document with set products", gin.H{"item_code": item.ItemCode})
		}
		if product.ItemType != 3 {
			prepared = append(prepared, preparedDocItem{docItem: item, ItemType: product.ItemType})
			if len(prepared) > maxDocumentItems {
				return nil, expandedItemLimitError(len(prepared))
			}
			continue
		}
		hasSet = true
		if route != routeSaleOrder && route != routeSaleInvoice {
			return nil, newAppError(http.StatusBadRequest, "set_expansion_route_unsupported", "set products can be expanded only for sale orders and sale invoices", gin.H{"item_code": item.ItemCode})
		}
		if product.Definition == nil || !product.Definition.DocumentValid {
			warnings := []string{"set_definition_missing"}
			if product.Definition != nil {
				warnings = product.Definition.WarningCodes
			}
			return nil, newAppError(http.StatusConflict, "set_definition_invalid", "set product definition must be fixed in SML before creating the document", gin.H{"item_code": item.ItemCode, "warning_codes": warnings})
		}
		guid, err := newRefGUID()
		if err != nil {
			return nil, fmt.Errorf("generate set parent ref_guid: %w", err)
		}
		prepared = append(prepared, preparedDocItem{
			docItem: item, ItemType: 3, RefGUID: guid, SetRefPrice: round6(item.Price),
		})
		definition := product.Definition
		if len(prepared)+len(definition.Components) > maxDocumentItems {
			return nil, expandedItemLimitError(len(prepared) + len(definition.Components))
		}
		sumAlloc, err := setproducts.AllocateCents(setproducts.MoneyToCents(item.SumAmount), definition.Components)
		if err != nil {
			return nil, newAppError(http.StatusConflict, "set_allocation_invalid", "set product price weights are invalid", gin.H{"item_code": item.ItemCode})
		}
		excludeAlloc, err := setproducts.AllocateCents(setproducts.MoneyToCents(item.SumAmountExclVAT), definition.Components)
		if err != nil {
			return nil, newAppError(http.StatusConflict, "set_allocation_invalid", "set product pre-VAT allocation is invalid", gin.H{"item_code": item.ItemCode})
		}
		vatAlloc, err := setproducts.AllocateCents(setproducts.MoneyToCents(item.TotalVATValue), definition.Components)
		if err != nil {
			return nil, newAppError(http.StatusConflict, "set_allocation_invalid", "set product VAT allocation is invalid", gin.H{"item_code": item.ItemCode})
		}
		for componentIndex, component := range definition.Components {
			childQty := item.Qty * component.Qty
			if childQty <= 0 {
				return nil, newAppError(http.StatusConflict, "set_component_qty_invalid", "set component quantity must be greater than zero", gin.H{"item_code": item.ItemCode, "component_code": component.ItemCode})
			}
			childSum := setproducts.CentsToMoney(sumAlloc[componentIndex])
			childExclude := setproducts.CentsToMoney(excludeAlloc[componentIndex])
			childVAT := setproducts.CentsToMoney(vatAlloc[componentIndex])
			childPrice := round6(childSum / childQty)
			childPriceExclude := round6(childExclude / childQty)
			child := docItem{
				DocRef: item.DocRef, RefDocNo: item.RefDocNo, RefLineNumber: item.RefLineNumber,
				RefRow: item.RefRow, DocRefType: item.DocRefType,
				ItemCode: component.ItemCode, ItemName: component.ItemName,
				IsGetPrice: 1, UnitCode: component.UnitCode,
				WHCode: item.WHCode, ShelfCode: item.ShelfCode, WHCode2: item.WHCode2, ShelfCode2: item.ShelfCode2,
				Qty: childQty, Price: childPrice, PriceExcludeVAT: childPriceExclude,
				DiscountAmount: 0, SumAmount: childSum,
				VATAmount: childVAT, TotalVATValue: childVAT,
				TaxType: item.TaxType, VATType: item.VATType, SumAmountExclVAT: childExclude,
			}
			prepared = append(prepared, preparedDocItem{
				docItem: child, ItemType: component.ItemType,
				SetRefPrice: childPrice, SetRefQty: component.Qty,
				ItemCodeMain: item.ItemCode, SetRefLine: guid, PriceSetRatio: component.PriceRatio,
			})
		}
	}
	if hasSet {
		headerDiscount := setproducts.MoneyToCents(p.TotalDiscount)
		if headerDiscount < 0 || headerDiscount > parentTotal {
			return nil, newAppError(http.StatusConflict, "document_total_mismatch", "document discount must be between zero and the marketplace gross total", gin.H{
				"parent_total": setproducts.CentsToMoney(parentTotal), "header_discount": p.TotalDiscount,
			})
		}
		expectedBeforeVAT, expectedVAT, expectedAfterVAT := expectedDiscountedHeaderCents(parentTotal-headerDiscount, p.VATType, p.VATRate)
		expectedTotalAmount := expectedAfterVAT
		if p.DocumentProfileVersion == documentProfileV1 && route == routeSaleInvoice && p.VATType == 2 {
			expectedBeforeVAT, expectedVAT, expectedAfterVAT = 0, 0, 0
			expectedTotalAmount = parentTotal - headerDiscount
		}
		if absCents(parentTotal-setproducts.MoneyToCents(p.TotalValue)) > 1 ||
			absCents(expectedVAT-setproducts.MoneyToCents(p.TotalVATValue)) > 1 ||
			absCents(expectedBeforeVAT-setproducts.MoneyToCents(p.TotalBeforeVAT)) > 1 ||
			absCents(expectedAfterVAT-setproducts.MoneyToCents(p.TotalAfterVAT)) > 1 ||
			absCents(expectedTotalAmount-setproducts.MoneyToCents(p.TotalAmount)) > 1 {
			return nil, newAppError(http.StatusConflict, "document_total_mismatch", "document header totals do not match marketplace parent lines", gin.H{
				"parent_total": setproducts.CentsToMoney(parentTotal), "header_total_value": p.TotalValue,
				"header_discount": p.TotalDiscount, "header_vat": p.TotalVATValue,
				"expected_total_amount": setproducts.CentsToMoney(expectedTotalAmount), "header_total_amount": p.TotalAmount,
			})
		}
	}
	for i := range prepared {
		prepared[i].LineNumber = i
	}
	return prepared, nil
}

func expandedItemLimitError(count int) error {
	return newAppError(http.StatusRequestEntityTooLarge, "expanded_item_limit_exceeded",
		fmt.Sprintf("set-product expansion produced %d rows; maximum is %d", count, maxDocumentItems),
		gin.H{"expanded_items": count, "max_expanded_items": maxDocumentItems})
}

// expectedDiscountedHeaderCents calculates header VAT from the gross parent
// total after the document-level discount. Set children stay at gross values;
// the discount is intentionally not distributed to detail rows.
func expectedDiscountedHeaderCents(netCents int64, vatType int, vatRate float64) (beforeVAT, vat, afterVAT int64) {
	net := setproducts.CentsToMoney(netCents)
	switch vatType {
	case 1:
		beforeVAT = setproducts.MoneyToCents(net / (1 + vatRate/100))
		vat = netCents - beforeVAT
		afterVAT = netCents
	case 2:
		beforeVAT = netCents
		afterVAT = netCents
	default:
		beforeVAT = netCents
		vat = setproducts.MoneyToCents(net * vatRate / 100)
		afterVAT = netCents + vat
	}
	return
}

func documentDetailCalcFlag(route docRoute) int {
	if route.name == routeSaleInvoice.name {
		return -1
	}
	return 1
}

func cancellationDetailCalcFlag(route docRoute) int {
	if route.name == routeSaleOrderCancel.name {
		return -1
	}
	return documentDetailCalcFlag(route)
}

func normalizeDocItem(item docItem) docItem {
	if item.TotalVATValue == 0 {
		item.TotalVATValue = item.VATAmount
	}
	if item.SumAmount == 0 {
		item.SumAmount = round2(item.Qty * item.Price)
	}
	if item.SumAmountExclVAT == 0 {
		item.SumAmountExclVAT = item.SumAmount
	}
	if item.PriceExcludeVAT == 0 {
		item.PriceExcludeVAT = item.Price
	}
	return item
}

func existingDocumentMatches(ctx context.Context, tx pgx.Tx, p docPayload, items []docItem, route docRoute) (bool, error) {
	var custCode string
	var totalValue, totalDiscount, totalVAT, totalAmount float64
	var docDate, docTime, docFormat, branchCode, saleCode, whCode, shelfCode, remark, remark2, remark5, userRequest string
	var vatType int
	var vatRate float64
	err := tx.QueryRow(ctx, `SELECT COALESCE(cust_code,''), COALESCE(total_value,0)::float8,
		COALESCE(total_discount,0)::float8, COALESCE(total_vat_value,0)::float8, COALESCE(total_amount,0)::float8
		,COALESCE(doc_date::text,''),COALESCE(doc_time,''),COALESCE(doc_format_code,''),
		COALESCE(branch_code,''),COALESCE(sale_code,''),COALESCE(wh_from,''),COALESCE(location_from,''),
		COALESCE(vat_type,0)::int,COALESCE(vat_rate,0)::float8,COALESCE(remark,''),COALESCE(remark_2,''),
		COALESCE(remark_5,''),COALESCE(user_request,'')
		FROM ic_trans WHERE doc_no=$1 AND trans_flag=$2 AND COALESCE(last_status,0)=0
		FOR UPDATE`, p.DocNo, route.transFlag).Scan(
		&custCode, &totalValue, &totalDiscount, &totalVAT, &totalAmount,
		&docDate, &docTime, &docFormat, &branchCode, &saleCode, &whCode, &shelfCode,
		&vatType, &vatRate, &remark, &remark2, &remark5, &userRequest,
	)
	if err != nil {
		return false, fmt.Errorf("load existing document header: %w", err)
	}
	if strings.TrimSpace(custCode) != p.CustCode ||
		absCents(setproducts.MoneyToCents(totalValue)-setproducts.MoneyToCents(p.TotalValue)) > 1 ||
		absCents(setproducts.MoneyToCents(totalDiscount)-setproducts.MoneyToCents(p.TotalDiscount)) > 1 ||
		absCents(setproducts.MoneyToCents(totalVAT)-setproducts.MoneyToCents(p.TotalVATValue)) > 1 ||
		absCents(setproducts.MoneyToCents(totalAmount)-setproducts.MoneyToCents(p.TotalAmount)) > 1 {
		return false, nil
	}
	if p.DocumentProfileVersion == documentProfileV1 && (docDate != p.DocDate || docTime != p.DocTime || docFormat != p.DocFormatCode ||
		branchCode != p.BranchCode || saleCode != p.SaleCode || whCode != p.WHCode || shelfCode != p.ShelfCode ||
		vatType != p.VATType || math.Abs(vatRate-p.VATRate) > 0.000001 ||
		remark != p.Remark || remark2 != p.Remark2 || remark5 != p.Remark5 || userRequest != p.UserRequest) {
		return false, nil
	}
	rows, err := tx.Query(ctx, `SELECT COALESCE(item_code,''), COALESCE(qty,0)::float8,
		COALESCE(sum_amount,0)::float8, COALESCE(item_type,0)::int,
		COALESCE(item_code_main,''), COALESCE(set_ref_line,''), COALESCE(ref_guid,''),
		COALESCE(line_number,0)::int,COALESCE(unit_code,''),COALESCE(wh_code,''),COALESCE(shelf_code,''),
		COALESCE(price,0)::float8,COALESCE(discount_amount,0)::float8,
		COALESCE(total_vat_value,0)::float8,COALESCE(sum_amount_exclude_vat,0)::float8
		FROM ic_trans_detail
		WHERE doc_no=$1 AND trans_flag=$2 AND COALESCE(last_status,0)=0
		ORDER BY COALESCE(line_number,0)`, p.DocNo, route.transFlag)
	if err != nil {
		return false, fmt.Errorf("load existing document details: %w", err)
	}
	defer rows.Close()
	type existingLine struct {
		code, mainCode, setRefLine, refGUID, unitCode, whCode, shelfCode string
		qty, sum, price, discount, vat, beforeVAT                        float64
		itemType, lineNumber                                             int
	}
	parents := make([]existingLine, 0)
	childCountByRef := map[string]int{}
	for rows.Next() {
		var line existingLine
		if err := rows.Scan(&line.code, &line.qty, &line.sum, &line.itemType, &line.mainCode, &line.setRefLine, &line.refGUID,
			&line.lineNumber, &line.unitCode, &line.whCode, &line.shelfCode, &line.price, &line.discount, &line.vat, &line.beforeVAT); err != nil {
			return false, fmt.Errorf("scan existing document detail: %w", err)
		}
		if strings.TrimSpace(line.mainCode) == "" {
			parents = append(parents, line)
		} else {
			childCountByRef[line.setRefLine]++
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	if len(parents) != len(items) {
		return false, nil
	}
	for i, raw := range items {
		item := normalizeDocItem(raw)
		if strings.TrimSpace(parents[i].code) != strings.TrimSpace(item.ItemCode) ||
			math.Abs(parents[i].qty-item.Qty) > 0.000001 ||
			absCents(setproducts.MoneyToCents(parents[i].sum)-setproducts.MoneyToCents(item.SumAmount)) > 1 {
			return false, nil
		}
		if p.DocumentProfileVersion == documentProfileV1 && (parents[i].lineNumber != item.LineNumber || parents[i].unitCode != strings.TrimSpace(item.UnitCode) ||
			parents[i].whCode != firstNonEmpty(item.WHCode, p.WHCode) || parents[i].shelfCode != firstNonEmpty(item.ShelfCode, p.ShelfCode) ||
			math.Abs(parents[i].price-item.Price) > 0.000001 ||
			absCents(setproducts.MoneyToCents(parents[i].discount)-setproducts.MoneyToCents(item.DiscountAmount)) > 1 ||
			absCents(setproducts.MoneyToCents(parents[i].vat)-setproducts.MoneyToCents(item.VATAmount)) > 1 ||
			absCents(setproducts.MoneyToCents(parents[i].beforeVAT)-setproducts.MoneyToCents(item.SumAmountExclVAT)) > 1) {
			return false, nil
		}
		if p.ExpandSetItems && !existingSetParentHasChildren(parents[i].itemType, parents[i].refGUID, childCountByRef) {
			return false, nil
		}
	}
	return true, nil
}

func existingSetParentHasChildren(itemType int, refGUID string, childCountByRef map[string]int) bool {
	return itemType != 3 || (strings.TrimSpace(refGUID) != "" && childCountByRef[refGUID] > 0)
}

func newRefGUID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		value[0:4], value[4:6], value[6:8], value[8:10], value[10:16]), nil
}

func round6(value float64) float64 { return math.Round(value*1_000_000) / 1_000_000 }
func absCents(value int64) int64 {
	if value < 0 {
		return -value
	}
	return value
}

func updatePurchaseOrderCreditor(ctx context.Context, pool txBeginner, docNo string, p updateCreditorPayload) (updateCreditorResult, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return updateCreditorResult{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var current string
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(cust_code, '')
		FROM ic_trans
		WHERE doc_no=$1 AND trans_flag=$2 AND last_status=0
		FOR UPDATE`, docNo, models.TransFlagPurchaseOrder).Scan(&current)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			var otherFlag int
			otherErr := tx.QueryRow(ctx, `
				SELECT trans_flag
				FROM ic_trans
				WHERE doc_no=$1 AND last_status=0
				ORDER BY trans_flag
				LIMIT 1`, docNo).Scan(&otherFlag)
			if otherErr == nil {
				return updateCreditorResult{}, newAppError(
					http.StatusBadRequest,
					"not_purchase_order",
					fmt.Sprintf("doc_no '%s' is trans_flag %d, not purchase order", docNo, otherFlag),
					gin.H{"doc_no": docNo, "trans_flag": otherFlag},
				)
			}
			if errors.Is(otherErr, pgx.ErrNoRows) {
				return updateCreditorResult{}, newAppError(
					http.StatusNotFound,
					"purchase_order_not_found",
					fmt.Sprintf("purchase order not found: %s", docNo),
					gin.H{"doc_no": docNo},
				)
			}
			return updateCreditorResult{}, fmt.Errorf("lookup active document: %w", otherErr)
		}
		return updateCreditorResult{}, fmt.Errorf("lookup purchase order: %w", err)
	}

	if p.ExpectedOldCustCode != "" && p.ExpectedOldCustCode != current {
		return updateCreditorResult{}, newAppError(
			http.StatusConflict,
			"creditor_changed",
			"purchase order creditor changed before this request",
			gin.H{"doc_no": docNo, "expected_old_cust_code": p.ExpectedOldCustCode, "actual_old_cust_code": current},
		)
	}

	var supplierExists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ap_supplier WHERE code=$1 AND status=0)`, p.CustCode).Scan(&supplierExists); err != nil {
		return updateCreditorResult{}, fmt.Errorf("validate supplier: %w", err)
	}
	if !supplierExists {
		return updateCreditorResult{}, newAppError(
			http.StatusBadRequest,
			"supplier_not_found",
			"supplier not found: "+p.CustCode,
			gin.H{"cust_code": p.CustCode},
		)
	}

	result := updateCreditorResult{
		DocNo:        docNo,
		OldCustCode:  current,
		NewCustCode:  p.CustCode,
		SupplierName: p.SupplierName,
		Changed:      current != p.CustCode,
	}
	if result.Changed {
		if _, err := tx.Exec(ctx, `
			UPDATE ic_trans
			SET cust_code=$1
			WHERE doc_no=$2 AND trans_flag=$3 AND last_status=0`,
			p.CustCode, docNo, models.TransFlagPurchaseOrder); err != nil {
			return updateCreditorResult{}, fmt.Errorf("update purchase order header: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE ic_trans_detail
			SET cust_code=$1
			WHERE doc_no=$2 AND trans_flag=$3 AND last_status=0`,
			p.CustCode, docNo, models.TransFlagPurchaseOrder)
		if err != nil {
			return updateCreditorResult{}, fmt.Errorf("update purchase order detail: %w", err)
		}
		result.UpdatedDetailRows = tag.RowsAffected()
	}

	if err := tx.Commit(ctx); err != nil {
		return updateCreditorResult{}, fmt.Errorf("commit creditor update: %w", err)
	}
	return result, nil
}

func (h *WriteHandler) updateERPLogCreditor(c *gin.Context, docNo string, route docRoute, custCode string, changed bool) erpLogResult {
	if !changed {
		return erpLogResult{Status: "skipped"}
	}
	tenant := strings.TrimSpace(c.GetString(middleware.TenantKey))
	if tenant == "" {
		return erpLogResult{Status: "warning", Warning: "อัปเดต SML erp_logs ไม่สำเร็จ: ไม่พบ tenant ของร้าน"}
	}
	logDB := tenant + "_logs"

	ctx, cancel := context.WithTimeout(c.Request.Context(), 2*time.Second)
	defer cancel()
	pool, err := h.dbm.Get(ctx, logDB)
	if err != nil {
		msg := erpLogWarningMessage(logDB, err)
		if h.log != nil {
			h.log.Warn("sml_erp_log_creditor_update_pool_unavailable",
				zap.String("tenant", tenant),
				zap.String("logs_db", logDB),
				zap.String("doc_no", docNo),
				zap.Error(err),
			)
		}
		return erpLogResult{Status: "warning", Warning: msg}
	}
	status, err := updateERPLogCreditor(ctx, pool, docNo, route.transFlag, custCode)
	if err != nil {
		msg := erpLogWarningMessage(logDB, err)
		if h.log != nil {
			h.log.Warn("sml_erp_log_creditor_update_failed",
				zap.String("tenant", tenant),
				zap.String("logs_db", logDB),
				zap.String("doc_no", docNo),
				zap.Int("trans_flag", route.transFlag),
				zap.Error(err),
			)
		}
		return erpLogResult{Status: "warning", Warning: msg}
	}
	return erpLogResult{Status: status}
}

func updateERPLogCreditor(ctx context.Context, pool erpLogPool, docNo string, transFlag int, custCode string) (string, error) {
	tag, err := pool.Exec(ctx, `
		UPDATE erp_logs
		SET cust_code=$1
		WHERE doc_no=$2 AND trans_flag=$3 AND function_code=1
		  AND `+smlactor.OwnedLogRowSQL,
		custCode, docNo, transFlag)
	if err != nil {
		return "warning", fmt.Errorf("update erp_logs creditor: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return "skipped", nil
	}
	return "updated", nil
}

func headerDiscountWord(totalDiscount float64) string {
	if totalDiscount == 0 {
		return ""
	}
	return fmt.Sprintf("%v", totalDiscount)
}

type txBeginner interface {
	Begin(context.Context) (pgx.Tx, error)
}

func docExists(ctx context.Context, tx pgx.Tx, docNo string, transFlag int) (bool, error) {
	var exists bool
	err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM ic_trans WHERE doc_no=$1 AND trans_flag=$2 AND last_status=0
	)`, docNo, transFlag).Scan(&exists)
	return exists, err
}

func validateRefs(ctx context.Context, tx pgx.Tx, tenant string, p docPayload, items []docItem, route docRoute) (map[string]setproducts.Product, error) {
	partyTable := "ar_customer"
	if route.partyKind == "supplier" {
		partyTable = "ap_supplier"
	}
	var ok bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM `+partyTable+` WHERE code=$1 AND status=0)`, p.CustCode).Scan(&ok); err != nil {
		return nil, fmt.Errorf("validate party: %w", err)
	}
	if !ok {
		return nil, newAppError(http.StatusBadRequest, route.partyKind+"_not_found", route.partyKind+" not found: "+p.CustCode, nil)
	}

	if p.WHCode != "" {
		if err := tx.QueryRow(ctx, warehouseExistsSQL(), p.WHCode).Scan(&ok); err != nil {
			return nil, fmt.Errorf("validate warehouse: %w", err)
		}
		if !ok {
			return nil, newAppError(http.StatusBadRequest, "warehouse_not_found", "warehouse not found: "+p.WHCode, nil)
		}
	}
	if p.WHCode != "" && p.ShelfCode != "" {
		if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ic_shelf WHERE whcode=$1 AND code=$2 AND COALESCE(status,0)=0)`, p.WHCode, p.ShelfCode).Scan(&ok); err != nil {
			return nil, fmt.Errorf("validate shelf: %w", err)
		}
		if !ok {
			return nil, newAppError(http.StatusBadRequest, "shelf_not_found", fmt.Sprintf("shelf %s not found under warehouse %s", p.ShelfCode, p.WHCode), nil)
		}
	}
	itemCodes := make([]string, 0, len(items))
	for _, item := range items {
		itemCodes = append(itemCodes, item.ItemCode)
	}
	products, err := setproducts.LoadProducts(ctx, tx, tenant, itemCodes, p.ExpandSetItems)
	if err != nil {
		if errors.Is(err, setproducts.ErrSchemaUnsupported) {
			return nil, newAppError(http.StatusConflict, "set_product_schema_unsupported", "this SML tenant does not support set-product expansion", nil)
		}
		return nil, err
	}
	rows, err := tx.Query(ctx, `SELECT TRIM(ic_code), TRIM(code)
		FROM ic_unit_use
		WHERE ic_code = ANY($1::text[]) AND COALESCE(status,0)=0
		UNION
		SELECT TRIM(code), TRIM(COALESCE(unit_standard,''))
		FROM ic_inventory
		WHERE code = ANY($1::text[]) AND TRIM(COALESCE(unit_standard,'')) <> ''`, itemCodes)
	if err != nil {
		return nil, fmt.Errorf("load product units: %w", err)
	}
	unitPairs := map[string]struct{}{}
	for rows.Next() {
		var itemCode, unitCode string
		if err := rows.Scan(&itemCode, &unitCode); err != nil {
			rows.Close()
			return nil, fmt.Errorf("scan product unit: %w", err)
		}
		unitPairs[itemCode+"\x00"+unitCode] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, fmt.Errorf("load product units: %w", err)
	}
	rows.Close()
	for i, it := range items {
		itemCode := strings.TrimSpace(it.ItemCode)
		product, found := products[itemCode]
		if !found || !product.Active {
			return nil, newAppError(http.StatusBadRequest, "product_not_found", fmt.Sprintf("item %d product not found: %s", i, itemCode), nil)
		}
		unitCode := strings.TrimSpace(it.UnitCode)
		if _, found := unitPairs[itemCode+"\x00"+unitCode]; !found {
			return nil, newAppError(http.StatusBadRequest, "unit_not_found", fmt.Sprintf("item %d unit %s not found for product %s", i, unitCode, itemCode), nil)
		}
	}
	return products, nil
}

func warehouseExistsSQL() string {
	return `SELECT EXISTS(SELECT 1 FROM ic_warehouse WHERE code=$1 AND COALESCE(status,0)=0)`
}

func normalizeInsertedDocument(ctx context.Context, tx pgx.Tx, docNo string, transFlag int) error {
	_, err := tx.Exec(ctx, `
		UPDATE ic_trans_detail d SET
			item_name = COALESCE(NULLIF(d.item_name,''), (
				SELECT i.name_1 FROM ic_inventory i WHERE i.code = d.item_code LIMIT 1
			)),
			item_type = COALESCE((
				SELECT i.item_type FROM ic_inventory i WHERE i.code = d.item_code LIMIT 1
			), d.item_type, 0),
			stand_value = COALESCE((
				SELECT u.stand_value FROM ic_unit_use u WHERE u.ic_code = d.item_code AND u.code = d.unit_code LIMIT 1
			), d.stand_value, 1),
			divide_value = COALESCE((
				SELECT u.divide_value FROM ic_unit_use u WHERE u.ic_code = d.item_code AND u.code = d.unit_code LIMIT 1
			), d.divide_value, 1),
			doc_date_calc = d.doc_date,
			doc_time_calc = d.doc_time,
			is_serial_number = COALESCE((
				SELECT i.ic_serial_no FROM ic_inventory i WHERE i.code = d.item_code LIMIT 1
			), 0)
		WHERE d.doc_no=$1 AND d.trans_flag=$2`, docNo, transFlag)
	if err != nil {
		return fmt.Errorf("normalize detail: %w", err)
	}
	return nil
}

func (h *WriteHandler) ProductWarehouseShelvesCapability(c *gin.Context) {
	api.OK(c, gin.H{"warehouse_shelves": true})
}

func (h *WriteHandler) CreateProduct(c *gin.Context) {
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
	var p createProductPayload
	if err := c.ShouldBindJSON(&p); err != nil {
		api.BadRequest(c, "invalid_json", "invalid request body", err.Error())
		return
	}
	p.Code = strings.TrimSpace(p.Code)
	p.Name = strings.TrimSpace(p.Name)
	if p.Code == "" || p.Name == "" {
		api.BadRequest(c, "validation_failed", "code and name are required", nil)
		return
	}
	unit := firstNonEmpty(p.UnitStandard, p.UnitCost)
	if unit == "" && len(p.Units) > 0 {
		unit = p.Units[0].UnitCode
	}
	if unit == "" {
		api.BadRequest(c, "validation_failed", "unit_standard or unit_cost is required", nil)
		return
	}

	pairs, err := parseProductWarehouseShelves(p.WarehouseShelves)
	if err != nil {
		api.BadRequest(c, "invalid_product_warehouse_shelves", err.Error(), nil)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 15*time.Second)
	defer cancel()
	pool := getPool(c, h.dbm)
	if pool == nil {
		return
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		api.Internal(c, "begin_failed", "begin transaction failed", err.Error())
		return
	}
	defer tx.Rollback(ctx)

	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM ic_inventory WHERE code=$1 AND status=0)`, p.Code).Scan(&exists); err != nil {
		api.Internal(c, "product_lookup_failed", "check existing product failed", err.Error())
		return
	}
	if exists {
		api.Conflict(c, "duplicate_product_code", fmt.Sprintf("product code '%s' already exists", p.Code), gin.H{"code": p.Code})
		return
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO ic_inventory (
			code, name_1, name_eng_1, name_eng_2,
			tax_type, item_type, unit_type,
			unit_cost, unit_standard, group_main, status
		) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,0)`,
		p.Code, p.Name, p.NameEng, p.NameEng2,
		p.TaxType, p.ItemType, p.UnitType,
		firstNonEmpty(p.UnitCost, unit), unit, p.GroupMain,
	)
	if err != nil {
		if isUniqueViolation(err) {
			api.Conflict(c, "duplicate_product_code", fmt.Sprintf("product code '%s' already exists", p.Code), gin.H{"code": p.Code})
			return
		}
		api.Internal(c, "product_insert_failed", "insert product failed", err.Error())
		return
	}

	units := p.Units
	if len(units) == 0 {
		units = []createProductUnit{{UnitCode: unit, UnitName: unit, StandValue: 1, DivideValue: 1}}
	}
	for i, u := range units {
		unitCode := firstNonEmpty(u.UnitCode, unit)
		stand := u.StandValue
		if stand == 0 {
			stand = 1
		}
		divide := u.DivideValue
		if divide == 0 {
			divide = 1
		}
		_, err = tx.Exec(ctx, `
			INSERT INTO ic_unit_use (ic_code, code, stand_value, divide_value, line_number)
			VALUES ($1,$2,$3,$4,$5)`,
			p.Code, unitCode, stand, divide, i)
		if err != nil && !isUniqueViolation(err) {
			api.Internal(c, "product_unit_insert_failed", fmt.Sprintf("insert unit %d failed", i), err.Error())
			return
		}
	}

	for i, pf := range p.PriceFormulas {
		unitCode := firstNonEmpty(pf.UnitCode, unit)
		_, err = tx.Exec(ctx, `
			INSERT INTO ic_inventory_price_formula (ic_code, unit_code, sale_type, price_0, tax_type, price_currency)
			VALUES ($1,$2,$3,$4,$5,$6)`,
			p.Code, unitCode, pf.SaleType, pf.Price0, pf.TaxType, pf.PriceCurrency,
		)
		if err != nil {
			api.Internal(c, "product_price_insert_failed", fmt.Sprintf("insert price formula %d failed", i), err.Error())
			return
		}
	}

	for _, pair := range pairs {
		var actual productWarehouseShelf
		var status int
		var zeroPoints bool
		// Copy only an exact, active pair from this tenant's master records.
		err := tx.QueryRow(ctx, `
			INSERT INTO public.ic_wh_shelf (ic_code, wh_code, shelf_code, status, min_point, max_point)
			SELECT $1, w.code, s.code, 1, 0, 0
			FROM public.ic_warehouse w
			JOIN public.ic_shelf s ON s.whcode COLLATE "C" = w.code COLLATE "C"
			WHERE w.code COLLATE "C" = $2 AND s.code COLLATE "C" = $3
			  AND COALESCE(w.status,0)=0 AND COALESCE(s.status,0)=0
			LIMIT 1
			RETURNING wh_code, shelf_code, status, min_point=0 AND max_point=0`,
			p.Code, pair.WHCode, pair.ShelfCode).Scan(&actual.WHCode, &actual.ShelfCode, &status, &zeroPoints)
		if errors.Is(err, pgx.ErrNoRows) {
			api.BadRequest(c, "product_warehouse_shelf_not_found",
				fmt.Sprintf("could not assign active warehouse/shelf pair: %s / %s", pair.WHCode, pair.ShelfCode), nil)
			return
		}
		if err != nil || actual != pair || status != 1 || !zeroPoints {
			h.log.Error("insert product warehouse/shelf", zap.Error(err), zap.String("product_code", p.Code),
				zap.String("warehouse", pair.WHCode), zap.String("shelf", pair.ShelfCode))
			api.Internal(c, "product_warehouse_shelf_insert_failed", "save product warehouse and shelf failed", nil)
			return
		}
	}

	if err := tx.Commit(ctx); err != nil {
		api.Internal(c, "commit_failed", "commit product failed", err.Error())
		return
	}
	data := gin.H{"code": p.Code, "status": "created"}
	if len(pairs) != 0 {
		data["warehouse_shelves"] = pairs
	}
	api.Created(c, data)
}

type appError struct {
	Status  int
	Code    string
	Message string
	Details interface{}
}

func (e *appError) Error() string { return e.Message }

func newAppError(status int, code, message string, details interface{}) *appError {
	return &appError{Status: status, Code: code, Message: message, Details: details}
}

func writeAppError(c *gin.Context, e *appError) {
	api.Error(c, e.Status, e.Code, e.Message, e.Details)
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func isUniqueViolation(err error) bool {
	if err == nil {
		return false
	}
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) && pgErr.Code == "23505" {
		return true
	}
	msg := err.Error()
	return strings.Contains(msg, "duplicate key") || strings.Contains(msg, "unique constraint")
}

func (h *WriteHandler) UpdatePurchaseOrderDocRef(c *gin.Context) {
	start := time.Now()
	docNo := strings.TrimSpace(c.Param("doc_no"))
	var p updateDocRefPayload
	if err := c.ShouldBindJSON(&p); err != nil {
		api.BadRequest(c, "invalid_json", "invalid doc_ref update payload", err.Error())
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "invalid_json")
		return
	}
	p.DocRef = strings.TrimSpace(p.DocRef)
	p.ExpectedOldDocRef = strings.TrimSpace(p.ExpectedOldDocRef)
	p.ExpectedRemark5 = strings.TrimSpace(p.ExpectedRemark5)
	if docNo == "" {
		api.BadRequest(c, "validation_failed", "doc_no is required", nil)
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "validation_failed")
		return
	}
	if p.DocRef == "" {
		api.BadRequest(c, "validation_failed", "doc_ref is required", nil)
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "validation_failed")
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	pool := getPool(c, h.dbm)
	if pool == nil {
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "db_pool_error")
		return
	}

	result, err := updatePurchaseOrderDocRef(ctx, pool, docNo, p)
	if err != nil {
		var ae *appError
		if errors.As(err, &ae) {
			writeAppError(c, ae)
			h.logWrite(c, routePurchaseOrder, docNo, 0, start, ae.Code)
			return
		}
		api.Internal(c, "purchase_order_doc_ref_update_failed", "update purchase order doc_ref failed", err.Error())
		h.logWrite(c, routePurchaseOrder, docNo, 0, start, "purchase_order_doc_ref_update_failed")
		return
	}

	api.OK(c, result)
	h.logWrite(c, routePurchaseOrder, docNo, int(result.UpdatedDetailRows)+1, start, "")
}

func updatePurchaseOrderDocRef(ctx context.Context, pool txBeginner, docNo string, p updateDocRefPayload) (updateDocRefResult, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return updateDocRefResult{}, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)

	var currentDocRef, currentRemark5 string
	err = tx.QueryRow(ctx, `
		SELECT COALESCE(doc_ref, ''), COALESCE(remark_5, '')
		FROM ic_trans
		WHERE doc_no=$1 AND trans_flag=$2 AND last_status=0
		FOR UPDATE`, docNo, models.TransFlagPurchaseOrder).Scan(&currentDocRef, &currentRemark5)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			var otherFlag int
			otherErr := tx.QueryRow(ctx, `
				SELECT trans_flag
				FROM ic_trans
				WHERE doc_no=$1 AND last_status=0
				ORDER BY trans_flag
				LIMIT 1`, docNo).Scan(&otherFlag)
			if otherErr == nil {
				return updateDocRefResult{}, newAppError(
					http.StatusBadRequest,
					"not_purchase_order",
					fmt.Sprintf("doc_no '%s' is trans_flag %d, not purchase order", docNo, otherFlag),
					gin.H{"doc_no": docNo, "trans_flag": otherFlag},
				)
			}
			if errors.Is(otherErr, pgx.ErrNoRows) {
				return updateDocRefResult{}, newAppError(
					http.StatusNotFound,
					"purchase_order_not_found",
					fmt.Sprintf("purchase order not found: %s", docNo),
					gin.H{"doc_no": docNo},
				)
			}
			return updateDocRefResult{}, fmt.Errorf("lookup active document: %w", otherErr)
		}
		return updateDocRefResult{}, fmt.Errorf("lookup purchase order: %w", err)
	}

	if p.ExpectedOldDocRef != "" && p.ExpectedOldDocRef != currentDocRef {
		return updateDocRefResult{}, newAppError(
			http.StatusConflict,
			"doc_ref_changed",
			"purchase order doc_ref does not match expected value",
			gin.H{"doc_no": docNo, "expected_old_doc_ref": p.ExpectedOldDocRef, "actual_old_doc_ref": currentDocRef},
		)
	}
	if p.ExpectedRemark5 != "" && p.ExpectedRemark5 != currentRemark5 {
		return updateDocRefResult{}, newAppError(
			http.StatusConflict,
			"remark_5_mismatch",
			"purchase order remark_5 does not match expected value",
			gin.H{"doc_no": docNo, "expected_remark_5": p.ExpectedRemark5, "actual_remark_5": currentRemark5},
		)
	}

	result := updateDocRefResult{
		DocNo:      docNo,
		OldDocRef:  currentDocRef,
		NewDocRef:  p.DocRef,
		OldRemark5: currentRemark5,
		Changed:    currentDocRef != p.DocRef,
		DryRun:     p.DryRun,
	}

	if p.DryRun {
		// Roll back — no writes for dry-run.
		return result, nil
	}

	if result.Changed {
		if _, err := tx.Exec(ctx, `
			UPDATE ic_trans
			SET doc_ref=$1
			WHERE doc_no=$2 AND trans_flag=$3 AND last_status=0`,
			p.DocRef, docNo, models.TransFlagPurchaseOrder); err != nil {
			return updateDocRefResult{}, fmt.Errorf("update purchase order header doc_ref: %w", err)
		}
		tag, err := tx.Exec(ctx, `
			UPDATE ic_trans_detail
			SET doc_ref=$1
			WHERE doc_no=$2 AND trans_flag=$3 AND last_status=0`,
			p.DocRef, docNo, models.TransFlagPurchaseOrder)
		if err != nil {
			return updateDocRefResult{}, fmt.Errorf("update purchase order detail doc_ref: %w", err)
		}
		result.UpdatedDetailRows = tag.RowsAffected()
	}

	if err := tx.Commit(ctx); err != nil {
		return updateDocRefResult{}, fmt.Errorf("commit doc_ref update: %w", err)
	}
	return result, nil
}

func (h *WriteHandler) logWrite(c *gin.Context, route docRoute, docNo string, rows int, start time.Time, errCode string) {
	if h.log == nil {
		return
	}
	fields := []zap.Field{
		zap.String("request_id", c.GetString(middleware.RequestIDKey)),
		zap.String("correlation_id", c.GetString(middleware.RequestIDKey)),
		zap.String("tenant", c.GetString(middleware.TenantKey)),
		zap.String("route", route.name),
		zap.String("doc_no", docNo),
		zap.Int("trans_flag", route.transFlag),
		zap.Int("rows_written", rows),
		zap.Int64("duration_ms", time.Since(start).Milliseconds()),
	}
	if errCode != "" {
		fields = append(fields, zap.String("error_code", errCode))
		h.log.Warn("sml_document_write", fields...)
		return
	}
	h.log.Info("sml_document_write", fields...)
}
