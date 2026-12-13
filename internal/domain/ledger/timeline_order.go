package ledger

import (
	"strings"
	"time"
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

const utcTimelineOrderSQL = "(" + utcTimelineKeySQL + ") DESC, id DESC"
const utcTimelineWindowSQL = "(" + utcTimelineKeySQL + ") >= ? AND (" + utcTimelineKeySQL + ") < ?"

// utcTimelineKeyForColumn 生成带表别名前缀（如 h.created_at）的统一 UTC 排序键表达式，避免关联子查询列歧义。
func utcTimelineKeyForColumn(col string) string {
	return strings.ReplaceAll(utcTimelineKeySQL, "created_at", col)
}

// formatUTCTimelineKey 将 UTC 时刻格式化为与 utcTimelineKeySQL 同构的无尾零归一化文本，用于精确边界比较。
func formatUTCTimelineKey(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05.999999999")
}
