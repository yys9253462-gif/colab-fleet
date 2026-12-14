// 包 app 的全角色路由隔离矩阵与全栈十大业务域仿真端到端集成测试。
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
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
)

type confirmedRuntimeFixture struct{ *colabRuntimeBridge }

func (confirmedRuntimeFixture) ReleaseRuntime(_ context.Context, req pool.ReleaseRuntimeRequest) (bool, error) {
	return req.AccountID != "" && req.ColabEndpoint == "fixture-runtime" && req.EnforceDoubleCheck, nil
}

func newTestApp(t *testing.T, role core.ProcessRole, mode core.RuntimeMode) *Application {
	t.Helper()
	tmp := t.TempDir()
	settings := core.Settings{
		Host:                        "127.0.0.1",
		Port:                        18800,
		Role:                        role,
		Mode:                        mode,
		DataDir:                     tmp,
		DBPath:                      filepath.Join(tmp, "integration.db"),
		VaultDir:                    filepath.Join(tmp, "vault"),
		BillingReconcileIntervalSec: 900,
		AdminSessionTTLHours:        24,
	}
	application, err := New(context.Background(), settings)
	if err != nil {
		t.Fatalf("初始化角色 %s 应用失败: %v", role, err)
	}
	t.Cleanup(func() { _ = application.Close() })
	return application
}

func doAppJSON(t *testing.T, a *Application, method, path, bearer string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var reader io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("序列化请求体失败: %v", err)
		}
		reader = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, reader)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	rec := httptest.NewRecorder()
	a.Router.ServeHTTP(rec, req)
	return rec
}

// TestRoleRoutingIsolationMatrix 验证 all/control/gateway/worker 四大进程角色的严格路由与职责隔离。
func TestRoleRoutingIsolationMatrix(t *testing.T) {
	t.Run("gateway角色仅开探针与推理数据面并拒绝控制面", func(t *testing.T) {
		a := newTestApp(t, core.RoleGateway, core.ModeSimulation)
		if rec := doAppJSON(t, a, http.MethodGet, "/api/health", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("gateway /api/health 期望 200，实际=%d", rec.Code)
		}
		if rec := doAppJSON(t, a, http.MethodGet, "/api/ready", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("gateway /api/ready 期望 200，实际=%d", rec.Code)
		}
		// 数据面 /v1/models 与 /mcp 必须已挂载（无密钥应返回 401 而非 404）
		if rec := doAppJSON(t, a, http.MethodGet, "/v1/models", "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("gateway /v1/models 未鉴权期望 401，实际=%d body=%s", rec.Code, rec.Body.String())
		}
		if rec := doAppJSON(t, a, http.MethodPost, "/mcp", "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("gateway /mcp 未鉴权期望 401，实际=%d body=%s", rec.Code, rec.Body.String())
		}
		// 控制面全部业务路由必须严格返回 404
		for _, ctrlPath := range []string{"/api/accounts", "/api/pool/nodes", "/api/proxies/overview", "/api/ledger/summary"} {
			if rec := doAppJSON(t, a, http.MethodGet, ctrlPath, "", nil); rec.Code != http.StatusNotFound {
				t.Fatalf("gateway 角色禁止暴露控制面 %s，期望 404，实际=%d", ctrlPath, rec.Code)
			}
		}
	})

	t.Run("control角色仅开控制面与前端并拒绝推理数据面", func(t *testing.T) {
		a := newTestApp(t, core.RoleControl, core.ModeSimulation)
		if rec := doAppJSON(t, a, http.MethodGet, "/api/health", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("control /api/health 期望 200，实际=%d", rec.Code)
		}
		// 控制面路由必须已挂载（无令牌返回 401）
		if rec := doAppJSON(t, a, http.MethodGet, "/api/accounts", "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("control /api/accounts 未鉴权期望 401，实际=%d", rec.Code)
		}
		// 内嵌单页前端必须可访问
		if rec := doAppJSON(t, a, http.MethodGet, "/", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("control 首页期望 200，实际=%d", rec.Code)
		}
		// 数据面 /v1/* 与 /mcp 必须严格返回 404
		if rec := doAppJSON(t, a, http.MethodGet, "/v1/models", "", nil); rec.Code != http.StatusNotFound {
			t.Fatalf("control 角色不得挂载 /v1/models，期望 404，实际=%d", rec.Code)
		}
		if rec := doAppJSON(t, a, http.MethodPost, "/v1/chat/completions", "", map[string]any{"model": "x"}); rec.Code != http.StatusNotFound {
			t.Fatalf("control 角色不得挂载 /v1/chat/completions，期望 404，实际=%d", rec.Code)
		}
		if rec := doAppJSON(t, a, http.MethodPost, "/mcp", "", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "ping"}); rec.Code != http.StatusNotFound {
			t.Fatalf("control 角色不得挂载 /mcp，期望 404，实际=%d", rec.Code)
		}
	})

	t.Run("worker角色仅保留探针与后台协程并拒绝控制面与数据面", func(t *testing.T) {
		a := newTestApp(t, core.RoleWorker, core.ModeSimulation)
		wCtx, cancel := context.WithCancel(context.Background())
		a.StartWorkers(wCtx)
		cancel()

		if rec := doAppJSON(t, a, http.MethodGet, "/api/health", "", nil); rec.Code != http.StatusOK {
			t.Fatalf("worker /api/health 期望 200，实际=%d", rec.Code)
		}
		if rec := doAppJSON(t, a, http.MethodGet, "/api/accounts", "", nil); rec.Code != http.StatusNotFound {
			t.Fatalf("worker 角色不得暴露 /api/accounts，期望 404，实际=%d", rec.Code)
		}
		if rec := doAppJSON(t, a, http.MethodGet, "/v1/models", "", nil); rec.Code != http.StatusNotFound {
			t.Fatalf("worker 角色不得暴露 /v1/models，期望 404，实际=%d", rec.Code)
		}
		if rec := doAppJSON(t, a, http.MethodPost, "/mcp", "", map[string]any{}); rec.Code != http.StatusNotFound {
			t.Fatalf("worker 角色不得暴露 /mcp，期望 404，实际=%d", rec.Code)
		}
	})

	t.Run("all角色全量开放控制面与数据面", func(t *testing.T) {
		a := newTestApp(t, core.RoleAll, core.ModeSimulation)
		if rec := doAppJSON(t, a, http.MethodGet, "/api/accounts", "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("all 角色 /api/accounts 期望 401，实际=%d", rec.Code)
		}
		if rec := doAppJSON(t, a, http.MethodGet, "/v1/models", "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("all 角色 /v1/models 期望 401，实际=%d", rec.Code)
		}
		if rec := doAppJSON(t, a, http.MethodPost, "/mcp", "", map[string]any{}); rec.Code != http.StatusUnauthorized {
			t.Fatalf("all 角色 /mcp 期望 401，实际=%d", rec.Code)
		}
	})
}

// TestFullCrossDomainSimulationLifecycle 覆盖全部十大业务域的完整仿真端到端闭环。
func TestFullCrossDomainSimulationLifecycle(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)

	// 1. 初始化管理员口令并换取会话令牌
	recSetup := doAppJSON(t, a, http.MethodPost, "/api/auth/setup", "", map[string]any{
		"password": "FAKE-ADMIN-E2E-PASSWORD-2026!",
	})
	if recSetup.Code != http.StatusOK {
		t.Fatalf("管理员初始化失败: %d %s", recSetup.Code, recSetup.Body.String())
	}
	var setupOut struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(recSetup.Body.Bytes(), &setupOut); err != nil || !strings.HasPrefix(setupOut.AccessToken, "nxs_") {
		t.Fatalf("管理员令牌格式异常: %s", recSetup.Body.String())
	}
	adminTok := setupOut.AccessToken

	// 2. 创建两个算力账号并执行单账号同步
	accountIDs := make([]string, 0, 2)
	for _, spec := range []struct{ alias, email string }{
		{"主力算力一号", "fake-acc1@example.com"},
		{"主力算力二号", "fake-acc2@example.com"},
	} {
		recAcc := doAppJSON(t, a, http.MethodPost, "/api/accounts", adminTok, map[string]any{
			"alias":      spec.alias,
			"email":      spec.email,
			"tier":       "pro_plus",
			"role":       "compute",
			"cu_balance": 500.0,
		})
		if recAcc.Code != http.StatusOK && recAcc.Code != http.StatusCreated {
			t.Fatalf("创建账号 %s 失败: %d %s", spec.alias, recAcc.Code, recAcc.Body.String())
		}
		var acc struct {
			ID string `json:"id"`
		}
		_ = json.Unmarshal(recAcc.Body.Bytes(), &acc)
		if acc.ID == "" {
			t.Fatalf("创建账号未返回编号: %s", recAcc.Body.String())
		}
		accountIDs = append(accountIDs, acc.ID)
	}
	recSync := doAppJSON(t, a, http.MethodPost, "/api/accounts/"+accountIDs[0]+"/sync", adminTok, nil)
	if recSync.Code != http.StatusOK || !strings.Contains(recSync.Body.String(), `"ok":true`) {
		t.Fatalf("单账号同步失败: %d %s", recSync.Code, recSync.Body.String())
	}

	// 3. 创建代理订阅源（含哥伦布美东节点 + 东京节点 + 公告伪节点过滤）
	clashSub := `
proxies:
  - {name: "美东-哥伦布 01", type: vless, server: 93.184.216.34, port: 443, uuid: "11111111-2222-3333-4444-555555555555", tls: true, servername: us.example.org}
  - {name: "日本东京 Hy2", type: hysteria2, server: 93.184.216.35, port: 8443, ports: 20000-30000, password: FAKE-HY2-PASS-TEST-ONLY, sni: jp.example.org}
  - {name: "剩余流量：888GB", type: trojan, server: 93.184.216.36, port: 443, password: FAKE-PASS-TEST-ONLY}
`
	recSub := doAppJSON(t, a, http.MethodPost, "/api/proxies/subscriptions", adminTok, map[string]any{
		"name":        "仿真多区订阅",
		"raw_content": clashSub,
	})
	if recSub.Code != http.StatusCreated {
		t.Fatalf("导入代理订阅失败: %d %s", recSub.Code, recSub.Body.String())
	}
	var subOut struct {
		ImportedNodes int `json:"imported_nodes"`
		SkippedTotal  int `json:"skipped_total"`
	}
	_ = json.Unmarshal(recSub.Body.Bytes(), &subOut)
	if subOut.ImportedNodes != 2 || subOut.SkippedTotal != 1 {
		t.Fatalf("代理订阅解析过滤结果异常: %+v", subOut)
	}

	// 4. 启动两轮同步并发抢卡，获取两张 G4-Blackwell-96GB 节点
	for i, accID := range accountIDs {
		recRace := doAppJSON(t, a, http.MethodPost, "/api/racer/start", adminTok, map[string]any{
			"name":                 "全链路抢卡-" + accID,
			"account_ids":          []string{accID},
			"gpu_priority":         []string{"G4-Blackwell-96GB"},
			"min_vram_gb":          80,
			"max_attempts":         2,
			"interval_seconds":     0.05,
			"multi_region_enabled": false,
			"execute_sync":         true,
		})
		if recRace.Code != http.StatusCreated {
			t.Fatalf("第 %d 次启动抢卡失败: %d %s", i+1, recRace.Code, recRace.Body.String())
		}
		if !strings.Contains(recRace.Body.String(), `"status":"succeeded"`) {
			t.Fatalf("第 %d 次仿真抢卡期望 succeeded，实际=%s", i+1, recRace.Body.String())
		}
	}

	// 5. 核查混合算力池节点均在线
	recPool := doAppJSON(t, a, http.MethodGet, "/api/pool/nodes", adminTok, nil)
	if recPool.Code != http.StatusOK {
		t.Fatalf("查询算力池节点失败: %d %s", recPool.Code, recPool.Body.String())
	}
	var poolList struct {
		Total int `json:"total"`
		Items []struct {
			ID        string  `json:"id"`
			AccountID string  `json:"account_id"`
			GPUType   string  `json:"gpu_type"`
			Status    string  `json:"status"`
			CUPerHour float64 `json:"cu_per_hour"`
		} `json:"items"`
	}
	_ = json.Unmarshal(recPool.Body.Bytes(), &poolList)
	if poolList.Total < 2 {
		t.Fatalf("期望算力池至少有 2 张已抢到显卡，实际=%d body=%s", poolList.Total, recPool.Body.String())
	}

	// 6. 一键部署大语言模型（Qwen4）与视频模型（MiniMax-H3），验证空闲卡优先分卡部署
	recLLMDep := doAppJSON(t, a, http.MethodPost, "/api/recipes/deploy", adminTok, map[string]any{
		"recipe_id": "model-qwen4-35b-a3b-fp8",
	})
	if recLLMDep.Code != http.StatusCreated {
		t.Fatalf("部署 Qwen4 模型失败: %d %s", recLLMDep.Code, recLLMDep.Body.String())
	}
	var llmDep struct {
		ID        string `json:"id"`
		NodeID    string `json:"node_id"`
		ModelName string `json:"model_name"`
	}
	_ = json.Unmarshal(recLLMDep.Body.Bytes(), &llmDep)

	recVidDep := doAppJSON(t, a, http.MethodPost, "/api/recipes/deploy", adminTok, map[string]any{
		"recipe_id": "model-minimax-h3",
	})
	if recVidDep.Code != http.StatusCreated {
		t.Fatalf("部署 MiniMax-H3 视频模型失败: %d %s", recVidDep.Code, recVidDep.Body.String())
	}
	var vidDep struct {
		ID        string `json:"id"`
		NodeID    string `json:"node_id"`
		ModelName string `json:"model_name"`
	}
	_ = json.Unmarshal(recVidDep.Body.Bytes(), &vidDep)
	if llmDep.NodeID == "" || vidDep.NodeID == "" || llmDep.NodeID == vidDep.NodeID {
		t.Fatalf("双模型部署应优先分配至不同空闲显卡，实际 llm=%s video=%s", llmDep.NodeID, vidDep.NodeID)
	}

	// 7. 签发全作用域网关密钥，实测 /v1/chat/completions、/v1/videos/generations、跨模态拦截与 /mcp
	recKey := doAppJSON(t, a, http.MethodPost, "/api/gateway/keys", adminTok, map[string]any{
		"name":           "全链路综合密钥",
		"scopes":         []string{"chat", "messages", "images", "videos", "audio", "mcp"},
		"rate_limit_rpm": 120,
	})
	if recKey.Code != http.StatusCreated {
		t.Fatalf("签发网关密钥失败: %d %s", recKey.Code, recKey.Body.String())
	}
	var keyOut struct {
		RawKey string `json:"raw_key"`
	}
	_ = json.Unmarshal(recKey.Body.Bytes(), &keyOut)
	if !strings.HasPrefix(keyOut.RawKey, "sk-nexus-") {
		t.Fatalf("网关明文密钥前缀异常: %s", recKey.Body.String())
	}

	recChat := doAppJSON(t, a, http.MethodPost, "/v1/chat/completions", keyOut.RawKey, map[string]any{
		"model":    llmDep.ModelName,
		"messages": []map[string]any{{"role": "user", "content": "请简述星穹算力台二代架构"}},
	})
	if recChat.Code != http.StatusOK || !strings.Contains(recChat.Body.String(), `"choices"`) {
		t.Fatalf("/v1/chat/completions 调用失败: %d %s", recChat.Code, recChat.Body.String())
	}

	recVideo := doAppJSON(t, a, http.MethodPost, "/v1/videos/generations", keyOut.RawKey, map[string]any{
		"model":      vidDep.ModelName,
		"prompt":     "星空流云延时摄影",
		"num_frames": 124,
	})
	if recVideo.Code != http.StatusOK || !strings.Contains(recVideo.Body.String(), `"b64_json"`) {
		t.Fatalf("/v1/videos/generations 调用失败: %d %s", recVideo.Code, recVideo.Body.String())
	}

	// 反向验证：用视频模型调对话接口必须被跨模态拦截返回 404
	recCross := doAppJSON(t, a, http.MethodPost, "/v1/chat/completions", keyOut.RawKey, map[string]any{
		"model":    vidDep.ModelName,
		"messages": []map[string]any{{"role": "user", "content": "越界测试"}},
	})
	if recCross.Code != http.StatusNotFound {
		t.Fatalf("视频模型跨模态调用 /v1/chat/completions 期望 404，实际=%d body=%s", recCross.Code, recCross.Body.String())
	}

	// 调用 /mcp 执行 initialize 与 tools/call(pool_overview)
	recMCPInit := doAppJSON(t, a, http.MethodPost, "/mcp", keyOut.RawKey, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "initialize",
	})
	if recMCPInit.Code != http.StatusOK || !strings.Contains(recMCPInit.Body.String(), `"protocolVersion"`) {
		t.Fatalf("MCP initialize 失败: %d %s", recMCPInit.Code, recMCPInit.Body.String())
	}
	recMCPCall := doAppJSON(t, a, http.MethodPost, "/mcp", keyOut.RawKey, map[string]any{
		"jsonrpc": "2.0",
		"id":      2,
		"method":  "tools/call",
		"params":  map[string]any{"name": "pool_overview", "arguments": map[string]any{}},
	})
	if recMCPCall.Code != http.StatusOK || !strings.Contains(recMCPCall.Body.String(), `"content"`) {
		t.Fatalf("MCP tools/call(pool_overview) 失败: %d %s", recMCPCall.Code, recMCPCall.Body.String())
	}

	// 8. 查询账单汇总与近 30 天连续曲线
	recLedger := doAppJSON(t, a, http.MethodGet, "/api/ledger/summary?mode=simulation&days=30", adminTok, nil)
	if recLedger.Code != http.StatusOK {
		t.Fatalf("账单汇总查询失败: %d %s", recLedger.Code, recLedger.Body.String())
	}
	var ledgerSum struct {
		DailyCurve []map[string]any `json:"daily_curve"`
	}
	_ = json.Unmarshal(recLedger.Body.Bytes(), &ledgerSum)
	if len(ledgerSum.DailyCurve) != 30 {
		t.Fatalf("账单近 30 天曲线应补零为 30 个点，实际=%d body=%s", len(ledgerSum.DailyCurve), recLedger.Body.String())
	}

	// 9. 导出并验证脱敏配置快照 + 拒绝未脱敏快照反向拦截 + 原子恢复
	recExport := doAppJSON(t, a, http.MethodGet, "/api/system/backup", adminTok, nil)
	if recExport.Code != http.StatusOK {
		t.Fatalf("导出脱敏备份失败: %d %s", recExport.Code, recExport.Body.String())
	}
	exportRaw := recExport.Body.String()
	if strings.Contains(exportRaw, "FAKE-ADMIN-E2E-PASSWORD-2026!") || strings.Contains(exportRaw, keyOut.RawKey) {
		t.Fatalf("脱敏备份绝不允许包含管理员口令或明文网关密钥")
	}
	var snap map[string]any
	if err := json.Unmarshal(recExport.Body.Bytes(), &snap); err != nil {
		t.Fatalf("解码备份快照失败: %v", err)
	}
	// 反向断言：合法结构但未脱敏快照（redacted=false）必须被业务层 400 拒收
	badSnap := make(map[string]any, len(snap))
	for k, v := range snap {
		badSnap[k] = v
	}
	badSnap["redacted"] = false
	if recBad := doAppJSON(t, a, http.MethodPost, "/api/system/backup", adminTok, badSnap); recBad.Code != http.StatusBadRequest {
		t.Fatalf("未脱敏快照应被 400 拦截，实际=%d body=%s", recBad.Code, recBad.Body.String())
	}
	// 正向原子恢复
	if recRestore := doAppJSON(t, a, http.MethodPost, "/api/system/backup", adminTok, snap); recRestore.Code != http.StatusOK {
		t.Fatalf("恢复合法脱敏备份失败: %d %s", recRestore.Code, recRestore.Body.String())
	}

	// 10. 停机防双重记账结算与级联下线验证（模拟 live 节点会话窗口内已被官方同步实扣 25 CU 全额覆盖 -> 必须 dedup_skipped=true、settled_cu=0 且级联下线部署）
	targetNodeID := llmDep.NodeID
	var targetAccountID string
	for _, n := range poolList.Items {
		if n.ID == targetNodeID {
			targetAccountID = n.AccountID
			break
		}
	}
	oneHourAgo := time.Now().UTC().Add(-1 * time.Hour).Format("2006-01-02T15:04:05Z")
	halfHourAgo := time.Now().UTC().Add(-30 * time.Minute).Format("2006-01-02T15:04:05Z")
	if _, err := a.Store.SQL.Exec(
		`UPDATE pool_nodes SET mode = 'live', colab_endpoint = '', created_at = ? WHERE id = ?`,
		oneHourAgo, targetNodeID,
	); err != nil {
		t.Fatalf("设置 live 防重扣测试节点状态失败: %v", err)
	}
	if _, err := a.Store.SQL.Exec(`
		INSERT INTO ledger_records (id, account_id, node_id, gpu_type, cu_consumed, duration_minutes, mode, note, created_at)
		VALUES ('led-sync-dedup-01', ?, ?, 'G4-Blackwell-96GB', 25.0, 60.0, 'live', '谷歌官方账单余额同步实扣：覆盖本会话全部燃耗', ?)
	`, targetAccountID, targetNodeID, halfHourAgo); err != nil {
		t.Fatalf("写入官方同步实扣对账流水失败: %v", err)
	}

	stopBody := map[string]any{
		"force":                true,
		"enforce_double_check": true,
		"reason":               "全链路集成测试收尾防重扣验证",
	}
	stopPath := "/api/pool/nodes/" + targetNodeID + "/stop"
	// 演练模式下跨模式停 live 真卡应被模式隔离防线拦截（409）。
	if recCross := doAppJSON(t, a, http.MethodPost, stopPath, adminTok, stopBody); recCross.Code != http.StatusConflict {
		t.Fatalf("演练模式下跨模式停 live 节点应返回 409，实际 %d body=%s", recCross.Code, recCross.Body.String())
	}
	// 切换至 live 运行模式后再验证缺失远端标识拦停与确认停机防重扣。
	if _, err := a.Store.SQL.Exec(
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('runtime_mode', '"live"', ?) ON CONFLICT(key) DO UPDATE SET value_json = '"live"', updated_at = excluded.updated_at`,
		core.UTCNowISO(),
	); err != nil {
		t.Fatalf("切换测试运行模式至 live 失败: %v", err)
	}
	if rec := doAppJSON(t, a, http.MethodPost, stopPath, adminTok, stopBody); rec.Code < 400 {
		t.Fatal("缺失远端标识不能确认停机")
	}
	if _, err := a.Store.SQL.Exec("UPDATE pool_nodes SET colab_endpoint = ? WHERE id = ?", "fixture-runtime", targetNodeID); err != nil {
		t.Fatal(err)
	}
	provider := confirmedRuntimeFixture{newColabRuntimeBridge(a.Store, a.Vault, a.Accounts, a.Tunnels)}
	a.Pool = pool.NewService(a.Store, a.Vault, a.Bus, a.Bus, core.ModeLive, provider)
	a.mountRoutes()
	recStop := doAppJSON(t, a, http.MethodPost, stopPath, adminTok, stopBody)
	if recStop.Code != http.StatusOK {
		t.Fatalf("停机释放节点失败: %d %s", recStop.Code, recStop.Body.String())
	}
	var stopRes struct {
		OK                  bool    `json:"ok"`
		VerifiedStopped     bool    `json:"verified_stopped"`
		SettledCU           float64 `json:"settled_cu"`
		AlreadySyncedCU     float64 `json:"already_synced_cu"`
		DedupSkipped        bool    `json:"dedup_skipped"`
		CascadedDeployments int     `json:"cascaded_deployments"`
	}
	_ = json.Unmarshal(recStop.Body.Bytes(), &stopRes)
	if !stopRes.OK || !stopRes.VerifiedStopped || !stopRes.DedupSkipped || stopRes.SettledCU != 0 || stopRes.AlreadySyncedCU < 25.0 || stopRes.CascadedDeployments < 1 {
		t.Fatalf("停机防重扣与级联下线结果异常: %+v raw=%s", stopRes, recStop.Body.String())
	}
}
