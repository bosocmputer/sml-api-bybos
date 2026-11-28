// Package smlactor builds the identity Nexflow stamps on SML audit rows
// (erp_logs and the main-DB logs table). The optional actor_email sent by
// Nexflow is folded into user_code / computer_name so SML users can see who
// triggered a write, while every value stays inside the SML column limits:
//
//	erp_logs.user_code     VARCHAR(100)
//	erp_logs.computer_name VARCHAR(255)
//	logs.user_code         VARCHAR(35)
//	logs.computer_name     VARCHAR(100)
package smlactor

import (
	"strings"
	"unicode"
)

const (
	// System is the base identity for every row Nexflow writes into SML.
	System = "NEXFLOW"
	// LegacySystem is the identity written before the Nexflow rename. It is
	// still accepted on input and recognised on lookups for backward-compat.
	LegacySystem = "BILLFLOW"
	// Auto marks writes made by a scheduled/automatic Nexflow job.
	Auto = "AUTO"

	maxActorRunes             = 120
	maxERPLogUserCodeRunes    = 100
	maxMainLogUserCodeRunes   = 35
	maxMainLogComputerNameRun = 100
)

// SanitizeEmail trims the actor, strips control characters, caps it at 120
// runes, and normalises any casing of "auto" to "AUTO".
func SanitizeEmail(actorEmail string) string {
	cleaned := strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, actorEmail)
	cleaned = strings.TrimSpace(cleaned)
	if strings.EqualFold(cleaned, Auto) {
		return Auto
	}
	return TruncateRunes(cleaned, maxActorRunes)
}

// ERPLogUserCode is the erp_logs.user_code value (VARCHAR(100)).
func ERPLogUserCode(actorEmail string) string {
	return prefixedUserCode(actorEmail, maxERPLogUserCodeRunes)
}

// MainLogUserCode is the main-DB logs.user_code value (VARCHAR(35)).
func MainLogUserCode(actorEmail string) string {
	return prefixedUserCode(actorEmail, maxMainLogUserCodeRunes)
}

// MainLogComputerName is the main-DB logs.computer_name value (VARCHAR(100)).
// It carries the full actor so it survives when logs.user_code is truncated.
func MainLogComputerName(actorEmail string) string {
	actor := SanitizeEmail(actorEmail)
	if actor == "" {
		return System
	}
	return TruncateRunes(System+" ("+actor+")", maxMainLogComputerNameRun)
}

// ERPLogComputerName is the erp_logs.computer_name value.
func ERPLogComputerName() string {
	return System
}

func prefixedUserCode(actorEmail string, limit int) string {
	actor := SanitizeEmail(actorEmail)
	if actor == "" {
		return System
	}
	return TruncateRunes(System+":"+actor, limit)
}

// TruncateRunes cuts s to at most n runes without splitting a UTF-8 sequence.
func TruncateRunes(s string, n int) string {
	if n <= 0 {
		return ""
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// OwnedUserCodeSQL matches erp_logs/logs rows written by this API under either
// the legacy BILLFLOW identity or the Nexflow identity (with or without actor).
const OwnedUserCodeSQL = `(COALESCE(user_code,'') IN ('BILLFLOW','NEXFLOW') OR COALESCE(user_code,'') LIKE 'NEXFLOW:%')`

// NormalizeSystemCode validates a creator_code / cashier_code sent by the
// client. Empty defaults to NEXFLOW; NEXFLOW and the legacy BILLFLOW are kept
// as sent. Any other value is rejected.
func NormalizeSystemCode(value string) (string, bool) {
	switch v := strings.TrimSpace(value); v {
	case "":
		return System, true
	case System, LegacySystem:
		return v, true
	default:
		return v, false
	}
}
