package compat

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"sml-api-bybos/internal/models"
	"sml-api-bybos/internal/smlactor"
)

func TestNormalizeAndValidateSaleInvoiceUsesDetails(t *testing.T) {
	p := &docPayload{
		DocNo:         " BF-APIQA26050001 ",
		DocDate:       "2026-05-18",
		DocFormatCode: "SI",
		CustCode:      "AR00001",
		DocTime:       "10:30",
		VATType:       0,
		VATRate:       7,
		Details: []docItem{{
			ItemCode: "BF00002",
			UnitCode: "ชิ้น",
			Qty:      1,
			Price:    100,
		}},
	}

	if err := normalizeAndValidate(p, p.Details, routeSaleInvoice); err != nil {
		t.Fatal(err)
	}
	if p.DocNo != "BF-APIQA26050001" {
		t.Fatalf("doc_no = %q", p.DocNo)
	}
	if p.DocTime != "10:30" {
		t.Fatalf("doc_time = %q, want preserved 10:30", p.DocTime)
	}
	if p.BranchCode != "" {
		t.Fatalf("branch = %q, want no hidden default", p.BranchCode)
	}
}

func TestNormalizeAndValidateRejectsMissingDocTime(t *testing.T) {
	p := &docPayload{
		DocNo:         "BF-APIQA26050001",
		DocDate:       "2026-05-18",
		DocFormatCode: "SI",
		CustCode:      "AR00001",
		VATType:       0,
		VATRate:       7,
		Details: []docItem{{
			ItemCode: "BF00002",
			UnitCode: "ชิ้น",
			Qty:      1,
			Price:    100,
		}},
	}
	err := normalizeAndValidate(p, p.Details, routeSaleInvoice)
	if err == nil || !strings.Contains(err.Error(), "doc_time") {
		t.Fatalf("error = %v, want doc_time required", err)
	}
}

func TestNormalizeAndValidateRejectsMissingRequiredItemFields(t *testing.T) {
	p := &docPayload{
		DocNo:         "BF-APIQA26050002",
		DocDate:       "2026-05-18",
		DocTime:       "09:00",
		DocFormatCode: "PO",
		CustCode:      "V-001",
		VATType:       0,
		VATRate:       7,
		Items: []docItem{{
			ItemCode: "BF00002",
			Qty:      1,
			Price:    100,
		}},
	}

	err := normalizeAndValidate(p, p.Items, routePurchaseOrder)
	if err == nil {
		t.Fatal("expected validation error")
	}
	if !strings.Contains(err.Error(), "unit_code") {
		t.Fatalf("error = %v, want unit_code", err)
	}
}

func TestPurchaseOrderPayloadAcceptsBillFlowHeaderFields(t *testing.T) {
	var p docPayload
	err := json.Unmarshal([]byte(`{
		"doc_no":"BF-PO26050001",
		"doc_date":"2026-05-25",
		"doc_format_code":"PO",
		"cust_code":"V001",
		"remark":"pun_coffee",
		"remark_2":"tax",
		"remark_5":"2605236MY1Q8EH",
		"doc_ref":"1440",
		"inquiry_type":1,
		"total_discount":0,
		"items":[{"item_code":"I001","unit_code":"ชิ้น","qty":1,"price":100,"discount_amount":12.5,"sum_amount":87.5}]
	}`), &p)
	if err != nil {
		t.Fatal(err)
	}
	if p.Remark != "pun_coffee" || p.Remark2 != "tax" || p.Remark5 != "2605236MY1Q8EH" || p.DocRef != "1440" || p.InquiryType != 1 {
		t.Fatalf("payload header fields = remark:%q remark_2:%q remark_5:%q doc_ref:%q inquiry_type:%d",
			p.Remark, p.Remark2, p.Remark5, p.DocRef, p.InquiryType)
	}
	if headerDiscountWord(p.TotalDiscount) != "" {
		t.Fatalf("header discount_word should be empty when total_discount is zero")
	}
	if len(p.Items) != 1 || p.Items[0].DiscountAmount != 12.5 || p.Items[0].SumAmount != 87.5 {
		t.Fatalf("line discount fields = %+v, want discount_amount=12.5 sum_amount=87.5", p.Items)
	}
}

func TestHeaderDiscountWordEmptyWhenTotalDiscountZero(t *testing.T) {
	if got := headerDiscountWord(0); got != "" {
		t.Fatalf("header discount_word = %q, want empty", got)
	}
	if got := headerDiscountWord(15); got != "15" {
		t.Fatalf("header discount_word = %q, want 15", got)
	}
}

func TestDocumentRoutesUseBillFlowTransFlags(t *testing.T) {
	cases := []struct {
		name      string
		route     docRoute
		transFlag int
		transType int
		itemKey   string
	}{
		{"saleorder", routeSaleOrder, models.TransFlagSaleOrder, models.TransTypeSale, "items"},
		{"saleinvoice", routeSaleInvoice, models.TransFlagSaleInvoice, models.TransTypeSale, "details"},
		{"purchaseorder", routePurchaseOrder, models.TransFlagPurchaseOrder, models.TransTypePurchase, "items"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.route.transFlag != tc.transFlag || tc.route.transType != tc.transType || tc.route.itemKey != tc.itemKey {
				t.Fatalf("route = %+v", tc.route)
			}
			menu := smlactor.MenuName(smlactor.System, tc.route.menuTitle)
			if tc.route.menuTitle == "" || !strings.HasPrefix(menu, "NEXFLOW - ") || strings.Contains(tc.route.menuTitle, "BillFlow") {
				t.Fatalf("menu_name = %q, want NEXFLOW - <Thai title>", menu)
			}
		})
	}
}

func TestInsertERPLogWritesBillFlowAddRow(t *testing.T) {
	pool := &fakeERPLogPool{}
	p := docPayload{
		DocNo:       "BF-PO26050001",
		DocDate:     "2026-05-25",
		DocTime:     "11:15",
		CustCode:    "V001",
		TotalAmount: 123.45,
	}
	status, err := insertERPLog(context.Background(), pool, p, routePurchaseOrder)
	if err != nil {
		t.Fatal(err)
	}
	if status != "created" {
		t.Fatalf("status = %q, want created", status)
	}
	if pool.execSQL == "" {
		t.Fatal("expected erp_logs insert")
	}
	if !strings.Contains(pool.execSQL, "function_code") {
		t.Fatalf("insert SQL = %s, want function_code", pool.execSQL)
	}
	if got := pool.execArgs[5]; got != models.TransFlagPurchaseOrder {
		t.Fatalf("trans_flag arg = %v, want %d", got, models.TransFlagPurchaseOrder)
	}
	if got := pool.execArgs[6]; got != models.TransTypePurchase {
		t.Fatalf("trans_type arg = %v, want %d", got, models.TransTypePurchase)
	}
	if got := pool.execArgs[9]; got != "NEXFLOW - ใบสั่งซื้อ" {
		t.Fatalf("menu_name arg = %v, want NEXFLOW - ใบสั่งซื้อ", got)
	}
}

func TestInsertERPLogSkipsDuplicateBillFlowLog(t *testing.T) {
	pool := &fakeERPLogPool{exists: true}
	p := docPayload{DocNo: "BF-SO26050001", DocDate: "2026-05-25", DocTime: "09:00", CustCode: "AR001"}
	status, err := insertERPLog(context.Background(), pool, p, routeSaleOrder)
	if err != nil {
		t.Fatal(err)
	}
	if status != "skipped" {
		t.Fatalf("status = %q, want skipped", status)
	}
	if pool.execSQL != "" {
		t.Fatalf("unexpected insert for duplicate: %s", pool.execSQL)
	}
}

func TestUpdateERPLogCreditorUpdatesBillFlowLog(t *testing.T) {
	pool := &fakeERPLogPool{rowsAffected: 1}
	status, err := updateERPLogCreditor(context.Background(), pool, "POL26060011", models.TransFlagPurchaseOrder, "AF00007")
	if err != nil {
		t.Fatal(err)
	}
	if status != "updated" {
		t.Fatalf("status = %q, want updated", status)
	}
	if !strings.Contains(pool.execSQL, "UPDATE erp_logs") {
		t.Fatalf("update SQL = %s, want erp_logs update", pool.execSQL)
	}
	if got := pool.execArgs[0]; got != "AF00007" {
		t.Fatalf("cust_code arg = %v, want AF00007", got)
	}
	if got := pool.execArgs[2]; got != models.TransFlagPurchaseOrder {
		t.Fatalf("trans_flag arg = %v, want purchase order", got)
	}
}

func TestUpdateERPLogCreditorSkipsWhenNoBillFlowLog(t *testing.T) {
	pool := &fakeERPLogPool{}
	status, err := updateERPLogCreditor(context.Background(), pool, "POL26060011", models.TransFlagPurchaseOrder, "AF00007")
	if err != nil {
		t.Fatal(err)
	}
	if status != "skipped" {
		t.Fatalf("status = %q, want skipped", status)
	}
}

func TestWarehouseValidationAllowsNullStatus(t *testing.T) {
	q := warehouseExistsSQL()
	if !strings.Contains(q, "COALESCE(status,0)=0") {
		t.Fatalf("warehouse validation must treat NULL status as active SML data: %s", q)
	}
}

type fakeERPLogPool struct {
	exists       bool
	rowErr       error
	execErr      error
	rowsAffected int64
	execSQL      string
	execArgs     []any
}

func (p *fakeERPLogPool) QueryRow(ctx context.Context, sql string, args ...any) pgx.Row {
	return fakeERPLogRow{exists: p.exists, err: p.rowErr}
}

func (p *fakeERPLogPool) Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	p.execSQL = sql
	p.execArgs = args
	if p.execErr != nil {
		return pgconn.CommandTag{}, p.execErr
	}
	if p.rowsAffected > 0 {
		return pgconn.NewCommandTag("UPDATE 1"), nil
	}
	return pgconn.NewCommandTag("UPDATE 0"), nil
}

type fakeERPLogRow struct {
	exists bool
	err    error
}

func (r fakeERPLogRow) Scan(dest ...any) error {
	if r.err != nil {
		return r.err
	}
	if len(dest) > 0 {
		if ptr, ok := dest[0].(*bool); ok {
			*ptr = r.exists
		}
	}
	return nil
}

func TestNormalizeAndValidateRejectsCashSaleInvoicesButAllowsCashOrders(t *testing.T) {
	basePayload := func(itemKey string, inquiryType int) *docPayload {
		item := docItem{ItemCode: "BF00002", UnitCode: "ชิ้น", Qty: 1, Price: 100}
		p := &docPayload{
			DocNo: "BF-DOC-1", DocDate: "2026-11-20", DocTime: "10:00",
			DocFormatCode: "SI", CustCode: "AR00001", InquiryType: inquiryType,
		}
		if itemKey == "details" {
			p.Details = []docItem{item}
		} else {
			p.Items = []docItem{item}
		}
		return p
	}

	for _, inquiryType := range []int{1, 3} {
		p := basePayload("details", inquiryType)
		err := normalizeAndValidate(p, p.Details, routeSaleInvoice)
		if err == nil || !strings.Contains(err.Error(), "cash sale") || !strings.Contains(err.Error(), "cb_trans") {
			t.Fatalf("sale invoice inquiry_type=%d error=%v, want fail-closed cb_trans message", inquiryType, err)
		}
	}

	for _, inquiryType := range []int{0, 2} {
		p := basePayload("details", inquiryType)
		if err := normalizeAndValidate(p, p.Details, routeSaleInvoice); err != nil {
			t.Fatalf("sale invoice inquiry_type=%d unexpectedly blocked: %v", inquiryType, err)
		}
	}

	for _, inquiryType := range []int{1, 3} {
		so := basePayload("items", inquiryType)
		so.DocFormatCode = "SO"
		if err := normalizeAndValidate(so, so.Items, routeSaleOrder); err != nil {
			t.Fatalf("sale order inquiry_type=%d must remain allowed: %v", inquiryType, err)
		}
		po := basePayload("items", inquiryType)
		po.DocFormatCode = "PO"
		if err := normalizeAndValidate(po, po.Items, routePurchaseOrder); err != nil {
			t.Fatalf("purchase order inquiry_type=%d must remain allowed: %v", inquiryType, err)
		}
	}
}

func TestDetailRefFieldsAndBuildDocumentDetailInsert(t *testing.T) {
	refDoc, refRow, refType := detailRefFields(docItem{ItemCode: "A"})
	if refDoc != "" || refRow != -1 || refType != 0 {
		t.Fatalf("default detailRefFields=(%q,%d,%d), want (\"\",-1,0)", refDoc, refRow, refType)
	}

	refDoc, refRow, refType = detailRefFields(docItem{RefDocNo: " BF-SO-1 ", RefLineNumber: 2})
	if refDoc != "BF-SO-1" || refRow != 2 || refType != 0 {
		t.Fatalf("fallback RefLineNumber detailRefFields=(%q,%d,%d), want (\"BF-SO-1\",2,0)", refDoc, refRow, refType)
	}

	explicitRow := 7
	refDoc, refRow, refType = detailRefFields(docItem{RefDocNo: "BF-SO-1", RefLineNumber: 2, RefRow: &explicitRow, DocRefType: 1})
	if refDoc != "BF-SO-1" || refRow != 7 || refType != 1 {
		t.Fatalf("explicit RefRow detailRefFields=(%q,%d,%d), want (\"BF-SO-1\",7,1)", refDoc, refRow, refType)
	}

	docDate := time.Date(2026, 11, 20, 0, 0, 0, 0, time.UTC)
	p := docPayload{DocNo: "BF-INV-1", DocTime: "10:00", CustCode: "AR-1", BranchCode: "000"}
	prepared := preparedDocItem{
		docItem: docItem{
			ItemCode: "SVC-1", ItemName: "Service", UnitCode: "งาน", LineNumber: 0,
			Qty: 1, Price: 100, RefDocNo: "BF-SO-1", RefLineNumber: 3, DocRefType: 2,
		},
		ItemType: 1,
	}
	sqlStr, args := buildDocumentDetailInsert(routeSaleInvoice, docDate, p, 0, prepared)
	if !strings.Contains(sqlStr, "ref_doc_no, ref_row, doc_ref_type") || !strings.Contains(sqlStr, "$38,$39,$40") {
		t.Fatalf("detail insert SQL missing ref columns: %s", sqlStr)
	}
	if len(args) != 40 {
		t.Fatalf("detail insert args=%d want 40", len(args))
	}
	if args[30] != 1 {
		t.Fatalf("item_type arg=%v want 1", args[30])
	}
	if args[37] != "BF-SO-1" || args[38] != 3 || args[39] != 2 {
		t.Fatalf("ref args=%v want [BF-SO-1 3 2]", args[37:40])
	}
}

func TestNormalizeInsertedDocumentSyncsItemType(t *testing.T) {
	tx := &docRefFakeTx{}
	if err := normalizeInsertedDocument(context.Background(), tx, "BF-INV-1", models.TransFlagSaleInvoice); err != nil {
		t.Fatal(err)
	}
	if len(tx.execCalls) != 1 || !strings.Contains(tx.execCalls[0].sql, "item_type = COALESCE(") {
		t.Fatalf("normalizeInsertedDocument SQL must sync item_type from ic_inventory: %+v", tx.execCalls)
	}
}
