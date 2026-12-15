package racer

import (
	"slices"
	"strconv"
	"strings"
)

// 等待的动态退避秒数会变化，比较原因时去掉末尾倒计时，展示仍采用最新文案。
func waitReason(e RacerLogEntry) string {
	if e.Type == "round_waiting" && strings.HasSuffix(e.Message, " 秒后复查。") {
		i := strings.LastIndex(e.Message, "，")
		if i >= 0 {
			seconds := strings.TrimSuffix(e.Message[i+len("，"):], " 秒后复查。")
			if _, err := strconv.Atoi(seconds); err == nil {
				return e.Message[:i]
			}
		}
	}
	return e.Message
}

// 使用原始序号和时间标识同一条聚合记录，同时保留最新的 SSE 游标和状态顺序。
// 恢复、重新派发或账号解除隔离后再次进入等待时必须开启新的记录。
func (run *activeTaskLog) appendReadable(ev RacerLogEntry) RacerLogEntry {
	hadGap := len(run.entries) > 0 && run.entries[0].TruncatedBefore
	repeated := false
	if ev.Type == "round_waiting" || ev.Type == "account_isolated" {
		reason := waitReason(ev)
		for i := len(run.entries) - 1; i >= 0; i-- {
			old := run.entries[i]
			if old.EventSource != ev.EventSource || old.Type == "task_resumed" || old.Type == "task_suspended" {
				break
			}
			if ev.Type == "account_isolated" && old.Type == "account_resumed" && old.AccountID == ev.AccountID {
				break
			}
			if ev.Type == "round_waiting" && (old.Type == "probe" || old.Type == "winner_pending") {
				break
			}
			if old.Type != ev.Type || ev.AccountID != old.AccountID || ev.Region != old.Region {
				continue
			}
			if reason != waitReason(old) {
				continue
			}
			ev.FirstSeq = old.FirstSeq
			if ev.FirstSeq == 0 {
				ev.FirstSeq = old.Seq
			}
			ev.LastTimestamp, ev.Timestamp = ev.Timestamp, old.Timestamp
			ev.RepeatCount = max(1, old.RepeatCount) + 1
			run.entries = slices.Delete(run.entries, i, i+1)
			repeated = true
			break
		}
	}
	if !repeated {
		run.lastNewSeq = ev.Seq
	}
	run.entries = append(run.entries, ev)
	if len(run.entries) > MaxTaskLogEntries {
		keep := retainedLogIndices(run.entries, MaxTaskLogEntries)
		for i, ok := range keep {
			if !ok {
				run.entries = slices.Delete(run.entries, i, i+1)
				break
			}
		}
		hadGap = true
	}
	if hadGap {
		run.entries[0].TruncatedBefore = true
	}
	return ev
}

func criticalTaskLog(kind string) bool {
	switch kind {
	case "release_unconfirmed", "winner_pending", "task_started", "task_resumed", "review_alert", "racer_wait_alert", "account_isolated":
		return true
	}
	return false
}

// 聚合条目会移到尾部。应以首次出现的顺序保护每个账号的原始隔离原因。
func earlierIsolation(a, b RacerLogEntry) bool {
	if a.EventSource != b.EventSource {
		return a.Timestamp != "" && b.Timestamp != "" && a.Timestamp < b.Timestamp
	}
	seq := func(e RacerLogEntry) int64 {
		if e.FirstSeq != 0 {
			return e.FirstSeq
		}
		return e.Seq
	}
	return seq(a) < seq(b)
}

// 先保留最新状态，再分配计费告警、开始和恢复标记、各账号首次隔离及其最新状态的空间。
// 其余位置从尾部补足；同一事件重复上报不会独占所有保护名额。
func retainedLogIndices(logs []RacerLogEntry, limit int) []bool {
	keep := make([]bool, len(logs))
	pin := func(i int) {
		if limit > 0 && !keep[i] {
			keep[i] = true
			limit--
		}
	}
	pin(len(logs) - 1)
	latest := make(map[string]int)
	first := make(map[string]int)
	states := make(map[string]int)
	for i, ev := range logs {
		if ev.Type == "account_isolated" {
			if saved, ok := first[ev.AccountID]; !ok || earlierIsolation(ev, logs[saved]) {
				first[ev.AccountID] = i
			}
		}
		if ev.Type == "account_isolated" || ev.Type == "account_resumed" {
			states[ev.AccountID] = i
		} else if criticalTaskLog(ev.Type) {
			latest[ev.Type] = i
		}
	}
	for _, kind := range []string{"release_unconfirmed", "winner_pending", "task_started", "task_resumed", "review_alert", "racer_wait_alert"} {
		if i, ok := latest[kind]; ok {
			pin(i)
		}
	}
	for i, ev := range logs {
		if ev.Type == "account_isolated" && first[ev.AccountID] == i {
			pin(i)
		}
	}
	for i := len(logs) - 1; limit > 0 && i >= 0; i-- {
		if idx, ok := states[logs[i].AccountID]; ok && idx == i {
			pin(i)
		}
	}
	for i := len(logs) - 1; limit > 0 && i >= 0; i-- {
		pin(i)
	}
	return keep
}

func taskLogTail(logs []RacerLogEntry, limit int) []RacerLogEntry {
	if len(logs) <= limit {
		return logs
	}
	if limit <= 0 {
		return nil
	}
	result := make([]RacerLogEntry, 0, limit)
	for i, keep := range retainedLogIndices(logs, limit) {
		if keep {
			result = append(result, logs[i])
		}
	}
	result[0].TruncatedBefore = true
	return result
}
