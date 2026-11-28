package smlactor

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestIdentityWithoutActorFallsBackToSystem(t *testing.T) {
	for _, in := range []string{"", "   ", "\t\n"} {
		if got := ERPLogUserCode(in); got != "NEXFLOW" {
			t.Fatalf("ERPLogUserCode(%q) = %q", in, got)
		}
		if got := MainLogUserCode(in); got != "NEXFLOW" {
			t.Fatalf("MainLogUserCode(%q) = %q", in, got)
		}
		if got := MainLogComputerName(in); got != "NEXFLOW" {
			t.Fatalf("MainLogComputerName(%q) = %q", in, got)
		}
	}
	if got := ERPLogComputerName(); got != "NEXFLOW" {
		t.Fatalf("ERPLogComputerName() = %q", got)
	}
}

func TestIdentityNormalizesAuto(t *testing.T) {
	for _, in := range []string{"AUTO", "auto", " Auto "} {
		if got := ERPLogUserCode(in); got != "NEXFLOW:AUTO" {
			t.Fatalf("ERPLogUserCode(%q) = %q", in, got)
		}
		if got := MainLogUserCode(in); got != "NEXFLOW:AUTO" {
			t.Fatalf("MainLogUserCode(%q) = %q", in, got)
		}
		if got := MainLogComputerName(in); got != "NEXFLOW (AUTO)" {
			t.Fatalf("MainLogComputerName(%q) = %q", in, got)
		}
	}
}

func TestIdentityLongEmailFitsSMLColumns(t *testing.T) {
	email := "very.long.operator.name.for.testing@example-company.co.th" // 57 runes
	if utf8.RuneCountInString("NEXFLOW:"+email) <= 35 {
		t.Fatal("test email must overflow logs.user_code")
	}
	main := MainLogUserCode(email)
	if utf8.RuneCountInString(main) != 35 || !strings.HasPrefix(main, "NEXFLOW:very.long") {
		t.Fatalf("MainLogUserCode = %q (%d runes), want 35-rune truncation", main, utf8.RuneCountInString(main))
	}
	if got := MainLogComputerName(email); got != "NEXFLOW ("+email+")" {
		t.Fatalf("MainLogComputerName = %q, want full email", got)
	}
	if got := ERPLogUserCode(email); got != "NEXFLOW:"+email {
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
	if got := ERPLogUserCode(huge); utf8.RuneCountInString(got) != 100 || !utf8.ValidString(got) {
		t.Fatalf("ERPLogUserCode length = %d runes", utf8.RuneCountInString(got))
	}
	if got := MainLogComputerName(huge); utf8.RuneCountInString(got) != 100 || !utf8.ValidString(got) {
		t.Fatalf("MainLogComputerName length = %d runes", utf8.RuneCountInString(got))
	}
}
