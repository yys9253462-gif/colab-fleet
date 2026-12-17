package gateway

import (
	"bytes"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P242UpdateKeyGuardsActiveDeploymentPrimaryScope 验证 S53-P2-42：
// 1) 编辑固定密钥时，若移除关联活跃部署（含同模式同模型及 api_key_id 引用）所需的协议主作用域，必须返回 400 拒绝保存；
// 2) 编辑已解绑受限密钥（fixed_model=” && fixed_mode!=”）且仍有活跃部署引用时，同样拦截移除主作用域；
// 3) 保留全部活跃部署主作用域的合理调整，以及所有关联部署停服后的收窄均正常放行。
func TestS54S53P242UpdateKeyGuardsActiveDeploymentPrimaryScope(t *testing.T) {
	svc, store, r, adminTok, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	ctx := t.Context()

	patchKeyHTTP := func(id, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, "/api/gateway/keys/"+id, bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+adminTok)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		return rec
	}

	// 1. 固定密钥 + 活跃对话部署（openai-chat，需主作用域 chat）
	fixedKey, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:          "对话固定密钥",
		Scopes:        []string{"chat", "messages", "embeddings"},
		AllowedModels: []string{"org/chat-model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET fixed_mode='simulation', fixed_model='org/chat-model' WHERE id=?`, fixedKey.Key.ID); err != nil {
		t.Fatal(err)
	}
	seedR29NodeAndDep(t, svc, "node-chat-fix", "http://example.test", "org/chat-model", "openai-chat", "simulation", "{}", core.UTCNowISO(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=? WHERE node_id='node-chat-fix'`, fixedKey.Key.ID); err != nil {
		t.Fatal(err)
	}

	// 收窄为 ["messages"]（移除了 chat）：必须返 400 且原作用域保持不变
	if rec := patchKeyHTTP(fixedKey.Key.ID, `{"scopes":["messages"]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("固定密钥移除活跃对话部署主作用域 chat 应返 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	gotFixed, err := svc.GetKey(ctx, fixedKey.Key.ID)
	if err != nil || !slices.Contains(gotFixed.Scopes, "chat") {
		t.Fatalf("拒绝收窄后原固定密钥 chat 权限必须保留，实际 scopes=%v err=%v", gotFixed.Scopes, err)
	}

	// 保留 chat、仅去掉 embeddings：应放行 200
	if rec := patchKeyHTTP(fixedKey.Key.ID, `{"scopes":["chat","messages"]}`); rec.Code != http.StatusOK {
		t.Fatalf("固定密钥保留主作用域 chat 时应允许保存，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	// 2. 固定密钥同时被另一个音频部署按同模式同模型匹配（未设 api_key_id，仅靠 mode+model_name 关联）
	audioFixed, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:          "音频固定密钥",
		Scopes:        []string{"audio", "chat"},
		AllowedModels: []string{"org/audio-model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET fixed_mode='simulation', fixed_model='org/audio-model' WHERE id=?`, audioFixed.Key.ID); err != nil {
		t.Fatal(err)
	}
	seedR29NodeAndDep(t, svc, "node-audio-fix", "http://example.test", "org/audio-model", "audio-speech", "simulation", "{}", core.UTCNowISO(), false)
	if _, err := svc.UpdateKey(ctx, audioFixed.Key.ID, GatewayKeyPatchInput{Scopes: []string{"chat"}}); !errors.Is(err, ErrInvalidRequest) {
		t.Fatalf("音频固定密钥移除主作用域 audio 应报 ErrInvalidRequest，实际 %v", err)
	}

	// 3. 已解绑受限密钥（fixed_model='' && fixed_mode='simulation'）且仍有活跃视频部署按 api_key_id 引用
	unpinnedKey, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:          "已解绑受限视频密钥",
		Scopes:        []string{"videos", "images"},
		AllowedModels: []string{"org/video-model"},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET fixed_mode='simulation', fixed_model='' WHERE id=?`, unpinnedKey.Key.ID); err != nil {
		t.Fatal(err)
	}
	seedR29NodeAndDep(t, svc, "node-vid-unpin", "http://example.test", "org/video-model", "openai-video", "simulation", "{}", core.UTCNowISO(), false)
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_id=? WHERE node_id='node-vid-unpin'`, unpinnedKey.Key.ID); err != nil {
		t.Fatal(err)
	}
	if rec := patchKeyHTTP(unpinnedKey.Key.ID, `{"scopes":["images"]}`); rec.Code != http.StatusBadRequest {
		t.Fatalf("已解绑受限密钥存在活跃视频部署时移除 videos 应返 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	// 保留 videos 并调整为仅 ["videos"]：允许保存且保留 fixed_mode
	if rec := patchKeyHTTP(unpinnedKey.Key.ID, `{"scopes":["videos"]}`); rec.Code != http.StatusOK {
		t.Fatalf("已解绑受限密钥保留主作用域 videos 应返 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}

	// 4. 所有活跃部署停服后，收窄作用域恢复放行
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status='stopped' WHERE node_id IN ('node-chat-fix','node-vid-unpin')`); err != nil {
		t.Fatal(err)
	}
	if rec := patchKeyHTTP(fixedKey.Key.ID, `{"scopes":["messages"]}`); rec.Code != http.StatusOK {
		t.Fatalf("关联部署均停服后应允许修改固定密钥作用域，实际 %d body=%s", rec.Code, rec.Body.String())
	}
	if rec := patchKeyHTTP(unpinnedKey.Key.ID, `{"scopes":["images"]}`); rec.Code != http.StatusOK {
		t.Fatalf("引用部署停服后应允许修改已解绑受限密钥作用域，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}
