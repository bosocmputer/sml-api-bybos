package handlers

import (
	"context"
	"errors"
	"html"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"sml-api-bybos/internal/models"
	"sml-api-bybos/internal/smlactor"
)

func TestNormalizeReceiptRequestRequiresExpenseOnlyWhenProvidedLater(t *testing.T) {
	req := createReceiptRequest{
		DocDate:       "2026-05-26",
		DocTime:       "15:10",
		DocFormatCode: "RC",
		PassbookCode:  "68667871",
		Lines: []createReceiptLine{{
			OrderSN:      " 260518PQXYSD3T ",
			InvoiceDocNo: " BF-INV26050048 ",
			PayoutAmount: 220,
		}},
	}
	if err := normalizeReceiptRequest(&req); err != nil {
		t.Fatal(err)
	}
	if req.Lines[0].OrderSN != "260518PQXYSD3T" || req.Lines[0].InvoiceDocNo != "BF-INV26050048" {
		t.Fatalf("line was not trimmed: %+v", req.Lines[0])
	}
}

func TestNormalizeReceiptRequestRejectsDuplicateOrder(t *testing.T) {
	req := createReceiptRequest{
		DocDate:       "2026-05-26",
		DocTime:       "15:10",
		DocFormatCode: "RC",
		PassbookCode:  "68667871",
		Lines: []createReceiptLine{
			{OrderSN: "260518PQXYSD3T", PayoutAmount: 220},
			{OrderSN: "260518PQXYSD3T", PayoutAmount: 220},
		},
	}
	err := normalizeReceiptRequest(&req)
	if err == nil || !strings.Contains(err.Error(), "duplicate order_sn") {
		t.Fatalf("error = %v, want duplicate order_sn", err)
	}
}

func TestNormalizeOrderSNsTrimsDedupesAndLimits(t *testing.T) {
	got := normalizeOrderSNs([]string{" A ", "", "B", "A", "C"}, 2)
	if len(got) != 2 || got[0] != "A" || got[1] != "B" {
		t.Fatalf("got %#v", got)
	}
}

type receiptExecCall struct {
	sql  string
	args []any
}

type receiptQueryCall struct {
	sql  string
	args []any
}

type receiptFakeRow struct {
	scanFn func(dest ...any) error
}

func (r receiptFakeRow) Scan(dest ...any) error {
	if r.scanFn == nil {
		return pgx.ErrNoRows
	}
	return r.scanFn(dest...)
}

type receiptFakeRows struct {
	rows [][]any
	idx  int
	err  error
}

func (r *receiptFakeRows) Close()                                       {}
func (r *receiptFakeRows) Err() error                                   { return r.err }
func (r *receiptFakeRows) CommandTag() pgconn.CommandTag                { return pgconn.CommandTag{} }
func (r *receiptFakeRows) FieldDescriptions() []pgconn.FieldDescription { return nil }
func (r *receiptFakeRows) Values() ([]any, error)                       { return nil, nil }
func (r *receiptFakeRows) RawValues() [][]byte                          { return nil }
func (r *receiptFakeRows) Conn() *pgx.Conn                              { return nil }

func (r *receiptFakeRows) Next() bool {
	if r.idx >= len(r.rows) {
		return false
	}
	r.idx++
	return true
}

func (r *receiptFakeRows) Scan(dest ...any) error {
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

type receiptFakeTx struct {
	queryRowFn    func(sql string, args ...any) pgx.Row
	queryFn       func(sql string, args ...any) (pgx.Rows, error)
	execFn        func(sql string, args ...any) (pgconn.CommandTag, error)
	queryRowCalls []receiptQueryCall
	queryCalls    []receiptQueryCall
	execCalls     []receiptExecCall
}

func (t *receiptFakeTx) Begin(context.Context) (pgx.Tx, error) { panic("not implemented") }
func (t *receiptFakeTx) Commit(context.Context) error          { return nil }
func (t *receiptFakeTx) Rollback(context.Context) error        { return nil }
func (t *receiptFakeTx) CopyFrom(context.Context, pgx.Identifier, []string, pgx.CopyFromSource) (int64, error) {
	panic("not implemented")
}
func (t *receiptFakeTx) SendBatch(context.Context, *pgx.Batch) pgx.BatchResults {
	panic("not implemented")
}
func (t *receiptFakeTx) LargeObjects() pgx.LargeObjects { panic("not implemented") }
func (t *receiptFakeTx) Prepare(context.Context, string, string) (*pgconn.StatementDescription, error) {
	panic("not implemented")
}
func (t *receiptFakeTx) Conn() *pgx.Conn { panic("not implemented") }

func (t *receiptFakeTx) QueryRow(_ context.Context, sql string, args ...any) pgx.Row {
	t.queryRowCalls = append(t.queryRowCalls, receiptQueryCall{sql: sql, args: args})
	if t.queryRowFn != nil {
		return t.queryRowFn(sql, args...)
	}
	return receiptFakeRow{}
}

func (t *receiptFakeTx) Query(_ context.Context, sql string, args ...any) (pgx.Rows, error) {
	t.queryCalls = append(t.queryCalls, receiptQueryCall{sql: sql, args: args})
	if t.queryFn != nil {
		return t.queryFn(sql, args...)
	}
	return &receiptFakeRows{}, nil
}

func (t *receiptFakeTx) Exec(_ context.Context, sql string, args ...any) (pgconn.CommandTag, error) {
	t.execCalls = append(t.execCalls, receiptExecCall{sql: sql, args: args})
	if t.execFn != nil {
		return t.execFn(sql, args...)
	}
	return pgconn.NewCommandTag("INSERT 0 1"), nil
}

func boolRow(val bool) pgx.Row {
	return receiptFakeRow{scanFn: func(dest ...any) error {
		*(dest[0].(*bool)) = val
		return nil
	}}
}

func isHex32(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range s {
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func TestInsertReceiptWritesBalancedAccountingAndAuditLogs(t *testing.T) {
	tx := &receiptFakeTx{
		queryRowFn: func(sql string, args ...any) pgx.Row {
			return boolRow(false)
		},
	}
	req := createReceiptRequest{
		DocNo:         "BF-RC26050001",
		DocDate:       "2026-05-26",
		DocTime:       "15:10",
		DocFormatCode: "RC",
		Remark:        "Shopee payout",
		PassbookCode:  "bk-01",
		ExpenseCode:   " EXP-01 ",
		ActorEmail:    "very.long.operator.name@example-company.co.th",
	}
	invDate := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	receipt := preparedReceipt{
		CustCode:         "AR-001",
		InvoiceAmount:    500,
		PayoutAmount:     430,
		DifferenceAmount: 70,
		Passbook: receiptPassbook{
			Code:       " bk-01 ",
			BankCode:   "KBANK",
			BankBranch: "001",
		},
		Lines: []preparedReceiptLine{
			{
				OrderSN:       "SN-1",
				InvoiceDocNo:  "INV-1",
				InvoiceDate:   invDate,
				InvoiceAmount: 500, // original invoice total_amount
				BalanceRef:    300, // remaining AR balance after CN
				PayoutAmount:  250,
			},
			{
				OrderSN:       "SN-2",
				InvoiceDocNo:  "INV-2",
				InvoiceDate:   invDate,
				InvoiceAmount: 200,
				BalanceRef:    200,
				PayoutAmount:  180,
			},
		},
	}

	if err := insertReceipt(context.Background(), tx, req, receipt); err != nil {
		t.Fatalf("insertReceipt error = %v", err)
	}

	if len(tx.queryRowCalls) != 1 {
		t.Fatalf("queryRowCalls = %d, want 1", len(tx.queryRowCalls))
	}
	dupSQL := tx.queryRowCalls[0].sql
	if !strings.Contains(dupSQL, "FROM ap_ar_trans WHERE doc_no=$1") {
		t.Fatalf("duplicate check must query ap_ar_trans without trans_flag/last_status filter: %s", dupSQL)
	}
	if !strings.Contains(dupSQL, "FROM cb_trans WHERE doc_no=$1 AND trans_flag=$2") {
		t.Fatalf("duplicate check missing cb_trans branch: %s", dupSQL)
	}

	// Expected Exec order:
	// 0: ap_ar_trans
	// 1: ap_ar_trans_detail (line 0)
	// 2: ap_ar_trans_detail (line 1)
	// 3: cb_trans
	// 4: cb_trans_detail (transfer, line 0)
	// 5: cb_trans_detail (expense, line 1)
	// 6: UPDATE ic_trans SET used_status_2 = 1
	// 7: INSERT INTO logs
	if len(tx.execCalls) != 8 {
		t.Fatalf("execCalls = %d, want 8", len(tx.execCalls))
	}

	// Verify ap_ar_trans_detail line 0: sum_debt_amount = InvoiceAmount (500), sum_pay_money & balance_ref = BalanceRef (300)
	detail0 := tx.execCalls[1]
	if !strings.Contains(detail0.sql, "INSERT INTO ap_ar_trans_detail") {
		t.Fatalf("exec[1] = %s", detail0.sql)
	}
	if !strings.Contains(detail0.sql, "$10,0,0,$10,0,0") {
		t.Fatalf("ap_ar_trans_detail must use $10 (BalanceRef) for sum_pay_money and balance_ref: %s", detail0.sql)
	}
	if detail0.args[6] != float64(500) || detail0.args[9] != float64(300) || detail0.args[10] != "SN-1" {
		t.Fatalf("detail0 args = %#v, want sum_debt_amount=500, balance_ref=300, ref_doc_no=SN-1", detail0.args)
	}

	// Verify cb_trans: total_income_other=0, total_expense_other=DifferenceAmount (70)
	cbTrans := tx.execCalls[3]
	if !strings.Contains(cbTrans.sql, "INSERT INTO cb_trans") || !strings.Contains(cbTrans.sql, "0,0,$10,0,") {
		t.Fatalf("cb_trans SQL must map DifferenceAmount to total_expense_other (0,0,$10,0,): %s", cbTrans.sql)
	}
	if cbTrans.args[9] != float64(70) {
		t.Fatalf("cb_trans DifferenceAmount arg = %v, want 70", cbTrans.args[9])
	}

	// Verify cb_trans_detail line numbers and uppercase trans_number
	cbTransfer := tx.execCalls[4]
	if !strings.Contains(cbTransfer.sql, "INSERT INTO cb_trans_detail") {
		t.Fatalf("exec[4] = %s", cbTransfer.sql)
	}
	if cbTransfer.args[4] != "BK-01" || cbTransfer.args[8] != 0 || cbTransfer.args[10] != receiptDocTypeTransfer {
		t.Fatalf("cbTransfer args = %#v, want trans_number=BK-01, line_number=0, doc_type=1", cbTransfer.args)
	}
	cbExpense := tx.execCalls[5]
	if cbExpense.args[4] != "EXP-01" || cbExpense.args[8] != 1 || cbExpense.args[10] != receiptDocTypeExpense {
		t.Fatalf("cbExpense args = %#v, want trans_number=EXP-01, line_number=1, doc_type=11", cbExpense.args)
	}

	// Verify Doc Flow UPDATE ic_trans
	icUpdate := tx.execCalls[6]
	if !strings.Contains(icUpdate.sql, "UPDATE ic_trans SET used_status_2 = 1 WHERE trans_flag IN (44, 46, 48) AND doc_no = ANY($1)") {
		t.Fatalf("unexpected ic_trans update SQL: %s", icUpdate.sql)
	}
	gotDocs, ok := icUpdate.args[0].([]string)
	if !ok || !reflect.DeepEqual(gotDocs, []string{"INV-1", "INV-2"}) {
		t.Fatalf("ic_trans update doc_nos = %#v, want [INV-1 INV-2]", icUpdate.args[0])
	}

	// Verify main logs insert
	logsInsert := tx.execCalls[7]
	if !strings.Contains(logsInsert.sql, "INSERT INTO logs") || !strings.Contains(logsInsert.sql, "WHERE NOT EXISTS") {
		t.Fatalf("unexpected logs insert SQL: %s", logsInsert.sql)
	}
	data1 := logsInsert.args[0].(string)
	unescaped := html.UnescapeString(data1)
	if !strings.Contains(unescaped, "<d t=2 f=doc_date>26/5/2569</d>") ||
		!strings.Contains(unescaped, "<d t=1 f=doc_no>BF-RC26050001</d>") ||
		!strings.Contains(unescaped, "<d t=1 f=doc_format_code>RC</d>") ||
		!strings.Contains(unescaped, "<d t=1 f=cust_code>AR-001</d>") {
		t.Fatalf("unexpected data1 XML: %s", unescaped)
	}
	if logsInsert.args[1] != models.TransFlagARReceipt || !isHex32(logsInsert.args[2].(string)) {
		t.Fatalf("logs screen_code/guid = %#v / %#v", logsInsert.args[1], logsInsert.args[2])
	}
	if logsInsert.args[3] != "2026-05-26" || logsInsert.args[4] != "BF-RC26050001" || logsInsert.args[5] != float64(500) || logsInsert.args[6] != "BillFlow - รับชำระหนี้" {
		t.Fatalf("logs args = %#v", logsInsert.args)
	}
	if logsInsert.args[7] != "BF-RC26050001" || logsInsert.args[8] != models.TransFlagARReceipt {
		t.Fatalf("logs NOT EXISTS args = %#v", logsInsert.args[7:])
	}
	// logs.user_code is VARCHAR(35) so the actor is truncated there; the full
	// actor survives in logs.computer_name (VARCHAR(100)).
	if strings.Contains(logsInsert.sql, "BILLFLOW") ||
		logsInsert.args[9] != "NEXFLOW:very.long.operator.name@exa" ||
		logsInsert.args[10] != "NEXFLOW (very.long.operator.name@example-company.co.th)" {
		t.Fatalf("logs identity args = %#v sql=%s", logsInsert.args[9:], logsInsert.sql)
	}
	if !containsArg(tx.execCalls[0].args, "NEXFLOW") || containsArg(tx.execCalls[0].args, "BILLFLOW") {
		t.Fatalf("ap_ar_trans creator_code must be NEXFLOW: %#v", tx.execCalls[0].args)
	}
}

func containsArg(args []any, want any) bool {
	for _, arg := range args {
		if arg == want {
			return true
		}
	}
	return false
}

func TestInsertReceiptDuplicateConflictAndExpenseOnlyLineNumber(t *testing.T) {
	dupTx := &receiptFakeTx{
		queryRowFn: func(sql string, args ...any) pgx.Row {
			return boolRow(true)
		},
	}
	err := insertReceipt(context.Background(), dupTx, createReceiptRequest{DocNo: "BF-RC26050001", DocDate: "2026-05-26"}, preparedReceipt{})
	var ae *receiptAppError
	if !errors.As(err, &ae) || ae.Status != http.StatusConflict || ae.Code != "duplicate_receipt_doc_no" {
		t.Fatalf("duplicate err = %#v", err)
	}
	if len(dupTx.execCalls) != 0 {
		t.Fatalf("expected 0 writes on duplicate, got %d", len(dupTx.execCalls))
	}

	// Expense-only receipt (PayoutAmount == 0, DifferenceAmount > 0) must use line_number = 0
	expTx := &receiptFakeTx{
		queryRowFn: func(sql string, args ...any) pgx.Row { return boolRow(false) },
	}
	err = insertReceipt(context.Background(), expTx, createReceiptRequest{
		DocNo:         "BF-RC26050002",
		DocDate:       "2026-05-26",
		DocTime:       "10:00",
		DocFormatCode: "RC",
		ExpenseCode:   "EXP-01",
	}, preparedReceipt{
		CustCode:         "AR-001",
		InvoiceAmount:    100,
		PayoutAmount:     0,
		DifferenceAmount: 100,
		Lines: []preparedReceiptLine{{
			OrderSN:       "SN-1",
			InvoiceDocNo:  "INV-1",
			InvoiceDate:   time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC),
			InvoiceAmount: 100,
			BalanceRef:    100,
			PayoutAmount:  0,
		}},
	})
	if err != nil {
		t.Fatalf("expense-only insertReceipt err = %v", err)
	}
	cbDetail := expTx.execCalls[3]
	if !strings.Contains(cbDetail.sql, "INSERT INTO cb_trans_detail") || cbDetail.args[8] != 0 || cbDetail.args[10] != receiptDocTypeExpense {
		t.Fatalf("expense-only cb_trans_detail = %s args=%#v", cbDetail.sql, cbDetail.args)
	}

	// Direct insertCBDetail uppercase enforcement for transfer
	directTx := &receiptFakeTx{}
	if err := insertCBDetail(context.Background(), directTx, createReceiptRequest{DocNo: "RC-1", DocTime: "09:00"}, time.Now(), 0, receiptDocTypeTransfer, "  bk-abc ", "KBANK", "01", 50); err != nil {
		t.Fatal(err)
	}
	if directTx.execCalls[0].args[4] != "BK-ABC" {
		t.Fatalf("trans_number = %v, want BK-ABC", directTx.execCalls[0].args[4])
	}
}

func TestInsertReceiptERPLogCreatesAndSkipsDuplicate(t *testing.T) {
	docDate := time.Date(2026, 5, 26, 0, 0, 0, 0, time.UTC)
	req := createReceiptRequest{
		DocNo:      "BF-RC26050001",
		DocDate:    "2026-05-26",
		DocTime:    "15:10",
		ActorEmail: "admin@aoy.com",
	}
	receipt := preparedReceipt{
		CustCode:      "AR-001",
		InvoiceAmount: 450.75,
	}

	var dupSQL string
	txCreate := &receiptFakeTx{
		queryRowFn: func(sql string, args ...any) pgx.Row { dupSQL = sql; return boolRow(false) },
	}
	status, err := insertReceiptERPLog(context.Background(), txCreate, req, docDate, receipt)
	if err != nil {
		t.Fatalf("insertReceiptERPLog err = %v", err)
	}
	if status != "created" {
		t.Fatalf("status = %q, want created", status)
	}
	if len(txCreate.execCalls) != 1 || !strings.Contains(txCreate.execCalls[0].sql, "INSERT INTO erp_logs") {
		t.Fatalf("execCalls = %+v", txCreate.execCalls)
	}
	args := txCreate.execCalls[0].args
	if args[0] != "BF-RC26050001" || args[2] != "15:10" || args[3] != "AR-001" ||
		args[4] != models.TransFlagARReceipt || args[5] != models.TransTypeSale ||
		args[6] != "BillFlow - รับชำระหนี้" || args[7] != 450.75 {
		t.Fatalf("erp_logs args = %#v", args)
	}
	if args[8] != "NEXFLOW:admin@aoy.com" || args[9] != "NEXFLOW" || strings.Contains(txCreate.execCalls[0].sql, "BILLFLOW") {
		t.Fatalf("erp_logs identity args = %#v", args[8:])
	}
	if !strings.Contains(dupSQL, smlactor.OwnedUserCodeSQL) {
		t.Fatalf("duplicate check must match BILLFLOW, NEXFLOW and NEXFLOW:%%: %s", dupSQL)
	}

	txSkip := &receiptFakeTx{
		queryRowFn: func(sql string, args ...any) pgx.Row { return boolRow(true) },
	}
	status, err = insertReceiptERPLog(context.Background(), txSkip, req, docDate, receipt)
	if err != nil {
		t.Fatalf("insertReceiptERPLog skip err = %v", err)
	}
	if status != "skipped" {
		t.Fatalf("status = %q, want skipped", status)
	}
	if len(txSkip.execCalls) != 0 {
		t.Fatalf("expected 0 execs when skipped, got %d", len(txSkip.execCalls))
	}
}

func TestNextReceiptDocNoHasNoTransFlagOrLastStatusFilterAndIncrementsPastCancelled(t *testing.T) {
	tx := &receiptFakeTx{
		queryRowFn: func(sql string, args ...any) pgx.Row {
			return receiptFakeRow{scanFn: func(dest ...any) error {
				*(dest[0].(*string)) = "@YYMM####"
				return nil
			}}
		},
		queryFn: func(sql string, args ...any) (pgx.Rows, error) {
			return &receiptFakeRows{
				rows: [][]any{{"BF-RC26050001"}},
			}, nil
		},
	}

	got, err := nextReceiptDocNo(context.Background(), tx, "BF-RC", time.Date(2026, 5, 26, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatalf("nextReceiptDocNo err = %v", err)
	}
	if got != "BF-RC26050002" {
		t.Fatalf("next doc_no = %q, want BF-RC26050002", got)
	}
	if len(tx.queryCalls) != 1 {
		t.Fatalf("queryCalls = %d, want 1", len(tx.queryCalls))
	}
	sql := tx.queryCalls[0].sql
	if strings.Contains(sql, "trans_flag") || strings.Contains(sql, "last_status") {
		t.Fatalf("nextReceiptDocNo SQL must not filter by trans_flag or last_status: %s", sql)
	}
	if !strings.Contains(sql, "FROM ap_ar_trans") || !strings.Contains(sql, "WHERE doc_no LIKE $1 ESCAPE '\\'") {
		t.Fatalf("unexpected nextReceiptDocNo SQL: %s", sql)
	}
}

func TestLoadReceiptInvoicesComputesARBalanceAndLock(t *testing.T) {
	invDate := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)

	for _, lock := range []bool{false, true} {
		tx := &receiptFakeTx{
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				return &receiptFakeRows{
					rows: [][]any{
						{"SN-1", "INV-1", invDate, "AR-001", float64(500), "RC-OLD", float64(79.75), float64(120.25)},
						{"SN-2", "INV-2", invDate, "AR-001", float64(500), "", float64(0), float64(600)},
					},
				}, nil
			},
		}
		got, err := loadReceiptInvoices(context.Background(), tx, []string{"SN-1", "SN-2"}, []string{"INV-1"}, lock)
		if err != nil {
			t.Fatalf("lock=%v loadReceiptInvoices err = %v", lock, err)
		}
		sql := tx.queryCalls[0].sql
		if !strings.Contains(sql, "COALESCE(t.inquiry_type, 0) IN (0, 2)") {
			t.Fatalf("SQL must filter credit sales IN (0, 2): %s", sql)
		}
		if !strings.Contains(sql, "cn.trans_flag = $5") || !strings.Contains(sql, "d.trans_flag = $3") {
			t.Fatalf("SQL missing CN 48 or prior receipt 239 deduction: %s", sql)
		}
		hasLock := strings.Contains(sql, "ORDER BY t.doc_no FOR UPDATE OF t")
		if hasLock != lock {
			t.Fatalf("lock=%v hasLock=%v SQL=%s", lock, hasLock, sql)
		}
		if tx.queryCalls[0].args[4] != models.TransFlagCreditNote {
			t.Fatalf("arg[4] = %v, want TransFlagCreditNote (%d)", tx.queryCalls[0].args[4], models.TransFlagCreditNote)
		}

		inv1 := got["SN-1"]
		if inv1.ARBalance != 300 || inv1.PaidAmount != 79.75 || inv1.CreditNoteAmount != 120.25 {
			t.Fatalf("inv1 = %+v, want ARBalance=300", inv1)
		}
		if got["INV-1"].ARBalance != 300 {
			t.Fatalf("INV-1 key ARBalance = %v, want 300", got["INV-1"].ARBalance)
		}
		if got["SN-2"].ARBalance != 0 {
			t.Fatalf("negative ARBalance must clamp to 0, got %v", got["SN-2"].ARBalance)
		}
	}
}

func TestPrepareReceiptGuardsAndCalculations(t *testing.T) {
	invDate := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	baseReq := createReceiptRequest{
		DocDate:       "2026-05-26",
		DocTime:       "15:10",
		DocFormatCode: "RC",
		PassbookCode:  "BK-01",
		ExpenseCode:   "EXP-01",
		Lines: []createReceiptLine{{
			OrderSN:      "SN-1",
			InvoiceDocNo: "INV-1",
			PayoutAmount: 240,
		}},
	}

	makePrepareTx := func(hasPeriods, hasOpen, hasClosed bool, invRow []any) *receiptFakeTx {
		return &receiptFakeTx{
			queryRowFn: func(sql string, args ...any) pgx.Row {
				switch {
				case strings.Contains(sql, "erp_account_period"):
					return receiptFakeRow{scanFn: func(dest ...any) error {
						*(dest[0].(*bool)) = hasPeriods
						*(dest[1].(*bool)) = hasOpen
						*(dest[2].(*bool)) = hasClosed
						return nil
					}}
				case strings.Contains(sql, "erp_doc_format"):
					return boolRow(true)
				case strings.Contains(sql, "erp_pass_book"):
					return receiptFakeRow{scanFn: func(dest ...any) error {
						*(dest[0].(*string)) = "BK-01"
						*(dest[1].(*string)) = "Main Bank"
						*(dest[2].(*string)) = "KBANK"
						*(dest[3].(*string)) = "001"
						return nil
					}}
				case strings.Contains(sql, "erp_expenses_list"):
					return boolRow(true)
				default:
					return receiptFakeRow{}
				}
			},
			queryFn: func(sql string, args ...any) (pgx.Rows, error) {
				if invRow == nil {
					return &receiptFakeRows{}, nil
				}
				return &receiptFakeRows{rows: [][]any{invRow}}, nil
			},
		}
	}

	t.Run("closed_period_returns_409", func(t *testing.T) {
		tx := makePrepareTx(true, false, true, nil)
		_, err := prepareReceipt(context.Background(), tx, baseReq)
		var ae *receiptAppError
		if !errors.As(err, &ae) || ae.Status != http.StatusConflict || ae.Code != "accounting_period_closed" {
			t.Fatalf("err = %#v, want 409 accounting_period_closed", err)
		}
		if len(tx.queryRowCalls) != 1 {
			t.Fatalf("expected period check to abort before other lookups, got %d queryRowCalls", len(tx.queryRowCalls))
		}
	})

	t.Run("not_open_period_returns_409", func(t *testing.T) {
		tx := makePrepareTx(true, false, false, nil)
		_, err := prepareReceipt(context.Background(), tx, baseReq)
		var ae *receiptAppError
		if !errors.As(err, &ae) || ae.Status != http.StatusConflict || ae.Code != "accounting_period_not_open" {
			t.Fatalf("err = %#v, want 409 accounting_period_not_open", err)
		}
	})

	t.Run("empty_periods_passes_and_computes_balance_diff", func(t *testing.T) {
		tx := makePrepareTx(false, false, false, []any{
			"SN-1", "INV-1", invDate, "AR-001", float64(500), "RC-PARTIAL", float64(50), float64(150),
		})
		out, err := prepareReceipt(context.Background(), tx, baseReq)
		if err != nil {
			t.Fatalf("prepareReceipt err = %v", err)
		}
		if len(tx.queryCalls) != 1 || !strings.Contains(tx.queryCalls[0].sql, "FOR UPDATE OF t") {
			t.Fatalf("prepareReceipt must lock invoice rows with FOR UPDATE OF t")
		}
		if len(out.Lines) != 1 {
			t.Fatalf("lines = %d", len(out.Lines))
		}
		line := out.Lines[0]
		if line.InvoiceAmount != 500 || line.BalanceRef != 300 || line.PayoutAmount != 240 {
			t.Fatalf("line = %+v, want InvoiceAmount=500 BalanceRef=300 PayoutAmount=240", line)
		}
		if out.InvoiceAmount != 300 || out.PayoutAmount != 240 || out.DifferenceAmount != 60 {
			t.Fatalf("totals = %+v, want InvoiceAmount=300 PayoutAmount=240 DifferenceAmount=60", out)
		}
	})

	t.Run("zero_ar_balance_without_receipt_returns_409", func(t *testing.T) {
		tx := makePrepareTx(true, true, false, []any{
			"SN-1", "INV-1", invDate, "AR-001", float64(500), "", float64(0), float64(500),
		})
		_, err := prepareReceipt(context.Background(), tx, baseReq)
		var ae *receiptAppError
		if !errors.As(err, &ae) || ae.Status != http.StatusConflict || ae.Code != "invoice_no_ar_balance" {
			t.Fatalf("err = %#v, want 409 invoice_no_ar_balance", err)
		}
	})

	t.Run("zero_ar_balance_with_receipt_returns_409_already_received", func(t *testing.T) {
		tx := makePrepareTx(true, true, false, []any{
			"SN-1", "INV-1", invDate, "AR-001", float64(500), "RC-OLD", float64(500), float64(0),
		})
		_, err := prepareReceipt(context.Background(), tx, baseReq)
		var ae *receiptAppError
		if !errors.As(err, &ae) || ae.Status != http.StatusConflict || ae.Code != "invoice_already_received" {
			t.Fatalf("err = %#v, want 409 invoice_already_received", err)
		}
	})

	t.Run("payout_capped_by_ar_balance_returns_400", func(t *testing.T) {
		tx := makePrepareTx(true, true, false, []any{
			"SN-1", "INV-1", invDate, "AR-001", float64(500), "", float64(0), float64(200),
		})
		reqOver := baseReq
		reqOver.Lines = []createReceiptLine{{OrderSN: "SN-1", PayoutAmount: 350}}
		_, err := prepareReceipt(context.Background(), tx, reqOver)
		var ae *receiptAppError
		if !errors.As(err, &ae) || ae.Status != http.StatusBadRequest || ae.Code != "payout_exceeds_invoice" {
			t.Fatalf("err = %#v, want 400 payout_exceeds_invoice", err)
		}
	})
}

func TestBuildReceiptCandidatesStatuses(t *testing.T) {
	invDate := time.Date(2026, 5, 20, 0, 0, 0, 0, time.UTC)
	invoices := map[string]receiptInvoice{
		"SN-READY": {OrderSN: "SN-READY", DocNo: "INV-1", DocDate: invDate, CustCode: "AR-1", TotalAmount: 500, ARBalance: 500},
		"SN-PART":  {OrderSN: "SN-PART", DocNo: "INV-2", DocDate: invDate, CustCode: "AR-1", TotalAmount: 500, ARBalance: 200, ReceiptDocNo: "RC-1"},
		"SN-DONE":  {OrderSN: "SN-DONE", DocNo: "INV-3", DocDate: invDate, CustCode: "AR-1", TotalAmount: 500, ARBalance: 0, ReceiptDocNo: "RC-2"},
		"SN-CN":    {OrderSN: "SN-CN", DocNo: "INV-4", DocDate: invDate, CustCode: "AR-1", TotalAmount: 500, ARBalance: 0, ReceiptDocNo: ""},
	}
	got := buildReceiptCandidates([]string{"SN-MISS", "SN-READY", "SN-PART", "SN-DONE", "SN-CN"}, invoices)
	if len(got) != 5 {
		t.Fatalf("len = %d", len(got))
	}
	if got[0].Status != "not_found" {
		t.Fatalf("got[0] = %+v", got[0])
	}
	if got[1].Status != "ready" || got[1].AlreadyReceived || got[1].ARBalance != 500 || got[1].InvoiceAmount != 500 {
		t.Fatalf("got[1] = %+v", got[1])
	}
	if got[2].Status != "ready" || got[2].AlreadyReceived || got[2].ARBalance != 200 || got[2].ExistingReceiptDocNo != "RC-1" {
		t.Fatalf("got[2] = %+v", got[2])
	}
	if got[3].Status != "already_received" || !got[3].AlreadyReceived || got[3].ExistingReceiptDocNo != "RC-2" {
		t.Fatalf("got[3] = %+v", got[3])
	}
	if got[4].Status != "no_balance" || got[4].AlreadyReceived || got[4].Message == "" {
		t.Fatalf("got[4] = %+v", got[4])
	}
}
