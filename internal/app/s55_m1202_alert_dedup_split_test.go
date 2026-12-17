package app

import (
	"encoding/json"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// TestS55M1202WinnerRecoveryAlertStagesDoNotSwallowTerminal 验证 S55-P1-15（M12-02）：
// 1）同端点无名官方命令行胜卡恢复过程重试提醒、终态释放完成闭环告警、终态未确认人工核对计费告警
//
//	必须拆分为独立 kind 并保留端点 scope，3 分钟去重窗内绝不互相吞没；
//
// 2）复核后重试仍无法入池（winner_pool_retry_failed）与任务状态多次未能合并提交（winner_merge_failed）
//
//	必须拥有独立去重键，避免 3 分钟内互吞。
func TestS55M1202WinnerRecoveryAlertStagesDoNotSwallowTerminal(t *testing.T) {
	marshal := func(ev racer.RacerLogEntry) []byte {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("同端点恢复重试告警不得在3分钟去重窗内吞没释放完成或终态人工核对告警", func(t *testing.T) {
		const ep = "m-s-anon-stage-1"
		retryMsg := "恢复胜卡端点 " + ep + " 时官方 CLI 本地会话名已丢失，双查释放尚未确认，将继续重试核对。"
		releasedMsg := "恢复胜卡端点 " + ep + " 时官方 CLI 本地会话名已丢失，已拒绝入池并完成双重核对释放。"
		terminalMsg := "胜卡端点 " + ep + "，补登记已达 30 分钟上限。未确认云端已停止，请到 Colab 管理会话人工核对计费。"

		kRetry, sRetry := classifyReviewAlert(retryMsg)
		kReleased, sReleased := classifyReviewAlert(releasedMsg)
		kTerminal, sTerminal := classifyReviewAlert(terminalMsg)

		if kRetry != "winner_recover_release_retry" || sRetry != ep {
			t.Fatalf("过程重试告警分类或端点异常：kind=%q scope=%q", kRetry, sRetry)
		}
		if kReleased != "winner_recover_released" || sReleased != ep {
			t.Fatalf("释放完成告警分类或端点异常：kind=%q scope=%q", kReleased, sReleased)
		}
		if kTerminal != "winner_terminal" || sTerminal != ep {
			t.Fatalf("终态人工核对告警分类或端点异常：kind=%q scope=%q", kTerminal, sTerminal)
		}

		retryJob, ok1 := racerAlert(marshal(racer.RacerLogEntry{
			Type: "review_alert", TaskID: "task-m1202", AccountID: "acc-m1202", Message: retryMsg,
		}))
		releasedJob, ok2 := racerAlert(marshal(racer.RacerLogEntry{
			Type: "review_alert", TaskID: "task-m1202", AccountID: "acc-m1202", Message: releasedMsg,
		}))
		terminalJob, ok3 := racerAlert(marshal(racer.RacerLogEntry{
			Type: "review_alert", TaskID: "task-m1202", AccountID: "acc-m1202", Message: terminalMsg,
		}))
		if !ok1 || !ok2 || !ok3 {
			t.Fatalf("三类阶段告警必须全部放行：ok1=%v ok2=%v ok3=%v", ok1, ok2, ok3)
		}
		if retryJob.dedupKey == terminalJob.dedupKey {
			t.Fatalf("过程重试告警与终态人工核对计费告警去重键碰撞，将被 3 分钟去重窗静默吞没：%s", retryJob.dedupKey)
		}
		if retryJob.dedupKey == releasedJob.dedupKey || releasedJob.dedupKey == terminalJob.dedupKey {
			t.Fatalf("同端点三阶段告警去重键必须两两互异：retry=%s released=%s terminal=%s", retryJob.dedupKey, releasedJob.dedupKey, terminalJob.dedupKey)
		}

		// 经真实 claimAlertDedup（MemoryBus + SQLite 持久化去重）验证 3 分钟内三阶段均可放行，而重复重试仍被折叠。
		a := newTestApp(t, core.RoleAll, core.ModeLive)
		ctx := t.Context()
		if !a.claimAlertDedup(ctx, retryJob) {
			t.Fatal("首次过程重试告警应获准投递")
		}
		if a.claimAlertDedup(ctx, retryJob) {
			t.Fatal("3 分钟内重复的过程重试告警应被折叠去重")
		}
		if !a.claimAlertDedup(ctx, releasedJob) {
			t.Fatal("同端点过程重试占锁后，终态释放完成告警绝不可被吞没")
		}
		if !a.claimAlertDedup(ctx, terminalJob) {
			t.Fatal("同端点过程重试占锁后，一次性终态人工核对计费告警绝不可被吞没")
		}

		// 不同端点的过程重试告警也必须互不碰撞。
		otherRetryJob, okOther := racerAlert(marshal(racer.RacerLogEntry{
			Type: "review_alert", TaskID: "task-m1202", AccountID: "acc-m1202",
			Message: "恢复胜卡端点 m-s-anon-stage-2 时官方 CLI 本地会话名已丢失，双查释放尚未确认，将继续重试核对。",
		}))
		if !okOther || otherRetryJob.dedupKey == retryJob.dedupKey {
			t.Fatalf("不同端点的过程重试告警去重键不应碰撞：other=%s retry=%s", otherRetryJob.dedupKey, retryJob.dedupKey)
		}
	})

	t.Run("复核无法入池告警与任务状态合并提交失败告警拆键防互吞", func(t *testing.T) {
		retryPoolMsg := "已复核胜卡归属，重试仍无法入池，将双重核对退卡结果。"
		mergeFailedMsg := "胜卡已由显卡池纳管，但任务状态多次未能合并提交，请人工核对任务与显卡池。"

		kPool, _ := classifyReviewAlert(retryPoolMsg)
		kMerge, _ := classifyReviewAlert(mergeFailedMsg)
		if kPool != "winner_pool_retry_failed" || kMerge != "winner_merge_failed" {
			t.Fatalf("两类入池/合并失败告警分类异常：kPool=%q kMerge=%q", kPool, kMerge)
		}

		jobPool, ok1 := racerAlert(marshal(racer.RacerLogEntry{
			Type: "review_alert", TaskID: "task-m1202-2", AccountID: "acc-m1202", Message: retryPoolMsg,
		}))
		jobMerge, ok2 := racerAlert(marshal(racer.RacerLogEntry{
			Type: "review_alert", TaskID: "task-m1202-2", AccountID: "acc-m1202", Message: mergeFailedMsg,
		}))
		if !ok1 || !ok2 || jobPool.dedupKey == jobMerge.dedupKey {
			t.Fatalf("两类告警必须独立去重防 3 分钟内互吞：pool=%s merge=%s", jobPool.dedupKey, jobMerge.dedupKey)
		}
	})
}
