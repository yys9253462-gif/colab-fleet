package racer

import (
	"fmt"
	"testing"
)

// unresolvedForTest 镜像前端 web/src/features/racer/taskStatus.ts 中 unresolvedReleaseUnconfirmed 的判定口径。
func unresolvedForTest(logs []RacerLogEntry) []RacerLogEntry {
	type indexed struct {
		ev  RacerLogEntry
		idx int
	}
	var resumed []indexed
	for i, ev := range logs {
		if ev.Type == "account_resumed" && ev.AccountID != "" {
			resumed = append(resumed, indexed{ev: ev, idx: i})
		}
	}
	var out []RacerLogEntry
	for i, ev := range logs {
		if ev.Type != "release_unconfirmed" {
			continue
		}
		if ev.AccountID == "" {
			out = append(out, ev)
			continue
		}
		closed := false
		for _, r := range resumed {
			if r.ev.AccountID == ev.AccountID && logLaterForTest(r.ev, ev, r.idx, i) {
				closed = true
				break
			}
		}
		if !closed {
			out = append(out, ev)
		}
	}
	return out
}

func logLaterForTest(a, b RacerLogEntry, aIdx, bIdx int) bool {
	if a.EventSource != "" && b.EventSource != "" && a.EventSource == b.EventSource && a.Seq > 0 && b.Seq > 0 {
		return a.Seq > b.Seq
	}
	if a.EventSource == "" && b.EventSource == "" && a.Seq > 0 && b.Seq > 0 {
		return a.Seq > b.Seq
	}
	return aIdx > bIdx
}

// TestS54S53P203MultiAccountResolvedHistoryTailDoesNotResurrectBanner 验证 S53-P2-03：
// 多账号产生待核对告警并全部核清后，历史尾部（12 条）裁剪不得丢弃用于闭合 release_unconfirmed 的同账号 account_resumed。
func TestS54S53P203MultiAccountResolvedHistoryTailDoesNotResurrectBanner(t *testing.T) {
	var seq int64
	next := func(kind, acc, node, msg string) RacerLogEntry {
		seq++
		return RacerLogEntry{
			EventSource: "src-1",
			Seq:         seq,
			TaskID:      "t-1",
			Type:        kind,
			AccountID:   acc,
			NodeID:      node,
			Message:     msg,
		}
	}
	logs := []RacerLogEntry{next("task_started", "", "", "开始")}
	for _, acc := range []string{"acc-1", "acc-2", "acc-3"} {
		logs = append(logs,
			next("account_isolated", acc, "", acc+" 隔离"),
			next("release_unconfirmed", acc, "ep-"+acc, acc+" 待核对"),
			next("review_alert", acc, "", acc+" 提醒"),
		)
	}
	for _, acc := range []string{"acc-1", "acc-2", "acc-3"} {
		logs = append(logs, next("account_resumed", acc, "", acc+" 已核清恢复"))
	}
	for i := 0; i < 40; i++ {
		logs = append(logs, next("probe", "", "", fmt.Sprintf("后续探测-%d", i)))
	}
	logs = append(logs, next("task_cancelled", "", "", "已停止"))

	if u := unresolvedForTest(logs); len(u) != 0 {
		t.Fatalf("前提错误：原始全量日志应全部核清，实际剩余 %d", len(u))
	}
	for _, limit := range []int{listHistoryTaskMaxLogs, listRecentTaskMaxLogs, MaxTaskLogEntries} {
		trimmed := taskLogTail(logs, limit)
		if u := unresolvedForTest(trimmed); len(u) != 0 {
			t.Errorf("limit=%d 裁剪后已核清账号待核对横幅复活：%d 条未闭合 %+v", limit, len(u), u)
		}
	}
}

// TestS54S53P203ReIsolatedAccountRollingDoesNotDropClosingResumed 验证 S53-P2-03：
// 账号核清闭合 release_unconfirmed 后再次进入 account_isolated 并继续滚动超过 500 条时，
// 闭合用的 account_resumed 不得因 states[acc] 被后续隔离覆盖而被淘汰。
func TestS54S53P203ReIsolatedAccountRollingDoesNotDropClosingResumed(t *testing.T) {
	run := &activeTaskLog{mode: "live"}
	var seq int64
	appendEv := func(kind, acc, msg string) {
		seq++
		run.appendReadable(RacerLogEntry{
			EventSource: "src-1",
			Seq:         seq,
			TaskID:      "t-roll",
			Type:        kind,
			AccountID:   acc,
			Message:     msg,
		})
	}

	appendEv("task_started", "", "开始")
	appendEv("account_isolated", "acc-1", "第 1 次隔离")
	appendEv("release_unconfirmed", "acc-1", "第 1 次待核对")
	appendEv("account_resumed", "acc-1", "三次核清恢复")
	// 后续再次隔离（未产生新 release_unconfirmed），覆盖 states["acc-1"]。
	appendEv("account_isolated", "acc-1", "后续换绑隔离")
	for i := 0; i < MaxTaskLogEntries+30; i++ {
		appendEv("probe", "", fmt.Sprintf("滚动探测-%d", i))
	}

	if u := unresolvedForTest(run.entries); len(u) != 0 {
		t.Fatalf("运行期滚动超过 500 条后，已闭合的 release_unconfirmed 因丢失 account_resumed 而复活：%+v", u)
	}
	if u := unresolvedForTest(taskLogTail(run.entries, listHistoryTaskMaxLogs)); len(u) != 0 {
		t.Fatalf("历史 12 条尾部裁剪后已闭合的 release_unconfirmed 复活：%+v", u)
	}
}

// TestS54S53P203MixedUnresolvedAndManyClosedAccountsAtomicPairing 验证 S53-P2-03：
// 1. 窄尾部中同时存在未核清与已核清账号时，未核清账号优先保留且已核清账号不拆对；
// 2. 超过 12 条容量的多账号已核清场景严禁拆散任何一对导致假告警复活。
func TestS54S53P203MixedUnresolvedAndManyClosedAccountsAtomicPairing(t *testing.T) {
	var seq int64
	next := func(kind, acc, msg string) RacerLogEntry {
		seq++
		return RacerLogEntry{EventSource: "src-1", Seq: seq, TaskID: "t-mix", Type: kind, AccountID: acc, Message: msg}
	}

	t.Run("未核清账号优先且已核清不复活", func(t *testing.T) {
		logs := []RacerLogEntry{
			next("task_started", "", "开始"),
			next("release_unconfirmed", "acc-open", "未核清账号"),
			next("release_unconfirmed", "acc-closed-1", "已核清1"),
			next("account_resumed", "acc-closed-1", "恢复1"),
			next("release_unconfirmed", "acc-closed-2", "已核清2"),
			next("account_resumed", "acc-closed-2", "恢复2"),
		}
		for i := 0; i < 30; i++ {
			logs = append(logs, next("probe", "", fmt.Sprintf("探测-%d", i)))
		}
		logs = append(logs, next("task_cancelled", "", "已停止"))

		trimmed := taskLogTail(logs, listHistoryTaskMaxLogs)
		u := unresolvedForTest(trimmed)
		if len(u) != 1 || u[0].AccountID != "acc-open" {
			t.Fatalf("期望仅保留真正未核清的 acc-open，实际未闭合列表：%+v", u)
		}
	})

	t.Run("6个已核清账号在12条尾部下原子成对绝不拆散", func(t *testing.T) {
		logs := []RacerLogEntry{next("task_started", "", "开始")}
		for i := 1; i <= 6; i++ {
			acc := fmt.Sprintf("acc-%d", i)
			logs = append(logs,
				next("release_unconfirmed", acc, acc+" 待核对"),
				next("account_resumed", acc, acc+" 核清"),
			)
		}
		for i := 0; i < 20; i++ {
			logs = append(logs, next("probe", "", fmt.Sprintf("探测-%d", i)))
		}
		logs = append(logs, next("task_cancelled", "", "已停止"))

		trimmed := taskLogTail(logs, listHistoryTaskMaxLogs)
		if len(trimmed) != listHistoryTaskMaxLogs {
			t.Fatalf("裁剪长度应为 %d，实际 %d", listHistoryTaskMaxLogs, len(trimmed))
		}
		if u := unresolvedForTest(trimmed); len(u) != 0 {
			t.Fatalf("超容量已核清场景发生半截拆对导致假未核清复活：%+v", u)
		}
	})
}
