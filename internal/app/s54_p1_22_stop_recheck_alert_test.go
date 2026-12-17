package app

import (
	"encoding/json"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// TestS54P122StopRecheckAlertHasIndependentDedupCategory 验证 P1-22：
// 任务停止自动核对失败后逐账号发出的 review_alert 必须拥有独立去重类别，
// 绝不可被同账号 3 分钟内的普通核对提醒吞没。
func TestS54P122StopRecheckAlertHasIndependentDedupCategory(t *testing.T) {
	marshal := func(ev racer.RacerLogEntry) []byte {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	normalJob, ok1 := racerAlert(marshal(racer.RacerLogEntry{
		Type:      "review_alert",
		TaskID:    "task-stop-1",
		AccountID: "acc-stop-1",
		Message:   "账号「A1」存在待核对回执，等待后台复核。",
	}))
	stopRecheckJob, ok2 := racerAlert(marshal(racer.RacerLogEntry{
		Type:      "review_alert",
		TaskID:    "task-stop-1",
		AccountID: "acc-stop-1",
		Message:   "账号「A1」停止任务后自动核对未能确认，云端可能仍存在计费实例。请到 Colab 管理会话核对，或在显卡池扫描游离卡。",
	}))
	otherAccountJob, ok3 := racerAlert(marshal(racer.RacerLogEntry{
		Type:      "review_alert",
		TaskID:    "task-stop-1",
		AccountID: "acc-stop-2",
		Message:   "账号「A2」停止任务后自动核对未能确认，云端可能仍存在计费实例。请到 Colab 管理会话核对，或在显卡池扫描游离卡。",
	}))

	if !ok1 || !ok2 || !ok3 {
		t.Fatalf("停机自动核对失败告警必须放行：ok1=%t ok2=%t ok3=%t", ok1, ok2, ok3)
	}
	if stopRecheckJob.dedupKey == normalJob.dedupKey {
		t.Fatalf("停机自动核对失败告警与普通账号提醒去重键碰撞，将被 3 分钟互斥吞没：%s", stopRecheckJob.dedupKey)
	}
	if stopRecheckJob.dedupKey == otherAccountJob.dedupKey {
		t.Fatalf("不同账号的停机自动核对失败告警不得共享同一去重键：%s", stopRecheckJob.dedupKey)
	}
}
