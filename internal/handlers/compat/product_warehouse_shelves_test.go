package compat

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/user"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"sml-api-bybos/internal/config"
	"sml-api-bybos/internal/db"
	"sml-api-bybos/internal/middleware"
)

func productRequestForTest(t *testing.T, h *WriteHandler, body, tenant string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	router := gin.New()
	router.Use(gin.Recovery(), func(c *gin.Context) { c.Set(middleware.TenantKey, tenant) })
	router.POST("/ic/products", h.CreateProduct)
	request := httptest.NewRequest(http.MethodPost, "/ic/products", strings.NewReader(body))
	request.Header.Set("Content-Type", "application/json")
	router.ServeHTTP(recorder, request)
	return recorder
}

func TestProductWarehouseShelvesRejectMalformedPayloadBeforeDatabase(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewWriteHandler(nil, zap.NewNop())
	for _, tc := range []struct {
		name  string
		pairs string
	}{
		{"null", "null"},
		{"object", `{"wh_code":"ST01","shelf_code":"LC01"}`},
		{"null element", `[null]`},
		{"missing shelf", `[{"wh_code":"ST01"}]`},
		{"duplicate after trim", `[{"wh_code":"ST01","shelf_code":"LC01"},{"wh_code":"ST01","shelf_code":" LC01 "}]`},
		{"control character", `[{"wh_code":"ST\u000001","shelf_code":"LC01"}]`},
		{"over limit", "[" + strings.Repeat(`{"wh_code":"ST01","shelf_code":"LC01"},`, 50) + `{"wh_code":"ST01","shelf_code":"LC01"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			body := fmt.Sprintf(`{"code":"QA1","name":"Fixture","unit_standard":"EA","warehouse_shelves":%s}`, tc.pairs)
			result := productRequestForTest(t, h, body, "fixture")
			if result.Code != http.StatusBadRequest || !strings.Contains(result.Body.String(), "invalid_product_warehouse_shelves") {
				t.Fatalf("status=%d body=%s", result.Code, result.Body)
			}
		})
	}
}

func TestProductWarehouseShelvesCapabilityWithProductLookupRoute(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := NewWriteHandler(nil, zap.NewNop())
	router := gin.New()
	router.GET("/ic/products/:code", func(c *gin.Context) { c.Status(http.StatusAccepted) })
	router.GET("/ic/products/warehouse-shelves/capability", h.ProductWarehouseShelvesCapability)
	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/ic/products/warehouse-shelves/capability", nil))
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			WarehouseShelves bool `json:"warehouse_shelves"`
		} `json:"data"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil ||
		response.Code != http.StatusOK || !body.Success || !body.Data.WarehouseShelves {
		t.Fatalf("unexpected capability response: %d %s (%v)", response.Code, response.Body.String(), err)
	}
}

func TestProductWarehouseShelvesTransactionIntegration(t *testing.T) {
	socket := os.Getenv("SML_PRODUCT_WAREHOUSE_TEST_SOCKET")
	if socket == "" {
		t.Skip("configure an isolated PostgreSQL cluster via SML_PRODUCT_WAREHOUSE_TEST_SOCKET")
	}
	// This test writes synthetic master data. Require a disposable Unix socket
	// and a fixed, clearly named test DB instead of accepting a server DSN.
	if !strings.HasPrefix(filepath.Base(socket), "sml-gateway-pairs-test-") || !filepath.IsAbs(socket) {
		t.Fatal("requires an isolated sml-gateway-pairs-test-* socket")
	}
	current, err := user.Current()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	const tenant = "sml_gateway_product_test"
	cfg := &config.Config{}
	cfg.DB.Host, cfg.DB.Port, cfg.DB.User, cfg.DB.SSLMode, cfg.DB.MaxConns = socket, "55412", current.Username, "disable", 2
	cfg.DB.Password = "synthetic-fixture"
	dbm := db.NewManager(cfg)
	t.Cleanup(dbm.Close)
	pool, err := dbm.Get(ctx, tenant)
	if err != nil {
		t.Fatal(err)
	}
	_, err = pool.Exec(ctx, `
		CREATE TABLE ic_inventory (
		  code text PRIMARY KEY, name_1 text, name_eng_1 text, name_eng_2 text,
		  tax_type integer, item_type integer, unit_type integer, unit_cost text, unit_standard text, group_main text, status integer
		);
		CREATE TABLE ic_unit_use (ic_code text, code text, stand_value numeric, divide_value numeric, line_number integer);
		CREATE TABLE ic_inventory_price_formula (
		  ic_code text, unit_code text, sale_type integer, price_0 numeric, tax_type integer, price_currency integer
		);
		CREATE TABLE ic_warehouse (code text PRIMARY KEY, status integer);
		CREATE TABLE ic_shelf (whcode text, code text, status integer, PRIMARY KEY(whcode, code));
		CREATE TABLE ic_wh_shelf (
		  ic_code text REFERENCES ic_inventory(code), wh_code text, shelf_code text, status integer,
		  min_point numeric, max_point numeric, CHECK (ic_code <> 'ROLLBACK'),
		  UNIQUE(ic_code, wh_code, shelf_code)
		);
		INSERT INTO ic_warehouse VALUES ('ST01', 0), ('ST02', NULL), ('DISABLED', 1);
		INSERT INTO ic_shelf VALUES ('ST01', 'LC01', 0), ('ST02', 'LC02', 0),
		  ('ST02','INACTIVE',1), ('DISABLED','LC01',0);
	`)
	if err != nil {
		t.Fatal(err)
	}
	h := NewWriteHandler(dbm, zap.NewNop())
	const correctPairs = `[{"wh_code":" ST01 ","shelf_code":"LC01"},{"wh_code":"ST02","shelf_code":"LC02"}]`
	makeBody := func(code, pairs string) string {
		pairField := ""
		if pairs != "" {
			pairField = `,"warehouse_shelves":` + pairs
		}
		return fmt.Sprintf(`{"code":%q,"name":"Fixture","unit_standard":"EA","price_formulas":[{"unit_code":"EA","price_0":"5"}]%s}`, code, pairField)
	}
	result := productRequestForTest(t, h, makeBody("VALID", correctPairs), tenant)
	if result.Code != http.StatusCreated {
		t.Fatalf("create status=%d body=%s", result.Code, result.Body)
	}
	var response struct {
		Data struct {
			Pairs []map[string]string `json:"warehouse_shelves"`
		} `json:"data"`
	}
	if err := json.Unmarshal(result.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Data.Pairs) != 2 || response.Data.Pairs[0]["wh_code"] != "ST01" ||
		response.Data.Pairs[0]["shelf_code"] != "LC01" ||
		response.Data.Pairs[1]["wh_code"] != "ST02" || response.Data.Pairs[1]["shelf_code"] != "LC02" {
		t.Fatalf("wrong persisted-pair response: %s", result.Body)
	}
	var rows int
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM ic_wh_shelf WHERE ic_code='VALID' AND status=1 AND min_point=0 AND max_point=0 AND ((wh_code,shelf_code) IN (('ST01','LC01'),('ST02','LC02')))`).Scan(&rows); err != nil || rows != 2 {
		t.Fatalf("active written pair rows=%d err=%v", rows, err)
	}
	for _, tc := range []struct {
		code, pairs string
		status      int
	}{
		{"WRONG_PAIR", `[{"wh_code":"ST02","shelf_code":"LC01"}]`, http.StatusBadRequest},
		{"SECOND_PAIR_INVALID", `[{"wh_code":"ST01","shelf_code":"LC01"},{"wh_code":"ST02","shelf_code":"LC01"}]`, http.StatusBadRequest},
		{"LOWERCASE", `[{"wh_code":"st02","shelf_code":"LC02"}]`, http.StatusBadRequest},
		{"INACTIVE_SHELF", `[{"wh_code":"ST02","shelf_code":"INACTIVE"}]`, http.StatusBadRequest},
		{"INACTIVE_WAREHOUSE", `[{"wh_code":"DISABLED","shelf_code":"LC01"}]`, http.StatusBadRequest},
		{"ROLLBACK", correctPairs, http.StatusInternalServerError},
	} {
		t.Run(tc.code, func(t *testing.T) {
			result := productRequestForTest(t, h, makeBody(tc.code, tc.pairs), tenant)
			if result.Code != tc.status {
				t.Fatalf("status=%d want=%d body=%s", result.Code, tc.status, result.Body)
			}
			var leaked int
			err := pool.QueryRow(ctx, `SELECT (SELECT COUNT(*) FROM ic_inventory WHERE code=$1) +
			  (SELECT COUNT(*) FROM ic_unit_use WHERE ic_code=$1) +
			  (SELECT COUNT(*) FROM ic_inventory_price_formula WHERE ic_code=$1) +
			  (SELECT COUNT(*) FROM ic_wh_shelf WHERE ic_code=$1)`, tc.code).Scan(&leaked)
			if err != nil || leaked != 0 {
				t.Fatalf("partial creation leaked=%d err=%v", leaked, err)
			}
		})
	}
	for _, tc := range []struct{ code, pairs string }{{"LEGACY", ""}, {"EMPTY", "[]"}} {
		r := productRequestForTest(t, h, makeBody(tc.code, tc.pairs), tenant)
		if r.Code != http.StatusCreated || strings.Contains(r.Body.String(), "warehouse_shelves") {
			t.Fatalf("legacy/empty request changed: status=%d body=%s", r.Code, r.Body)
		}
	}
}
