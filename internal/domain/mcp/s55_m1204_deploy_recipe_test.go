// 本文件为 S55-P2-31（M12-04/M25-01）智能体协议 deploy_recipe 独占锁覆盖冲突拦截与上下文残留清理回归测试。
package mcp

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestS55M1204DeployRecipeConfirmLockedNodeConflictAndContextReset(t *testing.T) {
	var (
		calls         int
		seenConfirm   bool
		seenForce     bool
		seenRecipeID  string
		seenNodeIDPtr *string
	)
	resetSpy := func() {
		calls = 0
		seenConfirm = false
		seenForce = false
		seenRecipeID = ""
		seenNodeIDPtr = nil
	}
	svc := NewService(nil, WithRecipeDeployer(func(dCtx context.Context, recipeID string, nodeID *string, _ map[string]any, forceOverride bool) (map[string]any, error) {
		calls++
		seenConfirm = ConfirmLockedNode(dCtx)
		seenForce = forceOverride
		seenRecipeID = recipeID
		seenNodeIDPtr = nodeID
		return map[string]any{"ok": true}, nil
	}))

	// 1. 显式传入 force_override=true 与 confirm_locked_node=false 必须参数冲突拦截，绝不能放行调用回调。
	resetSpy()
	rawResp := svc.handleToolCall(t.Context(), 1, []byte(`{"name":"deploy_recipe","arguments":{"recipe_id":"r-conflict","node_id":"node-locked-1","force_override":true,"confirm_locked_node":false}}`))
	var rpc struct {
		Result struct {
			IsError bool `json:"isError"`
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rawResp, &rpc); err != nil {
		t.Fatalf("解析工具响应 JSON 失败：%v（原始响应=%s）", err, string(rawResp))
	}
	if !rpc.Result.IsError || calls != 0 {
		t.Fatalf("force_override=true 与 confirm_locked_node=false 冲突时必须拦截且禁止调用部署回调，实际 isError=%v calls=%d 响应=%s",
			rpc.Result.IsError, calls, string(rawResp))
	}
	if len(rpc.Result.Content) == 0 || !strings.Contains(rpc.Result.Content[0].Text, "参数冲突") {
		t.Fatalf("参数冲突报错文案应明确提示冲突原因，实际=%+v", rpc.Result.Content)
	}

	// 2. 外层上下文预置 ConfirmLockedNode=true 时，本次省略 confirm_locked_node 必须显式清零，避免上下文污染泄露。
	resetSpy()
	pollutedCtx := WithConfirmLockedNode(t.Context(), true)
	if _, err := svc.toolDeployRecipe(pollutedCtx, map[string]any{
		"recipe_id": "r-clean-omit",
		"node_id":   "node-locked-2",
	}); err != nil {
		t.Fatalf("省略 confirm_locked_node 的普通部署不应报错：%v", err)
	}
	if calls != 1 || seenConfirm || seenForce {
		t.Fatalf("外层 ConfirmLockedNode=true 污染必须被清零：calls=%d seenConfirm=%v seenForce=%v", calls, seenConfirm, seenForce)
	}

	// 3. 外层上下文预置 ConfirmLockedNode=true 时，显式 confirm_locked_node=false 且 force_override=false 也必须清零。
	resetSpy()
	if _, err := svc.toolDeployRecipe(pollutedCtx, map[string]any{
		"recipe_id":           "r-clean-false",
		"confirm_locked_node": false,
		"force_override":      false,
	}); err != nil {
		t.Fatalf("显式 confirm_locked_node=false 搭配 force_override=false 不应报错：%v", err)
	}
	if calls != 1 || seenConfirm || seenForce {
		t.Fatalf("显式 confirm_locked_node=false 必须透传 false：calls=%d seenConfirm=%v seenForce=%v", calls, seenConfirm, seenForce)
	}

	// 4. 兼容旧版：仅传 force_override=true 且省略 confirm_locked_node 仍放行（且不继承外层污染的 ConfirmLockedNode）。
	resetSpy()
	if _, err := svc.toolDeployRecipe(pollutedCtx, map[string]any{
		"recipe_id":      "r-legacy-force",
		"node_id":        "node-locked-3",
		"force_override": true,
	}); err != nil {
		t.Fatalf("旧版仅传 force_override=true 且省略 confirm_locked_node 应保持兼容放行：%v", err)
	}
	if calls != 1 || !seenForce || seenConfirm || seenRecipeID != "r-legacy-force" || seenNodeIDPtr == nil || *seenNodeIDPtr != "node-locked-3" {
		t.Fatalf("旧版兼容调用透传状态不符：calls=%d seenForce=%v seenConfirm=%v recipe=%q node=%v",
			calls, seenForce, seenConfirm, seenRecipeID, seenNodeIDPtr)
	}

	// 5. 显式 confirm_locked_node=true（不开启 force_override）应正确注入 true。
	resetSpy()
	if _, err := svc.toolDeployRecipe(t.Context(), map[string]any{
		"recipe_id":           "r-explicit-confirm",
		"confirm_locked_node": true,
	}); err != nil {
		t.Fatalf("显式 confirm_locked_node=true 不应报错：%v", err)
	}
	if calls != 1 || !seenConfirm || seenForce {
		t.Fatalf("显式 confirm_locked_node=true 状态不符：calls=%d seenConfirm=%v seenForce=%v", calls, seenConfirm, seenForce)
	}

	// 6. 显式 confirm_locked_node=true + force_override=true 两者同真应正常放行。
	resetSpy()
	if _, err := svc.toolDeployRecipe(t.Context(), map[string]any{
		"recipe_id":           "r-both-true",
		"force_override":      true,
		"confirm_locked_node": true,
	}); err != nil {
		t.Fatalf("显式 confirm_locked_node=true 且 force_override=true 不应报错：%v", err)
	}
	if calls != 1 || !seenConfirm || !seenForce {
		t.Fatalf("两者同真时状态不符：calls=%d seenConfirm=%v seenForce=%v", calls, seenConfirm, seenForce)
	}
}
