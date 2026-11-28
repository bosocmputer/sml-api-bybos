package compat

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"sml-api-bybos/internal/models"
	"sml-api-bybos/internal/smlperiod"
)

type cancellationLockFake struct {
	calls []string
	err   error
}

func (f *cancellationLockFake) Exec(_ context.Context, sql string, _ ...any) (pgconn.CommandTag, error) {
	f.calls = append(f.calls, sql)
	return pgconn.CommandTag{}, f.err
}

func TestCreditNoteRouteUsesCreditNoteTransFlag(t *testing.T) {
	if routeCreditNote.name != "creditnote" {
		t.Fatalf("route name = %q", routeCreditNote.name)
	}
	if routeCreditNote.transFlag != models.TransFlagCreditNote {
		t.Fatalf("trans_flag = %d, want %d", routeCreditNote.transFlag, models.TransFlagCreditNote)
	}
	if routeCreditNote.transType != models.TransTypeSale || routeCreditNote.itemKey != "details" {
		t.Fatalf("route = %+v, want sale detail route", routeCreditNote)
	}
}

func TestSaleInvoiceCancelRouteUsesCancelSaleTransFlag(t *testing.T) {
	if routeSaleInvoiceCancel.name != "saleinvoicecancel" {
		t.Fatalf("route name = %q", routeSaleInvoiceCancel.name)
	}
	if routeSaleInvoiceCancel.transFlag != models.TransFlagSaleInvoiceCancel {
		t.Fatalf("trans_flag = %d, want %d", routeSaleInvoiceCancel.transFlag, models.TransFlagSaleInvoiceCancel)
	}
	if routeSaleInvoiceCancel.transType != models.TransTypeSale || routeSaleInvoiceCancel.itemKey != "" {
		t.Fatalf("route = %+v, want header-only sale cancellation route", routeSaleInvoiceCancel)
	}
}

func TestSaleOrderCancelRouteUsesVerifiedSSCContract(t *testing.T) {
	if routeSaleOrderCancel.name != "saleordercancel" || routeSaleOrderCancel.transFlag != models.TransFlagSaleOrderCancel {
		t.Fatalf("route=%+v", routeSaleOrderCancel)
	}
	if routeSaleOrderCancel.transType != models.TransTypeSale || routeSaleOrderCancel.itemKey != "details" || routeSaleOrderCancel.menuTitle != "" {
		t.Fatalf("route=%+v, want detail route with blank SML menu", routeSaleOrderCancel)
	}
}

func TestCancellationSourceLockIsSharedAndBounded(t *testing.T) {
	fake := &cancellationLockFake{}
	if err := acquireCancellationSourceLock(context.Background(), fake, models.TransFlagSaleInvoice, "INV-1"); err != nil {
		t.Fatal(err)
	}
	if len(fake.calls) != 2 || !strings.Contains(fake.calls[0], "lock_timeout") || !strings.Contains(fake.calls[1], "pg_advisory_xact_lock") {
		t.Fatalf("calls=%v", fake.calls)
	}
	busy := &cancellationLockFake{err: &pgconn.PgError{Code: "55P03"}}
	err := acquireCancellationSourceLock(context.Background(), busy, models.TransFlagSaleInvoice, "INV-1")
	var appErr *appError
	if !errors.As(err, &appErr) || appErr.Code != "document_busy" || appErr.Status != 409 {
		t.Fatalf("err=%#v", err)
	}
}

func TestCancellationProfileNeverAdoptsManualSMLDocument(t *testing.T) {
	err := validateExistingCancellationProfileOwnership("", strings.Repeat("a", 64), "INV-1", "CN-1")
	var appErr *appError
	if !errors.As(err, &appErr) || appErr.Code != "source_already_cancelled_externally" || appErr.Status != 409 {
		t.Fatalf("manual ownership error=%#v", err)
	}
	if err := validateExistingCancellationProfileOwnership(strings.Repeat("a", 64), strings.Repeat("a", 64), "INV-1", "CN-1"); err != nil {
		t.Fatalf("matching owned profile rejected: %v", err)
	}
	err = conflictingCancellationError("INV-1", "SIC-1", models.TransFlagSaleInvoiceCancel)
	if !errors.As(err, &appErr) || appErr.Code != "source_already_cancelled" {
		t.Fatalf("cross-kind error=%#v", err)
	}
}

func TestCancellationDateValidationPreservesLegacyCompatibility(t *testing.T) {
	legacy := saleInvoiceCancelRequest{DocNo: "CN-LEGACY", DocDate: "legacy-invalid-date"}
	if err := normalizeCancellationProfileRequest(&legacy, true); err != nil {
		t.Fatalf("legacy request must retain date fallback behavior: %v", err)
	}
	profile := saleInvoiceCancelRequest{
		DocumentProfileVersion: documentProfileV1,
		DocNo:                  "CN-PROFILE",
		DocDate:                "invalid-profile-date",
		Remark5:                "NEXFLOW|shopee_realtime|ORDER-1",
	}
	if err := normalizeCancellationProfileRequest(&profile, true); err == nil || !strings.Contains(err.Error(), "doc_date format") {
		t.Fatalf("Profile V1 must reject an ambiguous document date: %v", err)
	}
}

func TestSaleOrderCancelProfileMatchesFrozenParity(t *testing.T) {
	src := saleOrderForCancelFixture()
	req := saleInvoiceCancelRequest{
		DocNo: "BF-SSC26090001", DocDate: "2026-09-03", DocTime: "13:49", DocFormatCode: "SSC",
		DocumentProfileVersion: documentProfileV1, Remark: "Shopee cancelled", Remark2: "full reversal",
		Remark5: "NEXFLOW|shopee_realtime|ORDER-1", CreatorCode: "BILLFLOW", CashierCode: "BILLFLOW", UserRequest: "NEXFLOW",
	}
	p, err := saleOrderCancelProfilePayload("aoy", src, req, 2)
	if err != nil {
		t.Fatal(err)
	}
	if p.DocRef != src.DocNo || len(p.Details) != 1 || p.Details[0].RefDocNo != src.DocNo || p.Details[0].RefLineNumber != 0 {
		t.Fatalf("profile payload=%+v detail=%+v", p, p.Details)
	}
	if p.ProfilePayloadHash == "" || p.TotalAmountDecimal != "600" || p.Details[0].QtyDecimal != "2" {
		t.Fatalf("exact/hash fields missing: %+v", p)
	}
	if got := cancellationDetailCalcFlag(routeSaleOrderCancel); got != -1 {
		t.Fatalf("SSC calc_flag=%d want -1", got)
	}
	body, err := buildERPLogDataNew(p, routeSaleOrderCancel)
	if err != nil {
		t.Fatal(err)
	}
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(body, &sections); err != nil {
		t.Fatal(err)
	}
	gotKeys := make([]string, 0, len(sections))
	for key := range sections {
		gotKeys = append(gotKeys, key)
	}
	wantKeys := []string{"screenbottom", "screendetail", "screenmore", "screentop"}
	if !sameSortedStrings(gotKeys, wantKeys) {
		t.Fatalf("sections=%v want=%v", gotKeys, wantKeys)
	}
	encoded := buildMainLogData1(p, routeSaleOrderCancel)
	for _, want := range []string{"cancel_type", "SO26090001", "NEXFLOW"} {
		if !strings.Contains(encoded, want) {
			t.Fatalf("main log missing %q: %s", want, encoded)
		}
	}
}

func TestSaleInvoiceVoidProfileIsHeaderOnlyAndMatchesFrozenAuditShape(t *testing.T) {
	src := saleInvoiceForCancelFixture(1)
	req := profileCancellationRequest("BF-SIC26090001", "SIC")
	p, err := saleInvoiceCancellationProfilePayload("aoy", src, req, routeSaleInvoiceCancel)
	if err != nil {
		t.Fatal(err)
	}
	if len(p.Details) != 0 || p.TotalAmountDecimal != "0" || p.DocRef != src.DocNo {
		t.Fatalf("SIC profile=%+v", p)
	}
	tx := &docRefFakeTx{}
	if _, err := writeProfileRelations(context.Background(), tx, p, routeSaleInvoiceCancel, p.ProfilePayloadHash); err != nil {
		t.Fatal(err)
	}
	if len(tx.execCalls) != 1 || !strings.Contains(tx.execCalls[0].sql, "INSERT INTO logs") || testCallsContainSQL(tx.execCalls, "gl_journal") || testCallsContainSQL(tx.execCalls, "ap_ar") {
		t.Fatalf("SIC relation writes=%+v", tx.execCalls)
	}
	if !testArgsContain(tx.execCalls[0].args, "menu_so_invoice_cancel") {
		t.Fatalf("SIC main-log menu missing: %#v", tx.execCalls[0].args)
	}
	body, err := buildERPLogDataNew(p, routeSaleInvoiceCancel)
	if err != nil {
		t.Fatal(err)
	}
	assertERPSections(t, body, []string{"screenbottom", "screendetail", "screenmore", "screentop"})
}

func TestCreditNoteProfileMatchesVATReceivableAndExactSourceReferences(t *testing.T) {
	for _, vatType := range []int{0, 1, 2} {
		t.Run(fmt.Sprintf("vat_type_%d", vatType), func(t *testing.T) {
			src := saleInvoiceForCancelFixture(vatType)
			req := profileCancellationRequest(fmt.Sprintf("BF-CN-%d", vatType), "CN")
			p, err := saleInvoiceCancellationProfilePayload("aoy", src, req, routeCreditNote)
			if err != nil {
				t.Fatal(err)
			}
			if len(p.Details) != 1 || p.Details[0].RefDocNo != src.DocNo || p.Details[0].BranchCode != "" || p.Details[0].DocRefType != 1 {
				t.Fatalf("CN references=%+v", p.Details)
			}
			refAmount, receivableAmount := creditNoteReferenceAmounts(src)
			if refAmount != src.TotalAmountDecimal || receivableAmount != src.TotalAmountDecimal {
				t.Fatalf("reference authority=%s/%s source=%+v", refAmount, receivableAmount, src)
			}
			tx := &docRefFakeTx{}
			if _, err := writeProfileRelations(context.Background(), tx, p, routeCreditNote, p.ProfilePayloadHash); err != nil {
				t.Fatal(err)
			}
			if len(tx.execCalls) != 3 || !strings.Contains(tx.execCalls[0].sql, "gl_journal_vat_sale") ||
				!strings.Contains(tx.execCalls[1].sql, "ap_ar_trans_detail") || !strings.Contains(tx.execCalls[2].sql, "INSERT INTO logs") {
				t.Fatalf("CN relation writes=%+v", tx.execCalls)
			}
			body, err := buildERPLogDataNew(p, routeCreditNote)
			if err != nil {
				t.Fatal(err)
			}
			assertERPSections(t, body, []string{"screenbottom", "screendetail", "screengldetail", "screengltop", "screenmore", "screenpay", "screentop", "screenvatsale", "screenwithholdingtax"})
			var sections map[string]json.RawMessage
			_ = json.Unmarshal(body, &sections)
			var details []map[string]any
			_ = json.Unmarshal(sections["screendetail"], &details)
			if len(details) != 1 || details[0]["ref_doc_no"] != src.DocNo || details[0]["branch_code"] != "" {
				t.Fatalf("CN ERP detail=%+v", details)
			}
		})
	}
}

func profileCancellationRequest(docNo, format string) saleInvoiceCancelRequest {
	return saleInvoiceCancelRequest{
		DocumentProfileVersion: documentProfileV1, DocNo: docNo, DocDate: "2026-09-03", DocTime: "11:25",
		DocFormatCode: format, Remark: "Synthetic cancellation", Remark2: "full reversal",
		Remark5: "NEXFLOW|shopee_realtime|ORDER-1", CreatorCode: "BILLFLOW", CashierCode: "BILLFLOW", UserRequest: "NEXFLOW",
	}
}

func saleInvoiceForCancelFixture(vatType int) saleInvoiceForCancel {
	before, vat, after, total := "280.37", "19.63", "300", "300"
	if vatType == 0 {
		before, vat, after, total = "300", "21", "321", "321"
	}
	if vatType == 2 {
		before, vat, after, total = "0", "0", "0", "300"
	}
	detailBefore := before
	if vatType == 2 {
		detailBefore = "300"
	}
	return saleInvoiceForCancel{
		DocNo: "INV-SYNTHETIC", DocDate: time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC), DocTime: "11:24",
		DocFormatCode: "INV", CustCode: "AR-1", BranchCode: "", WHFrom: "AB-1", LocationFrom: "001",
		VATType: vatType, VATRate: 7, VATRateDecimal: "7", TotalValue: 300, TotalValueDecimal: "300",
		TotalBeforeVATDecimal: before, TotalVATValueDecimal: vat, TotalAfterVATDecimal: after,
		TotalAmountDecimal: total, TotalDiscountDecimal: "0", TotalExceptVATDecimal: "0",
		Items: []saleInvoiceCancelLine{{LineNumber: 0, ItemCode: "AH-0001", ItemName: "Synthetic item", UnitCode: "ชิ้น",
			WHCode: "AB-1", ShelfCode: "001", BranchCode: "", Qty: 1, QtyDecimal: "1", Price: 300,
			PriceDecimal: "300", PriceExcludeVATDecimal: detailBefore, DiscountAmountDecimal: "0",
			TotalVATValueDecimal: vat, SumAmountDecimal: "300", SumAmountExclVATDecimal: detailBefore,
			TaxType: 1, VATType: vatType}},
	}
}

func assertERPSections(t *testing.T, body []byte, want []string) {
	t.Helper()
	var sections map[string]json.RawMessage
	if err := json.Unmarshal(body, &sections); err != nil {
		t.Fatal(err)
	}
	got := make([]string, 0, len(sections))
	for key := range sections {
		got = append(got, key)
	}
	if !sameSortedStrings(got, want) {
		t.Fatalf("ERP sections=%v want=%v", got, want)
	}
}

func testCallsContainSQL(calls []docRefExecCall, fragment string) bool {
	for _, call := range calls {
		if strings.Contains(call.sql, fragment) {
			return true
		}
	}
	return false
}

func sameSortedStrings(got, want []string) bool {
	sortStrings := func(values []string) []string {
		out := append([]string(nil), values...)
		for i := range out {
			for j := i + 1; j < len(out); j++ {
				if out[j] < out[i] {
					out[i], out[j] = out[j], out[i]
				}
			}
		}
		return out
	}
	return reflect.DeepEqual(sortStrings(got), sortStrings(want))
}

func saleOrderForCancelFixture() saleOrderForCancel {
	return saleOrderForCancel{
		DocNo: "SO26090001", DocDate: time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC), DocTime: "13:48",
		DocFormatCode: "SO", CustCode: "AR-1", BranchCode: "", WHFrom: "AB-1", LocationFrom: "001",
		VATType: 1, VATRate: "7.00", InquiryType: 0, TotalValue: "600.00", TotalBeforeVAT: "560.75",
		TotalVATValue: "39.25", TotalAfterVAT: "600.00", TotalAmount: "600.00", TotalDiscount: "0",
		TotalExceptVAT: "0", Items: []saleOrderCancelLine{{LineNumber: 0, ItemCode: "AH-0001", ItemName: "Synthetic item",
			UnitCode: "กล่อง", WHCode: "AB-1", ShelfCode: "001", BranchCode: "000", Qty: "2.00", Price: "300.00",
			PriceExcludeVAT: "280.375", DiscountAmount: "0", TotalVATValue: "39.25", SumAmount: "600.00",
			SumAmountExcludeVAT: "560.75", TaxType: 1, VATType: 1}},
	}
}

func TestNormalizedCancelDocFieldsDefaultsToCreditNote(t *testing.T) {
	docDate, docTime, docFormat := normalizedCancelDocFields(saleInvoiceCancelRequest{})
	if docDate.Format("2006-01-02") != time.Now().Format("2006-01-02") {
		t.Fatalf("doc date = %s, want today", docDate.Format("2006-01-02"))
	}
	if docTime == "" {
		t.Fatal("doc time should default to current HH:mm")
	}
	if docFormat != "CN" {
		t.Fatalf("doc format = %q, want CN", docFormat)
	}
}

func TestNormalizedCancelDocFieldsKeepsProvidedValues(t *testing.T) {
	docDate, docTime, docFormat := normalizedCancelDocFields(saleInvoiceCancelRequest{
		DocDate:       "2026-06-16",
		DocTime:       "14:30",
		DocFormatCode: "CNX",
	})
	if docDate.Format("2006-01-02") != "2026-06-16" {
		t.Fatalf("doc date = %s", docDate.Format("2006-01-02"))
	}
	if docTime != "14:30" || docFormat != "CNX" {
		t.Fatalf("doc time/format = %q/%q", docTime, docFormat)
	}
}

func TestNormalizedVoidDocFieldsDefaultsToSIC(t *testing.T) {
	_, docTime, docFormat := normalizedVoidDocFields(saleInvoiceCancelRequest{})
	if docTime == "" {
		t.Fatal("doc time should default to current HH:mm")
	}
	if docFormat != "SIC" {
		t.Fatalf("doc format = %q, want SIC", docFormat)
	}
}

type accountingFakeRow struct {
	scanFn func(dest ...any) error
}

func (r accountingFakeRow) Scan(dest ...any) error {
	if r.scanFn == nil {
		return pgx.ErrNoRows
	}
	return r.scanFn(dest...)
}

type accountingFakeRows struct {
	rows [][]any
	idx  int
	err  error
}

func (r *accountingFakeRows) Close()                                       {}
func (r *accountingFakeRows) Err() error                                   { return r.err }
func (r *accountingFakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *accountingFakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *accountingFakeRows) Values() ([]any, error)                       { return nil, nil }
func (r *accountingFakeRows) RawValues() [][]byte                          { return nil }
func (r *accountingFakeRows) Conn() *pgx.Conn                              { return nil }
func (r *accountingFakeRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}
func (r *accountingFakeRows) Scan(dest ...any) error {
	row := r.rows[r.idx-1]
	for i := range dest {
		val := reflect.ValueOf(dest[i])
		if val.Kind() != reflect.Ptr || val.IsNil() {
			return errors.New("dest must be non-nil pointer")
		}
		val.Elem().Set(reflect.ValueOf(row[i]))
	}
	return nil
}

type accountingFakeBatchResults struct {
	remaining int
}

func (b *accountingFakeBatchResults) Exec() (pgconn.CommandTag, error) {
	b.remaining--
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}
func (b *accountingFakeBatchResults) Query() (pgx.Rows, error) { return &accountingFakeRows{}, nil }
func (b *accountingFakeBatchResults) QueryRow() pgx.Row        { return accountingFakeRow{} }
func (b *accountingFakeBatchResults) Close() error             { return nil }

type accountingFakeTx struct {
	queryRowFn func(sql string, args ...any) pgx.Row
	queryFn    func(sql string, args ...any) (pgx.Rows, error)
	execFn     func(sql string, args ...any) (pgconn.CommandTag, error)
	execCalls  []docRefExecCall
	batches    []int
	committed  bool
}

func (t *accountingFakeTx) Begin(context.Context) (pgx.Tx, error) { panic("not implemented") }
func (t *accountingFakeTx) Commit(context.Context) error {
	t.committed = true
	return nil
}
func (t *accountingFakeTx) Rollback(context.Context) error { return nil }
func (t *accountingFakeTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	panic("not implemented")
}
func (t *accountingFakeTx) LargeObjects() pgx.LargeObjects { panic("not implemented") }
func (t *accountingFakeTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	panic("not implemented")
}
func (t *accountingFakeTx) Conn() *pgx.Conn { panic("not implemented") }
func (t *accountingFakeTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	if t.queryRowFn != nil {
		return t.queryRowFn(sql, args...)
	}
	return accountingFakeRow{}
}
func (t *accountingFakeTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	if t.queryFn != nil {
		return t.queryFn(sql, args...)
	}
	return &accountingFakeRows{}, nil
}
func (t *accountingFakeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.execCalls = append(t.execCalls, docRefExecCall{sql: sql, args: args})
	if t.execFn != nil {
		return t.execFn(sql, args...)
	}
	return pgconn.NewCommandTag("UPDATE 1"), nil
}
func (t *accountingFakeTx) SendBatch(_ context.Context, b *pgx.Batch) pgx.BatchResults {
	t.batches = append(t.batches, b.Len())
	return &accountingFakeBatchResults{remaining: b.Len()}
}

type accountingFakePool struct {
	tx *accountingFakeTx
}

func (p *accountingFakePool) Begin(context.Context) (pgx.Tx, error) {
	return p.tx, nil
}

func scanValuesRow(vals ...any) pgx.Row {
	return accountingFakeRow{scanFn: func(dest ...any) error {
		for i := range dest {
			reflect.ValueOf(dest[i]).Elem().Set(reflect.ValueOf(vals[i]))
		}
		return nil
	}}
}

func saleInvoiceHeaderRow(src saleInvoiceForCancel) pgx.Row {
	return scanValuesRow(
		src.DocNo, src.DocDate, src.DocTime, src.DocFormatCode,
		src.CustCode, src.BranchCode, src.SaleCode,
		src.WHFrom, src.LocationFrom,
		src.VATType, src.VATRate,
		src.TotalValue, src.TotalVATValue, src.TotalAfterVAT, src.TotalAmount,
		src.TotalBeforeVAT, src.TotalDiscount, src.TotalExceptVAT, src.InquiryType,
		src.UsedStatus, src.LastStatus, src.UsedStatus2, src.DocSuccess,
		src.VATRateDecimal, src.TotalValueDecimal, src.TotalVATValueDecimal,
		src.TotalAfterVATDecimal, src.TotalAmountDecimal, src.TotalBeforeVATDecimal,
		src.TotalDiscountDecimal, src.TotalExceptVATDecimal,
	)
}

func saleInvoiceDetailRows(items []saleInvoiceCancelLine) pgx.Rows {
	rows := make([][]any, 0, len(items))
	for _, it := range items {
		rows = append(rows, []any{
			it.LineNumber, it.ItemCode, it.ItemName, it.UnitCode,
			it.IsPremium, it.IsGetPrice,
			it.WHCode, it.ShelfCode, it.WHCode2, it.ShelfCode2,
			it.Qty, it.Price, it.PriceExcludeVAT,
			it.DiscountAmount, it.Discount,
			it.TotalVATValue,
			it.SumAmount, it.SumAmountExclVAT,
			it.TaxType, it.VATType,
			it.ItemType, it.RefGUID, it.SetRefPrice, it.SetRefQty,
			it.ItemCodeMain, it.SetRefLine, it.PriceSetRatio,
			it.BranchCode, it.QtyDecimal, it.PriceDecimal, it.PriceExcludeVATDecimal,
			it.DiscountAmountDecimal, it.TotalVATValueDecimal,
			it.SumAmountDecimal, it.SumAmountExclVATDecimal,
		})
	}
	return &accountingFakeRows{rows: rows}
}

func saleOrderHeaderRow(src saleOrderForCancel) pgx.Row {
	return scanValuesRow(
		src.DocNo, src.DocDate, src.DocTime, src.DocFormatCode,
		src.CustCode, src.BranchCode, src.SaleCode, src.WHFrom, src.LocationFrom,
		src.VATType, src.VATRate, src.TotalValue, src.TotalVATValue, src.TotalAfterVAT,
		src.TotalAmount, src.TotalBeforeVAT, src.TotalDiscount, src.TotalExceptVAT,
		src.InquiryType, src.UsedStatus, src.DocSuccess,
	)
}

func saleOrderDetailRows(items []saleOrderCancelLine) pgx.Rows {
	rows := make([][]any, 0, len(items))
	for _, line := range items {
		rows = append(rows, []any{
			line.LineNumber, line.ItemCode, line.ItemName, line.UnitCode,
			line.IsPremium, line.IsGetPrice,
			line.WHCode, line.ShelfCode, line.WHCode2, line.ShelfCode2,
			line.Qty, line.Price, line.PriceExcludeVAT,
			line.DiscountAmount, line.Discount,
			line.TotalVATValue, line.SumAmount, line.SumAmountExcludeVAT,
			line.TaxType, line.VATType, line.BranchCode, line.ItemType,
		})
	}
	return &accountingFakeRows{rows: rows}
}

func TestCheckOpenAccountingPeriodMapsClosedAndNotOpenToConflict(t *testing.T) {
	docDate := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)

	t.Run("open period passes", func(t *testing.T) {
		tx := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				return scanValuesRow(true, true, false)
			},
		}
		if err := checkOpenAccountingPeriod(context.Background(), tx, docDate); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
	})

	for _, tc := range []struct {
		name      string
		hasClosed bool
		wantErr   error
	}{
		{name: "closed period", hasClosed: true, wantErr: smlperiod.ErrPeriodClosed},
		{name: "outside configured periods", hasClosed: false, wantErr: smlperiod.ErrPeriodNotOpen},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tx := &accountingFakeTx{
				queryRowFn: func(sql string, args ...any) pgx.Row {
					return scanValuesRow(true, false, tc.hasClosed)
				},
			}
			err := checkOpenAccountingPeriod(context.Background(), tx, docDate)
			var appErr *appError
			if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != "accounting_period_closed" {
				t.Fatalf("err=%#v want 409 accounting_period_closed", err)
			}
			details, ok := appErr.Details.(gin.H)
			if !ok || details["doc_date"] != "2026-11-20" {
				t.Fatalf("details=%#v want doc_date=2026-11-20", appErr.Details)
			}
		})
	}

	t.Run("db error propagates unmapped", func(t *testing.T) {
		dbErr := errors.New("connection refused")
		tx := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				return accountingFakeRow{scanFn: func(...any) error { return dbErr }}
			},
		}
		err := checkOpenAccountingPeriod(context.Background(), tx, docDate)
		var appErr *appError
		if errors.As(err, &appErr) || !errors.Is(err, dbErr) {
			t.Fatalf("err=%v want raw dbErr", err)
		}
	})
}

func TestSaleInvoiceVoid45Guards(t *testing.T) {
	t.Run("validateSaleInvoiceVoidable rejects blocked header states and active AR receipt 239", func(t *testing.T) {
		cases := []struct {
			name       string
			mutate     func(*saleInvoiceForCancel)
			receiptDoc string
			wantCode   string
		}{
			{name: "last_status=1", mutate: func(s *saleInvoiceForCancel) { s.LastStatus = 1 }, wantCode: "sale_invoice_already_cancelled"},
			{name: "doc_success=1", mutate: func(s *saleInvoiceForCancel) { s.DocSuccess = 1 }, wantCode: "sale_invoice_already_closed"},
			{name: "used_status=1", mutate: func(s *saleInvoiceForCancel) { s.UsedStatus = 1 }, wantCode: "sale_invoice_already_referenced"},
			{name: "used_status_2=1", mutate: func(s *saleInvoiceForCancel) { s.UsedStatus2 = 1 }, wantCode: "sale_invoice_already_received"},
			{name: "active AR receipt 239", mutate: func(*saleInvoiceForCancel) {}, receiptDoc: "RC26110001", wantCode: "sale_invoice_already_received"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				src := saleInvoiceForCancelFixture(1)
				tc.mutate(&src)
				tx := &accountingFakeTx{
					queryRowFn: func(sql string, args ...any) pgx.Row {
						if !strings.Contains(sql, "ap_ar_trans_detail") || args[0] != models.TransFlagARReceipt || args[1] != src.DocNo {
							t.Fatalf("unexpected receipt guard query sql=%s args=%v", sql, args)
						}
						if tc.receiptDoc == "" {
							return accountingFakeRow{}
						}
						return scanValuesRow(tc.receiptDoc)
					},
				}
				err := validateSaleInvoiceVoidable(context.Background(), tx, src)
				var appErr *appError
				if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != tc.wantCode {
					t.Fatalf("err=%#v want 409 %s", err, tc.wantCode)
				}
				if tc.receiptDoc != "" {
					details, _ := appErr.Details.(gin.H)
					if details["receipt_doc_no"] != tc.receiptDoc || details["sale_doc_no"] != src.DocNo {
						t.Fatalf("receipt details=%#v", appErr.Details)
					}
				}
			})
		}

		clean := saleInvoiceForCancelFixture(1)
		tx := &accountingFakeTx{}
		if err := validateSaleInvoiceVoidable(context.Background(), tx, clean); err != nil {
			t.Fatalf("clean sale invoice unexpectedly blocked: %v", err)
		}
	})

	t.Run("buildSaleInvoiceVoidPreview loads any state so already-cancelled invoice returns 409", func(t *testing.T) {
		src := saleInvoiceForCancelFixture(1)
		src.LastStatus = 1
		tx := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				if strings.Contains(sql, "FROM ic_trans") && strings.Contains(sql, "WHERE doc_no=$1 AND trans_flag=$2") {
					if strings.Contains(sql, "COALESCE(last_status,0)=0") {
						t.Fatal("void preview must use loadSaleInvoiceForCancelAnyState without last_status=0 filter")
					}
					return saleInvoiceHeaderRow(src)
				}
				return accountingFakeRow{}
			},
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				if strings.Contains(sql, "FROM ic_trans_detail") {
					return saleInvoiceDetailRows(src.Items), nil
				}
				return &accountingFakeRows{}, nil
			},
		}
		_, err := buildSaleInvoiceVoidPreview(context.Background(), tx, "aoy", src.DocNo, saleInvoiceCancelRequest{}, false)
		var appErr *appError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != "sale_invoice_already_cancelled" {
			t.Fatalf("err=%#v want 409 sale_invoice_already_cancelled", err)
		}
	})
}

func TestSaleInvoiceVoid45FiveTableFlowAndPeriodGuard(t *testing.T) {
	t.Run("closeVoidedSaleInvoiceSource updates all 5 tables and checks RowsAffected=1", func(t *testing.T) {
		tx := &accountingFakeTx{}
		if err := closeVoidedSaleInvoiceSource(context.Background(), tx, "INV-1"); err != nil {
			t.Fatal(err)
		}
		if len(tx.execCalls) != 5 {
			t.Fatalf("execCalls=%d want 5", len(tx.execCalls))
		}
		wantFragments := []string{
			"UPDATE ic_trans",
			"UPDATE ic_trans_detail",
			"UPDATE ap_ar_trans_detail",
			"UPDATE cb_trans",
			"UPDATE cb_trans_detail",
		}
		for i, frag := range wantFragments {
			if !strings.Contains(tx.execCalls[i].sql, frag) {
				t.Fatalf("call %d sql=%s want %s", i, tx.execCalls[i].sql, frag)
			}
		}
		if !strings.Contains(tx.execCalls[0].sql, "COALESCE(used_status_2,0)=0") || !strings.Contains(tx.execCalls[0].sql, "COALESCE(doc_success,0)=0") {
			t.Fatalf("ic_trans update missing optimistic guards: %s", tx.execCalls[0].sql)
		}
		if !strings.Contains(tx.execCalls[3].sql, "SET status=1") || !strings.Contains(tx.execCalls[3].sql, "COALESCE(status,0)<>1") {
			t.Fatalf("cb_trans update must set status=1: %s", tx.execCalls[3].sql)
		}
		if !strings.Contains(tx.execCalls[4].sql, "SET last_status=1") {
			t.Fatalf("cb_trans_detail update must set last_status=1: %s", tx.execCalls[4].sql)
		}

		racedTx := &accountingFakeTx{
			execFn: func(sql string, args ...any) (pgconn.CommandTag, error) {
				return pgconn.NewCommandTag("UPDATE 0"), nil
			},
		}
		err := closeVoidedSaleInvoiceSource(context.Background(), racedTx, "INV-1")
		var appErr *appError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != "source_sale_state_changed" {
			t.Fatalf("err=%#v want 409 source_sale_state_changed", err)
		}
	})

	t.Run("createSaleInvoiceVoid rejects closed accounting period before insert", func(t *testing.T) {
		src := saleInvoiceForCancelFixture(1)
		tx := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				switch {
				case strings.Contains(sql, "erp_doc_format"):
					return scanValuesRow(true)
				case strings.Contains(sql, "erp_account_period"):
					return scanValuesRow(true, false, true)
				case strings.Contains(sql, "FROM ic_trans") && strings.Contains(sql, "WHERE doc_no=$1 AND trans_flag=$2"):
					return saleInvoiceHeaderRow(src)
				default:
					return accountingFakeRow{}
				}
			},
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				if strings.Contains(sql, "FROM ic_trans_detail") {
					return saleInvoiceDetailRows(src.Items), nil
				}
				return &accountingFakeRows{}, nil
			},
		}
		req := profileCancellationRequest("BF-SIC-1", "SIC")
		_, _, err := createSaleInvoiceVoid(context.Background(), &accountingFakePool{tx: tx}, "aoy", src.DocNo, req)
		var appErr *appError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != "accounting_period_closed" {
			t.Fatalf("err=%#v want 409 accounting_period_closed", err)
		}
		for _, call := range tx.execCalls {
			if strings.Contains(call.sql, "INSERT INTO ic_trans") {
				t.Fatalf("void inserted ic_trans despite closed period: %s", call.sql)
			}
		}
	})
}

func TestCreditNote48AccountingParityAndGuards(t *testing.T) {
	t.Run("creditNoteReferenceAmounts uses TotalAmount post-discount/VAT and creditNoteFinalAmount uses big.Rat", func(t *testing.T) {
		src := saleInvoiceForCancel{
			TotalValue: 300, TotalValueDecimal: "300.00",
			TotalDiscount: 50, TotalDiscountDecimal: "50.00",
			TotalAmount: 267.50, TotalAmountDecimal: "267.50",
		}
		refAmt, arAmt := creditNoteReferenceAmounts(src)
		if refAmt != "267.50" || arAmt != "267.50" {
			t.Fatalf("amounts=(%q,%q) want (267.50,267.50)", refAmt, arAmt)
		}
		if got := creditNoteFinalAmount("267.50", "267.5"); got != "0" {
			t.Fatalf("equal final_amount=%q want \"0\"", got)
		}
		if got := creditNoteFinalAmount("300.00", "250.25"); got != "49.75" {
			t.Fatalf("remaining final_amount=%q want \"49.75\"", got)
		}
		if got := creditNoteFinalAmount("", "10"); got != "0" {
			t.Fatalf("empty balance final_amount=%q want \"0\"", got)
		}
	})

	t.Run("creditNoteDetailInsertSQLAndArgs includes ref_row after ref_line_number", func(t *testing.T) {
		src := saleInvoiceForCancelFixture(1)
		it := src.Items[0]
		it.LineNumber = 3
		docDate := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
		sqlStr, args := creditNoteDetailInsertSQLAndArgs(documentProfileV1, docDate, "BF-CN-1", "11:25", src, it, "guid-1", "set-1")
		if !strings.Contains(sqlStr, "ref_doc_no, ref_line_number, ref_row, doc_ref_type") || !strings.Contains(sqlStr, "$28,$29,$30,1") {
			t.Fatalf("CN detail SQL missing ref_row: %s", sqlStr)
		}
		if len(args) != 38 {
			t.Fatalf("CN detail args=%d want 38", len(args))
		}
		if args[27] != src.DocNo || args[28] != 3 || args[29] != 3 || args[30] != it.BranchCode {
			t.Fatalf("CN ref args=%v want [%s 3 3 %s]", args[27:31], src.DocNo, it.BranchCode)
		}
	})

	t.Run("insertCreditNoteReceivableRef sets calc_flag=-1, TotalAmount base, and final_amount", func(t *testing.T) {
		src := saleInvoiceForCancelFixture(0)
		docDate := time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC)
		tx := &docRefFakeTx{}
		if err := insertCreditNoteReceivableRef(context.Background(), tx, documentProfileV1, docDate, "BF-CN-1", src, "321"); err != nil {
			t.Fatal(err)
		}
		if len(tx.execCalls) != 1 {
			t.Fatalf("execCalls=%d want 1", len(tx.execCalls))
		}
		call := tx.execCalls[0]
		if !strings.Contains(call.sql, "calc_flag,") || !strings.Contains(call.sql, "final_amount,") ||
			!strings.Contains(call.sql, "VALUES (-1,$1,$2,$3,$4,0,$5,$6,$7,$7,$7,$8,$9,1,0)") {
			t.Fatalf("unexpected CN ap_ar SQL: %s", call.sql)
		}
		if call.args[6] != "321" || call.args[7] != "0" {
			t.Fatalf("profile args=%v want debt=321 final_amount=\"0\"", call.args[6:8])
		}

		legacyTx := &docRefFakeTx{}
		if err := insertCreditNoteReceivableRef(context.Background(), legacyTx, "", docDate, "BF-CN-L", src, "321"); err != nil {
			t.Fatal(err)
		}
		if legacyTx.execCalls[0].args[6] != src.TotalAmount || legacyTx.execCalls[0].args[7] != float64(0) {
			t.Fatalf("legacy args=%v want numeric debt/0.0", legacyTx.execCalls[0].args[6:8])
		}
	})

	t.Run("buildSaleInvoiceCancelPreview blocks cash CN inquiry_type 1, 3, 5 with 400", func(t *testing.T) {
		for _, inquiryType := range []int{1, 3, 5} {
			src := saleInvoiceForCancelFixture(1)
			src.InquiryType = inquiryType
			tx := &accountingFakeTx{
				queryRowFn: func(sql string, args ...any) pgx.Row {
					if strings.Contains(sql, "FROM ic_trans") && strings.Contains(sql, "WHERE doc_no=$1 AND trans_flag=$2") {
						return saleInvoiceHeaderRow(src)
					}
					return accountingFakeRow{}
				},
				queryFn: func(sql string, args ...any) (pgx.Rows, error) {
					if strings.Contains(sql, "FROM ic_trans_detail") {
						return saleInvoiceDetailRows(src.Items), nil
					}
					return &accountingFakeRows{}, nil
				},
			}
			_, err := buildSaleInvoiceCancelPreview(context.Background(), tx, "aoy", src.DocNo, saleInvoiceCancelRequest{}, false)
			var appErr *appError
			if !errors.As(err, &appErr) || appErr.Status != http.StatusBadRequest || appErr.Code != "cash_credit_note_not_supported" {
				t.Fatalf("inquiry_type=%d err=%#v want 400 cash_credit_note_not_supported", inquiryType, err)
			}
		}
	})

	t.Run("createSaleInvoiceCancellation rejects closed accounting period before insert", func(t *testing.T) {
		src := saleInvoiceForCancelFixture(1)
		tx := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				switch {
				case strings.Contains(sql, "erp_doc_format"):
					return scanValuesRow(true)
				case strings.Contains(sql, "erp_account_period"):
					return scanValuesRow(true, false, true)
				case strings.Contains(sql, "FROM ic_trans") && strings.Contains(sql, "WHERE doc_no=$1 AND trans_flag=$2"):
					return saleInvoiceHeaderRow(src)
				default:
					return accountingFakeRow{}
				}
			},
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				if strings.Contains(sql, "FROM ic_trans_detail") {
					return saleInvoiceDetailRows(src.Items), nil
				}
				return &accountingFakeRows{}, nil
			},
		}
		req := profileCancellationRequest("BF-CN-CLOSED", "CN")
		_, _, err := createSaleInvoiceCancellation(context.Background(), &accountingFakePool{tx: tx}, "aoy", src.DocNo, req, saleInvoiceCancelKindCreditNote)
		var appErr *appError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != "accounting_period_closed" {
			t.Fatalf("err=%#v want 409 accounting_period_closed", err)
		}
		for _, call := range tx.execCalls {
			if strings.Contains(call.sql, "INSERT INTO ic_trans") {
				t.Fatalf("CN inserted ic_trans despite closed period: %s", call.sql)
			}
		}
	})
}

func TestSaleOrderVoid37ParityAndGuards(t *testing.T) {
	t.Run("normalizedSaleOrderCancelType", func(t *testing.T) {
		if got, err := normalizedSaleOrderCancelType(saleInvoiceCancelRequest{}); err != nil || got != 2 {
			t.Fatalf("default=(%d,%v) want (2,nil)", got, err)
		}
		if got, err := normalizedSaleOrderCancelType(saleInvoiceCancelRequest{CancelType: 2}); err != nil || got != 2 {
			t.Fatalf("cancel_type=2 -> (%d,%v)", got, err)
		}
		if got, err := normalizedSaleOrderCancelType(saleInvoiceCancelRequest{CancelType: 1}); err != nil || got != 1 {
			t.Fatalf("cancel_type=1 -> (%d,%v)", got, err)
		}
		if _, err := normalizedSaleOrderCancelType(saleInvoiceCancelRequest{CancelType: 3}); err == nil {
			t.Fatal("cancel_type=3 must fail")
		}
	})

	t.Run("executeSaleOrderVoid rejects doc_success=1 and closed period", func(t *testing.T) {
		closedSO := saleOrderForCancelFixture()
		closedSO.DocSuccess = 1
		txClosed := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				switch {
				case strings.Contains(sql, "erp_doc_format"):
					return scanValuesRow(true)
				case strings.Contains(sql, "FROM ic_trans WHERE doc_no=$1 AND trans_flag=$2"):
					return saleOrderHeaderRow(closedSO)
				default:
					return accountingFakeRow{}
				}
			},
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				if strings.Contains(sql, "FROM ic_trans_detail") {
					return saleOrderDetailRows(closedSO.Items), nil
				}
				return &accountingFakeRows{}, nil
			},
		}
		req := profileCancellationRequest("BF-SSC-1", "SSC")
		_, _, err := executeSaleOrderVoid(context.Background(), &accountingFakePool{tx: txClosed}, "aoy", closedSO.DocNo, req, false)
		var appErr *appError
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != "source_sale_order_already_closed" {
			t.Fatalf("err=%#v want 409 source_sale_order_already_closed", err)
		}

		activeSO := saleOrderForCancelFixture()
		txPeriod := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				switch {
				case strings.Contains(sql, "erp_doc_format"):
					return scanValuesRow(true)
				case strings.Contains(sql, "erp_account_period"):
					return scanValuesRow(true, false, true)
				case strings.Contains(sql, "FROM ic_trans WHERE doc_no=$1 AND trans_flag=$2"):
					return saleOrderHeaderRow(activeSO)
				default:
					return accountingFakeRow{}
				}
			},
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				if strings.Contains(sql, "FROM ic_trans_detail") {
					return saleOrderDetailRows(activeSO.Items), nil
				}
				return &accountingFakeRows{}, nil
			},
		}
		_, _, err = executeSaleOrderVoid(context.Background(), &accountingFakePool{tx: txPeriod}, "aoy", activeSO.DocNo, req, false)
		if !errors.As(err, &appErr) || appErr.Status != http.StatusConflict || appErr.Code != "accounting_period_closed" {
			t.Fatalf("err=%#v want 409 accounting_period_closed", err)
		}
		for _, call := range txPeriod.execCalls {
			if strings.Contains(call.sql, "INSERT INTO ic_trans") {
				t.Fatalf("SSC inserted despite closed period: %s", call.sql)
			}
		}
	})

	t.Run("executeSaleOrderVoid cancel_type=2 normalizes details, writes ap_ar, and updates doc_success SQL", func(t *testing.T) {
		src := saleOrderForCancelFixture()
		src.Items[0].ItemType = 1
		tx := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				switch {
				case strings.Contains(sql, "erp_doc_format"):
					return scanValuesRow(true)
				case strings.Contains(sql, "erp_account_period"):
					return scanValuesRow(true, true, false)
				case strings.Contains(sql, "FROM ic_trans WHERE doc_no=$1 AND trans_flag=$2"):
					return saleOrderHeaderRow(src)
				default:
					return accountingFakeRow{}
				}
			},
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				if strings.Contains(sql, "FROM ic_trans_detail") {
					return saleOrderDetailRows(src.Items), nil
				}
				return &accountingFakeRows{}, nil
			},
		}
		req := profileCancellationRequest("BF-SSC-2", "SSC")
		req.CancelType = 2
		res, rows, err := executeSaleOrderVoid(context.Background(), &accountingFakePool{tx: tx}, "aoy", src.DocNo, req, false)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "created" || !tx.committed || len(tx.batches) != 1 || tx.batches[0] != 1 {
			t.Fatalf("res=%+v committed=%v batches=%v", res, tx.committed, tx.batches)
		}
		// 1 header + 1 detail + 1 ap_ar_trans_detail + 1 main log = 4 rowsWritten
		if rows != 4 {
			t.Fatalf("rows=%d want 4", rows)
		}
		var sawNormalize, sawAPAR, sawSourceUpdate bool
		for _, call := range tx.execCalls {
			if strings.Contains(call.sql, "UPDATE ic_trans_detail d SET") &&
				strings.Contains(call.sql, "stand_value = COALESCE") &&
				strings.Contains(call.sql, "divide_value = COALESCE") &&
				strings.Contains(call.sql, "doc_date_calc = d.doc_date") &&
				call.args[0] == "BF-SSC-2" && call.args[1] == models.TransFlagSaleOrderCancel {
				sawNormalize = true
			}
			if strings.Contains(call.sql, "INSERT INTO ap_ar_trans_detail (calc_flag, trans_type, trans_flag") {
				sawAPAR = true
			}
			if strings.Contains(call.sql, "UPDATE ic_trans SET used_status = 1, doc_success = CASE") &&
				strings.Contains(call.sql, "d.trans_flag IN (37,44)") {
				sawSourceUpdate = true
			}
		}
		if !sawNormalize || !sawAPAR || !sawSourceUpdate {
			t.Fatalf("missing cancel_type=2 steps: normalize=%v ap_ar=%v sourceUpdate=%v", sawNormalize, sawAPAR, sawSourceUpdate)
		}
		detailSQL, detailArgs := saleOrderCancelDetailInsertSQLAndArgs(time.Date(2026, 9, 3, 0, 0, 0, 0, time.UTC), "BF-SSC-2", "11:25", src, src.Items[0])
		if !strings.Contains(detailSQL, "ref_doc_no,ref_line_number,ref_row,doc_ref_type") || detailArgs[29] != src.Items[0].LineNumber || detailArgs[31] != 1 {
			t.Fatalf("SO Void detail SQL/args missing ref_row or item_type: sql=%s args=%v", detailSQL, detailArgs)
		}
	})

	t.Run("executeSaleOrderVoid cancel_type=1 writes header-only and marks source last_status=1", func(t *testing.T) {
		src := saleOrderForCancelFixture()
		tx := &accountingFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				switch {
				case strings.Contains(sql, "erp_doc_format"):
					return scanValuesRow(true)
				case strings.Contains(sql, "erp_account_period"):
					return scanValuesRow(true, true, false)
				case strings.Contains(sql, "FROM ic_trans WHERE doc_no=$1 AND trans_flag=$2"):
					return saleOrderHeaderRow(src)
				default:
					return accountingFakeRow{}
				}
			},
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				if strings.Contains(sql, "FROM ic_trans_detail") {
					return saleOrderDetailRows(src.Items), nil
				}
				return &accountingFakeRows{}, nil
			},
		}
		req := profileCancellationRequest("BF-SSC-1", "SSC")
		req.CancelType = 1
		res, rows, err := executeSaleOrderVoid(context.Background(), &accountingFakePool{tx: tx}, "aoy", src.DocNo, req, false)
		if err != nil {
			t.Fatal(err)
		}
		if res.Status != "created" || !tx.committed || len(tx.batches) != 0 {
			t.Fatalf("res=%+v committed=%v batches=%v (want no detail batch)", res, tx.committed, tx.batches)
		}
		// 1 header + 1 main log = 2 rowsWritten
		if rows != 2 {
			t.Fatalf("rows=%d want 2", rows)
		}
		if res.profilePayload == nil || len(res.profilePayload.Details) != 0 || res.profilePayload.TotalAmountDecimal != "0" || res.profilePayload.CancelType != 1 {
			t.Fatalf("cancel_type=1 profilePayload=%+v", res.profilePayload)
		}
		if res.ItemCount != 0 || len(res.Items) != 0 || res.TotalAmount != 0 || res.SourceTotalAmount != 600 || res.SourceItemCount != 1 {
			t.Fatalf("cancel_type=1 preview shape must be header-only: %+v", res)
		}
		var sawInsert, sawSrcHeader, sawSrcDetail, sawSrcAPAR bool
		for _, call := range tx.execCalls {
			if strings.Contains(call.sql, "INSERT INTO ic_trans ") {
				sawInsert = true
				if call.args[16] != "0" || call.args[19] != "" || call.args[30] != 1 {
					t.Fatalf("cancel_type=1 header insert totals/discount_word/cancel_type=%v/%v/%v", call.args[16], call.args[19], call.args[30])
				}
			}
			if strings.Contains(call.sql, "UPDATE ic_trans_detail d SET") || strings.Contains(call.sql, "INSERT INTO ap_ar_trans_detail") {
				t.Fatalf("cancel_type=1 must not normalize details or insert ap_ar_trans_detail: %s", call.sql)
			}
			if strings.Contains(call.sql, "UPDATE ic_trans SET last_status=1") {
				sawSrcHeader = true
			}
			if strings.Contains(call.sql, "UPDATE ic_trans_detail SET last_status=1") {
				sawSrcDetail = true
			}
			if strings.Contains(call.sql, "UPDATE ap_ar_trans_detail SET last_status=1") {
				sawSrcAPAR = true
			}
		}
		if !sawInsert || !sawSrcHeader || !sawSrcDetail || !sawSrcAPAR {
			t.Fatalf("missing cancel_type=1 updates: insert=%v hdr=%v dtl=%v apar=%v", sawInsert, sawSrcHeader, sawSrcDetail, sawSrcAPAR)
		}
	})
}
