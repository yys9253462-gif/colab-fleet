package gateway_test

import (
	"errors"
	"net/http"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// S53 P1-07：非固定密钥仍被活跃部署引用时，单条删除与批量清理都不能物理删除，部署停止后恢复可删。
func TestS53DeleteAndPurgeSkipKeysReferencedByActiveDeployments(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	ctx := t.Context()
	seedSimNodeAndDep(t, h.store, "a", "org/a", "openai-chat")
	seedSimNodeAndDep(t, h.store, "b", "org/b", "openai-chat")
	keyA, err := h.gwSvc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "部署A", Scopes: []string{"chat"}})
	if err != nil {
		t.Fatal(err)
	}
	keyB, err := h.gwSvc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "部署B", Scopes: []string{"chat"}})
	if err != nil {
		t.Fatal(err)
	}
	orphan, err := h.gwSvc.CreateKey(ctx, gateway.GatewayKeyCreateInput{Name: "无引用", Scopes: []string{"chat"}})
	if err != nil {
		t.Fatal(err)
	}
	for node, id := range map[string]string{"a": keyA.Key.ID, "b": keyB.Key.ID} {
		if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET api_key_id=? WHERE node_id=?`, id, node); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := h.store.SQL.Exec(`UPDATE gateway_keys SET enabled=0 WHERE id IN (?, ?)`, keyB.Key.ID, orphan.Key.ID); err != nil {
		t.Fatal(err)
	}

	if err := h.gwSvc.DeleteKey(ctx, keyA.Key.ID); !errors.Is(err, gateway.ErrInvalidRequest) {
		t.Errorf("活跃部署引用的密钥不应被单条删除，err=%v", err)
	}
	rec := fixedKeyHTTP(h, h.adminToken, http.MethodDelete, "/api/gateway/keys/"+keyA.Key.ID, "")
	if rec.Code != http.StatusBadRequest {
		t.Errorf("HTTP 删除活跃部署密钥应返回 400，实际 %d", rec.Code)
	}
	if n, err := h.gwSvc.PurgeDisabledKeys(ctx); err != nil || n != 1 {
		t.Errorf("批量清理只应删除无引用的停用密钥，n=%d err=%v", n, err)
	}
	for _, id := range []string{keyA.Key.ID, keyB.Key.ID} {
		if _, err := h.gwSvc.GetKey(ctx, id); err != nil {
			t.Errorf("活跃部署引用的密钥 %s 被删除：%v", id, err)
		}
	}
	if _, err := h.gwSvc.GetKey(ctx, orphan.Key.ID); !errors.Is(err, gateway.ErrKeyNotFound) {
		t.Errorf("无引用的停用密钥应被清理，err=%v", err)
	}

	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET status='stopped'`); err != nil {
		t.Fatal(err)
	}
	if err := h.gwSvc.DeleteKey(ctx, keyA.Key.ID); err != nil {
		t.Errorf("部署停止后应允许删除，err=%v", err)
	}
	if n, err := h.gwSvc.PurgeDisabledKeys(ctx); err != nil || n != 1 {
		t.Errorf("部署停止后应清理剩余停用密钥，n=%d err=%v", n, err)
	}
}
