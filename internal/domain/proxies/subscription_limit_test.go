package proxies

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

const (
	firstLimitEntry = "http://first.example.invalid:8042#JP\n"
	lastLimitEntry  = "http://last.example.invalid:8042#US\n"
)

func limitSubscriptionText(count int) string {
	var body strings.Builder
	for i := range count {
		fmt.Fprintf(&body, "http://fixture.example.invalid:%d#JP\n", 10000+i)
	}
	return body.String()
}

func TestSubscriptionLimitRejectsPartialImport(t *testing.T) {
	env := newPhase2ProxyEnv(t)
	ctx := t.Context()
	create := func(count int) (*CreateSubscriptionResult, error) {
		return env.svc.CreateSubscription(ctx, CreateSubscriptionInput{RawContent: limitSubscriptionText(count), AutoTest: false}, "test")
	}
	if result, err := create(601); !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "600") || result != nil {
		t.Error("超出 600 个唯一节点的正文应明确拒绝导入")
	}
	overview, err := env.svc.Overview(ctx)
	if err != nil || overview.TotalNodes != 0 || overview.TotalSubscriptions != 0 {
		t.Fatal("超限导入留下了部分订阅或节点")
	}
	result, err := create(600)
	if err != nil || result.ImportedNodes != 600 || result.Subscription.NodeCount != 600 {
		t.Fatal("恰好 600 个唯一节点应完整导入")
	}
}

func TestSubscriptionLimitPreservesExistingNodes(t *testing.T) {
	for _, remote := range []bool{false, true} {
		t.Run(map[bool]string{false: "更新正文", true: "同步订阅"}[remote], func(t *testing.T) {
			ctx := t.Context()
			source := firstLimitEntry + lastLimitEntry
			input := CreateSubscriptionInput{Name: "合成订阅", RawContent: source, AutoTest: false}
			var upstream atomic.Value
			if remote {
				upstream.Store(source)
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					_, _ = io.WriteString(w, upstream.Load().(string))
				}))
				defer server.Close()
				input.URL, input.RawContent = server.URL, ""
			}
			env := newPhase2ProxyEnv(t, WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true}))
			res, err := env.svc.CreateSubscription(ctx, input, "test")
			if err != nil || res.ImportedNodes != 2 {
				t.Fatal("准备初始订阅失败")
			}
			id := res.Subscription.ID
			update := func(body string) (*SubscriptionOut, error) {
				if remote {
					upstream.Store(body)
					return env.svc.SyncSubscription(ctx, id, "test")
				}
				return env.svc.UpdateSubscriptionContent(ctx, id, body, "test")
			}
			if _, err := env.store.SQL.ExecContext(ctx, `UPDATE proxy_nodes SET enabled=0,last_test_ok=1,latency_ms=33,last_tested_at='2025-01-01T00:00:00Z' WHERE subscription_id=?`, id); err != nil {
				t.Fatal(err)
			}
			read := func() *OverviewOut {
				t.Helper()
				out, err := env.svc.Overview(ctx)
				if err != nil || len(out.Subscriptions) != 1 {
					t.Fatal("读取订阅失败")
				}
				return out
			}
			before := read()
			updated, err := update(limitSubscriptionText(601))
			if updated != nil || !errors.Is(err, ErrInvalidInput) || !strings.Contains(err.Error(), "600") {
				t.Error("超限不应返回同步成功或覆盖旧清单")
			}
			after := read()
			sub := after.Subscriptions[0]
			if !reflect.DeepEqual(before.Nodes, after.Nodes) || sub.NodeCount != 2 || sub.RegionCount != 2 || !reflect.DeepEqual(before.Subscriptions[0].LastSyncedAt, sub.LastSyncedAt) {
				t.Errorf("超限后旧节点或同步记录改变，剩余 %d 个节点", len(after.Nodes))
			}
			if remote && (sub.LastError == nil || !strings.Contains(*sub.LastError, "600")) {
				t.Error("远程同步失败后应在订阅卡显示上限")
			}
			updated, err = update(strings.Repeat(firstLimitEntry, 600) + lastLimitEntry)
			if err != nil || updated.NodeCount != 2 || updated.LastError != nil {
				t.Fatal("600 个重复项之后的唯一节点被遗漏，或恢复后仍显示错误")
			}
			restored := read()
			if len(restored.Nodes) != 2 {
				t.Fatalf("重试后应保留 2 个节点，实际 %d 个", len(restored.Nodes))
			}
			var changedID string
			for i, n := range restored.Nodes {
				if n.Name == "JP" {
					changedID = n.ID
				}
				if n.ID != before.Nodes[i].ID || n.Enabled || n.LastTestOK == nil || !*n.LastTestOK || n.LatencyMs == nil || *n.LatencyMs != 33 {
					t.Error("重试后节点编号、停用状态或历史延迟丢失")
				}
			}
			// 相同身份在下一份订阅中换了配置，仍沿用编号与停用状态，但不沿用旧测活结果。
			if _, err := update(strings.Replace(source, "#JP", "?sni=changed.example.invalid#JP", 1)); err != nil {
				t.Fatal("更新同名节点配置失败")
			}
			for _, n := range read().Nodes {
				if n.ID == changedID && n.Name == "JP" && !n.Enabled && n.LastTestOK == nil && n.LatencyMs == nil {
					return
				}
			}
			t.Error("同名节点更换配置后，节点编号、停用状态或健康标记不正确")
		})
	}
}
