package ledger

import (
	"cmp"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// utcTimelineKeySQL 对 UTC 文本生成可索引的排序键，原始 created_at 仍用于响应。
// 固定宽度到秒，再比较去除末尾零的小数；相同瞬间由唯一 id 决定顺序。
// 非零时区及未知格式沿用原文字串。年份仅在确认是四位数字后计算闰年。
// 同一表达式用于迁移 0025 的两个索引，查询计划回归负责校验两处一致性。
const utcTimelineKeySQL = `CASE WHEN length(created_at) >= 19
 AND substr(created_at,5,1)='-' AND substr(created_at,8,1)='-'
 AND substr(created_at,11,1) IN ('T',' ') AND substr(created_at,14,1)=':' AND substr(created_at,17,1)=':'
 AND ltrim(substr(created_at,1,4)||substr(created_at,6,2)||substr(created_at,9,2)||
           substr(created_at,12,2)||substr(created_at,15,2)||substr(created_at,18,2), '0123456789')=''
 AND substr(created_at,6,2) BETWEEN '01' AND '12' AND substr(created_at,9,2) BETWEEN '01' AND '31'
 AND substr(created_at,12,2)<='23' AND substr(created_at,15,2)<='59' AND substr(created_at,18,2)<='59'
 AND (substr(created_at,20) IN ('','Z','+00:00','-00:00') OR
      (substr(created_at,20,1) IN ('.',',') AND substr(created_at,21,1) BETWEEN '0' AND '9'
       AND ltrim(substr(created_at,21),'0123456789') IN ('','Z','+00:00','-00:00')))
 THEN CASE
      WHEN substr(created_at,6,2) IN ('04','06','09','11') AND substr(created_at,9,2)='31' THEN created_at
      WHEN substr(created_at,6,2)='02' AND (substr(created_at,9,2)>'29' OR
          (substr(created_at,9,2)='29' AND (CAST(substr(created_at,1,4) AS INTEGER)%4<>0 OR
              (substr(created_at,3,2)='00' AND CAST(substr(created_at,1,4) AS INTEGER)%400<>0)))) THEN created_at
      ELSE replace(substr(created_at,1,19),' ','T') ||
           rtrim(replace(replace(replace(replace(substr(created_at,20),'Z',''),'+00:00',''),'-00:00',''),',','.'),'.0') END
 ELSE created_at END`

// utcTimelineIsCanonicalSQL 判断 created_at 是否已属于可由 utcTimelineKeySQL 准确归一化的合法零偏移 UTC 文本。
// 凡含非零时区偏移（如 +08:00 / -08:00）、小写 z、平年 2 月 29 日、4 月 31 日或异常格式的行均返回假，
// 供上层自动切换精确 UTC 解析，既不破坏迁移 0025 索引命中，又保证跨时区与脏日期严格勾稽。
const utcTimelineIsCanonicalSQL = `(CASE WHEN length(created_at) >= 19
 AND substr(created_at,5,1)='-' AND substr(created_at,8,1)='-'
 AND substr(created_at,11,1) IN ('T',' ') AND substr(created_at,14,1)=':' AND substr(created_at,17,1)=':'
 AND ltrim(substr(created_at,1,4)||substr(created_at,6,2)||substr(created_at,9,2)||
           substr(created_at,12,2)||substr(created_at,15,2)||substr(created_at,18,2), '0123456789')=''
 AND substr(created_at,6,2) BETWEEN '01' AND '12' AND substr(created_at,9,2) BETWEEN '01' AND '31'
 AND substr(created_at,12,2)<='23' AND substr(created_at,15,2)<='59' AND substr(created_at,18,2)<='59'
 AND (substr(created_at,20) IN ('','Z','+00:00','-00:00') OR
      (substr(created_at,20,1) IN ('.',',') AND substr(created_at,21,1) BETWEEN '0' AND '9'
       AND ltrim(substr(created_at,21),'0123456789') IN ('','Z','+00:00','-00:00')))
 THEN NOT (substr(created_at,6,2) IN ('04','06','09','11') AND substr(created_at,9,2)='31')
 AND NOT (substr(created_at,6,2)='02' AND (substr(created_at,9,2)>'29' OR
     (substr(created_at,9,2)='29' AND (CAST(substr(created_at,1,4) AS INTEGER)%4<>0 OR
         (substr(created_at,3,2)='00' AND CAST(substr(created_at,1,4) AS INTEGER)%400<>0))))) ELSE FALSE END)`

const utcTimelineOrderSQL = "(" + utcTimelineKeySQL + ") DESC, id DESC"
const utcTimelineWindowSQL = "(" + utcTimelineKeySQL + ") >= ? AND (" + utcTimelineKeySQL + ") < ?"

// utcTimelineCanonicalFlagSQL 将标准 UTC 布尔判定显式映射为 1/0 确定性整数表达式，
// 与迁移 0044_s54_perf_indexes.sql 中的表达式索引定义逐字一致，同时兼容 SQLite 与 PostgreSQL。
const utcTimelineCanonicalFlagSQL = `CASE WHEN ` + utcTimelineIsCanonicalSQL + ` THEN 1 ELSE 0 END`

// utcTimelineIsNonCanonicalSQL 用于非规范时间前置探针与慢路径读取，命中 0/1 表达式索引消除干净库线性扫描。
const utcTimelineIsNonCanonicalSQL = `(` + utcTimelineCanonicalFlagSQL + `) = 0`

// PostgreSQL 的本地化排序可能把 A 排在 a 之后。分页截取前缀和 Go 堆归并都按字节比较。
func (s *Service) timelineOrderSQL() string {
	if s.store.Dialect == db.DialectPostgres {
		return "(" + utcTimelineKeySQL + `) COLLATE "C" DESC, id COLLATE "C" DESC`
	}
	return utcTimelineOrderSQL
}

// utcTimelineKeyForColumn 生成带表别名前缀（如 h.created_at）的统一 UTC 排序键表达式，避免关联子查询列歧义。
func utcTimelineKeyForColumn(col string) string {
	return strings.ReplaceAll(utcTimelineKeySQL, "created_at", col)
}

// formatUTCTimelineKey 将 UTC 时刻格式化为与 utcTimelineKeySQL 同构的无尾零归一化文本，用于精确边界比较。
func formatUTCTimelineKey(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.999999999")
}

// parseLedgerTimelineUTC 解析账本与审计时间戳原文并换算为标准 UTC 时刻：
// 完整兼容 RFC3339/RFC3339Nano（含非零时区偏移）、小写 z、空格分隔与逗号小数点；
// 对平年 2 月 29 日、4 月 31 日等非法日历日期严格返回 false。
func parseLedgerTimelineUTC(raw string) (time.Time, bool) {
	clean := strings.TrimSpace(raw)
	if len(clean) < 19 {
		return time.Time{}, false
	}
	norm := clean
	if norm[10] == ' ' || norm[10] == 't' {
		norm = norm[:10] + "T" + norm[11:]
	}
	if len(norm) > 19 && norm[19] == ',' {
		norm = norm[:19] + "." + norm[20:]
	}
	if idx := strings.IndexAny(norm[19:], "+-"); idx > 0 {
		sep := 19 + idx
		if strings.TrimSpace(norm[19:sep]) == "" || strings.HasSuffix(norm[:sep], " ") {
			norm = strings.TrimRight(norm[:sep], " ") + norm[sep:]
		}
	}
	if strings.HasSuffix(norm, "z") {
		norm = norm[:len(norm)-1] + "Z"
	}
	if strings.HasSuffix(norm, ".") {
		return time.Time{}, false
	}
	if t, err := time.Parse(time.RFC3339Nano, norm); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05.999999999-0700", norm); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05.999999999-07", norm); err == nil {
		return t.UTC(), true
	}
	if t, err := time.Parse("2006-01-02T15:04:05.999999999", norm); err == nil {
		return t.UTC(), true
	}
	return time.Time{}, false
}

// NormalizeLedgerTimestampUTC 将账本或审计记录中的合法历史 UTC/带偏移时间戳规范化为标准 RFC3339 UTC 字符串
// （整秒形如 2026-12-31T23:30:00Z，含小数秒自动去尾零形如 2026-12-31T23:30:00.123Z）。
// 对平年 2 月 29 日、4 月 31 日等非法日历日期严格返回 ("", false)，绝不静默滚动日期。
func NormalizeLedgerTimestampUTC(raw string) (string, bool) {
	t, ok := parseLedgerTimelineUTC(raw)
	if !ok {
		return "", false
	}
	return t.UTC().Format(time.RFC3339Nano), true
}

func timelineSortKey(raw string) string {
	if t, ok := parseLedgerTimelineUTC(raw); ok {
		// time.Time 只能表示纳秒。先换算 UTC 整秒，再接回原始小数，保持与 SQL 索引完全同序。
		clean := strings.TrimSpace(raw)
		if len(clean) > 29 && (clean[19] == '.' || clean[19] == ',') {
			end := 20
			for end < len(clean) && clean[end] >= '0' && clean[end] <= '9' {
				end++
			}
			if end > 29 {
				key := t.UTC().Format("2006-01-02T15:04:05")
				if digits := strings.TrimRight(clean[20:end], "0"); digits != "" {
					key += "." + digits
				}
				return key
			}
		}
		return formatUTCTimelineKey(t)
	}
	return raw
}

func inUTCTimelineWindow(raw string, startDay, endDay time.Time) (time.Time, bool) {
	t, ok := parseLedgerTimelineUTC(raw)
	if !ok {
		return time.Time{}, false
	}
	if t.Before(startDay) || !t.Before(endDay) {
		return time.Time{}, false
	}
	return t, true
}

func compareTimelineDesc(aTime, aID, bTime, bID string) int {
	if c := cmp.Compare(timelineSortKey(bTime), timelineSortKey(aTime)); c != 0 {
		return c
	}
	return cmp.Compare(bID, aID)
}
