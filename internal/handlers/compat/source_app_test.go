package compat

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
)

// 1. source_app PAPERLESS + actor_email stamps PAPERLESS on every erp_logs field.
func TestSourceAppPaperlessStampsERPLog(t *testing.T) {
	for _, tc := range []struct {
		name string
		p    docPayload
	}{
		{"profile", func() docPayload {
			p := profilePayloadForTest()
			p.SourceApp, p.ActorEmail = "PAPERLESS", "acc@shop.com"
			return p
		}()},
		{"legacy", docPayload{DocNo: "BF-INV1", DocDate: "2026-05-25", DocTime: "10:00", DocFormatCode: "SI", CustCode: "AR-1",
			VATRate: 7, SourceApp: "paperless", ActorEmail: "acc@shop.com",
			Details: []docItem{{ItemCode: "A", UnitCode: "PCS", Qty: 1, Price: 10}}}},
	} {
		p := tc.p
		if err := normalizeAndValidate(&p, p.Details, routeSaleInvoice); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if p.DocumentProfileVersion != "" && (p.CreatorCode != "PAPERLESS" || p.CashierCode != "PAPERLESS" || p.UserRequest != "PAPERLESS") {
			t.Fatalf("%s: codes default to source app, got %q/%q/%q", tc.name, p.CreatorCode, p.CashierCode, p.UserRequest)
		}
		pool := &fakeERPLogPool{}
		if _, err := insertERPLog(context.Background(), pool, p, routeSaleInvoice); err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		if pool.execArgs[4] != "PAPERLESS:acc@shop.com" || pool.execArgs[7] != "PAPERLESS" ||
			pool.execArgs[9] != "PAPERLESS - ขายสินค้าและบริการ" {
			t.Fatalf("%s: erp_logs user_code/computer_name/menu_name = %#v / %#v / %#v",
				tc.name, pool.execArgs[4], pool.execArgs[7], pool.execArgs[9])
		}
	}
}

// 2. An unregistered source_app is rejected with HTTP 400 before any DB access.
func TestSourceAppOutsideAllowlistIsRejected(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, payload := range []docPayload{
		func() docPayload { p := profilePayloadForTest(); p.SourceApp = "ADMIN"; return p }(),
		func() docPayload { p := profilePayloadForTest(); p.UserRequest = "STAFF01"; return p }(),
		{DocNo: "BF-INV1", DocDate: "2026-05-25", DocTime: "10:00", CustCode: "AR-1", SourceApp: "ADMIN"},
	} {
		body, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		recorder := httptest.NewRecorder()
		ctx, _ := gin.CreateTestContext(recorder)
		ctx.Request = httptest.NewRequest(http.MethodPost, "/api/v1/ic/sale-invoices", strings.NewReader(string(body)))
		ctx.Request.Header.Set("Content-Type", "application/json")
		NewWriteHandler(nil, nil).CreateSaleInvoice(ctx)
		got := recorder.Body.String()
		if recorder.Code != http.StatusBadRequest || !strings.Contains(got, "validation_failed") ||
			!(strings.Contains(got, "source_app must be one of") || strings.Contains(got, "user_request/creator_code must be one of")) {
			t.Fatalf("source_app=%q user_request=%q: status=%d body=%s", payload.SourceApp, payload.UserRequest, recorder.Code, got)
		}
	}

	req := profileCancellationRequest("CN-1", "CN")
	req.SourceApp = "ADMIN"
	if err := normalizeCancellationProfileRequest(&req, true); err == nil || !strings.Contains(err.Error(), "source_app") {
		t.Fatalf("cancel with source_app ADMIN must be rejected: %v", err)
	}
	legacyCancel := saleInvoiceCancelRequest{DocNo: "CN-LEGACY", SourceApp: "ADMIN"}
	if err := normalizeCancellationProfileRequest(&legacyCancel, true); err == nil {
		t.Fatal("legacy cancel with source_app ADMIN must be rejected")
	}
}

// 3. A legacy client sending creator_code BILLFLOW without source_app still
// works and is written as NEXFLOW (never BILLFLOW) in new log rows.
func TestLegacyBillflowPayloadWritesNexflowIdentity(t *testing.T) {
	p := profilePayloadForTest()
	p.CreatorCode, p.CashierCode = "BILLFLOW", "BILLFLOW"
	if err := normalizeAndValidate(&p, p.Details, routeSaleInvoice); err != nil {
		t.Fatal(err)
	}
	if p.SourceApp != "NEXFLOW" || p.CreatorCode != "BILLFLOW" {
		t.Fatalf("source_app=%q creator=%q", p.SourceApp, p.CreatorCode)
	}
	pool := &fakeERPLogPool{}
	if _, err := insertERPLog(context.Background(), pool, p, routeSaleInvoice); err != nil {
		t.Fatal(err)
	}
	if pool.execArgs[4] != "NEXFLOW" || pool.execArgs[7] != "NEXFLOW" || pool.execArgs[9] != "NEXFLOW - ขายสินค้าและบริการ" {
		t.Fatalf("erp_logs args = %#v", pool.execArgs)
	}
	for _, arg := range pool.execArgs {
		if s, ok := arg.(string); ok && (s == "BILLFLOW" || strings.HasPrefix(s, "BillFlow")) {
			t.Fatalf("new erp_logs row must not carry the legacy identity: %#v", pool.execArgs)
		}
	}

	// Legacy (pre-Profile) user_request is free text: an unregistered value is
	// neither rejected nor trusted as identity.
	legacy := docPayload{DocNo: "PO-1", DocDate: "2026-05-25", DocTime: "10:00", DocFormatCode: "PO", CustCode: "V1",
		VATRate: 7, UserRequest: "somchai", Items: []docItem{{ItemCode: "A", UnitCode: "PCS", Qty: 1, Price: 10}}}
	if err := normalizeAndValidate(&legacy, legacy.Items, routePurchaseOrder); err != nil {
		t.Fatalf("legacy free-text user_request must still pass: %v", err)
	}
	if legacy.SourceApp != "NEXFLOW" || legacy.UserRequest != "somchai" {
		t.Fatalf("legacy source_app=%q user_request=%q", legacy.SourceApp, legacy.UserRequest)
	}
}

// source_app and actor_email must not change the Profile V1 canonical hash,
// so retries from clients that do or do not send them stay idempotent.
func TestSourceAppAndActorDoNotChangeProfileHash(t *testing.T) {
	base := profilePayloadForTest()
	if err := normalizeAndValidate(&base, base.Details, routeSaleInvoice); err != nil {
		t.Fatal(err)
	}
	withIdentity := profilePayloadForTest()
	withIdentity.SourceApp, withIdentity.ActorEmail = "PAPERLESS", "acc@shop.com"
	if err := normalizeAndValidate(&withIdentity, withIdentity.Details, routeSaleInvoice); err != nil {
		t.Fatal(err)
	}
	h1, err := canonicalProfileHash("aoy", base, base.Details, routeSaleInvoice)
	if err != nil {
		t.Fatal(err)
	}
	h2, err := canonicalProfileHash("aoy", withIdentity, withIdentity.Details, routeSaleInvoice)
	if err != nil {
		t.Fatal(err)
	}
	if h1 != h2 {
		t.Fatalf("hash changed with source_app/actor_email: %s vs %s", h1, h2)
	}
}

func TestERPLogLookupsUseOwnedLogRowSQL(t *testing.T) {
	pool := &fakeERPLogPool{rowsAffected: 1}
	if _, err := updateERPLogCreditor(context.Background(), pool, "PO-1", routePurchaseOrder.transFlag, "V2"); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(pool.execSQL, "LIKE 'PAPERLESS:%'") || !strings.Contains(pool.execSQL, "LIKE 'BillFlow%'") {
		t.Fatalf("updateERPLogCreditor must match every registered app and legacy rows: %s", pool.execSQL)
	}
}
