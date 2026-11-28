package handlers

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"html"
	"math"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"sml-api-bybos/internal/api"
	"sml-api-bybos/internal/db"
	"sml-api-bybos/internal/middleware"
	"sml-api-bybos/internal/models"
	"sml-api-bybos/internal/smlactor"
	"sml-api-bybos/internal/smlperiod"
)

const receiptDocTypeTransfer = 1
const receiptDocTypeExpense = 11

type ARReceiptHandler struct {
	dbm *db.Manager
}

func NewARReceiptHandler(dbm *db.Manager) *ARReceiptHandler {
	return &ARReceiptHandler{dbm: dbm}
}

type receiptCandidateRequest struct {
	OrderSNs []string `json:"order_sns"`
}

type receiptCandidate struct {
	OrderSN              string  `json:"order_sn"`
	InvoiceDocNo         string  `json:"invoice_doc_no,omitempty"`
	InvoiceDocDate       string  `json:"invoice_doc_date,omitempty"`
	CustCode             string  `json:"cust_code,omitempty"`
	InvoiceAmount        float64 `json:"invoice_amount,omitempty"`
	ARBalance            float64 `json:"ar_balance,omitempty"`
	AlreadyReceived      bool    `json:"already_received"`
	ExistingReceiptDocNo string  `json:"existing_receipt_doc_no,omitempty"`
	Status               string  `json:"status"`
	Message              string  `json:"message,omitempty"`
}

type createReceiptRequest struct {
	DocNo         string              `json:"doc_no"`
	DocDate       string              `json:"doc_date" binding:"required"`
	DocTime       string              `json:"doc_time" binding:"required"`
	DocFormatCode string              `json:"doc_format_code" binding:"required"`
	CustCode      string              `json:"cust_code"`
	Remark        string              `json:"remark"`
	PassbookCode  string              `json:"passbook_code" binding:"required"`
	ExpenseCode   string              `json:"expense_code"`
	Lines         []createReceiptLine `json:"lines" binding:"required,min=1"`
	ActorEmail    string              `json:"actor_email,omitempty"`
	SourceApp     string              `json:"source_app,omitempty"`
}

type createReceiptLine struct {
	OrderSN      string  `json:"order_sn" binding:"required"`
	InvoiceDocNo string  `json:"invoice_doc_no"`
	PayoutAmount float64 `json:"payout_amount"`
}

type receiptInvoice struct {
	OrderSN          string
	DocNo            string
	DocDate          time.Time
	CustCode         string
	TotalAmount      float64
	ReceiptDocNo     string
	CreditNoteAmount float64
	PaidAmount       float64
	ARBalance        float64
}

type receiptPassbook struct {
	Code       string
	Name1      string
	BankCode   string
	BankBranch string
}

// POST /api/v1/ar/receipt-candidates
func (h *ARReceiptHandler) Candidates(c *gin.Context) {
	var req receiptCandidateRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		api.BadRequest(c, "invalid_json", "invalid receipt candidate payload", err.Error())
		return
	}
	orderSNs := normalizeOrderSNs(req.OrderSNs, 200)
	if len(orderSNs) == 0 {
		api.BadRequest(c, "validation_failed", "order_sns is required", nil)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 10*time.Second)
	defer cancel()
	pool, err := h.dbm.Get(ctx, c.GetString(middleware.TenantKey))
	if err != nil {
		api.Internal(c, "db_pool_error", "connect to SML database failed", err.Error())
		return
	}

	invoices, err := loadReceiptInvoices(ctx, pool, orderSNs, nil, false)
	if err != nil {
		api.Internal(c, "receipt_candidate_failed", "load receipt candidates failed", err.Error())
		return
	}

	results := buildReceiptCandidates(orderSNs, invoices)
	api.OK(c, gin.H{"items": results})
}

func buildReceiptCandidates(orderSNs []string, invoices map[string]receiptInvoice) []receiptCandidate {
	results := make([]receiptCandidate, 0, len(orderSNs))
	for _, orderSN := range orderSNs {
		inv, ok := invoices[orderSN]
		if !ok {
			results = append(results, receiptCandidate{
				OrderSN: orderSN,
				Status:  "not_found",
				Message: "ไม่พบใบขาย SML ที่ doc_ref ตรงกับคำสั่งซื้อ Shopee",
			})
			continue
		}
		status := "ready"
		msg := ""
		alreadyReceived := false
		if inv.ARBalance <= 0 {
			if inv.ReceiptDocNo != "" {
				status = "already_received"
				alreadyReceived = true
				msg = "ใบขายนี้เคยถูกนำไปรับชำระแล้ว"
			} else {
				status = "no_balance"
				msg = "ใบขายนี้ไม่มียอดลูกหนี้คงค้าง (อาจถูกลดหนี้หรือรับชำระครบแล้ว)"
			}
		}
		results = append(results, receiptCandidate{
			OrderSN:              orderSN,
			InvoiceDocNo:         inv.DocNo,
			InvoiceDocDate:       inv.DocDate.Format("2006-01-02"),
			CustCode:             inv.CustCode,
			InvoiceAmount:        roundReceipt(inv.TotalAmount),
			ARBalance:            roundReceipt(inv.ARBalance),
			AlreadyReceived:      alreadyReceived,
			ExistingReceiptDocNo: inv.ReceiptDocNo,
			Status:               status,
			Message:              msg,
		})
	}
	return results
}

// POST /api/v1/ar/receipts
func (h *ARReceiptHandler) Create(c *gin.Context) {
	var req createReceiptRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		api.BadRequest(c, "invalid_json", "invalid receipt payload", err.Error())
		return
	}
	if err := normalizeReceiptRequest(&req); err != nil {
		api.BadRequest(c, "validation_failed", err.Error(), nil)
		return
	}

	ctx, cancel := context.WithTimeout(c.Request.Context(), 20*time.Second)
	defer cancel()
	pool, err := h.dbm.Get(ctx, c.GetString(middleware.TenantKey))
	if err != nil {
		api.Internal(c, "db_pool_error", "connect to SML database failed", err.Error())
		return
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		api.Internal(c, "receipt_tx_failed", "start receipt transaction failed", err.Error())
		return
	}
	defer tx.Rollback(ctx)

	docDate, _ := time.Parse("2006-01-02", req.DocDate)
	if req.DocNo == "" {
		req.DocNo, err = nextReceiptDocNo(ctx, tx, req.DocFormatCode, docDate)
		if err != nil {
			api.Internal(c, "receipt_doc_no_failed", "ออกเลขเอกสารรับชำระไม่สำเร็จ", err.Error())
			return
		}
	}

	receipt, err := prepareReceipt(ctx, tx, req)
	if err != nil {
		writeReceiptError(c, err)
		return
	}
	if err := insertReceipt(ctx, tx, req, receipt); err != nil {
		writeReceiptError(c, err)
		return
	}
	if err := tx.Commit(ctx); err != nil {
		api.Internal(c, "receipt_commit_failed", "commit receipt failed", err.Error())
		return
	}

	logStatus, logWarning := h.writeReceiptERPLog(c, req, docDate, receipt)
	resp := gin.H{
		"doc_no":            req.DocNo,
		"status":            "created",
		"invoice_count":     len(receipt.Lines),
		"invoice_amount":    receipt.InvoiceAmount,
		"payout_amount":     receipt.PayoutAmount,
		"difference_amount": receipt.DifferenceAmount,
		"passbook_code":     receipt.Passbook.Code,
		"expense_code":      req.ExpenseCode,
		"trans_flag":        models.TransFlagARReceipt,
		"trans_type":        models.TransTypeSale,
		"log_status":        logStatus,
	}
	if logWarning != "" {
		resp["log_warning"] = logWarning
	}
	api.Created(c, resp)
}

type preparedReceipt struct {
	Lines            []preparedReceiptLine
	CustCode         string
	InvoiceAmount    float64
	PayoutAmount     float64
	DifferenceAmount float64
	Passbook         receiptPassbook
}

type preparedReceiptLine struct {
	OrderSN       string
	InvoiceDocNo  string
	InvoiceDate   time.Time
	InvoiceAmount float64
	BalanceRef    float64
	PayoutAmount  float64
}

// receiptMenuTitle is the SML menu title for AR receipts; menu_name is
// written as "<APP> - รับชำระหนี้".
const receiptMenuTitle = "รับชำระหนี้"

// receiptApp is the registered source program stamped on receipt rows.
// normalizeReceiptRequest has already rejected unregistered values.
func receiptApp(req createReceiptRequest) string {
	return smlactor.NormalizeApp(req.SourceApp)
}

func normalizeReceiptRequest(req *createReceiptRequest) error {
	req.DocNo = strings.TrimSpace(req.DocNo)
	req.DocDate = strings.TrimSpace(req.DocDate)
	req.DocTime = strings.TrimSpace(req.DocTime)
	req.DocFormatCode = strings.TrimSpace(req.DocFormatCode)
	req.CustCode = strings.TrimSpace(req.CustCode)
	req.Remark = strings.TrimSpace(req.Remark)
	req.PassbookCode = strings.TrimSpace(req.PassbookCode)
	req.ExpenseCode = strings.TrimSpace(req.ExpenseCode)
	app, ok := smlactor.ResolveApp(req.SourceApp, "", "")
	if !ok {
		return fmt.Errorf("source_app must be one of %s", strings.Join(smlactor.AllowedApps, ", "))
	}
	req.SourceApp = app
	req.ActorEmail = smlactor.SanitizeEmail(req.ActorEmail)
	if _, err := time.Parse("2006-01-02", req.DocDate); err != nil {
		return fmt.Errorf("doc_date format must be YYYY-MM-DD")
	}
	if req.DocTime == "" || len(req.DocTime) > 5 {
		return fmt.Errorf("doc_time format must be HH:MM")
	}
	if req.DocFormatCode == "" {
		return fmt.Errorf("doc_format_code is required")
	}
	if req.PassbookCode == "" {
		return fmt.Errorf("passbook_code is required")
	}
	if len(req.Lines) == 0 {
		return fmt.Errorf("lines is required")
	}
	seen := map[string]bool{}
	for i := range req.Lines {
		req.Lines[i].OrderSN = strings.TrimSpace(req.Lines[i].OrderSN)
		req.Lines[i].InvoiceDocNo = strings.TrimSpace(req.Lines[i].InvoiceDocNo)
		if req.Lines[i].OrderSN == "" {
			return fmt.Errorf("line %d order_sn is required", i)
		}
		if seen[req.Lines[i].OrderSN] {
			return fmt.Errorf("line %d duplicate order_sn %s", i, req.Lines[i].OrderSN)
		}
		seen[req.Lines[i].OrderSN] = true
		if req.Lines[i].PayoutAmount < 0 {
			return fmt.Errorf("line %d payout_amount must be >= 0", i)
		}
	}
	return nil
}

func checkReceiptOpenPeriod(ctx context.Context, q smlperiod.RowQueryer, docDate time.Time) error {
	err := smlperiod.CheckOpenPeriod(ctx, q, docDate)
	if err == nil {
		return nil
	}
	dateStr := docDate.Format("2006-01-02")
	if errors.Is(err, smlperiod.ErrPeriodClosed) {
		return newReceiptAppError(http.StatusConflict, "accounting_period_closed", "งวดบัญชีของวันที่เอกสารปิดแล้ว: "+dateStr, gin.H{"doc_date": dateStr})
	}
	if errors.Is(err, smlperiod.ErrPeriodNotOpen) {
		return newReceiptAppError(http.StatusConflict, "accounting_period_not_open", "ไม่พบงวดบัญชีที่เปิดอยู่สำหรับวันที่เอกสาร: "+dateStr, gin.H{"doc_date": dateStr})
	}
	return err
}

func prepareReceipt(ctx context.Context, tx pgx.Tx, req createReceiptRequest) (preparedReceipt, error) {
	docDate, err := time.Parse("2006-01-02", req.DocDate)
	if err != nil {
		return preparedReceipt{}, newReceiptAppError(http.StatusBadRequest, "validation_failed", "doc_date format must be YYYY-MM-DD", nil)
	}
	if err := checkReceiptOpenPeriod(ctx, tx, docDate); err != nil {
		return preparedReceipt{}, err
	}
	if err := ensureDocFormat(ctx, tx, req.DocFormatCode); err != nil {
		return preparedReceipt{}, err
	}
	passbook, err := loadReceiptPassbook(ctx, tx, req.PassbookCode)
	if err != nil {
		return preparedReceipt{}, err
	}
	orderSNs := make([]string, 0, len(req.Lines))
	invoiceNos := make([]string, 0, len(req.Lines))
	for _, line := range req.Lines {
		orderSNs = append(orderSNs, line.OrderSN)
		if line.InvoiceDocNo != "" {
			invoiceNos = append(invoiceNos, line.InvoiceDocNo)
		}
	}
	invoices, err := loadReceiptInvoices(ctx, tx, orderSNs, invoiceNos, true)
	if err != nil {
		return preparedReceipt{}, fmt.Errorf("load invoices: %w", err)
	}
	var out preparedReceipt
	out.Passbook = passbook
	for _, line := range req.Lines {
		inv, ok := invoices[line.OrderSN]
		if !ok && line.InvoiceDocNo != "" {
			inv, ok = invoices[line.InvoiceDocNo]
		}
		if !ok {
			return out, newReceiptAppError(http.StatusBadRequest, "invoice_not_found", "ไม่พบใบขาย SML ของคำสั่งซื้อ "+line.OrderSN, nil)
		}
		if inv.ARBalance <= 0 {
			if inv.ReceiptDocNo != "" {
				return out, newReceiptAppError(http.StatusConflict, "invoice_already_received", "ใบขาย "+inv.DocNo+" เคยรับชำระแล้วในเอกสาร "+inv.ReceiptDocNo, gin.H{"receipt_doc_no": inv.ReceiptDocNo, "invoice_doc_no": inv.DocNo, "order_sn": inv.OrderSN})
			}
			return out, newReceiptAppError(http.StatusConflict, "invoice_no_ar_balance", "ใบขาย "+inv.DocNo+" ไม่มียอดลูกหนี้คงค้างสำหรับรับชำระ", gin.H{"invoice_doc_no": inv.DocNo, "order_sn": inv.OrderSN, "total_amount": roundReceipt(inv.TotalAmount), "credit_note_amount": roundReceipt(inv.CreditNoteAmount), "paid_amount": roundReceipt(inv.PaidAmount)})
		}
		if out.CustCode == "" {
			out.CustCode = inv.CustCode
		}
		if inv.CustCode != out.CustCode {
			return out, newReceiptAppError(http.StatusBadRequest, "multi_customer_not_allowed", "รายการที่เลือกมีลูกค้าหลายรหัส กรุณาแยกส่งรับชำระ", nil)
		}
		if req.CustCode != "" && req.CustCode != inv.CustCode {
			return out, newReceiptAppError(http.StatusBadRequest, "cust_code_mismatch", "cust_code ไม่ตรงกับใบขาย SML", gin.H{"request_cust_code": req.CustCode, "invoice_cust_code": inv.CustCode})
		}
		invoiceAmount := roundReceipt(inv.TotalAmount)
		balanceAmount := roundReceipt(inv.ARBalance)
		payout := roundReceipt(line.PayoutAmount)
		if payout > balanceAmount {
			return out, newReceiptAppError(http.StatusBadRequest, "payout_exceeds_invoice", "Shopee payout มากกว่ายอดลูกหนี้คงค้างของใบขาย SML รอบนี้ยังไม่รองรับ กรุณาตรวจยอดก่อนส่ง", gin.H{"order_sn": line.OrderSN, "invoice_amount": balanceAmount, "ar_balance": balanceAmount, "total_amount": invoiceAmount, "payout_amount": payout})
		}
		out.Lines = append(out.Lines, preparedReceiptLine{
			OrderSN:       line.OrderSN,
			InvoiceDocNo:  inv.DocNo,
			InvoiceDate:   inv.DocDate,
			InvoiceAmount: invoiceAmount,
			BalanceRef:    balanceAmount,
			PayoutAmount:  payout,
		})
		out.InvoiceAmount = roundReceipt(out.InvoiceAmount + balanceAmount)
		out.PayoutAmount = roundReceipt(out.PayoutAmount + payout)
	}
	out.DifferenceAmount = roundReceipt(out.InvoiceAmount - out.PayoutAmount)
	if out.DifferenceAmount > 0 {
		if req.ExpenseCode == "" {
			return out, newReceiptAppError(http.StatusBadRequest, "expense_code_required", "กรุณาเลือกค่าใช้จ่าย Shopee สำหรับส่วนต่าง", nil)
		}
		if err := ensureExpense(ctx, tx, req.ExpenseCode); err != nil {
			return out, err
		}
	}
	return out, nil
}

func insertReceipt(ctx context.Context, tx pgx.Tx, req createReceiptRequest, receipt preparedReceipt) error {
	docDate, _ := time.Parse("2006-01-02", req.DocDate)
	var exists bool
	if err := tx.QueryRow(ctx, `SELECT EXISTS(
		SELECT 1 FROM ap_ar_trans WHERE doc_no=$1
		UNION
		SELECT 1 FROM cb_trans WHERE doc_no=$1 AND trans_flag=$2
	)`, req.DocNo, models.TransFlagARReceipt).Scan(&exists); err != nil {
		return fmt.Errorf("check duplicate receipt: %w", err)
	}
	if exists {
		return newReceiptAppError(http.StatusConflict, "duplicate_receipt_doc_no", "เลขเอกสารรับชำระนี้มีอยู่แล้วใน SML: "+req.DocNo, nil)
	}

	_, err := tx.Exec(ctx, `
		INSERT INTO ap_ar_trans (
			trans_type, trans_flag, doc_date, doc_no, cust_code,
			credit_day, exchange_rate, currency_money, vat_type, vat_rate,
			total_net_value, amount, money_balance,
			sum_pay_money_cash, sum_pay_money_chq, sum_pay_money_credit, sum_pay_money_transfer,
			total_before_vat, total_discount, total_pay_money, total_debt_balance,
			total_after_discount, last_status, used_status, doc_success,
			total_pay_tax, total_debt_value, sum_pay_money_diff,
			doc_time, doc_format_code, creator_code, branch_code,
			is_manual_vat, is_cancel, create_datetime, create_date_time_now, remark, status
		) VALUES (
			$1,$2,$3,$4,$5,
			0,0,0,0,0,
			$6,0,0,
			0,0,0,0,
			0,0,0,0,
			0,0,0,0,
			0,0,0,
			$7,$8,$9,'',
			0,0,NOW(),NOW(),$10,0
		)`,
		models.TransTypeSale, models.TransFlagARReceipt, docDate, req.DocNo, receipt.CustCode,
		receipt.InvoiceAmount, req.DocTime, req.DocFormatCode, smlactor.TruncateRunes(receiptApp(req), smlactor.MaxDocumentCodeRunes), req.Remark,
	)
	if err != nil {
		return fmt.Errorf("insert ap_ar_trans: %w", err)
	}

	for i, line := range receipt.Lines {
		_, err = tx.Exec(ctx, `
			INSERT INTO ap_ar_trans_detail (
				trans_type, trans_flag, doc_date, doc_no,
				billing_no, billing_date, due_date, exchange_rate,
				sum_debt_value, sum_tax_value, sum_debt_amount, sum_discount, sum_after_discount,
				sum_pay_money_cash, sum_pay_money_chq, sum_pay_money_credit, sum_pay_money_transfer,
				sum_debt_balance, status, line_number, bill_type,
				sum_pay_money, sum_before_vat, sum_value, balance_ref, vat_rate, final_amount,
				last_status, calc_flag, ref_doc_no, ref_doc_date, create_datetime, create_date_time_now
			) VALUES (
				$1,$2,$3,$4,
				$5,$6,$6,0,
				0,0,$7,0,0,
				0,0,0,0,
				0,0,$8,$9,
				$10,0,0,$10,0,0,
				0,0,$11,$6,NOW(),NOW()
			)`,
			models.TransTypeSale, models.TransFlagARReceipt, docDate, req.DocNo,
			line.InvoiceDocNo, line.InvoiceDate, line.InvoiceAmount, i,
			models.TransFlagSaleInvoice, line.BalanceRef, line.OrderSN,
		)
		if err != nil {
			return fmt.Errorf("insert ap_ar_trans_detail %d: %w", i, err)
		}
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO cb_trans (
			trans_type, trans_flag, doc_date, doc_no,
			total_amount, total_fee_amount, total_other_amount, total_tax_at_pay, total_net_amount,
			status, cash_amount, chq_amount, tranfer_amount, card_amount, total_amount_pay,
			total_income_amount, deposit_amount, advance_amount, petty_cash_amount,
			doc_time, ap_ar_code, pay_type, doc_format_code, pay_cash_amount, money_change,
			coupon_amount, point_amount, point_qty, point_rate, total_credit_charge,
			discount_amount, total_income_other, total_expense_other, total_other_currency,
			is_doc_copy, wallet_amount, total_other_currency_charge, create_date_time_now
		) VALUES (
			$1,$2,$3,$4,
			$5,0,0,0,$5,
			0,0,0,$6,0,$5,
			0,0,0,0,
			$7,$8,1,$9,0,0,
			0,0,0,0,0,
			0,0,$10,0,
			0,0,0,NOW()
		)`,
		models.TransTypeSale, models.TransFlagARReceipt, docDate, req.DocNo,
		receipt.InvoiceAmount, receipt.PayoutAmount, req.DocTime, receipt.CustCode,
		req.DocFormatCode, receipt.DifferenceAmount,
	)
	if err != nil {
		return fmt.Errorf("insert cb_trans: %w", err)
	}

	cbLineNumber := 0
	if receipt.PayoutAmount > 0 {
		if err := insertCBDetail(ctx, tx, req, docDate, cbLineNumber, receiptDocTypeTransfer, strings.ToUpper(strings.TrimSpace(receipt.Passbook.Code)), receipt.Passbook.BankCode, receipt.Passbook.BankBranch, receipt.PayoutAmount); err != nil {
			return err
		}
		cbLineNumber++
	}
	if receipt.DifferenceAmount > 0 {
		if err := insertCBDetail(ctx, tx, req, docDate, cbLineNumber, receiptDocTypeExpense, strings.TrimSpace(req.ExpenseCode), "", "", receipt.DifferenceAmount); err != nil {
			return err
		}
		cbLineNumber++
	}

	invoiceDocNos := make([]string, 0, len(receipt.Lines))
	seenInvoices := make(map[string]bool, len(receipt.Lines))
	for _, line := range receipt.Lines {
		if line.InvoiceDocNo != "" && !seenInvoices[line.InvoiceDocNo] {
			seenInvoices[line.InvoiceDocNo] = true
			invoiceDocNos = append(invoiceDocNos, line.InvoiceDocNo)
		}
	}
	if len(invoiceDocNos) > 0 {
		if _, err := tx.Exec(ctx,
			`UPDATE ic_trans SET used_status_2 = 1 WHERE trans_flag IN (44, 46, 48) AND doc_no = ANY($1)`,
			invoiceDocNos,
		); err != nil {
			return fmt.Errorf("update ic_trans used_status_2: %w", err)
		}
	}

	if err := insertReceiptMainLog(ctx, tx, req, docDate, receipt); err != nil {
		return err
	}
	return nil
}

func insertCBDetail(ctx context.Context, tx pgx.Tx, req createReceiptRequest, docDate time.Time, lineNumber, docType int, transNumber, bankCode, bankBranch string, amount float64) error {
	if docType == receiptDocTypeTransfer {
		transNumber = strings.ToUpper(strings.TrimSpace(transNumber))
	}
	var dueDate any
	if docType == receiptDocTypeTransfer {
		dueDate = docDate
	}
	_, err := tx.Exec(ctx, `
		INSERT INTO cb_trans_detail (
			trans_type, trans_flag, doc_date, doc_no,
			trans_number, pass_book_code, bank_code, bank_branch,
			exchange_rate, amount, fee_amount, other_amount, tax_at_pay, sum_amount,
			status, line_number, chq_due_date, doc_type, doc_time,
			trans_number_type, ap_ar_type, ap_ar_code, last_status, create_date_time_now
		) VALUES (
			$1,$2,$3,$4,
			$5,'',$6,$7,
			0,$8,0,0,0,0,
			0,$9,$10,$11,$12,
			0,0,'',0,NOW()
		)`,
		models.TransTypeSale, models.TransFlagARReceipt, docDate, req.DocNo,
		transNumber, bankCode, bankBranch, amount, lineNumber, dueDate, docType, req.DocTime,
	)
	if err != nil {
		return fmt.Errorf("insert cb_trans_detail doc_type %d: %w", docType, err)
	}
	return nil
}

func newReceiptLogGUID() (string, error) {
	value := make([]byte, 16)
	if _, err := rand.Read(value); err != nil {
		return "", err
	}
	value[6] = (value[6] & 0x0f) | 0x40
	value[8] = (value[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x%04x%04x%04x%012x",
		value[0:4], value[4:6], value[6:8], value[8:10], value[10:16]), nil
}

func buildReceiptMainLogData1(req createReceiptRequest, docDate time.Time, custCode string) string {
	thaiDate := fmt.Sprintf("%d/%d/%d", docDate.Day(), int(docDate.Month()), docDate.Year()+543)
	xml := `<?xml version="1.0" encoding="utf-8"?><top>` +
		`<d t=2 f=doc_date>` + thaiDate + `</d>` +
		`<d t=1 f=doc_time>` + html.EscapeString(req.DocTime) + `</d>` +
		`<d t=1 f=doc_no>` + html.EscapeString(req.DocNo) + `</d>` +
		`<d t=1 f=doc_format_code>` + html.EscapeString(req.DocFormatCode) + `</d>` +
		`<d t=1 f=cust_code>` + html.EscapeString(custCode) + `</d>` +
		`</top>`
	return html.EscapeString(xml)
}

func insertReceiptMainLog(ctx context.Context, tx pgx.Tx, req createReceiptRequest, docDate time.Time, receipt preparedReceipt) error {
	guid, err := newReceiptLogGUID()
	if err != nil {
		return fmt.Errorf("generate receipt log guid: %w", err)
	}
	data1 := buildReceiptMainLogData1(req, docDate, receipt.CustCode)
	_, err = tx.Exec(ctx, `
		INSERT INTO logs (
			function_code, data1, data2, user_code, date_time, screen_code, guid,
			doc_date, doc_no, doc_amount, function_type, computer_name, menu_name
		)
		SELECT 1, $1, '', $10, NOW(), $2, $3, $4, $5, $6, 2, $11, $7
		WHERE NOT EXISTS (
			SELECT 1 FROM logs WHERE doc_no=$8 AND screen_code=$9 AND function_code=1
		)`,
		data1, models.TransFlagARReceipt, guid, req.DocDate, req.DocNo, receipt.InvoiceAmount,
		smlactor.MenuName(receiptApp(req), receiptMenuTitle), req.DocNo, models.TransFlagARReceipt,
		smlactor.MainLogUserCode(receiptApp(req), req.ActorEmail), smlactor.MainLogComputerName(receiptApp(req), req.ActorEmail),
	)
	if err != nil {
		return fmt.Errorf("insert receipt main log: %w", err)
	}
	return nil
}

func (h *ARReceiptHandler) writeReceiptERPLog(c *gin.Context, req createReceiptRequest, docDate time.Time, receipt preparedReceipt) (string, string) {
	tenant := strings.TrimSpace(c.GetString(middleware.TenantKey))
	if tenant == "" {
		return "warning", "บันทึก SML erp_logs ไม่สำเร็จ: ไม่พบ tenant ของร้าน"
	}
	if h.dbm == nil {
		return "warning", "บันทึก SML erp_logs ไม่สำเร็จ: ตรวจฐานข้อมูล logs ของร้านนี้"
	}
	logDB := logsDBName(tenant)
	baseCtx := context.Background()
	if c != nil && c.Request != nil {
		baseCtx = c.Request.Context()
	}
	ctx, cancel := context.WithTimeout(baseCtx, 2*time.Second)
	defer cancel()
	pool, err := h.dbm.Get(ctx, logDB)
	if err != nil {
		return "warning", receiptERPLogWarningMessage(logDB, err)
	}
	tx, err := pool.Begin(ctx)
	if err == nil {
		_, err = tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1,0))`,
			fmt.Sprintf("%s:%d:%s", tenant, models.TransFlagARReceipt, req.DocNo))
	}
	status := "warning"
	if err == nil {
		status, err = insertReceiptERPLog(ctx, tx, req, docDate, receipt)
	}
	if err == nil {
		err = tx.Commit(ctx)
	} else if tx != nil {
		_ = tx.Rollback(ctx)
	}
	if err != nil {
		return "warning", receiptERPLogWarningMessage(logDB, err)
	}
	return status, ""
}

func insertReceiptERPLog(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, req createReceiptRequest, docDate time.Time, receipt preparedReceipt) (string, error) {
	var exists bool
	if err := q.QueryRow(ctx, `
		SELECT EXISTS(
			SELECT 1 FROM erp_logs
			 WHERE doc_no=$1 AND trans_flag=$2 AND function_code=1
			   AND `+smlactor.OwnedLogRowSQL+`
			 LIMIT 1
		)`, req.DocNo, models.TransFlagARReceipt).Scan(&exists); err != nil {
		return "warning", fmt.Errorf("check duplicate erp_logs: %w", err)
	}
	if exists {
		return "skipped", nil
	}
	_, err := q.Exec(ctx, `
		INSERT INTO erp_logs (
			doc_no, doc_date, doc_time, cust_code, user_code, date_time,
			trans_flag, trans_type, computer_name, function_code, menu_name, doc_amount
		) VALUES ($1,$2,$3,$4,$9,NOW(),$5,$6,$10,1,$7,$8)`,
		req.DocNo, docDate, req.DocTime, receipt.CustCode,
		models.TransFlagARReceipt, models.TransTypeSale, smlactor.MenuName(receiptApp(req), receiptMenuTitle), receipt.InvoiceAmount,
		smlactor.ERPLogUserCode(receiptApp(req), req.ActorEmail), smlactor.ERPLogComputerName(receiptApp(req)),
	)
	if err != nil {
		return "warning", fmt.Errorf("insert erp_logs: %w", err)
	}
	return "created", nil
}

func receiptERPLogWarningMessage(logDB string, err error) string {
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

func loadReceiptInvoices(ctx context.Context, q interface {
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, orderSNs []string, invoiceNos []string, lock bool) (map[string]receiptInvoice, error) {
	query := `
		SELECT COALESCE(t.doc_ref,''), COALESCE(t.doc_no,''), t.doc_date, COALESCE(t.cust_code,''),
		       COALESCE(NULLIF(t.total_amount,0), NULLIF(t.total_after_vat,0), NULLIF(t.total_value,0), 0)::float8,
		       COALESCE((
		        SELECT d.doc_no
		          FROM ap_ar_trans_detail d
		         WHERE d.trans_flag=$3
		           AND COALESCE(d.last_status,0)=0
		           AND (d.billing_no=t.doc_no OR (COALESCE(t.doc_ref,'')<>'' AND d.ref_doc_no=t.doc_ref))
		         ORDER BY d.roworder DESC
		         LIMIT 1
		       ), ''),
		       COALESCE((
		        SELECT SUM(COALESCE(d.sum_pay_money, 0) + COALESCE(d.lost_profit_exchange_amount, 0))
		          FROM ap_ar_trans_detail d
		         WHERE d.trans_flag = $3
		           AND COALESCE(d.last_status, 0) = 0
		           AND d.billing_no = t.doc_no
		           AND COALESCE(d.bill_type, $1) = $1
		       ), 0)::float8,
		       COALESCE((
		        SELECT SUM(COALESCE(
		            (SELECT SUM(COALESCE(ad.sum_debt_amount, 0))
		               FROM ap_ar_trans_detail ad
		              WHERE ad.doc_no = cn.doc_no
		                AND ad.trans_flag = $5
		                AND COALESCE(ad.last_status, 0) = 0
		                AND ad.billing_no = t.doc_no),
		            NULLIF(cn.total_amount, 0),
		            NULLIF(cn.total_after_vat, 0),
		            NULLIF(cn.total_value, 0),
		            0))
		          FROM ic_trans cn
		         WHERE cn.trans_flag = $5
		           AND COALESCE(cn.last_status, 0) = 0
		           AND COALESCE(cn.inquiry_type, 0) IN (0, 2, 4)
		           AND (
		             cn.doc_ref = t.doc_no
		             OR EXISTS (
		               SELECT 1
		                 FROM ap_ar_trans_detail ad2
		                WHERE ad2.doc_no = cn.doc_no
		                  AND ad2.trans_flag = $5
		                  AND COALESCE(ad2.last_status, 0) = 0
		                  AND ad2.billing_no = t.doc_no
		             )
		             OR EXISTS (
		               SELECT 1
		                 FROM ic_trans_detail cd
		                WHERE cd.doc_no = cn.doc_no
		                  AND cd.trans_flag = $5
		                  AND COALESCE(cd.last_status, 0) = 0
		                  AND cd.ref_doc_no = t.doc_no
		             )
		           )
		       ), 0)::float8
		  FROM ic_trans t
		 WHERE t.trans_flag=$1
		   AND COALESCE(t.last_status,0)=0
		   AND COALESCE(t.inquiry_type, 0) IN (0, 2)
		   AND (
		     (COALESCE(t.doc_ref,'') <> '' AND t.doc_ref = ANY($2))
		     OR (COALESCE(t.doc_no,'') <> '' AND t.doc_no = ANY($4))
		   )`
	if lock {
		query += ` ORDER BY t.doc_no FOR UPDATE OF t`
	}
	rows, err := q.Query(ctx, query,
		models.TransFlagSaleInvoice,
		orderSNs,
		models.TransFlagARReceipt,
		invoiceNos,
		models.TransFlagCreditNote,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]receiptInvoice{}
	for rows.Next() {
		var inv receiptInvoice
		if err := rows.Scan(&inv.OrderSN, &inv.DocNo, &inv.DocDate, &inv.CustCode, &inv.TotalAmount, &inv.ReceiptDocNo, &inv.PaidAmount, &inv.CreditNoteAmount); err != nil {
			return nil, err
		}
		inv.OrderSN = strings.TrimSpace(inv.OrderSN)
		inv.DocNo = strings.TrimSpace(inv.DocNo)
		inv.CustCode = strings.TrimSpace(inv.CustCode)
		inv.ReceiptDocNo = strings.TrimSpace(inv.ReceiptDocNo)
		inv.ARBalance = roundReceipt(inv.TotalAmount - inv.CreditNoteAmount - inv.PaidAmount)
		if inv.ARBalance < 0 {
			inv.ARBalance = 0
		}
		if inv.OrderSN != "" {
			out[inv.OrderSN] = inv
		}
		if inv.DocNo != "" {
			out[inv.DocNo] = inv
		}
	}
	return out, rows.Err()
}

func loadReceiptPassbook(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, code string) (receiptPassbook, error) {
	var p receiptPassbook
	err := q.QueryRow(ctx, `
		SELECT COALESCE(code,''), COALESCE(name_1,''), COALESCE(bank_code,''), COALESCE(bank_branch,'')
		  FROM erp_pass_book
		 WHERE code=$1 AND COALESCE(status,0)=0`, code).
		Scan(&p.Code, &p.Name1, &p.BankCode, &p.BankBranch)
	if err == pgx.ErrNoRows {
		return p, newReceiptAppError(http.StatusBadRequest, "passbook_not_found", "ไม่พบบัญชีรับเงินใน SML: "+code, nil)
	}
	if err != nil {
		return p, fmt.Errorf("load passbook: %w", err)
	}
	return p, nil
}

func ensureExpense(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, code string) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM erp_expenses_list WHERE code=$1)`, code).Scan(&ok); err != nil {
		return fmt.Errorf("check expense: %w", err)
	}
	if !ok {
		return newReceiptAppError(http.StatusBadRequest, "expense_not_found", "ไม่พบรหัสค่าใช้จ่ายใน SML: "+code, nil)
	}
	return nil
}

func ensureDocFormat(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, code string) error {
	var ok bool
	if err := q.QueryRow(ctx, `SELECT EXISTS(SELECT 1 FROM erp_doc_format WHERE screen_code='EE' AND code=$1)`, code).Scan(&ok); err != nil {
		return fmt.Errorf("check doc format: %w", err)
	}
	if !ok {
		return newReceiptAppError(http.StatusBadRequest, "doc_format_not_found", "ไม่พบรูปแบบเอกสารรับชำระใน SML: "+code, nil)
	}
	return nil
}

func nextReceiptDocNo(ctx context.Context, q interface {
	QueryRow(context.Context, string, ...any) pgx.Row
	Query(context.Context, string, ...any) (pgx.Rows, error)
}, docFormatCode string, docDate time.Time) (string, error) {
	var format string
	if err := q.QueryRow(ctx, `SELECT COALESCE(format,'') FROM erp_doc_format WHERE screen_code='EE' AND code=$1`, docFormatCode).Scan(&format); err != nil {
		return "", err
	}
	format = strings.TrimSpace(format)
	prefix := docFormatCode
	if strings.HasPrefix(format, "@") {
		format = strings.TrimPrefix(format, "@")
	}
	if format == "" {
		format = "YYMM####"
	}
	route := docNoRoute{name: "receipt", transFlag: models.TransFlagARReceipt, table: "ap_ar_trans"}
	queryPrefix, err := docNoStaticPrefix(prefix, format, docDate)
	if err != nil {
		return "", err
	}
	rows, err := q.Query(ctx, `
		SELECT COALESCE(doc_no, '')
		  FROM ap_ar_trans
		 WHERE doc_no LIKE $1 ESCAPE '\'
		 ORDER BY doc_no DESC`,
		escapeSQLLike(queryPrefix)+"%",
	)
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var existing []string
	for rows.Next() {
		var docNo string
		if err := rows.Scan(&docNo); err != nil {
			return "", err
		}
		existing = append(existing, docNo)
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	next, err := nextDocNoFromExisting(route, prefix, format, docDate, existing)
	if err != nil {
		return "", err
	}
	return next.NextDocNo, nil
}

func normalizeOrderSNs(values []string, max int) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, value := range values {
		value = strings.TrimSpace(value)
		if value == "" || seen[value] {
			continue
		}
		seen[value] = true
		out = append(out, value)
		if max > 0 && len(out) >= max {
			break
		}
	}
	return out
}

func roundReceipt(v float64) float64 {
	return math.Round(v*100) / 100
}

type receiptAppError struct {
	Status  int
	Code    string
	Message string
	Details interface{}
}

func (e *receiptAppError) Error() string { return e.Message }

func newReceiptAppError(status int, code, message string, details interface{}) *receiptAppError {
	return &receiptAppError{Status: status, Code: code, Message: message, Details: details}
}

func writeReceiptError(c *gin.Context, err error) {
	var ae *receiptAppError
	if errors.As(err, &ae) {
		api.Error(c, ae.Status, ae.Code, ae.Message, ae.Details)
		return
	}
	var pgErr *pgconn.PgError
	if (errors.As(err, &pgErr) && pgErr.Code == "23505") || strings.Contains(strings.ToLower(err.Error()), "duplicate") {
		api.Conflict(c, "duplicate_receipt", "เอกสารรับชำระนี้มีอยู่แล้วใน SML", nil)
		return
	}
	api.Internal(c, "receipt_write_failed", "write SML receipt failed", err.Error())
}

var _ interface {
	Begin(context.Context) (pgx.Tx, error)
} = (*pgxpool.Pool)(nil)
