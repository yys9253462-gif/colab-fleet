// 本文件验证网关 API 密钥静态 AES-256-GCM 加密落盘、管理员控制面明文回显、轮换更新与历史空密文兼容。
package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestGatewayKeyStaticEncryptionAdminRevealRotateAndLegacyCompat(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "gw_key_reveal.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	defer store.Close()

	vault := core.NewVaultWithSecret(filepath.Join(tmp, "vault"), "FAKE-VAULT-MASTER-KEY-TEST-ONLY-999")
	authSvc := auth.NewService(store, 24)
	adminTok, _, err := authSvc.SetupAdmin(ctx, "Fake-Admin-Reveal-99!")
	if err != nil {
		t.Fatalf("初始化管理员口令失败: %v", err)
	}

	svc := NewService(store, WithDefaultMode(core.ModeLive), WithVault(vault))
	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("测试网关", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)

	// 1. 插入一条历史存量未加密老密钥（key_encrypted 为空），验证兼容回退 key_prefix。
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO gateway_keys (id, name, key_hash, key_prefix, key_encrypted, scopes_json, allowed_models_json, rate_limit_rpm, enabled, created_at)
		VALUES ('gwk-legacy-01', '历史老密钥', ?, 'sk-nexus-legacy...', '', '["chat"]', '[]', 60, 1, '2026-12-01T00:00:00Z')
	`, core.HashToken("sk-nexus-FAKE-LEGACY-KEY-TEST-ONLY"))
	if err != nil {
		t.Fatalf("写入历史存量密钥失败: %v", err)
	}

	// 2. 新签发密钥：数据库必须存 AES-256-GCM 静态密文（绝不含明文），且管理员列表/详情可精确回显明文。
	created, err := svc.CreateKey(ctx, GatewayKeyCreateInput{
		Name:         "千问四代直连密钥",
		Scopes:       []string{"chat", "mcp_read"},
		RateLimitRPM: 120,
	})
	if err != nil {
		t.Fatalf("签发新密钥失败: %v", err)
	}
	if created.RawKey == "" || created.Key.RawKey != created.RawKey {
		t.Fatalf("签发返回缺少明文或 Key.RawKey 未对齐: %+v", created)
	}

	var storedCipher, storedHash string
	if err := store.SQL.QueryRowContext(ctx, `SELECT key_encrypted, key_hash FROM gateway_keys WHERE id = ?`, created.Key.ID).Scan(&storedCipher, &storedHash); err != nil {
		t.Fatalf("查询落库密文失败: %v", err)
	}
	if storedCipher == "" || !strings.HasPrefix(storedCipher, "v2gcm:") {
		t.Fatalf("数据库 key_encrypted 必须以 AES-256-GCM 密文格式存储，实际 %q", storedCipher)
	}
	if strings.Contains(storedCipher, created.RawKey) || strings.Contains(storedCipher, "sk-nexus-") {
		t.Fatalf("安全断言失败：数据库 key_encrypted 疑似明文落盘: %q", storedCipher)
	}
	if storedHash != core.HashToken(created.RawKey) {
		t.Fatalf("key_hash 与 SHA-256 摘要不一致")
	}

	// 3. 未携带管理员令牌访问 GET /api/gateway/keys 必须返回 401，绝不泄露任何密钥。
	recUnauth := httptest.NewRecorder()
	r.ServeHTTP(recUnauth, httptest.NewRequest(http.MethodGet, "/api/gateway/keys", nil))
	if recUnauth.Code != http.StatusUnauthorized || strings.Contains(recUnauth.Body.String(), created.RawKey) {
		t.Fatalf("未授权访问 /api/gateway/keys 应返 401 且零泄露: code=%d body=%s", recUnauth.Code, recUnauth.Body.String())
	}

	// 4. 已登录管理员访问 GET /api/gateway/keys：新密钥带完整 raw_key，历史老密钥 raw_key 留空且兼容返回。
	reqList := httptest.NewRequest(http.MethodGet, "/api/gateway/keys", nil)
	reqList.Header.Set("Authorization", "Bearer "+adminTok)
	recList := httptest.NewRecorder()
	r.ServeHTTP(recList, reqList)
	if recList.Code != http.StatusOK {
		t.Fatalf("管理员查询密钥列表失败: code=%d body=%s", recList.Code, recList.Body.String())
	}
	var listResp struct {
		Items []GatewayKey `json:"items"`
		Total int          `json:"total"`
	}
	if err := json.Unmarshal(recList.Body.Bytes(), &listResp); err != nil {
		t.Fatalf("解析密钥列表失败: %v", err)
	}
	if listResp.Total != 2 {
		t.Fatalf("期望共 2 条密钥，实际 %d", listResp.Total)
	}
	byID := map[string]GatewayKey{}
	for _, it := range listResp.Items {
		byID[it.ID] = it
	}
	if got := byID[created.Key.ID].RawKey; got != created.RawKey {
		t.Fatalf("管理员列表回显明文不匹配: got=%q want=%q", got, created.RawKey)
	}
	if legacy := byID["gwk-legacy-01"]; legacy.RawKey != "" || legacy.KeyPrefix != "sk-nexus-legacy..." {
		t.Fatalf("历史未加密密钥应留空 RawKey 回退前缀，实际: %+v", legacy)
	}

	// 5. GetKey 与 UpdateKey 同样保持回显明文；数据面 VerifyGatewayKey 绝不返回明文。
	gotSingle, err := svc.GetKey(ctx, created.Key.ID)
	if err != nil || gotSingle.RawKey != created.RawKey {
		t.Fatalf("GetKey 回显明文异常: %+v err=%v", gotSingle, err)
	}
	newName := "千问四代改名后"
	updated, err := svc.UpdateKey(ctx, created.Key.ID, GatewayKeyPatchInput{Name: &newName})
	if err != nil || updated.RawKey != created.RawKey {
		t.Fatalf("UpdateKey 后明文回显丢失: %+v err=%v", updated, err)
	}
	verified, err := svc.VerifyGatewayKey(ctx, created.RawKey, "chat")
	if err != nil {
		t.Fatalf("数据面校验合法密钥失败: %v", err)
	}
	if verified.RawKey != "" {
		t.Fatalf("数据面鉴权结构体绝不应回填 RawKey: %+v", verified)
	}

	// 6. RotateKey 轮换密钥：同步更新静态密文，回显切换为新明文，旧密钥立刻失效。
	rotated, err := svc.RotateKey(ctx, created.Key.ID)
	if err != nil {
		t.Fatalf("轮换密钥失败: %v", err)
	}
	if rotated.RawKey == "" || rotated.RawKey == created.RawKey || rotated.Key.RawKey != rotated.RawKey {
		t.Fatalf("轮换后新明文异常: old=%q new=%+v", created.RawKey, rotated)
	}
	var rotatedCipher string
	_ = store.SQL.QueryRowContext(ctx, `SELECT key_encrypted FROM gateway_keys WHERE id = ?`, created.Key.ID).Scan(&rotatedCipher)
	if !strings.HasPrefix(rotatedCipher, "v2gcm:") || rotatedCipher == storedCipher || strings.Contains(rotatedCipher, rotated.RawKey) {
		t.Fatalf("轮换后数据库密文未安全更新: %q", rotatedCipher)
	}
	gotAfterRotate, err := svc.GetKey(ctx, created.Key.ID)
	if err != nil || gotAfterRotate.RawKey != rotated.RawKey {
		t.Fatalf("轮换后 GetKey 未返回新明文: got=%q want=%q err=%v", gotAfterRotate.RawKey, rotated.RawKey, err)
	}
	if _, err := svc.VerifyGatewayKey(ctx, created.RawKey, "chat"); err == nil {
		t.Fatal("轮换后旧密钥应立刻失效")
	}

	off := false
	if k, err := svc.UpdateKey(ctx, created.Key.ID, GatewayKeyPatchInput{Enabled: &off}); err != nil || k.RawKey != "" {
		t.Error("停用响应泄露密钥", err)
	}
	if k, err := svc.GetKey(ctx, created.Key.ID); err != nil || k.RawKey != "" {
		t.Error("停用密钥被回显", err)
	}
	if keys, err := svc.ListKeys(ctx); err != nil {
		t.Fatal(err)
	} else {
		for _, k := range keys {
			if !k.Enabled && k.RawKey != "" {
				t.Error("停用密钥在列表中被回显")
			}
		}
	}
	on := true
	if _, err := svc.UpdateKey(ctx, created.Key.ID, GatewayKeyPatchInput{Enabled: &on}); err != nil {
		t.Fatal(err)
	}
	// 7. 密文损坏记录安全降级留空 RawKey，绝不拖垮整张列表。
	_, _ = store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET key_encrypted = 'v2gcm:corrupted-invalid-base64!!!' WHERE id = 'gwk-legacy-01'`)
	itemsAfterCorrupt, err := svc.ListKeys(ctx)
	if err != nil || len(itemsAfterCorrupt) != 2 {
		t.Fatalf("坏密文不应导致 ListKeys 报错崩溃: len=%d err=%v", len(itemsAfterCorrupt), err)
	}
}
