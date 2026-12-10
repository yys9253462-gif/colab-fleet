// 本文件验证 app.New 全栈装配中主保险箱 Vault 接通至 gateway 与 recipes 后，
// 经真实路由创建的网关密钥与模型部署专属密钥均静态加密落盘、管理态自动解密回显明文且未授权严返 401。
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestGatewayAndDeploymentKeyRevealWiredThroughRealAppRoutes(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	application, err := New(ctx, core.Settings{
		Host:                 "127.0.0.1",
		Port:                 18831,
		Role:                 core.RoleAll,
		Mode:                 core.ModeSimulation,
		DataDir:              tmp,
		DBPath:               filepath.Join(tmp, "r8_reveal.db"),
		VaultDir:             filepath.Join(tmp, "vault"),
		AdminSessionTTLHours: 24,
	})
	if err != nil {
		t.Fatalf("初始化应用失败: %v", err)
	}
	defer application.Close()

	// 1. 初始化管理员口令
	setupReq := httptest.NewRequest(http.MethodPost, "/api/auth/setup", bytes.NewBufferString(`{"password":"Fake-R8-Reveal-99!"}`))
	setupReq.Header.Set("Content-Type", "application/json")
	recSetup := httptest.NewRecorder()
	application.Router.ServeHTTP(recSetup, setupReq)
	if recSetup.Code != http.StatusOK {
		t.Fatalf("初始化管理员失败: %d %s", recSetup.Code, recSetup.Body.String())
	}
	var tokResp struct {
		AccessToken string `json:"access_token"`
	}
	_ = json.Unmarshal(recSetup.Body.Bytes(), &tokResp)

	doJSON := func(method, path, body string, authed bool) *httptest.ResponseRecorder {
		t.Helper()
		var rdr io.Reader
		if body != "" {
			rdr = bytes.NewBufferString(body)
		}
		req := httptest.NewRequest(method, path, rdr)
		if authed {
			req.Header.Set("Authorization", "Bearer "+tokResp.AccessToken)
		}
		if body != "" {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		application.Router.ServeHTTP(rec, req)
		return rec
	}

	// 2. 经真实路由创建网关密钥 -> 查库确认 AES-256-GCM 密文落盘 -> 管理态 GET 回显明文 -> 未授权严返 401
	recCreateKey := doJSON(http.MethodPost, "/api/gateway/keys", `{"name":"全栈验证密钥","scopes":["chat"],"rate_limit_rpm":60}`, true)
	if recCreateKey.Code != http.StatusCreated {
		t.Fatalf("创建网关密钥失败: %d %s", recCreateKey.Code, recCreateKey.Body.String())
	}
	var keyCreateOut struct {
		Key struct {
			ID     string `json:"id"`
			RawKey string `json:"raw_key"`
		} `json:"key"`
		RawKey string `json:"raw_key"`
	}
	_ = json.Unmarshal(recCreateKey.Body.Bytes(), &keyCreateOut)
	if keyCreateOut.RawKey == "" || keyCreateOut.Key.ID == "" {
		t.Fatalf("新建密钥返回异常: %s", recCreateKey.Body.String())
	}

	var gwCipher string
	if err := application.Store.SQL.QueryRowContext(ctx, `SELECT key_encrypted FROM gateway_keys WHERE id = ?`, keyCreateOut.Key.ID).Scan(&gwCipher); err != nil {
		t.Fatalf("查询网关密钥密文失败: %v", err)
	}
	if !strings.HasPrefix(gwCipher, "v2gcm:") || strings.Contains(gwCipher, keyCreateOut.RawKey) {
		t.Fatalf("网关密钥未按 v2gcm 静态密文落盘: %q", gwCipher)
	}

	recUnauth := doJSON(http.MethodGet, "/api/gateway/keys", "", false)
	if recUnauth.Code != http.StatusUnauthorized || strings.Contains(recUnauth.Body.String(), keyCreateOut.RawKey) {
		t.Fatalf("未授权访问网关密钥应返 401 且零泄露: %d %s", recUnauth.Code, recUnauth.Body.String())
	}

	recListKeys := doJSON(http.MethodGet, "/api/gateway/keys", "", true)
	if recListKeys.Code != http.StatusOK || !strings.Contains(recListKeys.Body.String(), `"raw_key":"`+keyCreateOut.RawKey+`"`) {
		t.Fatalf("管理态查询网关密钥列表未回显明文: %d %s", recListKeys.Code, recListKeys.Body.String())
	}

	// 3. 写入模拟在线节点并经真实路由部署内置模型 -> 确认专属密钥加密落盘且刷新部署列表回显明文与 elapsed_seconds
	nowISO := core.UTCNowISO()
	_, err = application.Store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, gpu_type, vram_total_gb, disk_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-r8-sim', 'Sim-G4', 'G4-Blackwell-96GB', 96, 195, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("写入测试显卡节点失败: %v", err)
	}
	recRecs := doJSON(http.MethodGet, "/api/recipes", "", true)
	if recRecs.Code != http.StatusOK {
		t.Fatalf("查询内置配方失败: %d %s", recRecs.Code, recRecs.Body.String())
	}
	var recsOut struct {
		Items []struct {
			ID string `json:"id"`
		} `json:"items"`
	}
	_ = json.Unmarshal(recRecs.Body.Bytes(), &recsOut)
	if len(recsOut.Items) == 0 {
		t.Fatalf("内置配方列表为空: %s", recRecs.Body.String())
	}
	recDep := doJSON(http.MethodPost, "/api/recipes/deploy", `{"recipe_id":"`+recsOut.Items[0].ID+`","node_id":"node-r8-sim"}`, true)
	if recDep.Code != http.StatusOK && recDep.Code != http.StatusCreated {
		t.Fatalf("部署内置模型失败: %d %s", recDep.Code, recDep.Body.String())
	}
	var depOut struct {
		ID            string `json:"id"`
		GatewayAccess struct {
			APIKey   string `json:"api_key"`
			APIKeyID string `json:"api_key_id"`
		} `json:"gateway_access"`
	}
	_ = json.Unmarshal(recDep.Body.Bytes(), &depOut)
	if depOut.ID == "" || depOut.GatewayAccess.APIKey == "" {
		t.Fatalf("部署返回缺少专属密钥明文: %s", recDep.Body.String())
	}

	var depKeyCipher string
	if err := application.Store.SQL.QueryRowContext(ctx, `
		SELECT k.key_encrypted FROM gateway_keys k
		INNER JOIN recipe_deployments d ON d.api_key_id = k.id
		WHERE d.id = ?`, depOut.ID).Scan(&depKeyCipher); err != nil {
		t.Fatalf("查询部署专属密钥密文失败: %v", err)
	}
	if !strings.HasPrefix(depKeyCipher, "v2gcm:") || strings.Contains(depKeyCipher, depOut.GatewayAccess.APIKey) {
		t.Fatalf("部署专属密钥未按 v2gcm 密文落盘: %q", depKeyCipher)
	}

	recDepList := doJSON(http.MethodGet, "/api/recipes/deployments", "", true)
	if recDepList.Code != http.StatusOK || !strings.Contains(recDepList.Body.String(), `"api_key":"`+depOut.GatewayAccess.APIKey+`"`) || !strings.Contains(recDepList.Body.String(), `"elapsed_seconds"`) {
		t.Fatalf("刷新部署列表未解密回显专属密钥或缺失耗时字段: %d %s", recDepList.Code, recDepList.Body.String())
	}
}
