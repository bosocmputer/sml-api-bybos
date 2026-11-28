package handlers

import (
	"regexp"
	"strings"
	"testing"
)

// paperlessFilterKeeps evaluates paperlessLogFilter against one row in Go so
// the exact SQL constant is exercised without a live SML database. It only
// understands the `AND COALESCE(col,”) <> 'x'` and `NOT LIKE 'x%'` forms the
// filter uses, and fails the test on anything else.
func paperlessFilterKeeps(t *testing.T, row map[string]string) bool {
	t.Helper()
	clause := regexp.MustCompile(`^AND COALESCE\((\w+),''\) (<>|NOT LIKE) '([^']*)'$`)
	for _, line := range strings.Split(strings.TrimSpace(paperlessLogFilter), "\n") {
		m := clause.FindStringSubmatch(strings.TrimSpace(line))
		if m == nil {
			t.Fatalf("unsupported filter clause %q", line)
		}
		value, lit := row[m[1]], m[3]
		switch m[2] {
		case "<>":
			if value == lit {
				return false
			}
		case "NOT LIKE":
			if !strings.HasSuffix(lit, "%") || strings.ContainsAny(strings.TrimSuffix(lit, "%"), "%_") {
				t.Fatalf("unsupported LIKE pattern %q", lit)
			}
			if strings.HasPrefix(value, strings.TrimSuffix(lit, "%")) {
				return false
			}
		}
	}
	return true
}

func TestPaperlessLogFilterIgnoresNexflowRowsButKeepsManualEdits(t *testing.T) {
	for _, row := range []map[string]string{
		{"user_code": "NEXFLOW:admin@aoy.com", "computer_name": "NEXFLOW", "menu_name": "menu_so_invoice"},
		{"user_code": "NEXFLOW:AUTO", "computer_name": "NEXFLOW (AUTO)", "menu_name": "menu_so_invoice"},
		{"user_code": "NEXFLOW", "computer_name": "NEXFLOW"},
		{"user_code": "BILLFLOW", "computer_name": "BILLFLOW", "menu_name": "BillFlow - ใบสั่งขาย"},
		{"user_code": "SOMEONE", "computer_name": "NEXFLOW"},
	} {
		if paperlessFilterKeeps(t, row) {
			t.Fatalf("system-written row %v must not count as a manual SML edit", row)
		}
	}
	for _, row := range []map[string]string{
		{"user_code": "ADMIN", "computer_name": "POS-01", "menu_name": "menu_so_invoice"},
		{"user_code": "ADMIN", "computer_name": "", "menu_name": ""},
		{"user_code": "NEXFLOWER", "computer_name": "DESKTOP-1"},
	} {
		if !paperlessFilterKeeps(t, row) {
			t.Fatalf("manual edit %v must still be detected", row)
		}
	}
}
