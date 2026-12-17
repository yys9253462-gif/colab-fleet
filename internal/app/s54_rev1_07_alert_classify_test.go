package app

import (
	"encoding/json"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// TestS54REV107AlertClassifyCoversStopRestartAndRecoveredWinner 验证 REV1-07：
// 1. 停止后重启补查单账号告警（「停止后核对未闭合创建请求时」）必须进入独立去重类别，不被普通账号级 3 分钟过程提醒吞没；
// 2. 无名官方命令行胜卡恢复释放文案（「恢复胜卡端点 ...」）必须进入 winner_terminal 并按端点独立去重，既不被普通提醒吞没，不同端点间也不互相碰撞。
func TestS54REV107AlertClassifyCoversStopRestartAndRecoveredWinner(t *testing.T) {
	marshal := func(ev racer.RacerLogEntry) []byte {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	normalJob, ok := racerAlert(marshal(racer.RacerLogEntry{
		Type:      "review_alert",
		TaskID:    "task-rev107-1",
		AccountID: "acc-rev107-1",
		Message:   "账号「A1」存在待核对回执，等待后台复核。",
	}))
	if !ok {
		t.Fatal("前置失败：普通账号级过程提醒应能构造告警任务")
	}

	t.Run("停止后重启补查单账号带AccountID告警独立去重", func(t *testing.T) {
		msg := "抢卡任务停止后核对未闭合创建请求时，仍有 1 个账号无法确认是否已停止计费，云端可能仍有计费实例。请到 Colab 管理会话核对，或在显卡池扫描游离卡。"
		kind, _ := classifyReviewAlert(msg)
		if kind == "" {
			t.Fatalf("停止后重启补查文案未被 classifyReviewAlert 识别，将跌落普通账号级去重桶")
		}
		stopJob, ok1 := racerAlert(marshal(racer.RacerLogEntry{
			Type:      "review_alert",
			TaskID:    "task-rev107-1",
			AccountID: "acc-rev107-1",
			Message:   msg,
		}))
		otherAccJob, ok2 := racerAlert(marshal(racer.RacerLogEntry{
			Type:      "review_alert",
			TaskID:    "task-rev107-1",
			AccountID: "acc-rev107-2",
			Message:   msg,
		}))
		if !ok1 || !ok2 {
			t.Fatalf("停止后重启补查告警构造失败：ok1=%t ok2=%t", ok1, ok2)
		}
		if stopJob.dedupKey == normalJob.dedupKey {
			t.Fatalf("停止后重启补查单账号告警与普通过程提醒去重键碰撞，将被 3 分钟互斥吞没：%s", stopJob.dedupKey)
		}
		if stopJob.dedupKey == otherAccJob.dedupKey {
			t.Fatalf("不同账号的停止后重启补查告警不应碰撞：%s", stopJob.dedupKey)
		}
	})

	t.Run("无名官方命令行胜卡恢复释放文案进入终态并按端点独立去重", func(t *testing.T) {
		msg1 := "恢复胜卡端点 m-s-anon-1 时发现官方 CLI 本地会话名已丢失，未能确认已释放，请前往 Colab 核查。"
		msg2 := "恢复胜卡端点 m-s-anon-2 时发现官方 CLI 本地会话名已丢失，未能确认已释放，请前往 Colab 核查。"
		kind1, scope1 := classifyReviewAlert(msg1)
		if kind1 != "winner_terminal" || scope1 != "m-s-anon-1" {
			t.Fatalf("恢复胜卡端点分类或端点提取异常：kind=%q scope=%q", kind1, scope1)
		}
		job1, ok1 := racerAlert(marshal(racer.RacerLogEntry{
			Type:      "review_alert",
			TaskID:    "task-rev107-1",
			AccountID: "acc-rev107-1",
			Message:   msg1,
		}))
		job2, ok2 := racerAlert(marshal(racer.RacerLogEntry{
			Type:      "review_alert",
			TaskID:    "task-rev107-1",
			AccountID: "acc-rev107-1",
			Message:   msg2,
		}))
		if !ok1 || !ok2 {
			t.Fatalf("恢复胜卡端点告警构造失败：ok1=%t ok2=%t", ok1, ok2)
		}
		if job1.dedupKey == normalJob.dedupKey {
			t.Fatalf("恢复胜卡端点告警与普通过程提醒去重键碰撞：%s", job1.dedupKey)
		}
		if job1.dedupKey == job2.dedupKey {
			t.Fatalf("不同恢复胜卡端点的去重键不应碰撞：%s", job1.dedupKey)
		}
	})
}
