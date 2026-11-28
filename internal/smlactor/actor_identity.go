// Package smlactor builds the identity a registered source program (Nexflow,
// PaperLess, ...) stamps on SML audit rows (erp_logs and the main-DB logs
// table). The source program is chosen from a fixed allowlist so a client can
// never impersonate an SML employee; the optional actor_email is folded into
// user_code / computer_name so SML users can see who triggered a write, while
// every value stays inside the SML column limits:
//
//	erp_logs.user_code     VARCHAR(100)
//	erp_logs.computer_name VARCHAR(255)
//	logs.user_code         VARCHAR(35)
//	logs.computer_name     VARCHAR(100)
//	ic_trans.cashier_code / ic_trans.user_request / ap_ar_trans.creator_code VARCHAR(25)
package smlactor

import (
	"strings"
	"unicode"
)

const (
	// System is the default source program when a client sends none.
	System = "NEXFLOW"
	// LegacySystem is the identity written before the Nexflow rename. It is
	// still accepted on input and recognised on lookups for backward-compat,
	// but it is never written into a new log row (it resolves to System).
	LegacySystem = "BILLFLOW"
	// Auto marks writes made by a scheduled/automatic job.
	Auto = "AUTO"

	maxActorRunes              = 120
	maxERPLogUserCodeRunes     = 100
	maxERPLogComputerNameRunes = 255
	maxMainLogUserCodeRunes    = 35
	maxMainLogComputerNameRuns = 100
	// MaxDocumentCodeRunes is the width of ic_trans.cashier_code,
	// ic_trans.user_request and ap_ar_trans.creator_code.
	MaxDocumentCodeRunes = 25
)

// AllowedApps is the registry of source programs allowed to write into SML.
// The same list drives request validation and the SQL that recognises rows
// this API wrote. Names must stay upper-case ASCII letters: they are embedded
// verbatim in SQL literals and LIKE patterns.
var AllowedApps = []string{"NEXFLOW", "PAPERLESS", "KEPTOH", "ORDERONE"}

// ResolveApp picks the first non-empty value of sourceApp, userRequest and
// creatorCode (defaulting to NEXFLOW), upper-cases it, and checks it against
// AllowedApps. The legacy BILLFLOW resolves to NEXFLOW. Anything else (for
// example an SML user code such as "ADMIN") is rejected with "", false.
func ResolveApp(sourceApp, userRequest, creatorCode string) (string, bool) {
	candidate := System
	for _, value := range []string{sourceApp, userRequest, creatorCode} {
		if v := strings.TrimSpace(value); v != "" {
			candidate = v
			break
		}
	}
	candidate = strings.ToUpper(candidate)
	if candidate == LegacySystem {
		return System, true
	}
	if isAllowedApp(candidate) {
		return candidate, true
	}
	return "", false
}

// NormalizeApp resolves app for writing into a log, falling back to NEXFLOW
// for anything outside the allowlist so an unvalidated value is never written.
func NormalizeApp(app string) string {
	if resolved, ok := ResolveApp(app, "", ""); ok {
		return resolved
	}
	return System
}

// NormalizeSystemCode validates a creator_code / cashier_code / user_request
// sent by the client. Empty defaults to defaultApp; any AllowedApps value or
// the legacy BILLFLOW is accepted (upper-cased, BILLFLOW kept as sent for the
// document header). Any other value is rejected.
func NormalizeSystemCode(value, defaultApp string) (string, bool) {
	v := strings.ToUpper(strings.TrimSpace(value))
	if v == "" {
		return TruncateRunes(NormalizeApp(defaultApp), MaxDocumentCodeRunes), true
	}
	if v == LegacySystem || isAllowedApp(v) {
		return v, true
	}
	return v, false
}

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

// ERPLogUserCode is the erp_logs.user_code value: <APP>, <APP>:AUTO or
// <APP>:<email> (VARCHAR(100)).
func ERPLogUserCode(app, actorEmail string) string {
	return prefixedUserCode(app, actorEmail, maxERPLogUserCodeRunes)
}

// MainLogUserCode is the main-DB logs.user_code value (VARCHAR(35)).
func MainLogUserCode(app, actorEmail string) string {
	return prefixedUserCode(app, actorEmail, maxMainLogUserCodeRunes)
}

// MainLogComputerName is the main-DB logs.computer_name value (VARCHAR(100)):
// <APP>, <APP> (AUTO) or <APP> (<email>). It carries the full actor so it
// survives when logs.user_code is truncated.
func MainLogComputerName(app, actorEmail string) string {
	app = NormalizeApp(app)
	actor := SanitizeEmail(actorEmail)
	if actor == "" {
		return app
	}
	return TruncateRunes(app+" ("+actor+")", maxMainLogComputerNameRuns)
}

// ERPLogComputerName is the erp_logs.computer_name value (VARCHAR(255)).
func ERPLogComputerName(app string) string {
	return TruncateRunes(NormalizeApp(app), maxERPLogComputerNameRunes)
}

// MenuName is the erp_logs / logs menu_name for a write: "<APP> - <title>".
// An empty title stays empty (routes that intentionally carry no menu).
func MenuName(app, titleSuffix string) string {
	titleSuffix = strings.TrimSpace(titleSuffix)
	if titleSuffix == "" {
		return ""
	}
	return NormalizeApp(app) + " - " + titleSuffix
}

func prefixedUserCode(app, actorEmail string, limit int) string {
	app = NormalizeApp(app)
	actor := SanitizeEmail(actorEmail)
	if actor == "" {
		return TruncateRunes(app, limit)
	}
	return TruncateRunes(app+":"+actor, limit)
}

func isAllowedApp(v string) bool {
	for _, app := range AllowedApps {
		if v == app {
			return true
		}
	}
	return false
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

// SQL predicates recognising rows this API wrote, built once from
// AllowedApps + the legacy identity so validation and lookups never drift.
var (
	// OwnedUserCodeSQL matches user_code BILLFLOW, <APP> or <APP>:<actor>.
	OwnedUserCodeSQL = buildOwnedUserCodeSQL()
	// OwnedComputerNameSQL matches computer_name <APP>.
	OwnedComputerNameSQL = `COALESCE(computer_name,'') IN (` + quotedList(AllowedApps) + `)`
	// OwnedMenuPrefixSQL matches menu_name BillFlow%, Nexflow% or "<APP> - %".
	OwnedMenuPrefixSQL = buildOwnedMenuPrefixSQL()
	// OwnedLogRowSQL matches a row by its owned user_code or menu prefix.
	OwnedLogRowSQL = `(` + OwnedUserCodeSQL + ` OR ` + OwnedMenuPrefixSQL + `)`
)

func buildOwnedUserCodeSQL() string {
	parts := []string{`COALESCE(user_code,'') IN (` + quotedList(append([]string{LegacySystem}, AllowedApps...)) + `)`}
	for _, app := range AllowedApps {
		parts = append(parts, `COALESCE(user_code,'') LIKE '`+app+`:%'`)
	}
	return `(` + strings.Join(parts, ` OR `) + `)`
}

func buildOwnedMenuPrefixSQL() string {
	parts := []string{`COALESCE(menu_name,'') LIKE 'BillFlow%'`, `COALESCE(menu_name,'') LIKE 'Nexflow%'`}
	for _, app := range AllowedApps {
		parts = append(parts, `COALESCE(menu_name,'') LIKE '`+app+` - %'`)
	}
	return `(` + strings.Join(parts, ` OR `) + `)`
}

func quotedList(values []string) string {
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = `'` + v + `'`
	}
	return strings.Join(quoted, ",")
}
