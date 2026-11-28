package smlactor

import (
	"regexp"
	"strings"
	"testing"
	"unicode/utf8"
)

func TestResolveAppAllowlist(t *testing.T) {
	for _, tc := range []struct {
		source, userRequest, creator, want string
		ok                                 bool
	}{
		{"", "", "", "NEXFLOW", true},
		{" paperless ", "", "", "PAPERLESS", true},
		{"", "KEPTOH", "BILLFLOW", "KEPTOH", true},
		{"", "", "orderone", "ORDERONE", true},
		{"", "", "BILLFLOW", "NEXFLOW", true},
		{"BILLFLOW", "", "", "NEXFLOW", true},
		{"PAPERLESS", "NEXFLOW", "BILLFLOW", "PAPERLESS", true},
		{"ADMIN", "", "", "", false},
		{"", "STAFF01", "NEXFLOW", "", false},
		{"NEXFLOW:x", "", "", "", false},
	} {
		got, ok := ResolveApp(tc.source, tc.userRequest, tc.creator)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("ResolveApp(%q,%q,%q) = %q,%v want %q,%v", tc.source, tc.userRequest, tc.creator, got, ok, tc.want, tc.ok)
		}
	}
}

func TestAllowedAppsAreSQLSafe(t *testing.T) {
	safe := regexp.MustCompile(`^[A-Z]{1,25}$`)
	for _, app := range append([]string{LegacySystem}, AllowedApps...) {
		if !safe.MatchString(app) {
			t.Fatalf("app %q must be 1-25 upper-case letters: it is embedded in SQL and VARCHAR(25) columns", app)
		}
	}
}

func TestNormalizeSystemCode(t *testing.T) {
	for _, tc := range []struct{ in, def, want string }{
		{"", "PAPERLESS", "PAPERLESS"}, {"", "", "NEXFLOW"}, {"", "ADMIN", "NEXFLOW"},
		{"nexflow", "PAPERLESS", "NEXFLOW"}, {"BILLFLOW", "NEXFLOW", "BILLFLOW"}, {"KEPTOH", "NEXFLOW", "KEPTOH"},
	} {
		if got, ok := NormalizeSystemCode(tc.in, tc.def); !ok || got != tc.want {
			t.Fatalf("NormalizeSystemCode(%q,%q) = %q,%v want %q", tc.in, tc.def, got, ok, tc.want)
		}
	}
	if _, ok := NormalizeSystemCode("ADMIN", "NEXFLOW"); ok {
		t.Fatal("ADMIN must be rejected")
	}
}

func TestIdentityWithoutActorFallsBackToApp(t *testing.T) {
	for _, in := range []string{"", "   ", "\t\n"} {
		if got := ERPLogUserCode("", in); got != "NEXFLOW" {
			t.Fatalf("ERPLogUserCode(%q) = %q", in, got)
		}
		if got := MainLogUserCode("PAPERLESS", in); got != "PAPERLESS" {
			t.Fatalf("MainLogUserCode(%q) = %q", in, got)
		}
		if got := MainLogComputerName("KEPTOH", in); got != "KEPTOH" {
			t.Fatalf("MainLogComputerName(%q) = %q", in, got)
		}
	}
	if got := ERPLogComputerName("paperless"); got != "PAPERLESS" {
		t.Fatalf("ERPLogComputerName = %q", got)
	}
}

func TestIdentityNeverWritesLegacyOrUnknownApp(t *testing.T) {
	for _, app := range []string{"BILLFLOW", "ADMIN", ""} {
		if got := ERPLogUserCode(app, "a@b.co"); got != "NEXFLOW:a@b.co" {
			t.Fatalf("ERPLogUserCode(%q) = %q", app, got)
		}
		if got := ERPLogComputerName(app); got != "NEXFLOW" {
			t.Fatalf("ERPLogComputerName(%q) = %q", app, got)
		}
		if got := MenuName(app, "ใบสั่งขาย"); got != "NEXFLOW - ใบสั่งขาย" {
			t.Fatalf("MenuName(%q) = %q", app, got)
		}
	}
}

func TestIdentityNormalizesAuto(t *testing.T) {
	for _, in := range []string{"AUTO", "auto", " Auto "} {
		if got := ERPLogUserCode("NEXFLOW", in); got != "NEXFLOW:AUTO" {
			t.Fatalf("ERPLogUserCode(%q) = %q", in, got)
		}
		if got := MainLogUserCode("PAPERLESS", in); got != "PAPERLESS:AUTO" {
			t.Fatalf("MainLogUserCode(%q) = %q", in, got)
		}
		if got := MainLogComputerName("NEXFLOW", in); got != "NEXFLOW (AUTO)" {
			t.Fatalf("MainLogComputerName(%q) = %q", in, got)
		}
	}
}

func TestIdentityLongEmailFitsSMLColumns(t *testing.T) {
	email := "very.long.operator.name.for.testing@example-company.co.th" // 57 runes
	main := MainLogUserCode("NEXFLOW", email)
	if utf8.RuneCountInString(main) != 35 || !strings.HasPrefix(main, "NEXFLOW:very.long") {
		t.Fatalf("MainLogUserCode = %q (%d runes), want 35-rune truncation", main, utf8.RuneCountInString(main))
	}
	if got := MainLogUserCode("PAPERLESS", email); utf8.RuneCountInString(got) != 35 || !strings.HasPrefix(got, "PAPERLESS:") {
		t.Fatalf("PAPERLESS MainLogUserCode = %q", got)
	}
	if got := MainLogComputerName("NEXFLOW", email); got != "NEXFLOW ("+email+")" {
		t.Fatalf("MainLogComputerName = %q, want full email", got)
	}
	if got := ERPLogUserCode("NEXFLOW", email); got != "NEXFLOW:"+email {
		t.Fatalf("ERPLogUserCode = %q, want full email", got)
	}
}

func TestIdentityCapsAndCleansActor(t *testing.T) {
	if got := SanitizeEmail(" admin@\x00aoy.com\x7f\n"); got != "admin@aoy.com" {
		t.Fatalf("SanitizeEmail = %q", got)
	}
	huge := strings.Repeat("ก", 300)
	if got := SanitizeEmail(huge); utf8.RuneCountInString(got) != 120 || !utf8.ValidString(got) {
		t.Fatalf("SanitizeEmail length = %d runes", utf8.RuneCountInString(got))
	}
	if got := ERPLogUserCode("NEXFLOW", huge); utf8.RuneCountInString(got) != 100 || !utf8.ValidString(got) {
		t.Fatalf("ERPLogUserCode length = %d runes", utf8.RuneCountInString(got))
	}
	if got := MainLogComputerName("NEXFLOW", huge); utf8.RuneCountInString(got) != 100 || !utf8.ValidString(got) {
		t.Fatalf("MainLogComputerName length = %d runes", utf8.RuneCountInString(got))
	}
}

func TestMenuName(t *testing.T) {
	if got := MenuName("PAPERLESS", "ขายสินค้าและบริการ"); got != "PAPERLESS - ขายสินค้าและบริการ" {
		t.Fatalf("MenuName = %q", got)
	}
	if got := MenuName("NEXFLOW", ""); got != "" {
		t.Fatalf("empty title must stay empty, got %q", got)
	}
}

func TestOwnedSQLCoversEveryApp(t *testing.T) {
	for _, app := range AllowedApps {
		if !strings.Contains(OwnedUserCodeSQL, "'"+app+"'") || !strings.Contains(OwnedUserCodeSQL, "LIKE '"+app+":%'") {
			t.Fatalf("OwnedUserCodeSQL missing %s: %s", app, OwnedUserCodeSQL)
		}
		if !strings.Contains(OwnedComputerNameSQL, "'"+app+"'") {
			t.Fatalf("OwnedComputerNameSQL missing %s", app)
		}
		if !strings.Contains(OwnedMenuPrefixSQL, "LIKE '"+app+" - %'") {
			t.Fatalf("OwnedMenuPrefixSQL missing %s", app)
		}
	}
	for _, legacy := range []string{"'BILLFLOW'"} {
		if !strings.Contains(OwnedUserCodeSQL, legacy) {
			t.Fatalf("OwnedUserCodeSQL missing %s", legacy)
		}
	}
	for _, legacy := range []string{"LIKE 'BillFlow%'", "LIKE 'Nexflow%'"} {
		if !strings.Contains(OwnedMenuPrefixSQL, legacy) {
			t.Fatalf("OwnedMenuPrefixSQL missing %s", legacy)
		}
	}
	if OwnedLogRowSQL != "("+OwnedUserCodeSQL+" OR "+OwnedMenuPrefixSQL+")" {
		t.Fatalf("OwnedLogRowSQL = %s", OwnedLogRowSQL)
	}
}
