package docs

import (
	"encoding/json"
	"testing"

	"sml-api-bybos/internal/smlactor"
)

func TestOpenAPISpecIsValidAndBillFlowNative(t *testing.T) {
	b, err := FS.ReadFile("openapi.json")
	if err != nil {
		t.Fatalf("read openapi.json: %v", err)
	}

	var spec map[string]any
	if err := json.Unmarshal(b, &spec); err != nil {
		t.Fatalf("openapi.json must be valid JSON: %v", err)
	}

	paths := spec["paths"].(map[string]any)
	for _, path := range []string{
		"/api/v1/capabilities",
		"/api/v1/ar/customers",
		"/api/v1/ar/receipt-candidates",
		"/api/v1/ar/receipts",
		"/api/v1/ap/suppliers",
		"/api/v1/erp/branches",
		"/api/v1/erp/users",
		"/api/v1/erp/expenses",
		"/api/v1/erp/incomes",
		"/api/v1/erp/passbooks",
		"/api/v1/ic/doc-formats",
		"/api/v1/ic/doc-formats/by-code",
		"/api/v1/ic/doc-no/next",
		"/api/v1/ic/document-candidates/batch",
		"/api/v1/ic/units",
		"/api/v1/ic/products",
		"/api/v1/ic/products/{code}/images",
		"/api/v1/ic/products/{code}/images/{roworder}",
		"/api/v1/ic/products/{code}/units",
		"/api/v1/ic/warehouses",
		"/api/v1/ic/stock-locations",
		"/api/v1/ic/stock-catalog",
		"/api/v1/ic/product-sets/batch",
		"/api/v1/ic/stock-balances/batch",
		"/api/v1/marketplace/nextstep/orders",
		"/api/v1/ic/sale-orders",
		"/api/v1/ic/sale-orders/{doc_no}/void/preview",
		"/api/v1/ic/sale-orders/{doc_no}/void",
		"/api/v1/ic/document-profile-capabilities",
		"/api/v1/ic/sale-invoices",
		"/api/v1/ic/sale-invoices/{doc_no}/void/preview",
		"/api/v1/ic/sale-invoices/{doc_no}/void",
		"/api/v1/ic/sale-invoices/{doc_no}/cancel/preview",
		"/api/v1/ic/sale-invoices/{doc_no}/cancel",
		"/api/v1/ic/purchase-orders",
		"/openapi.json",
	} {
		if _, ok := paths[path]; !ok {
			t.Fatalf("required path missing from OpenAPI spec: %s", path)
		}
	}

	schemas := spec["components"].(map[string]any)["schemas"].(map[string]any)
	errorResponse := schemas["ErrorResponse"].(map[string]any)
	errorProps := errorResponse["properties"].(map[string]any)["error"].(map[string]any)["properties"].(map[string]any)
	for _, field := range []string{"code", "message", "details"} {
		if _, ok := errorProps[field]; !ok {
			t.Fatalf("ErrorResponse.error.%s missing", field)
		}
	}

	pagedProps := schemas["PagedResponse"].(map[string]any)["properties"].(map[string]any)
	if _, ok := pagedProps["meta"]; !ok {
		t.Fatal("PagedResponse.meta missing")
	}
	if _, ok := pagedProps["page"]; ok {
		t.Fatal("PagedResponse must use meta.page, not top-level page")
	}

	for _, schema := range []string{"DocFormat", "NextDocNo", "NextStepMarketplaceOrdersResponse", "ERPMasterItem", "ReceiptCandidate", "ARReceiptRequest", "ARReceiptCreated"} {
		if _, ok := schemas[schema]; !ok {
			t.Fatalf("required schema missing from OpenAPI spec: %s", schema)
		}
	}
	if _, ok := schemas["GatewayCapabilitiesResponse"]; !ok {
		t.Fatal("GatewayCapabilitiesResponse missing")
	}

	docCreated := schemas["DocCreatedResponse"].(map[string]any)
	docData := docCreated["properties"].(map[string]any)["data"].(map[string]any)["properties"].(map[string]any)
	for _, field := range []string{"log_status", "log_warning", "payload_hash", "core_status", "profile_status", "required_checks", "completed_checks", "reconciliation_required"} {
		if _, ok := docData[field]; !ok {
			t.Fatalf("DocCreatedResponse.data.%s missing", field)
		}
	}

	saleInvoiceProps := schemas["SaleInvoiceRequest"].(map[string]any)["properties"].(map[string]any)
	for _, field := range []string{"document_profile_version", "shipment_applicability", "shipment", "creator_code", "cashier_code", "user_request", "currency_code", "exchange_rate_decimal", "remark_5", "total_amount_decimal"} {
		if _, ok := saleInvoiceProps[field]; !ok {
			t.Fatalf("SaleInvoiceRequest.%s missing", field)
		}
	}
	details := saleInvoiceProps["details"].(map[string]any)
	if details["maxItems"] != float64(500) {
		t.Fatalf("SaleInvoiceRequest.details maxItems = %v, want 500", details["maxItems"])
	}

	cancellationProps := schemas["SaleInvoiceCancelRequest"].(map[string]any)["properties"].(map[string]any)
	for _, field := range []string{"document_profile_version", "remark_2", "remark_5", "creator_code", "cashier_code", "user_request", "actor_email"} {
		if _, ok := cancellationProps[field]; !ok {
			t.Fatalf("SaleInvoiceCancelRequest.%s missing", field)
		}
	}

	// Source-app identity: source_app enum is exactly smlactor.AllowedApps;
	// creator/cashier/user_request also accept the legacy BILLFLOW; actor_email
	// and source_app stay optional on every SML write that logs.
	wantCodes := append(append([]string(nil), smlactor.AllowedApps...), smlactor.LegacySystem)
	for _, name := range []string{"SaleInvoiceRequest", "SaleOrderRequest", "SaleInvoiceCancelRequest"} {
		schema := schemas[name].(map[string]any)
		props := schema["properties"].(map[string]any)
		for _, field := range []string{"creator_code", "cashier_code", "user_request"} {
			assertEnum(t, name+"."+field, props[field], wantCodes)
		}
	}
	for _, name := range []string{"SaleInvoiceRequest", "SaleOrderRequest", "SaleInvoiceCancelRequest", "ARReceiptRequest", "PurchaseOrderRequest"} {
		schema := schemas[name].(map[string]any)
		assertEnum(t, name+".source_app", schema["properties"].(map[string]any)["source_app"], smlactor.AllowedApps)
		assertOptional(t, name, schema, "source_app")
		assertOptionalActorEmail(t, name, schema)
	}
}

func assertEnum(t *testing.T, name string, prop any, want []string) {
	t.Helper()
	m, _ := prop.(map[string]any)
	enum, _ := m["enum"].([]any)
	if len(enum) != len(want) {
		t.Fatalf("%s enum = %v, want %v", name, enum, want)
	}
	for i := range want {
		if enum[i] != want[i] {
			t.Fatalf("%s enum = %v, want %v", name, enum, want)
		}
	}
}

func assertOptional(t *testing.T, name string, schema map[string]any, field string) {
	t.Helper()
	required, _ := schema["required"].([]any)
	for _, f := range required {
		if f == field {
			t.Fatalf("%s.%s must stay optional", name, field)
		}
	}
}

func assertOptionalActorEmail(t *testing.T, name string, schema map[string]any) {
	t.Helper()
	actor, ok := schema["properties"].(map[string]any)["actor_email"].(map[string]any)
	if !ok || actor["maxLength"] != float64(120) {
		t.Fatalf("%s.actor_email missing or without maxLength 120: %v", name, actor)
	}
	assertOptional(t, name, schema, "actor_email")
}

func TestSwaggerUIAssetsAreEmbedded(t *testing.T) {
	for _, name := range []string{"swagger-ui.css", "swagger-ui-bundle.js"} {
		b, err := FS.ReadFile(name)
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if len(b) < 1024 {
			t.Fatalf("%s looks too small to be official Swagger UI asset", name)
		}
	}
}
