package recipes

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54P115ExplicitDeployLockedNodeGuardAndCapacityLockHolder 验证 P1-15 及 REV3-F03/REV4-07 契约：
// 1) /api/recipes/vram-matrix 的 node_capacities 稳定回传 lock_holder（空闲或解锁节点必须显式输出空串 ""，不省略键）；
// 2) 显式指定被独占锁定节点且未传 confirm_locked_node=true 时，锁内复核拦截并返回 409 Conflict 与持有人名称；
// 3) 显式确认 confirm_locked_node=true 后允许继续部署；
// 4) 节点解锁后再次查询 /api/recipes/vram-matrix，仍显式返回 "lock_holder":"" 供前端清除陈旧独占锁。
func TestS54P115ExplicitDeployLockedNodeGuardAndCapacityLockHolder(t *testing.T) {
	svc, store, _, tok, _, router := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	now := core.UTCNowISO()
	insertTestNode(t, store, "node-p115-locked", "独占A100", "A100-80GB", 80, 200, "simulation", now)
	insertTestNode(t, store, "node-p115-free", "空闲L4", "L4", 24, 200, "simulation", now)
	if _, err := store.SQL.ExecContext(ctx, "UPDATE pool_nodes SET lock_holder=?, locked_at=? WHERE id=?", "mcp-agent-alpha", now, "node-p115-locked"); err != nil {
		t.Fatalf("设置节点独占锁失败: %v", err)
	}

	// 1. 通过 HTTP 查询 /api/recipes/vram-matrix，核对 node_capacities.lock_holder JSON 字段
	matrixBody := []byte(`{"recipe_id":"model-qwen36-27b","include_node_capacity":true}`)
	reqMatrix := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", bytes.NewReader(matrixBody))
	reqMatrix.Header.Set("Authorization", "Bearer "+tok)
	reqMatrix.Header.Set("Content-Type", "application/json")
	recMatrix := httptest.NewRecorder()
	router.ServeHTTP(recMatrix, reqMatrix)
	if recMatrix.Code != http.StatusOK {
		t.Fatalf("查询显存矩阵失败 status=%d body=%s", recMatrix.Code, recMatrix.Body.String())
	}
	var matrixPayload struct {
		NodeCapacities []map[string]any `json:"node_capacities"`
	}
	if err := json.Unmarshal(recMatrix.Body.Bytes(), &matrixPayload); err != nil {
		t.Fatalf("解析显存矩阵响应失败: %v", err)
	}
	var lockedHolder string
	foundLocked := false
	foundFree := false
	for _, nc := range matrixPayload.NodeCapacities {
		if nc["node_id"] == "node-p115-locked" {
			foundLocked = true
			lockedHolder = toString(nc["lock_holder"])
		}
		if nc["node_id"] == "node-p115-free" {
			foundFree = true
			rawHolder, exists := nc["lock_holder"]
			if !exists {
				t.Errorf("空闲节点必须显式输出 lock_holder 键（空串）供前端清除陈旧锁，实际缺键 body=%s", recMatrix.Body.String())
			} else if s, ok := rawHolder.(string); !ok || s != "" {
				t.Errorf("空闲节点 lock_holder 应为空串 \"\"，实际 %#v", rawHolder)
			}
		}
	}
	if !foundFree {
		t.Errorf("显存矩阵缺少空闲节点 node-p115-free，body=%s", recMatrix.Body.String())
	}
	if !foundLocked || lockedHolder != "mcp-agent-alpha" {
		t.Errorf("VRAMNodeCapacity 应回传 lock_holder=\"mcp-agent-alpha\"，实际 found=%v holder=%q body=%s", foundLocked, lockedHolder, recMatrix.Body.String())
	}

	// 2. 显式指定被锁定节点且未确认 confirm_locked_node：服务层与 HTTP 均须返回 409 Conflict 并附持有人名
	nodeID := "node-p115-locked"
	_, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen36-27b",
		NodeID:   &nodeID,
	}, "https://panel.test", "admin")
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("显式指定独占节点未确认时应返回 ErrConflict，实际: %v", err)
	}
	if !strings.Contains(err.Error(), "mcp-agent-alpha") {
		t.Errorf("独占冲突报错应包含持有人名称 mcp-agent-alpha，实际: %v", err)
	}

	deployNoConfirm := []byte(`{"recipe_id":"model-qwen36-27b","node_id":"node-p115-locked"}`)
	reqNoConfirm := httptest.NewRequest(http.MethodPost, "/api/recipes/deploy", bytes.NewReader(deployNoConfirm))
	reqNoConfirm.Header.Set("Authorization", "Bearer "+tok)
	reqNoConfirm.Header.Set("Content-Type", "application/json")
	recNoConfirm := httptest.NewRecorder()
	router.ServeHTTP(recNoConfirm, reqNoConfirm)
	if recNoConfirm.Code != http.StatusConflict {
		t.Fatalf("HTTP 未确认部署独占节点期望 409，实际 %d body=%s", recNoConfirm.Code, recNoConfirm.Body.String())
	}

	// 3. 显式传 confirm_locked_node: true 后放行部署
	deployConfirm := []byte(`{"recipe_id":"model-qwen36-27b","node_id":"node-p115-locked","confirm_locked_node":true}`)
	reqConfirm := httptest.NewRequest(http.MethodPost, "/api/recipes/deploy", bytes.NewReader(deployConfirm))
	reqConfirm.Header.Set("Authorization", "Bearer "+tok)
	reqConfirm.Header.Set("Content-Type", "application/json")
	recConfirm := httptest.NewRecorder()
	router.ServeHTTP(recConfirm, reqConfirm)
	if recConfirm.Code != http.StatusOK && recConfirm.Code != http.StatusCreated {
		t.Fatalf("HTTP 传 confirm_locked_node=true 后应允许部署，实际 %d body=%s", recConfirm.Code, recConfirm.Body.String())
	}

	// 4. 节点释放独占锁后重新查询 /api/recipes/vram-matrix，必须显式回传 "lock_holder":"" 清除陈旧锁
	if _, err := store.SQL.ExecContext(ctx, "UPDATE pool_nodes SET lock_holder='', locked_at='' WHERE id=?", "node-p115-locked"); err != nil {
		t.Fatalf("释放节点独占锁失败: %v", err)
	}
	reqUnlocked := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix", bytes.NewReader(matrixBody))
	reqUnlocked.Header.Set("Authorization", "Bearer "+tok)
	reqUnlocked.Header.Set("Content-Type", "application/json")
	recUnlocked := httptest.NewRecorder()
	router.ServeHTTP(recUnlocked, reqUnlocked)
	if recUnlocked.Code != http.StatusOK {
		t.Fatalf("解锁后查询显存矩阵失败 status=%d body=%s", recUnlocked.Code, recUnlocked.Body.String())
	}
	var unlockedPayload struct {
		NodeCapacities []map[string]any `json:"node_capacities"`
	}
	if err := json.Unmarshal(recUnlocked.Body.Bytes(), &unlockedPayload); err != nil {
		t.Fatalf("解析解锁后显存矩阵响应失败: %v", err)
	}
	checkedUnlocked := false
	for _, nc := range unlockedPayload.NodeCapacities {
		if nc["node_id"] == "node-p115-locked" {
			checkedUnlocked = true
			rawHolder, exists := nc["lock_holder"]
			if !exists {
				t.Errorf("已解锁节点必须显式输出 lock_holder 键，实际缺键 body=%s", recUnlocked.Body.String())
			} else if s, ok := rawHolder.(string); !ok || s != "" {
				t.Errorf("已解锁节点 lock_holder 应为空串 \"\"，实际 %#v", rawHolder)
			}
		}
	}
	if !checkedUnlocked {
		t.Errorf("解锁后显存矩阵缺少节点 node-p115-locked，body=%s", recUnlocked.Body.String())
	}
}
