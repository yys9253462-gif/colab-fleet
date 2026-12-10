// 本文件验证第 7 轮网关流水模型模糊查询 SQL 通配符转义与配置/熔断集群回调防回环语义。
package gateway

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestListRequestsFilteredEscapesLikeWildcards(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_like.db"), "")
	if err != nil {
		t.Fatalf("初始化测试库失败: %v", err)
	}
	defer store.Close()

	svc := NewService(store, WithDefaultMode(core.ModeLive))
	samples := []string{
		"org/model_100%_exact",
		"org/model_alpha_v1",
		"org/modelXalphaXv1",
		`org/model\backslash`,
	}
	for _, m := range samples {
		svc.LogRequest(ctx, GatewayRequestLog{
			Protocol:        "openai-chat",
			Model:           m,
			RoutingStrategy: DefaultRoutingStrategy,
			StatusCode:      200,
			Mode:            string(core.ModeLive),
		})
	}

	// 1. 搜 100% 仅应命中字面量包含 "100%" 的 1 条，绝不可因 % 被当通配符误匹配其他模型。
	itemsPct, totalPct, err := svc.ListRequestsFiltered(ctx, GatewayRequestQuery{Model: "100%", Limit: 50})
	if err != nil || totalPct != 1 || len(itemsPct) != 1 || itemsPct[0].Model != "org/model_100%_exact" {
		t.Fatalf("百分号通配符未转义: total=%d items=%+v err=%v", totalPct, itemsPct, err)
	}

	// 2. 搜 _alpha_ 仅应命中字面量下划线，绝不可把 _ 当单字符通配符误匹配 modelXalphaXv1。
	itemsUnder, totalUnder, err := svc.ListRequestsFiltered(ctx, GatewayRequestQuery{Model: "_alpha_", Limit: 50})
	if err != nil || totalUnder != 1 || len(itemsUnder) != 1 || itemsUnder[0].Model != "org/model_alpha_v1" {
		t.Fatalf("下划线通配符未转义: total=%d items=%+v err=%v", totalUnder, itemsUnder, err)
	}

	// 3. 搜反斜杠字面量应精准命中。
	itemsSlash, totalSlash, err := svc.ListRequestsFiltered(ctx, GatewayRequestQuery{Model: `model\backslash`, Limit: 50})
	if err != nil || totalSlash != 1 || len(itemsSlash) != 1 || itemsSlash[0].Model != `org/model\backslash` {
		t.Fatalf("反斜杠字面量查询未命中: total=%d items=%+v err=%v", totalSlash, itemsSlash, err)
	}
}

func TestGatewayClusterBroadcastCallbacksAndLocalNoLoop(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "gw_cb.db"), "")
	if err != nil {
		t.Fatalf("初始化测试库失败: %v", err)
	}
	defer store.Close()

	svc := NewService(store, WithDefaultMode(core.ModeLive))
	cfgEvents := 0
	var resetTargets []string
	svc.SetOnConfigUpdated(func() { cfgEvents++ })
	svc.SetOnCircuitReset(func(nodeID string) { resetTargets = append(resetTargets, nodeID) })

	timeout := 120
	if _, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{TimeoutSeconds: &timeout}); err != nil {
		t.Fatalf("更新网关配置失败: %v", err)
	}
	if cfgEvents != 1 {
		t.Fatalf("UpdateConfig 后应触发 1 次配置更新广播回调，实际 %d", cfgEvents)
	}

	// 触发节点熔断后，ResetCircuitBreakers 必须回调广播；ResetCircuitBreakersLocal 仅本地清除绝不二次广播。
	for i := 0; i < 3; i++ {
		svc.RecordNodeFailure(ctx, "node-a", "connection refused")
		svc.RecordNodeFailure(ctx, "node-b", "connection refused")
	}
	cleared, _ := svc.ResetCircuitBreakers("node-a")
	if cleared != 1 || len(resetTargets) != 1 || resetTargets[0] != "node-a" {
		t.Fatalf("ResetCircuitBreakers 回调异常: cleared=%d targets=%v", cleared, resetTargets)
	}
	clearedLocal, rem := svc.ResetCircuitBreakersLocal("node-b")
	if clearedLocal != 1 || len(rem) != 0 || len(resetTargets) != 1 {
		t.Fatalf("ResetCircuitBreakersLocal 不得触发广播回调防回环: cleared=%d rem=%v targets=%v", clearedLocal, rem, resetTargets)
	}
}
