package handlers

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

func receiptRequestForSourceAppTest(sourceApp string) createReceiptRequest {
	return createReceiptRequest{
		DocNo: "BF-RC26050001", DocDate: "2026-05-26", DocTime: "15:10", DocFormatCode: "RC",
		PassbookCode: "68667871", SourceApp: sourceApp, ActorEmail: "acc@shop.com",
		Lines: []createReceiptLine{{OrderSN: "SN-1", InvoiceDocNo: "INV-1", PayoutAmount: 100}},
	}
}

func TestNormalizeReceiptRequestValidatesSourceApp(t *testing.T) {
	for _, tc := range []struct{ in, want string }{{"", "NEXFLOW"}, {" paperless ", "PAPERLESS"}, {"BILLFLOW", "NEXFLOW"}} {
		req := receiptRequestForSourceAppTest(tc.in)
		if err := normalizeReceiptRequest(&req); err != nil {
			t.Fatalf("source_app %q: %v", tc.in, err)
		}
		if req.SourceApp != tc.want {
			t.Fatalf("source_app %q -> %q, want %q", tc.in, req.SourceApp, tc.want)
		}
	}
	for _, bad := range []string{"ADMIN", "STAFF01"} {
		req := receiptRequestForSourceAppTest(bad)
		if err := normalizeReceiptRequest(&req); err == nil || !strings.Contains(err.Error(), "source_app") {
			t.Fatalf("source_app %q must be rejected, got %v", bad, err)
		}
	}
}

func TestInsertReceiptERPLogUsesSourceApp(t *testing.T) {
	req := receiptRequestForSourceAppTest("PAPERLESS")
	if err := normalizeReceiptRequest(&req); err != nil {
		t.Fatal(err)
	}
	tx := &receiptFakeTx{queryRowFn: func(sql string, args ...any) pgx.Row { return boolRow(false) }}
	if _, err := insertReceiptERPLog(context.Background(), tx, req, time.Date(2026, 5, 26, 0, 0, 0, 0, time.UTC),
		preparedReceipt{CustCode: "AR-001", InvoiceAmount: 100}); err != nil {
		t.Fatal(err)
	}
	args := tx.execCalls[0].args
	if args[6] != "PAPERLESS - รับชำระหนี้" || args[8] != "PAPERLESS:acc@shop.com" || args[9] != "PAPERLESS" {
		t.Fatalf("erp_logs args = %#v", args)
	}
}
