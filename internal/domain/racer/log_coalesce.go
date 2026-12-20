package racer

import (
	"slices"
	"strconv"
	"strings"
	"time"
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
			if ev.Type == "round_waiting" {
				// 仅在真正进入新一轮动作、胜出、终态、账号恢复或出现新的未确认/限流/探测报错时截断合并，
				// 保留长时间等待期与重复 account_isolated / 周期 review_alert / racer_wait_alert 共存时的合并降噪能力。
				switch old.Type {
				case "probe", "winner_pending", "account_resumed",
					"release_unconfirmed", "rate_limited", "probe_error",
					"winner_locked", "task_failed", "task_cancelled":
					break
				default:
					goto checkMatch
				}
				break
			}
		checkMatch:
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
		filtered := make([]RacerLogEntry, 0, MaxTaskLogEntries)
		for i, ok := range keep {
			if ok {
				filtered = append(filtered, run.entries[i])
			}
		}
		run.entries = filtered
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

func perAccountAlertLog(kind string) bool {
	switch kind {
	case "release_unconfirmed", "review_alert", "racer_wait_alert":
		return true
	}
	return false
}

// logEntryLater 按与前端 unresolvedReleaseUnconfirmed 一致的事件顺序口径，判断 candidate 是否晚于 target。
func logEntryLater(candidate, target RacerLogEntry, candidateIdx, targetIdx int) bool {
	if candidate.EventSource != "" && target.EventSource != "" &&
		candidate.EventSource == target.EventSource && candidate.Seq > 0 && target.Seq > 0 {
		return candidate.Seq > target.Seq
	}
	if candidate.EventSource == "" && target.EventSource == "" && candidate.Seq > 0 && target.Seq > 0 {
		return candidate.Seq > target.Seq
	}
	candTS := candidate.LastTimestamp
	if candTS == "" {
		candTS = candidate.Timestamp
	}
	targetTS := target.LastTimestamp
	if targetTS == "" {
		targetTS = target.Timestamp
	}
	if candTS != "" && targetTS != "" && candTS != targetTS {
		if ct, cerr := time.Parse(time.RFC3339Nano, candTS); cerr == nil {
			if tt, terr := time.Parse(time.RFC3339Nano, targetTS); terr == nil {
				if !ct.Equal(tt) {
					return ct.After(tt)
				}
			}
		}
	}
	return candidateIdx > targetIdx
}

// 先保留最新状态，再分配各账号维度计费/等待告警、任务开始与恢复标记、各账号首次隔离及其最新状态的空间。
// 已由同账号更晚 account_resumed 闭合的 release_unconfirmed 必须与该恢复事件原子成对保护，
// 避免历史尾部裁剪或后续再次隔离滚动丢弃恢复记录，导致前端待核对横幅复活。
// 其余位置从尾部补足；同一事件重复上报或单类多账号告警不会独占所有保护名额。
func retainedLogIndices(logs []RacerLogEntry, limit int) []bool {
	keep := make([]bool, len(logs))
	origLimit := limit
	pin := func(i int) {
		if limit > 0 && !keep[i] {
			keep[i] = true
			limit--
		}
	}
	latestGlobal := make(map[string]int)
	type alertDimKey struct {
		kind, accountID, nodeID string
	}
	latestAlerts := make(map[alertDimKey]int)
	latestResumed := make(map[string]int)
	first := make(map[string]int)
	states := make(map[string]int)
	for i, ev := range logs {
		if ev.Type == "account_isolated" {
			if saved, ok := first[ev.AccountID]; !ok || earlierIsolation(ev, logs[saved]) {
				first[ev.AccountID] = i
			}
		}
		if ev.Type == "account_resumed" && ev.AccountID != "" {
			if saved, ok := latestResumed[ev.AccountID]; !ok || logEntryLater(ev, logs[saved], i, saved) {
				latestResumed[ev.AccountID] = i
			}
		}
		if ev.Type == "account_isolated" || ev.Type == "account_resumed" {
			states[ev.AccountID] = i
		} else if perAccountAlertLog(ev.Type) {
			latestGlobal[ev.Type] = i
			latestAlerts[alertDimKey{kind: ev.Type, accountID: ev.AccountID, nodeID: ev.NodeID}] = i
		} else if criticalTaskLog(ev.Type) {
			latestGlobal[ev.Type] = i
		}
	}
	closingResumedIndex := func(uIdx int) int {
		ev := logs[uIdx]
		if ev.Type != "release_unconfirmed" || ev.AccountID == "" {
			return -1
		}
		if rIdx, ok := latestResumed[ev.AccountID]; ok && logEntryLater(logs[rIdx], ev, rIdx, uIdx) {
			return rIdx
		}
		return -1
	}
	pinReleaseOrPair := func(uIdx int) (int, bool) {
		rIdx := closingResumedIndex(uIdx)
		if rIdx < 0 {
			if keep[uIdx] {
				return 0, true
			}
			if limit < 1 {
				return 0, false
			}
			pin(uIdx)
			return 1, true
		}
		need := 0
		if !keep[uIdx] {
			need++
		}
		if !keep[rIdx] {
			need++
		}
		if limit < need {
			return 0, false
		}
		pin(uIdx)
		pin(rIdx)
		return need, true
	}

	if _, ok := pinReleaseOrPair(len(logs) - 1); !ok {
		pin(len(logs) - 1)
	}

	// 全局最新未闭合 release_unconfirmed 优先于已闭合记录，确保窄尾部优先保住真正待核对项。
	latestUnresolvedRelease := -1
	for i := len(logs) - 1; i >= 0; i-- {
		if logs[i].Type == "release_unconfirmed" && closingResumedIndex(i) < 0 {
			latestUnresolvedRelease = i
			break
		}
	}
	// 先保障每类关键里程碑与告警至少保留全局最新 1 条，避免单类多账号告警在窄尾部中挤掉其他关键类型。
	for _, kind := range []string{"release_unconfirmed", "winner_pending", "task_started", "task_resumed", "review_alert", "racer_wait_alert"} {
		if kind == "release_unconfirmed" {
			if latestUnresolvedRelease >= 0 {
				pin(latestUnresolvedRelease)
			} else if i, ok := latestGlobal[kind]; ok {
				_, _ = pinReleaseOrPair(i)
			}
			continue
		}
		if i, ok := latestGlobal[kind]; ok {
			pin(i)
		}
	}
	// 再按 (Type, AccountID, NodeID) 维度倒序补齐多账号各自的最新关键告警，并限制单类与总告警占额上限以防挤占最新进度。
	perKindCap := max(2, origLimit/4)
	totalAlertCap := max(3, origLimit/2)
	kindPinned := make(map[string]int)
	totalPinned := 0
	for i := range logs {
		if keep[i] && perAccountAlertLog(logs[i].Type) {
			kindPinned[logs[i].Type]++
			totalPinned++
		}
	}
	for _, kind := range []string{"release_unconfirmed", "review_alert", "racer_wait_alert"} {
		if kind == "release_unconfirmed" {
			// 先保留所有未闭合的 release_unconfirmed，再原子成对保留已闭合记录。
			for _, wantClosed := range []bool{false, true} {
				for i := len(logs) - 1; i >= 0 && limit > 0 && kindPinned[kind] < perKindCap && totalPinned < totalAlertCap; i-- {
					ev := logs[i]
					if ev.Type != kind || keep[i] {
						continue
					}
					key := alertDimKey{kind: ev.Type, accountID: ev.AccountID, nodeID: ev.NodeID}
					if latestAlerts[key] != i {
						continue
					}
					isClosed := closingResumedIndex(i) >= 0
					if isClosed != wantClosed {
						continue
					}
					if added, ok := pinReleaseOrPair(i); ok && added > 0 {
						kindPinned[kind] += added
						totalPinned += added
					}
				}
			}
			continue
		}
		for i := len(logs) - 1; i >= 0 && limit > 0 && kindPinned[kind] < perKindCap && totalPinned < totalAlertCap; i-- {
			ev := logs[i]
			if ev.Type != kind || keep[i] {
				continue
			}
			key := alertDimKey{kind: ev.Type, accountID: ev.AccountID, nodeID: ev.NodeID}
			if latestAlerts[key] == i {
				pin(i)
				kindPinned[kind]++
				totalPinned++
			}
		}
	}
	// 优先保留各账号最新状态（如 account_resumed / 最新隔离态），再用剩余名额保留各账号首次隔离原因与普通尾部日志，
	// 防止账号数接近 limit 时旧的首次隔离把最新已恢复状态裁掉导致前端永久错显「已隔离」。
	for i := len(logs) - 1; limit > 0 && i >= 0; i-- {
		if idx, ok := states[logs[i].AccountID]; ok && idx == i {
			pin(i)
		}
	}
	for i, ev := range logs {
		if limit <= 0 {
			break
		}
		if ev.Type == "account_isolated" && first[ev.AccountID] == i {
			pin(i)
		}
	}
	for i := len(logs) - 1; limit > 0 && i >= 0; i-- {
		if keep[i] {
			continue
		}
		if logs[i].Type == "release_unconfirmed" {
			_, _ = pinReleaseOrPair(i)
			continue
		}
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
