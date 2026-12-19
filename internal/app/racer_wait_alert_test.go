package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

func TestRaceWaitingAlertDedupAndReasons(t *testing.T) {
	get := func(task, account, why string) alertJob {
		t.Helper()
		raw, _ := json.Marshal(racer.RacerLogEntry{Type: "racer_wait_alert", TaskID: task, AccountID: account, Message: why})
		j, ok := racerAlert(raw)
		if !ok || j.event != "racer.waiting" || !strings.Contains(j.body, why) || j.dedupKey == "" || strings.Contains(j.title, "失败") {
			t.Fatalf("等待任务需进入重要告警，事件类型 %q", j.event)
		}
		return j
	}
	a := get("race1", "a", "第 3 轮，等待可用账号，30 秒后自动复查")
	b := get("race1", "a", "第 8 轮，等待可用账号，60 秒后自动复查")
	if a.dedupKey != b.dedupKey {
		t.Fatal("同任务、账号、原因的回放未去重")
	}
	for _, j := range []alertJob{get("race2", "a", "等待可用账号"), get("race1", "b", "等待可用账号"), get("race1", "a", "等待可用代理")} {
		if j.dedupKey == a.dedupKey {
			t.Fatal("不同任务、账号或原因不应互相吞掉告警")
		}
	}
	inv, invOK := poolAlert([]byte(`{"type":"unlocated_assignment","account_id":"a","message":"实例待核对"}`))
	job, ok := racerAlert([]byte(`{"type":"review_alert","task_id":"t","account_id":"a","message":"实例待核对"}`))
	jobDup, okDup := racerAlert([]byte(`{"type":"review_alert","task_id":"t","account_id":"a","message":"实例待核对"}`))
	if !invOK || !ok || !okDup || inv.event != AlertUnlocatedAssignment || job.event != AlertUnlocatedAssignment {
		t.Fatal("任务和自动对账应均进入未定位实例重要告警通道")
	}
	if job.dedupKey != jobDup.dedupKey || job.dedupKey == inv.dedupKey {
		t.Fatal("任务待核对告警应按任务维度独立去重避免跨任务/跨来源互吞，同任务重复事件保持折叠")
	}
	for _, event := range []string{"round_waiting", "account_isolated", "account_resumed", "probe"} {
		raw, _ := json.Marshal(racer.RacerLogEntry{Type: event, TaskID: "example", Message: "未达到提醒时间"})
		if _, ok := racerAlert(raw); ok {
			t.Fatalf("普通日志 %s 不能绕过告警限频", event)
		}
	}
}

func TestRaceWaitingTelegramDelivery(t *testing.T) {
	app := newTestApp(t, core.RoleAll, core.ModeSimulation)
	messages := make(chan string, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload struct {
			Text string `json:"text"`
		}
		if json.NewDecoder(r.Body).Decode(&payload) != nil {
			t.Error("无法解析告警正文")
		}
		select {
		case messages <- payload.Text:
		default:
			t.Error("告警重复投递")
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	app.Ledger.SetAllowPrivateWebhooksForTest(true)
	hooks := []ledger.WebhookItem{{ID: "wait-fixture", Name: "本地测试通道", Channel: "telegram", URL: server.URL, Enabled: true, Events: []string{"account.unlocated_assignment", "racer.waiting"}}}
	if _, err := app.Ledger.UpdateSettings(t.Context(), ledger.UpdateSettingsRequest{Webhooks: &hooks}, "test"); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	app.startAlertDispatcher(ctx)
	events := []racer.RacerLogEntry{
		{Type: "review_alert", TaskID: "task-A", AccountID: "acct", Message: "待核对，原申请暂未返回"},
		{Type: "racer_wait_alert", TaskID: "task-A", Message: "等待可用代理，稍后恢复"},
	}
	for _, ev := range events {
		for n := 1; n <= 2; n++ {
			ev.Seq = int64(n)
			raw, _ := json.Marshal(ev)
			if err := app.Bus.Publish(ctx, racer.TopicRacerEvents, raw); err != nil {
				t.Fatal(err)
			}
		}
	}
	seen := make(map[string]int)
	for i := 0; i < len(events); i++ {
		select {
		case got := <-messages:
			for _, ev := range events {
				if strings.Contains(got, ev.Message) && strings.Contains(got, ev.TaskID) {
					seen[ev.Type]++
				}
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("等待和核对告警未全部送达，本地只收到 %d 条", i)
		}
	}
	for _, ev := range events {
		if seen[ev.Type] != 1 {
			t.Errorf("%s 事件收到 %d 条", ev.Type, seen[ev.Type])
		}
	}
	select {
	case <-messages:
		t.Error("相同告警被重复投递")
	case <-time.After(150 * time.Millisecond):
	}
}
