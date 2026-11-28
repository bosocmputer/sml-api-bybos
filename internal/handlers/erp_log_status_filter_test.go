package handlers

import (
	"regexp"
	"strings"
	"testing"
)

// filterAtom matches the only predicate shapes smlactor emits:
//
//	COALESCE(col,'') IN ('A','B')
//	COALESCE(col,'') LIKE 'prefix%'
var filterAtom = regexp.MustCompile(`COALESCE\((\w+),''\) (IN \(((?:'[^']*',?)+)\)|LIKE '([^']*)')`)

// paperlessFilterKeeps evaluates paperlessLogFilter against one row in Go so
// the exact SQL string is exercised without a live SML database. The filter
// is a chain of `AND NOT (<atom> OR <atom> ...)` groups; any other shape
// fails the test rather than being silently mis-evaluated.
func paperlessFilterKeeps(t *testing.T, row map[string]string) bool {
	t.Helper()
	groups := strings.Split(strings.TrimSpace(paperlessLogFilter), "AND NOT")
	if strings.TrimSpace(groups[0]) != "" {
		t.Fatalf("filter must start with AND NOT: %q", paperlessLogFilter)
	}
	for _, group := range groups[1:] {
		if rest := filterAtom.ReplaceAllString(group, ""); strings.Trim(rest, " \t\n()OR") != "" {
			t.Fatalf("unsupported filter syntax %q in group %q", rest, group)
		}
		for _, m := range filterAtom.FindAllStringSubmatch(group, -1) {
			if atomMatches(t, row[m[1]], m) {
				return false // row is owned by a registered app: excluded
			}
		}
	}
	return true
}

func atomMatches(t *testing.T, value string, m []string) bool {
	t.Helper()
	if m[3] != "" {
		for _, lit := range strings.Split(m[3], ",") {
			if value == strings.Trim(lit, "'") {
				return true
			}
		}
		return false
	}
	prefix := strings.TrimSuffix(m[4], "%")
	if prefix == m[4] || strings.ContainsAny(prefix, "%_") {
		t.Fatalf("unsupported LIKE pattern %q", m[4])
	}
	return strings.HasPrefix(value, prefix)
}

func TestPaperlessLogFilterIgnoresRegisteredAppsButKeepsManualEdits(t *testing.T) {
	for _, row := range []map[string]string{
		{"user_code": "NEXFLOW:admin@aoy.com", "computer_name": "NEXFLOW", "menu_name": "NEXFLOW - ขายสินค้าและบริการ"},
		{"user_code": "PAPERLESS:acc@shop.com", "computer_name": "PAPERLESS", "menu_name": "PAPERLESS - ขายสินค้าและบริการ"},
		{"user_code": "KEPTOH:AUTO", "computer_name": "KEPTOH", "menu_name": "menu_so_invoice"},
		{"user_code": "ORDERONE", "computer_name": "ORDERONE"},
		{"user_code": "BILLFLOW", "computer_name": "BILLFLOW", "menu_name": "BillFlow - ใบสั่งขาย"},
		{"user_code": "SOMEONE", "computer_name": "DESKTOP", "menu_name": "Nexflow - รับคืนสินค้า/ลดหนี้"},
		{"user_code": "SOMEONE", "computer_name": "NEXFLOW"},
	} {
		if paperlessFilterKeeps(t, row) {
			t.Fatalf("system-written row %v must not count as a manual SML edit", row)
		}
	}
	for _, row := range []map[string]string{
		{"user_code": "ADMIN", "computer_name": "POS-01", "menu_name": "menu_so_invoice"},
		{"user_code": "ADMIN", "computer_name": "", "menu_name": ""},
		{"user_code": "NEXFLOWER", "computer_name": "DESKTOP-1", "menu_name": "ใบสั่งซื้อ"},
		{"user_code": "STAFF01", "computer_name": "PAPERLESS-PC", "menu_name": "PAPERLESS"},
	} {
		if !paperlessFilterKeeps(t, row) {
			t.Fatalf("manual edit %v must still be detected", row)
		}
	}
}
