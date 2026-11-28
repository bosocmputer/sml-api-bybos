package compat

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"sml-api-bybos/internal/api"
	"sml-api-bybos/internal/middleware"
	"sml-api-bybos/internal/models"
)

type saleOrderForCancel struct {
	DocNo, DocTime, DocFormatCode                        string
	CustCode, BranchCode, SaleCode, WHFrom, LocationFrom string
	DocDate                                              time.Time
	VATType, InquiryType, UsedStatus, DocSuccess         int
	VATRate, TotalValue, TotalVATValue                   string
	TotalAfterVAT, TotalAmount, TotalBeforeVAT           string
	TotalDiscount, TotalExceptVAT                        string
	Items                                                []saleOrderCancelLine
}

type saleOrderCancelLine struct {
	LineNumber                                                 int
	ItemCode, ItemName, UnitCode                               string
	WHCode, ShelfCode, WHCode2, ShelfCode2, BranchCode         string
	Qty, Price, PriceExcludeVAT, DiscountAmount, TotalVATValue string
	SumAmount, SumAmountExcludeVAT                             string
	Discount                                                   string
	IsPremium, IsGetPrice, TaxType, VATType, ItemType          int
}

func (h *WriteHandler) PreviewSaleOrderVoid(c *gin.Context) {
	h.handleSaleOrderVoid(c, true)
}

func (h *WriteHandler) CreateSaleOrderVoid(c *gin.Context) {
	h.handleSaleOrderVoid(c, false)
}

func (h *WriteHandler) handleSaleOrderVoid(c *gin.Context, previewOnly bool) {
	start := time.Now()
	sourceDocNo := strings.TrimSpace(c.Param("doc_no"))
	c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, maxDocumentRequestBytes)
	var req saleInvoiceCancelRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		writeDocumentJSONError(c, "invalid sale-order cancellation payload", err)
		return
	}
	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	pool := getPool(c, h.dbm)
	if pool == nil {
		return
	}
	tenant := c.GetString(middleware.TenantKey)
	result, rows, err := executeSaleOrderVoid(ctx, pool, tenant, sourceDocNo, req, previewOnly)
	if err != nil {
		var appErr *appError
		if errorsAsAppError(err, &appErr) {
			writeAppError(c, appErr)
		} else {
			api.Internal(c, "sale_order_cancel_failed", "sale-order cancellation failed", err.Error())
		}
		h.logWrite(c, routeSaleOrderCancel, req.DocNo, rows, start, errorCode(err))
		return
	}
	if previewOnly {
		api.OK(c, result)
		h.logWrite(c, routeSaleOrderCancel, req.DocNo, 0, start, "")
		return
	}
	if result.profilePayload != nil {
		logResult := h.writeERPLog(c, *result.profilePayload, routeSaleOrderCancel, true)
		applyCancellationProfileStatus(&result, routeSaleOrderCancel, logResult)
	}
	if result.Status == "already_exists" {
		api.OK(c, result)
	} else {
		api.Created(c, result)
	}
	h.logWrite(c, routeSaleOrderCancel, result.CancelDocNo, rows, start, "")
}

func errorsAsAppError(err error, target **appError) bool {
	return errors.As(err, target)
}

func errorCode(err error) string {
	var appErr *appError
	if errors.As(err, &appErr) {
		return appErr.Code
	}
	return "sale_order_cancel_failed"
}

func executeSaleOrderVoid(ctx context.Context, pool txBeginner, tenant, sourceDocNo string, req saleInvoiceCancelRequest, previewOnly bool) (saleInvoiceCancelPreview, int, error) {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return saleInvoiceCancelPreview{}, 0, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback(ctx)
	if err := configureDocumentTransaction(ctx, tx); err != nil {
		return saleInvoiceCancelPreview{}, 0, err
	}
	if err := acquireCancellationSourceLock(ctx, tx, models.TransFlagSaleOrder, sourceDocNo); err != nil {
		return saleInvoiceCancelPreview{}, 0, err
	}
	if err := normalizeCancellationProfileRequest(&req, !previewOnly); err != nil {
		return saleInvoiceCancelPreview{}, 0, newAppError(http.StatusBadRequest, "validation_failed", err.Error(), nil)
	}
	cancelType, err := normalizedSaleOrderCancelType(req)
	if err != nil {
		return saleInvoiceCancelPreview{}, 0, newAppError(http.StatusBadRequest, "validation_failed", err.Error(), nil)
	}
	existing, err := existingSaleOrderVoid(ctx, tx, sourceDocNo)
	if err != nil {
		return saleInvoiceCancelPreview{}, 0, err
	}
	src, err := loadSaleOrderForCancel(ctx, tx, sourceDocNo, !previewOnly)
	if err != nil {
		return saleInvoiceCancelPreview{}, 0, err
	}
	if len(src.Items) > maxDocumentItems {
		return saleInvoiceCancelPreview{}, 0, newAppError(http.StatusRequestEntityTooLarge, "source_item_limit_exceeded", fmt.Sprintf("source sale order has %d items; maximum is %d", len(src.Items), maxDocumentItems), gin.H{"source_items": len(src.Items), "max_items": maxDocumentItems})
	}
	if err := validateCancellationDocFormat(ctx, tx, firstNonEmpty(req.DocFormatCode, "SSC"), "SSC"); err != nil {
		return saleInvoiceCancelPreview{}, 0, err
	}
	p, err := saleOrderCancelProfilePayload(tenant, src, req, cancelType)
	if err != nil {
		return saleInvoiceCancelPreview{}, 0, newAppError(http.StatusBadRequest, "validation_failed", err.Error(), nil)
	}
	result := saleOrderCancelPreviewFromSource(src, req, p)
	if existing != "" {
		result.Status = "already_exists"
		result.CancelDocNo = existing
		result.ExistingCancelDocNo = existing
		result.CoreStatus = "already_exists"
		if req.DocumentProfileVersion == documentProfileV1 {
			storedHash, err := storedProfileHash(ctx, tx, existing, models.TransFlagSaleOrderCancel)
			if err != nil {
				return saleInvoiceCancelPreview{}, 0, err
			}
			if err := validateExistingCancellationProfileOwnership(storedHash, p.ProfilePayloadHash, src.DocNo, existing); err != nil {
				return saleInvoiceCancelPreview{}, 0, err
			}
			p.DocNo = existing
			result.profilePayload = &p
		}
		if previewOnly {
			return result, 0, nil
		}
		rows := 0
		if req.DocumentProfileVersion == documentProfileV1 {
			rows, err = writeProfileRelations(ctx, tx, p, routeSaleOrderCancel, p.ProfilePayloadHash)
			if err != nil {
				return saleInvoiceCancelPreview{}, rows, err
			}
		}
		if err := tx.Commit(ctx); err != nil {
			return saleInvoiceCancelPreview{}, rows, fmt.Errorf("commit existing SSC reconciliation: %w", err)
		}
		return result, rows, nil
	}
	if src.DocSuccess != 0 {
		return saleInvoiceCancelPreview{}, 0, newAppError(http.StatusConflict, "source_sale_order_already_closed", "source sale order is already closed and cannot be cancelled", gin.H{"source_doc_no": src.DocNo})
	}
	if src.UsedStatus != 0 {
		return saleInvoiceCancelPreview{}, 0, newAppError(http.StatusConflict, "source_sale_order_already_used", "source sale order is already referenced but no SSC document was found", gin.H{"source_doc_no": src.DocNo})
	}
	if previewOnly {
		return result, 0, nil
	}
	docDate, err := time.Parse("2006-01-02", p.DocDate)
	if err != nil {
		return saleInvoiceCancelPreview{}, 0, newAppError(http.StatusBadRequest, "validation_failed", "doc_date format must be YYYY-MM-DD", nil)
	}
	if err := checkOpenAccountingPeriod(ctx, tx, docDate); err != nil {
		return saleInvoiceCancelPreview{}, 0, err
	}
	rows, err := insertSaleOrderCancelCore(ctx, tx, src, req, p, cancelType)
	if err != nil {
		return saleInvoiceCancelPreview{}, rows, err
	}
	if req.DocumentProfileVersion == documentProfileV1 {
		profileRows, err := writeProfileRelations(ctx, tx, p, routeSaleOrderCancel, p.ProfilePayloadHash)
		rows += profileRows
		if err != nil {
			return saleInvoiceCancelPreview{}, rows, err
		}
	}
	if err := updateCancelledSaleOrderSource(ctx, tx, src.DocNo, cancelType); err != nil {
		return saleInvoiceCancelPreview{}, rows, err
	}
	if err := tx.Commit(ctx); err != nil {
		return saleInvoiceCancelPreview{}, rows, fmt.Errorf("commit SSC: %w", err)
	}
	result.Status = "created"
	result.CoreStatus = "created"
	result.profilePayload = &p
	return result, rows, nil
}

func normalizeCancellationProfileRequest(req *saleInvoiceCancelRequest, requireDocNo bool) error {
	req.DocumentProfileVersion = strings.TrimSpace(req.DocumentProfileVersion)
	req.DocNo = strings.TrimSpace(req.DocNo)
	req.DocDate = strings.TrimSpace(req.DocDate)
	req.DocTime = strings.TrimSpace(req.DocTime)
	req.DocFormatCode = strings.TrimSpace(req.DocFormatCode)
	req.Remark = strings.TrimSpace(req.Remark)
	req.Remark2 = strings.TrimSpace(req.Remark2)
	req.Remark5 = strings.TrimSpace(req.Remark5)
	if requireDocNo && req.DocNo == "" {
		return fmt.Errorf("doc_no is required for cancellation create")
	}
	if req.DocumentProfileVersion != "" && req.DocumentProfileVersion != documentProfileV1 {
		return fmt.Errorf("document_profile_version must be %q", documentProfileV1)
	}
	// Preserve the legacy cancellation contract: the pre-Profile writers fall
	// back to today's date when doc_date is missing or malformed. Profile V1 is
	// deliberately strict because its canonical hash and audit relations must
	// all agree on the same document date.
	if req.DocumentProfileVersion == "" {
		return nil
	}
	if req.DocDate != "" {
		if _, err := time.Parse("2006-01-02", req.DocDate); err != nil {
			return fmt.Errorf("doc_date format must be YYYY-MM-DD")
		}
	}
	for _, field := range []struct{ name, value string }{{"remark", req.Remark}, {"remark_2", req.Remark2}, {"remark_5", req.Remark5}} {
		if err := validateBoundedLiteral(field.name, field.value, maxProfileTextRunes); err != nil {
			return err
		}
	}
	if !strings.HasPrefix(req.Remark5, "NEXFLOW|") {
		return fmt.Errorf("remark_5 must use NEXFLOW|<channel>|<order-or-bill>")
	}
	if err := normalizeProfileSystemCodes(&req.CreatorCode, &req.CashierCode); err != nil {
		return err
	}
	for _, field := range []struct {
		name  string
		value *string
		want  string
	}{
		{"user_request", &req.UserRequest, "NEXFLOW"},
	} {
		*field.value = strings.TrimSpace(*field.value)
		if *field.value == "" {
			*field.value = field.want
		}
		if *field.value != field.want {
			return fmt.Errorf("%s must be %s for %s", field.name, field.want, documentProfileV1)
		}
	}
	return nil
}

func normalizedSaleOrderCancelType(req saleInvoiceCancelRequest) (int, error) {
	switch req.CancelType {
	case 0, 2:
		return 2, nil
	case 1:
		return 1, nil
	default:
		return 0, fmt.Errorf("cancel_type must be 1 or 2")
	}
}

func saleOrderCancelProfilePayload(tenant string, src saleOrderForCancel, req saleInvoiceCancelRequest, cancelType int) (docPayload, error) {
	docDate, docTime, docFormat := normalizedCancellationDocFields(req, "SSC")
	p := docPayload{
		DocumentProfileVersion: req.DocumentProfileVersion, CancelType: cancelType, DocNo: req.DocNo,
		DocDate: docDate.Format("2006-01-02"), DocTime: docTime, DocFormatCode: docFormat,
		DocRef: src.DocNo, DocRefDate: src.DocDate.Format("2006-01-02"), CustCode: src.CustCode,
		BranchCode: src.BranchCode, SaleCode: src.SaleCode, WHCode: src.WHFrom, ShelfCode: src.LocationFrom,
		VATType: src.VATType, InquiryType: src.InquiryType, Remark: req.Remark, Remark2: req.Remark2,
		Remark5: req.Remark5, CreatorCode: req.CreatorCode, CashierCode: req.CashierCode,
		UserRequest: req.UserRequest, ActorEmail: req.ActorEmail, CurrencyCode: "THB", ExchangeRateDecimal: "1",
		ShipmentApplicability: "not_applicable",
	}
	if cancelType == 1 {
		p.VATRateDecimal = "0"
		p.TotalValueDecimal = "0"
		p.TotalVATValueDecimal = "0"
		p.TotalAfterVATDecimal = "0"
		p.TotalAmountDecimal = "0"
		p.TotalBeforeVATDecimal = "0"
		p.TotalDiscountDecimal = "0"
		p.TotalExceptVATDecimal = "0"
		p.Details = nil
	} else {
		p.VATRateDecimal = src.VATRate
		p.TotalValueDecimal = src.TotalValue
		p.TotalVATValueDecimal = src.TotalVATValue
		p.TotalAfterVATDecimal = src.TotalAfterVAT
		p.TotalAmountDecimal = src.TotalAmount
		p.TotalBeforeVATDecimal = src.TotalBeforeVAT
		p.TotalDiscountDecimal = src.TotalDiscount
		p.TotalExceptVATDecimal = src.TotalExceptVAT
		p.VATRate, _ = strconv.ParseFloat(src.VATRate, 64)
		p.TotalValue, _ = strconv.ParseFloat(src.TotalValue, 64)
		p.TotalVATValue, _ = strconv.ParseFloat(src.TotalVATValue, 64)
		p.TotalAfterVAT, _ = strconv.ParseFloat(src.TotalAfterVAT, 64)
		p.TotalAmount, _ = strconv.ParseFloat(src.TotalAmount, 64)
		p.TotalBeforeVAT, _ = strconv.ParseFloat(src.TotalBeforeVAT, 64)
		p.TotalDiscount, _ = strconv.ParseFloat(src.TotalDiscount, 64)
		p.TotalExceptVAT, _ = strconv.ParseFloat(src.TotalExceptVAT, 64)
		for _, line := range src.Items {
			item := docItem{LineNumber: line.LineNumber, ItemCode: line.ItemCode, ItemName: line.ItemName, UnitCode: line.UnitCode,
				WHCode: line.WHCode, ShelfCode: line.ShelfCode, WHCode2: line.WHCode2, ShelfCode2: line.ShelfCode2,
				RefDocNo: src.DocNo, RefLineNumber: line.LineNumber, DocRefType: 0, BranchCode: line.BranchCode,
				IsPremium: line.IsPremium, IsGetPrice: line.IsGetPrice, TaxType: line.TaxType, VATType: line.VATType,
				QtyDecimal: line.Qty, PriceDecimal: line.Price, PriceExcludeVATDecimal: line.PriceExcludeVAT,
				DiscountAmountDecimal: line.DiscountAmount, SumAmountDecimal: line.SumAmount,
				VATAmountDecimal: line.TotalVATValue, SumAmountExclVATDecimal: line.SumAmountExcludeVAT}
			item.Qty, _ = strconv.ParseFloat(line.Qty, 64)
			item.Price, _ = strconv.ParseFloat(line.Price, 64)
			item.PriceExcludeVAT, _ = strconv.ParseFloat(line.PriceExcludeVAT, 64)
			item.DiscountAmount, _ = strconv.ParseFloat(line.DiscountAmount, 64)
			item.SumAmount, _ = strconv.ParseFloat(line.SumAmount, 64)
			item.VATAmount, _ = strconv.ParseFloat(line.TotalVATValue, 64)
			item.TotalVATValue = item.VATAmount
			item.SumAmountExclVAT, _ = strconv.ParseFloat(line.SumAmountExcludeVAT, 64)
			p.Details = append(p.Details, item)
		}
	}
	if req.DocumentProfileVersion != documentProfileV1 {
		return p, nil
	}
	if err := normalizeAndValidateProfile(&p, p.Details, routeSaleOrderCancel); err != nil {
		return docPayload{}, err
	}
	baseHash, err := canonicalProfileHash(tenant, p, p.Details, routeSaleOrderCancel)
	if err != nil {
		return docPayload{}, err
	}
	p.ProfilePayloadHash = cancellationIntentProfileHash(tenant, models.TransFlagSaleOrder, src.DocNo, models.TransFlagSaleOrderCancel, baseHash)
	return p, nil
}

func cancellationIntentProfileHash(tenant string, sourceTransFlag int, sourceDocNo string, destinationTransFlag int, baseHash string) string {
	sum := sha256.Sum256([]byte(fmt.Sprintf("%s|%d|%s|%d|%s", strings.TrimSpace(tenant), sourceTransFlag, strings.TrimSpace(sourceDocNo), destinationTransFlag, baseHash)))
	return hex.EncodeToString(sum[:])
}

func saleOrderCancelPreviewFromSource(src saleOrderForCancel, req saleInvoiceCancelRequest, p docPayload) saleInvoiceCancelPreview {
	result := saleInvoiceCancelPreview{Status: "ready", Kind: saleInvoiceCancelKindSaleOrder, SaleDocNo: src.DocNo,
		CancelDocNo: req.DocNo, TransFlag: models.TransFlagSaleOrderCancel, DocFormatCode: p.DocFormatCode,
		DocDate: p.DocDate, CustCode: src.CustCode, SourceItemCount: len(src.Items), ItemCount: len(p.Details),
		PayloadHash: p.ProfilePayloadHash}
	result.TotalAmount = p.TotalAmount
	result.TotalValue = p.TotalValue
	result.TotalVATValue = p.TotalVATValue
	result.TotalAfterVAT = p.TotalAfterVAT
	result.SourceTotalAmount, _ = strconv.ParseFloat(src.TotalAmount, 64)
	if p.DocumentProfileVersion == documentProfileV1 {
		result.profilePayload = &p
		result.CoreStatus = "pending"
		result.ProfileStatus = "pending"
		result.RequiredChecks = []string{"core", "main_log", "erp_log"}
		result.CompletedChecks = []string{}
	}
	for _, item := range p.Details {
		result.Items = append(result.Items, saleInvoiceCancelPreviewItem{LineNumber: item.LineNumber, ItemCode: item.ItemCode,
			ItemName: item.ItemName, UnitCode: item.UnitCode, Qty: item.Qty, Price: item.Price, SumAmount: item.SumAmount,
			RefDocNo: item.RefDocNo, RefLineNumber: item.RefLineNumber, DocRefType: item.DocRefType,
			PriceExcludeVAT: item.PriceExcludeVAT, SumExcludeVAT: item.SumAmountExclVAT})
	}
	if result.Items == nil {
		result.Items = []saleInvoiceCancelPreviewItem{}
	}
	return result
}

func applyCancellationProfileStatus(result *saleInvoiceCancelPreview, route docRoute, logResult erpLogResult) {
	if result == nil || result.profilePayload == nil || result.profilePayload.DocumentProfileVersion != documentProfileV1 {
		return
	}
	result.RequiredChecks = cancellationProfileRequiredChecks(route)
	result.CompletedChecks = make([]string, 0, len(result.RequiredChecks))
	for _, check := range result.RequiredChecks {
		if check != "erp_log" {
			result.CompletedChecks = append(result.CompletedChecks, check)
		}
	}
	result.LogStatus = logResult.Status
	result.LogWarning = logResult.Warning
	result.ProfileStatus = "needs_reconciliation"
	result.ReconciliationRequired = true
	if logResult.Status != "warning" {
		result.CompletedChecks = append(result.CompletedChecks, "erp_log")
		result.ProfileStatus = "complete"
		result.ReconciliationRequired = false
	}
}

func existingSaleOrderVoid(ctx context.Context, tx pgx.Tx, sourceDocNo string) (string, error) {
	var docNo string
	err := tx.QueryRow(ctx, `SELECT COALESCE(doc_no,'') FROM ic_trans WHERE trans_flag=$1 AND COALESCE(last_status,0)=0 AND doc_ref=$2 ORDER BY doc_date DESC,doc_no DESC LIMIT 1`, models.TransFlagSaleOrderCancel, strings.TrimSpace(sourceDocNo)).Scan(&docNo)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("lookup existing SSC: %w", err)
	}
	return strings.TrimSpace(docNo), nil
}

func loadSaleOrderForCancel(ctx context.Context, tx pgx.Tx, sourceDocNo string, lock bool) (saleOrderForCancel, error) {
	query := `SELECT doc_no,doc_date,COALESCE(doc_time,''),COALESCE(doc_format_code,''),COALESCE(cust_code,''),COALESCE(branch_code,''),COALESCE(sale_code,''),COALESCE(wh_from,''),COALESCE(location_from,''),COALESCE(vat_type,0),COALESCE(vat_rate,0)::text,COALESCE(total_value,0)::text,COALESCE(total_vat_value,0)::text,COALESCE(total_after_vat,0)::text,COALESCE(total_amount,0)::text,COALESCE(total_before_vat,0)::text,COALESCE(total_discount,0)::text,COALESCE(total_except_vat,0)::text,COALESCE(inquiry_type,0),COALESCE(used_status,0),COALESCE(doc_success,0) FROM ic_trans WHERE doc_no=$1 AND trans_flag=$2 AND COALESCE(last_status,0)=0`
	if lock {
		query += ` FOR UPDATE`
	}
	var src saleOrderForCancel
	err := tx.QueryRow(ctx, query, strings.TrimSpace(sourceDocNo), models.TransFlagSaleOrder).Scan(&src.DocNo, &src.DocDate, &src.DocTime, &src.DocFormatCode, &src.CustCode, &src.BranchCode, &src.SaleCode, &src.WHFrom, &src.LocationFrom, &src.VATType, &src.VATRate, &src.TotalValue, &src.TotalVATValue, &src.TotalAfterVAT, &src.TotalAmount, &src.TotalBeforeVAT, &src.TotalDiscount, &src.TotalExceptVAT, &src.InquiryType, &src.UsedStatus, &src.DocSuccess)
	if errors.Is(err, pgx.ErrNoRows) {
		return saleOrderForCancel{}, newAppError(http.StatusNotFound, "sale_order_not_found", "source sale order not found", gin.H{"source_doc_no": sourceDocNo})
	}
	if err != nil {
		return saleOrderForCancel{}, fmt.Errorf("load source sale order: %w", err)
	}
	detailQuery := `SELECT COALESCE(line_number,0),COALESCE(item_code,''),COALESCE(item_name,''),COALESCE(unit_code,''),COALESCE(is_permium,0),COALESCE(is_get_price,0),COALESCE(wh_code,''),COALESCE(shelf_code,''),COALESCE(wh_code_2,''),COALESCE(shelf_code_2,''),COALESCE(qty,0)::text,COALESCE(price,0)::text,COALESCE(price_exclude_vat,0)::text,COALESCE(discount_amount,0)::text,COALESCE(discount,''),COALESCE(total_vat_value,0)::text,COALESCE(sum_amount,0)::text,COALESCE(sum_amount_exclude_vat,0)::text,COALESCE(tax_type,0),COALESCE(vat_type,0),COALESCE(branch_code,''),COALESCE(item_type,0)::int FROM ic_trans_detail WHERE doc_no=$1 AND trans_flag=$2 AND COALESCE(last_status,0)=0 ORDER BY COALESCE(line_number,0),roworder LIMIT $3`
	if lock {
		detailQuery += ` FOR UPDATE`
	}
	rows, err := tx.Query(ctx, detailQuery, src.DocNo, models.TransFlagSaleOrder, maxDocumentItems+1)
	if err != nil {
		return saleOrderForCancel{}, fmt.Errorf("load source sale-order details: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var line saleOrderCancelLine
		if err := rows.Scan(&line.LineNumber, &line.ItemCode, &line.ItemName, &line.UnitCode, &line.IsPremium, &line.IsGetPrice, &line.WHCode, &line.ShelfCode, &line.WHCode2, &line.ShelfCode2, &line.Qty, &line.Price, &line.PriceExcludeVAT, &line.DiscountAmount, &line.Discount, &line.TotalVATValue, &line.SumAmount, &line.SumAmountExcludeVAT, &line.TaxType, &line.VATType, &line.BranchCode, &line.ItemType); err != nil {
			return saleOrderForCancel{}, fmt.Errorf("scan source sale-order detail: %w", err)
		}
		src.Items = append(src.Items, line)
	}
	if err := rows.Err(); err != nil {
		return saleOrderForCancel{}, err
	}
	if len(src.Items) == 0 {
		return saleOrderForCancel{}, newAppError(http.StatusConflict, "sale_order_has_no_items", "source sale order has no active detail rows", gin.H{"source_doc_no": sourceDocNo})
	}
	return src, nil
}

func insertSaleOrderCancelCore(ctx context.Context, tx pgx.Tx, src saleOrderForCancel, req saleInvoiceCancelRequest, p docPayload, cancelType int) (int, error) {
	docDate, _ := time.Parse("2006-01-02", p.DocDate)
	vatRate, totalValue, totalVATValue := src.VATRate, src.TotalValue, src.TotalVATValue
	totalAfterVAT, totalAmount, totalBeforeVAT := src.TotalAfterVAT, src.TotalAmount, src.TotalBeforeVAT
	totalDiscount, discountWord, totalExceptVAT := src.TotalDiscount, headerDiscountWord(p.TotalDiscount), src.TotalExceptVAT
	if cancelType == 1 {
		vatRate, totalValue, totalVATValue = "0", "0", "0"
		totalAfterVAT, totalAmount, totalBeforeVAT = "0", "0", "0"
		totalDiscount, discountWord, totalExceptVAT = "0", "", "0"
	}
	_, err := tx.Exec(ctx, `INSERT INTO ic_trans (trans_type,trans_flag,doc_date,doc_no,doc_time,doc_format_code,cust_code,branch_code,sale_code,wh_from,location_from,vat_type,vat_rate,total_value,total_vat_value,total_after_vat,total_amount,total_before_vat,total_discount,discount_word,total_except_vat,doc_ref,doc_ref_date,inquiry_type,remark,remark_2,remark_5,user_request,creator_code,cashier_code,cancel_type,send_date,credit_date,last_status) VALUES ($1,$2,$3,$4,$5,$6,$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,$31,$32,$33,0)`,
		models.TransTypeSale, models.TransFlagSaleOrderCancel, docDate, p.DocNo, p.DocTime, p.DocFormatCode,
		src.CustCode, src.BranchCode, src.SaleCode, src.WHFrom, src.LocationFrom, src.VATType, vatRate,
		totalValue, totalVATValue, totalAfterVAT, totalAmount, totalBeforeVAT, totalDiscount, discountWord,
		totalExceptVAT, src.DocNo, src.DocDate, src.InquiryType, req.Remark, req.Remark2, req.Remark5,
		req.UserRequest, req.CreatorCode, req.CashierCode, cancelType, docDate, docDate)
	if err != nil {
		if isUniqueViolation(err) {
			return 0, newAppError(http.StatusConflict, "duplicate_doc_no", "SSC doc_no already exists", gin.H{"doc_no": p.DocNo})
		}
		return 0, fmt.Errorf("insert SSC header: %w", err)
	}
	rowsWritten := 1
	if cancelType == 1 {
		return rowsWritten, nil
	}
	var detailBatch pgx.Batch
	for _, line := range src.Items {
		detailSQL, detailArgs := saleOrderCancelDetailInsertSQLAndArgs(docDate, p.DocNo, p.DocTime, src, line)
		detailBatch.Queue(detailSQL, detailArgs...)
	}
	detailResults := tx.SendBatch(ctx, &detailBatch)
	for _, line := range src.Items {
		tag, execErr := detailResults.Exec()
		if execErr != nil {
			_ = detailResults.Close()
			return rowsWritten, fmt.Errorf("insert SSC detail %d: %w", line.LineNumber, execErr)
		}
		rowsWritten += int(tag.RowsAffected())
	}
	if err := detailResults.Close(); err != nil {
		return rowsWritten, fmt.Errorf("close SSC detail insert batch: %w", err)
	}
	if err := normalizeInsertedDocument(ctx, tx, p.DocNo, models.TransFlagSaleOrderCancel); err != nil {
		return rowsWritten, err
	}
	tag, err := tx.Exec(ctx, `INSERT INTO ap_ar_trans_detail (calc_flag, trans_type, trans_flag, doc_date, doc_no, billing_no, billing_date, line_number, last_status) VALUES (-1, $1, $2, $3, $4, $5, $6, 0, 0)`,
		models.TransTypeSale, models.TransFlagSaleOrderCancel, docDate, p.DocNo, src.DocNo, src.DocDate)
	if err != nil {
		return rowsWritten, fmt.Errorf("insert SSC receivable reference: %w", err)
	}
	rowsWritten += int(tag.RowsAffected())
	return rowsWritten, nil
}

func updateCancelledSaleOrderSource(ctx context.Context, tx pgx.Tx, sourceDocNo string, cancelType int) error {
	if cancelType == 1 {
		updated, err := tx.Exec(ctx, `UPDATE ic_trans SET last_status=1 WHERE doc_no=$1 AND trans_flag=$2 AND COALESCE(last_status,0)=0 AND COALESCE(used_status,0)=0 AND COALESCE(doc_success,0)=0`,
			sourceDocNo, models.TransFlagSaleOrder)
		if err != nil {
			return fmt.Errorf("void source sale order header: %w", err)
		}
		if updated.RowsAffected() != 1 {
			return newAppError(http.StatusConflict, "source_sale_order_state_changed", "source sale order changed before SSC creation", gin.H{"source_doc_no": sourceDocNo})
		}
		if _, err := tx.Exec(ctx, `UPDATE ic_trans_detail SET last_status=1 WHERE doc_no=$1 AND trans_flag=$2 AND COALESCE(last_status,0)<>1`,
			sourceDocNo, models.TransFlagSaleOrder); err != nil {
			return fmt.Errorf("void source sale order details: %w", err)
		}
		if _, err := tx.Exec(ctx, `UPDATE ap_ar_trans_detail SET last_status=1 WHERE doc_no=$1 AND trans_flag=$2 AND COALESCE(last_status,0)<>1`,
			sourceDocNo, models.TransFlagSaleOrder); err != nil {
			return fmt.Errorf("void source sale order receivable details: %w", err)
		}
		return nil
	}
	updated, err := tx.Exec(ctx, `UPDATE ic_trans SET used_status = 1, doc_success = CASE WHEN COALESCE((SELECT SUM(COALESCE(d.qty,0)*COALESCE(NULLIF(d.stand_value,0),1)/COALESCE(NULLIF(d.divide_value,0),1)) FROM ic_trans_detail d WHERE d.ref_doc_no=$1 AND d.trans_flag IN (37,44) AND COALESCE(d.last_status,0)=0),0) >= COALESCE((SELECT SUM(COALESCE(s.qty,0)*COALESCE(NULLIF(s.stand_value,0),1)/COALESCE(NULLIF(s.divide_value,0),1)) FROM ic_trans_detail s WHERE s.doc_no=$1 AND s.trans_flag=$2 AND COALESCE(s.last_status,0)=0),0) THEN 1 ELSE COALESCE(doc_success,0) END WHERE doc_no=$1 AND trans_flag=$2 AND COALESCE(last_status,0)=0 AND COALESCE(used_status,0)=0`,
		sourceDocNo, models.TransFlagSaleOrder)
	if err != nil {
		return fmt.Errorf("mark source sale order used: %w", err)
	}
	if updated.RowsAffected() != 1 {
		return newAppError(http.StatusConflict, "source_sale_order_state_changed", "source sale order changed before SSC creation", gin.H{"source_doc_no": sourceDocNo})
	}
	return nil
}

func saleOrderCancelDetailInsertSQLAndArgs(docDate time.Time, cancelDocNo, docTime string, src saleOrderForCancel, line saleOrderCancelLine) (string, []any) {
	sqlStr := `INSERT INTO ic_trans_detail (trans_type,trans_flag,doc_date,doc_no,line_number,cust_code,doc_time,calc_flag,inquiry_type,item_code,item_name,unit_code,is_permium,is_get_price,wh_code,shelf_code,wh_code_2,shelf_code_2,qty,price,price_exclude_vat,discount_amount,discount,total_vat_value,sum_amount,sum_amount_exclude_vat,tax_type,vat_type,ref_doc_no,ref_line_number,ref_row,doc_ref_type,branch_code,item_type,last_status) VALUES ($1,$2,$3,$4,$5,$6,$7,-1,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17,$18,$19,$20,$21,$22,$23,$24,$25,$26,$27,$28,$29,$30,0,$31,$32,0)`
	args := []any{
		models.TransTypeSale, models.TransFlagSaleOrderCancel, docDate, cancelDocNo, line.LineNumber,
		src.CustCode, docTime, src.InquiryType, line.ItemCode, line.ItemName, line.UnitCode,
		line.IsPremium, line.IsGetPrice, line.WHCode, line.ShelfCode, line.WHCode2, line.ShelfCode2,
		line.Qty, line.Price, line.PriceExcludeVAT, line.DiscountAmount, line.Discount, line.TotalVATValue,
		line.SumAmount, line.SumAmountExcludeVAT, line.TaxType, line.VATType,
		src.DocNo, line.LineNumber, line.LineNumber, line.BranchCode, line.ItemType,
	}
	return sqlStr, args
}
