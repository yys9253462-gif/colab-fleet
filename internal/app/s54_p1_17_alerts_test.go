package app

import (
	"encoding/json"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// TestS54P117RacerAlertKeepsRestartRecheckAndIsolatesWinnerMergeFailed 验证 P1-17：
// 1）重启补查发出的无账号 review_alert 绝不可被静默丢弃；
// 2）胜卡合并提交失败与复核后重试仍无法入池告警必须拥有独立去重键，不与普通账号提醒碰撞；
// 3）未知文案的无账号 review_alert 必须经内容摘要兜底去重放行，防文案漂移静默丢失。
func TestS54P117RacerAlertKeepsRestartRecheckAndIsolatesWinnerMergeFailed(t *testing.T) {
	marshal := func(ev racer.RacerLogEntry) []byte {
		raw, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}

	t.Run("重启补查无账号告警不得静默丢弃", func(t *testing.T) {
		raw := marshal(racer.RacerLogEntry{
			Type:    "review_alert",
			TaskID:  "task-restart-1",
			Message: "抢卡任务在胜卡入池后、补查其他创建请求前中断。重启后仍有 2 个账号的创建请求无法确认是否建出实例，可能仍在计费。请到 Colab 管理会话核对，或在显卡池扫描游离卡。",
		})
		job, ok := racerAlert(raw)
		if !ok {
			t.Fatal("重启补查发布的 review_alert 被 racerAlert 静默丢弃")
		}
		if job.event != AlertUnlocatedAssignment || job.dedupKey == "" {
			t.Fatalf("重启补查告警字段异常：%+v", job)
		}
	})

	t.Run("胜卡合并提交失败与复核无法入池告警不与普通账号提醒去重碰撞", func(t *testing.T) {
		normalJob, ok1 := racerAlert(marshal(racer.RacerLogEntry{
			Type:      "review_alert",
			TaskID:    "task-merge-1",
			AccountID: "acc-1",
			Message:   "账号「A1」存在待核对回执，已隔离等待复核。",
		}))
		mergeFailedJob, ok2 := racerAlert(marshal(racer.RacerLogEntry{
			Type:      "review_alert",
			TaskID:    "task-merge-1",
			AccountID: "acc-1",
			Message:   "胜卡已由显卡池纳管，但任务状态多次未能合并提交，请人工核对任务与显卡池。",
		}))
		retryPoolFailedJob, ok3 := racerAlert(marshal(racer.RacerLogEntry{
			Type:      "review_alert",
			TaskID:    "task-merge-1",
			AccountID: "acc-1",
			Message:   "已复核胜卡归属，重试仍无法入池，将双重核对退卡结果。",
		}))
		if !ok1 || !ok2 || !ok3 {
			t.Fatalf("三类告警均应放行：normal=%t mergeFailed=%t retryPoolFailed=%t", ok1, ok2, ok3)
		}
		if mergeFailedJob.dedupKey == normalJob.dedupKey {
			t.Fatalf("胜卡合并提交失败终态告警与普通账号提醒去重键碰撞：%s", mergeFailedJob.dedupKey)
		}
		if retryPoolFailedJob.dedupKey == normalJob.dedupKey {
			t.Fatalf("复核后仍无法入池告警与普通账号提醒去重键碰撞：%s", retryPoolFailedJob.dedupKey)
		}
	})

	t.Run("无账号未知文案review_alert走内容摘要兜底去重放行", func(t *testing.T) {
		jobA, okA := racerAlert(marshal(racer.RacerLogEntry{
			Type:    "review_alert",
			TaskID:  "task-drift-1",
			Message: "新增重启后残留未定位提示甲",
		}))
		jobB, okB := racerAlert(marshal(racer.RacerLogEntry{
			Type:    "review_alert",
			TaskID:  "task-drift-1",
			Message: "新增重启后残留未定位提示乙",
		}))
		if !okA || !okB {
			t.Fatalf("无账号非空文案 review_alert 不得静默丢弃：okA=%t okB=%t", okA, okB)
		}
		if jobA.dedupKey == "" || jobA.dedupKey == jobB.dedupKey {
			t.Fatalf("不同文案的兜底去重键必须非空且互异：keyA=%q keyB=%q", jobA.dedupKey, jobB.dedupKey)
		}
	})
}
