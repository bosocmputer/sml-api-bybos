package compat

import (
	"context"
	"strings"
	"testing"

	"sml-api-bybos/internal/smlactor"
)

func TestProfileSystemCodesDefaultToNexflowAndAcceptLegacyBillflow(t *testing.T) {
	for _, tc := range []struct{ in, want string }{
		{"", "NEXFLOW"}, {" NEXFLOW ", "NEXFLOW"}, {"BILLFLOW", "BILLFLOW"},
	} {
		p := profilePayloadForTest()
		p.CreatorCode, p.CashierCode = tc.in, tc.in
		if err := normalizeAndValidate(&p, p.Details, routeSaleInvoice); err != nil {
			t.Fatalf("creator/cashier %q: %v", tc.in, err)
		}
		if p.CreatorCode != tc.want || p.CashierCode != tc.want {
			t.Fatalf("creator/cashier %q -> %q/%q, want %q", tc.in, p.CreatorCode, p.CashierCode, tc.want)
		}
	}
	p := profilePayloadForTest()
	p.CreatorCode = "ADMIN"
	if err := normalizeAndValidate(&p, p.Details, routeSaleInvoice); err == nil || !strings.Contains(err.Error(), "creator_code") {
		t.Fatalf("unknown creator_code must be rejected: %v", err)
	}
}

func TestCancellationProfileAcceptsNexflowAndLegacyBillflowCodes(t *testing.T) {
	for _, tc := range []struct{ in, want string }{{"", "NEXFLOW"}, {"NEXFLOW", "NEXFLOW"}, {"BILLFLOW", "BILLFLOW"}} {
		req := profileCancellationRequest("CN-1", "CN")
		req.CreatorCode, req.CashierCode = tc.in, tc.in
		if err := normalizeCancellationProfileRequest(&req, true); err != nil {
			t.Fatalf("cancel creator/cashier %q: %v", tc.in, err)
		}
		if req.CreatorCode != tc.want || req.CashierCode != tc.want {
			t.Fatalf("cancel %q -> %q/%q, want %q", tc.in, req.CreatorCode, req.CashierCode, tc.want)
		}
	}
	req := profileCancellationRequest("CN-1", "CN")
	req.CashierCode = "CASHIER01"
	if err := normalizeCancellationProfileRequest(&req, true); err == nil || !strings.Contains(err.Error(), "cashier_code") {
		t.Fatalf("unknown cashier_code must be rejected: %v", err)
	}
}

func TestSaleOrderCancelProfileForwardsActorEmail(t *testing.T) {
	req := saleInvoiceCancelRequest{
		DocNo: "BF-SSC26090001", DocDate: "2026-09-03", DocTime: "13:49", DocFormatCode: "SSC",
		DocumentProfileVersion: documentProfileV1, Remark5: "NEXFLOW|shopee_realtime|ORDER-1",
		ActorEmail: "admin@aoy.com",
	}
	if err := normalizeCancellationProfileRequest(&req, true); err != nil {
		t.Fatal(err)
	}
	p, err := saleOrderCancelProfilePayload("aoy", saleOrderForCancelFixture(), req, 2)
	if err != nil {
		t.Fatal(err)
	}
	if p.ActorEmail != "admin@aoy.com" || p.CreatorCode != "NEXFLOW" {
		t.Fatalf("payload actor=%q creator=%q", p.ActorEmail, p.CreatorCode)
	}
}

func TestInsertERPLogStampsNexflowActor(t *testing.T) {
	email := "very.long.operator.name@example-company.co.th"
	for _, tc := range []struct {
		name  string
		p     docPayload
		route docRoute
	}{
		{"legacy", docPayload{DocNo: "BF-PO1", DocDate: "2026-05-25", DocTime: "11:15", CustCode: "V001", ActorEmail: email}, routePurchaseOrder},
		{"profile", func() docPayload {
			p := profilePayloadForTest()
			p.ActorEmail = email
			return p
		}(), routeSaleInvoice},
	} {
		pool := &fakeERPLogPool{}
		if _, err := insertERPLog(context.Background(), pool, tc.p, tc.route); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if strings.Contains(pool.execSQL, "BILLFLOW") {
			t.Fatalf("%s: SQL still hardcodes BILLFLOW: %s", tc.name, pool.execSQL)
		}
		// erp_logs.user_code is VARCHAR(100): the full actor fits.
		if got := pool.execArgs[4]; got != "NEXFLOW:"+email {
			t.Fatalf("%s: user_code=%#v", tc.name, got)
		}
		if got := pool.execArgs[7]; got != "NEXFLOW" {
			t.Fatalf("%s: computer_name=%#v", tc.name, got)
		}
	}

	pool := &fakeERPLogPool{}
	p := docPayload{DocNo: "BF-PO2", DocDate: "2026-05-25", DocTime: "11:15", ActorEmail: "auto"}
	if _, err := insertERPLog(context.Background(), pool, p, routePurchaseOrder); err != nil {
		t.Fatal(err)
	}
	if got := pool.execArgs[4]; got != "NEXFLOW:AUTO" {
		t.Fatalf("AUTO user_code=%#v", got)
	}
}

func TestProfileERPLogUpdateMatchesLegacyAndNexflowRows(t *testing.T) {
	p := profilePayloadForTest()
	p.ActorEmail = "admin@aoy.com"
	pool := &fakeERPLogPool{rowsAffected: 1}
	status, err := insertERPLog(context.Background(), pool, p, routeSaleInvoice)
	if err != nil || status != "updated" {
		t.Fatalf("status=%q err=%v", status, err)
	}
	if !strings.Contains(pool.execSQL, smlactor.OwnedUserCodeSQL) {
		t.Fatalf("UPDATE lookup must accept BILLFLOW/NEXFLOW/NEXFLOW:%%: %s", pool.execSQL)
	}
	if pool.execArgs[5] != "NEXFLOW:admin@aoy.com" || pool.execArgs[6] != "NEXFLOW" {
		t.Fatalf("UPDATE identity args=%#v", pool.execArgs[5:])
	}
}
