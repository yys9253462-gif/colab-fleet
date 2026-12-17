package core

import (
	"strings"
	"time"
)

// AccountBalanceReportedSQL 判断账号是否具有已确认的计算单元余额。
const AccountBalanceReportedSQL = `NOT EXISTS (SELECT 1 FROM google_account_bindings gb WHERE gb.account_id=accounts.id AND gb.mode='live')
  AND NOT EXISTS (SELECT 1 FROM cli_account_environments e WHERE e.result_status='registered' AND e.id=accounts.cli_profile_dir AND e.account_id=accounts.id AND e.balance_synced=0)`

// ParseUTCTimestamp 兼容解析常见协调世界时时间戳格式。
func ParseUTCTimestamp(raw string) (time.Time, bool) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return time.Time{}, false
	}
	if len(clean) >= 19 && (clean[10] == ' ' || clean[10] == 't') {
		clean = clean[:10] + "T" + clean[11:]
	}
	if strings.HasSuffix(clean, "z") {
		clean = clean[:len(clean)-1] + "Z"
	}
	if strings.HasSuffix(clean, ".") {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		"2006-01-02T15:04:05.999999999-0700",
		"2006-01-02T15:04:05.999999999-07",
		"2006-01-02T15:04:05.999999999",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, clean); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}
