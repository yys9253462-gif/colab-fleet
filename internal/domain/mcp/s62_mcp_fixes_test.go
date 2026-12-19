package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestS62MCPProxyHeadersTripleBugAndForwardedProto 验证 R2-P2-1 与 R2-P2-3(协议头)：
// 1. X-Forwarded-For 含尾随空段（如 "203.0.113.10,"）跳过空段正确提取客户端 IP，不误退回 peer；
// 2. X-Forwarded-For 全空时安全回退 X-Real-IP（支持多值与逗号）；
// 3. 兼容带端口的 IPv4:port 与 [IPv6]:port 代理跳点格式；
// 4. 多级代理 X-Forwarded-Proto 取最右非空协议段。
func TestS62MCPProxyHeadersTripleBugAndForwardedProto(t *testing.T) {
	settings := core.Settings{
		TrustProxyHeaders: true,
		TrustedProxies:    []string{"127.0.0.1", "10.0.0.1"},
	}
	cases := []struct {
		name string
		xff  []string
		xri  []string
		want string
	}{
		{
			name: "尾随空段跳过",
			xff:  []string{"203.0.113.10, "},
			want: "203.0.113.10",
		},
		{
			name: "全空XFF回退X-Real-IP",
			xff:  []string{" , "},
			xri:  []string{"198.51.100.20"},
			want: "198.51.100.20",
		},
		{
			name: "XFF带端口IPv4剥离端口",
			xff:  []string{"203.0.113.55:44321, 10.0.0.1:8080"},
			want: "203.0.113.55",
		},
		{
			name: "XFF带端口IPv6剥离端口",
			xff:  []string{"[2001:db8::42]:50000, 10.0.0.1"},
			want: "2001:db8::42",
		},
		{
			name: "多值X-Real-IP从右向左取首个非可信IP",
			xri:  []string{"198.51.100.1", "198.51.100.99:1234, 10.0.0.1"},
			want: "198.51.100.99",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
			req.RemoteAddr = "127.0.0.1:12345"
			for _, v := range tc.xff {
				req.Header.Add("X-Forwarded-For", v)
			}
			for _, v := range tc.xri {
				req.Header.Add("X-Real-IP", v)
			}
			if got := extractMCPClientSource(req, settings); got != tc.want {
				t.Fatalf("extractMCPClientSource 期望 %q，实际 %q", tc.want, got)
			}
		})
	}

	// 验证多级 X-Forwarded-Proto 取最右非空段（防止客户端伪造前置 http 覆盖后端可信反代追加的 https）。
	store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "mcp_proto.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := core.UTCNowISO()
	_, _ = store.SQL.Exec(`INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at) VALUES ('n-p1','卡','colab','T4',16,'running','live',?,?,?)`, now, now, now)
	_, _ = store.SQL.Exec(`INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, model_name, gateway_protocol, status, mode, created_at) VALUES ('d-p1','r1','配方','n-p1','m1','openai-chat','running','live',?)`, now)
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithOriginSettings(settings))
	r := chi.NewRouter()
	MountMCP(r, svc)
	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"list_models","arguments":{}}}`))
	req.Host = "panel.example.test"
	req.RemoteAddr = "127.0.0.1:12345"
	req.Header.Add("X-Forwarded-Proto", "http")
	req.Header.Add("X-Forwarded-Proto", " , https , ")
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if !strings.Contains(rec.Body.String(), "https://panel.example.test/v1/chat/completions") {
		t.Fatalf("多级 X-Forwarded-Proto 未取最右非空协议段 https，body=%s", rec.Body.String())
	}
}

// TestS62MCPResponseBodyHardCapAndCachedSchema 验证 R2-P2-2 与 OPT-6：
// 1. exec_code 等工具超大输出施加硬体积上限，防止双份序列化致控制面 OOM；
// 2. 静态 ToolsSchema 缓存不因调用方修改返回切片而污染内部参数校验。
func TestS62MCPResponseBodyHardCapAndCachedSchema(t *testing.T) {
	huge := strings.Repeat("日志行测试内容ABCD0123456789\n", 180_000) // ~5.4 MB
	svc := NewService(nil, WithCodeRunner(func(_ context.Context, _, _, _ string, _ int) (map[string]any, error) {
		return map[string]any{
			"exit_code": 0,
			"stdout":    huge,
			"stderr":    huge,
		}, nil
	}))
	r := chi.NewRouter()
	MountMCP(r, svc)

	req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":62,"method":"tools/call","params":{"name":"exec_code","arguments":{"node_id":"n1","code":"cat big.log"}}}`))
	rec := httptest.NewRecorder()
	r.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /mcp 失败：HTTP %d", rec.Code)
	}
	const maxAllowed = 2 * 1024 * 1024
	if rec.Body.Len() > maxAllowed {
		t.Fatalf("MCP 响应体超出硬上限：len=%d > max=%d", rec.Body.Len(), maxAllowed)
	}
	var parsed struct {
		Result struct {
			IsError           bool           `json:"isError"`
			StructuredContent map[string]any `json:"structuredContent"`
		} `json:"result"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("响应体应保持合法 JSON：%v", err)
	}
	if trunc, _ := parsed.Result.StructuredContent["truncated"].(bool); !trunc {
		t.Fatalf("超大输出被截断后应标注 truncated=true，实际：%v", parsed.Result.StructuredContent["truncated"])
	}

	// 验证外部修改 ToolsSchema() 返回值不影响内部缓存校验。
	tools := ToolsSchema()
	tools[0].Name = "corrupted_name"
	if err := validateToolArguments("pool_overview", map[string]any{"unexpected": 1}); err == nil {
		t.Fatal("外部修改 ToolsSchema() 返回切片污染了内部校验缓存")
	}
}

// TestS62MCPErrorAndHeaderRedaction 验证 P2-14 与 R2-P2-3：
// 1. 带字面 @ 口令的连接串完整掩码至最后一个 @，不漏后半段；
// 2. JSON 转义引号 \" 不提前截断口令掩码；
// 3. 补齐 X-API-Key / X-Goog-Colab-Token / Set-Cookie / Proxy-Authorization 脱敏；
// 4. sanitizePublicAuthError 复用完整数据库错误词表拦截 pgx / sqlstate / deadlock。
func TestS62MCPErrorAndHeaderRedaction(t *testing.T) {
	samples := []struct {
		name      string
		raw       string
		forbidden string
	}{
		{
			name:      "连接串密码含字面@",
			raw:       "dial postgres://admin:p@ssword_tail@db.internal:5432/app failed",
			forbidden: "ssword_tail",
		},
		{
			name:      "JSON转义引号密码",
			raw:       `upstream error: {"password":"abc\"REAL_SECRET_TAIL_99"}`,
			forbidden: "REAL_SECRET_TAIL_99",
		},
		{
			name:      "X-API-Key头",
			raw:       "header X-API-Key: FAKE-XAPI-SECRET-111 failed",
			forbidden: "FAKE-XAPI-SECRET-111",
		},
		{
			name:      "X-Goog-Colab-Token头",
			raw:       "header X-Goog-Colab-Token: FAKE-COLAB-SECRET-222 failed",
			forbidden: "FAKE-COLAB-SECRET-222",
		},
		{
			name:      "Set-Cookie头",
			raw:       "Set-Cookie: session=FAKE-SETCOOKIE-333; HttpOnly; Secure",
			forbidden: "FAKE-SETCOOKIE-333",
		},
		{
			name:      "Proxy-Authorization头",
			raw:       "Proxy-Authorization: Basic RmFrZTpQYXNzMTIzNDU=",
			forbidden: "RmFrZTpQYXNzMTIzNDU=",
		},
	}
	for _, tc := range samples {
		t.Run(tc.name, func(t *testing.T) {
			got := redactSensitiveErrorText(tc.raw)
			if strings.Contains(got, tc.forbidden) {
				t.Fatalf("脱敏失败，残留明文 %q：%s", tc.forbidden, got)
			}
		})
	}

	for _, dbErr := range []string{
		"pgx: failed to acquire conn",
		"ERROR: deadlock detected (SQLSTATE 40P01)",
		"FATAL: remaining connection slots are reserved",
		"no such column: foo",
	} {
		got := sanitizePublicAuthError(http.StatusUnauthorized, dbErr)
		if got != "网关鉴权存储暂不可用，请稍后重试" {
			t.Errorf("sanitizePublicAuthError 未拦截数据库特征 %q，实际返回 %q", dbErr, got)
		}
	}
}

// TestS62MCPAnonRateLimit503AuditReadToolsAndWriteArgs 验证 P2-11、P2-12、P2-13、P2-15 与 R2-OPT-4：
// 1. 1024 匿名封禁桶满表时，全新合法来源携带有效 sk-nexus- 密钥不被饿死（匿名探测仍 429）；
// 2. 503 鉴权存储故障纳入匿名采样与非阻塞闸门保护；
// 3. list_accounts 保留截断前真实 total 并返回 truncated；list_nodes 默认排除 72h 留痕停机云卡并返回 verified_stopped；
// 4. 写工具枚举纯空白串报错；min_vram_gb 补齐 Schema 上下限；字符串字段校验 maxLength；
// 5. 无 id 通知帧审计标签带 notification: 前缀。
func TestS62MCPAnonRateLimit503AuditReadToolsAndWriteArgs(t *testing.T) {
	ctx := t.Context()

	t.Run("全封禁1024桶不饿死新来源有效sk-nexus密钥", func(t *testing.T) {
		now := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		svc := NewService(
			nil,
			WithOriginSettings(core.Settings{
				TrustProxyHeaders: true,
				TrustedProxies:    []string{"127.0.0.1"},
			}),
			WithAnonAuthRateLimit(2),
			WithScopedKeyVerifier(func(_ context.Context, rawKey string) (string, bool, int, error) {
				if rawKey == "sk-nexus-FAKE-LEGIT-KEY-2026" {
					return "key-legit", true, http.StatusOK, nil
				}
				return "", false, http.StatusUnauthorized, errors.New("无效密钥")
			}),
		)
		svc.anonAuthLimiter.nowFn = func() time.Time { return now }
		for i := 0; i < maxUnauthAuditTrackedIPs; i++ {
			ip := fmt.Sprintf("172.18.%d.%d", i/250, (i%250)+1)
			for range 2 {
				ok, _, rel := svc.anonAuthLimiter.acquire(ip)
				if !ok {
					t.Fatalf("填充第 %d 封禁桶失败", i)
				}
				rel(true)
			}
		}

		r := chi.NewRouter()
		MountMCP(r, svc)

		// 新来源无密钥探测仍须被 429 拦截。
		anonReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		anonReq.RemoteAddr = "127.0.0.1:1111"
		anonReq.Header.Set("X-Forwarded-For", "203.0.113.88")
		anonRec := httptest.NewRecorder()
		r.ServeHTTP(anonRec, anonReq)
		if anonRec.Code != http.StatusTooManyRequests {
			t.Fatalf("满封禁表时新匿名源应返 429，实际 %d", anonRec.Code)
		}

		// 新来源携带合法 sk-nexus- 密钥必须成功放行 200。
		legitReq := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
		legitReq.RemoteAddr = "127.0.0.1:1112"
		legitReq.Header.Set("X-Forwarded-For", "203.0.113.99")
		legitReq.Header.Set("Authorization", "Bearer sk-nexus-FAKE-LEGIT-KEY-2026")
		legitRec := httptest.NewRecorder()
		r.ServeHTTP(legitRec, legitReq)
		if legitRec.Code != http.StatusOK {
			t.Fatalf("满封禁表时新来源携带有效 sk-nexus 密钥不应被饿死，期望 200，实际 %d body=%s", legitRec.Code, legitRec.Body.String())
		}
	})

	t.Run("503鉴权存储故障纳入采样与非阻塞保护", func(t *testing.T) {
		var auditCount atomic.Int32
		svc := NewService(nil, WithRequestLogger(func(context.Context, string, string, int, int64, string) {
			auditCount.Add(1)
		}))
		for range 20 {
			svc.recordMCPAuditWithSource(ctx, "203.0.113.7", "", "mcp.auth", http.StatusServiceUnavailable, 2, "存储暂不可用")
		}
		if got := auditCount.Load(); got > maxUnauthAuditPerIPPerWindow {
			t.Fatalf("503 鉴权故障未进入采样限流，20 次故障全部写入 %d 条审计", got)
		}
	})

	t.Run("list_accounts真实总数与list_nodes留痕过滤", func(t *testing.T) {
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "mcp_s62.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		defer store.Close()
		now := core.UTCNowISO()
		for i := 0; i < 205; i++ {
			id := fmt.Sprintf("acc-%03d", i)
			if _, err := store.SQL.ExecContext(ctx,
				`INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at)
				 VALUES (?, ?, ?, 'pro', 'compute', 'active', 'FAKE', ?, 100, 0, ?, ?)`,
				id, id, id+"@example.test", float64(i), now, now); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := store.SQL.ExecContext(ctx,
			`INSERT INTO pool_nodes (id, name, source_type, account_id, gpu_type, vram_total_gb, vram_used_gb, gpu_util_percent, cu_per_hour, status, verified_stopped, lock_holder, mode, last_heartbeat_at, created_at, updated_at)
			 VALUES
			   ('n-live-1', '在线卡', 'colab', 'acc-001', 'L4-24GB', 24, 2, 10, 1.97, 'running', 0, '', 'live', ?, ?, ?),
			   ('n-ret-1',  '留痕停卡', 'colab', 'acc-001', 'T4-16GB', 16, 0, 0, 1.2, 'stopped', 1, '', 'live', ?, ?, ?),
			   ('n-ssh-1',  '自有停卡', 'ssh', NULL, 'RTX-4090', 24, 0, 0, 0, 'stopped', 1, '', 'live', ?, ?, ?)`,
			now, now, now, now, now, now, now, now, now); err != nil {
			t.Fatal(err)
		}
		svc := NewService(store, WithDefaultMode(core.ModeLive))
		accRes, err := svc.toolListAccounts(ctx, map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		if accRes["total"] != 200 || accRes["total_accounts"] != 205 {
			t.Fatalf("list_accounts 应兼容 total=200 且返回截断前真实总数 total_accounts=205，实际 total=%v total_accounts=%v", accRes["total"], accRes["total_accounts"])
		}
		if trunc, _ := accRes["truncated"].(bool); !trunc {
			t.Fatalf("list_accounts 截断时应返回 truncated=true，实际 %v", accRes["truncated"])
		}

		nodeRes, err := svc.toolListNodes(ctx, map[string]any{})
		if err != nil {
			t.Fatal(err)
		}
		if nodeRes["total"] != int64(2) {
			t.Fatalf("list_nodes 默认应排除 72h 留痕停机云卡（期望 total=2，与 pool_overview 一致），实际 %v", nodeRes["total"])
		}
		items := nodeRes["items"].([]map[string]any)
		for _, it := range items {
			if _, hasVS := it["verified_stopped"]; !hasVS {
				t.Fatalf("list_nodes 返回节点缺少 verified_stopped 字段：%v", it)
			}
		}
	})

	t.Run("写工具纯空白枚举拒收与Schema上下限及通知审计前缀", func(t *testing.T) {
		if err := validateToolArguments("exec_code", map[string]any{"node_id": "n1", "code": "ls", "language": "   "}); err == nil {
			t.Fatal("写工具可选枚举字段传纯空白串应显式报错，不得静默删除")
		}
		// 确认 min_vram_gb Schema 补齐上限与下限声明。
		var foundClaim bool
		for _, tool := range ToolsSchema() {
			if tool.Name == "claim_or_race_gpu" {
				foundClaim = true
				props := tool.InputSchema["properties"].(map[string]any)
				vram := props["min_vram_gb"].(map[string]any)
				if _, hasMax := vram["maximum"]; !hasMax {
					t.Fatal("claim_or_race_gpu.min_vram_gb Schema 缺少 maximum 声明")
				}
			}
		}
		if !foundClaim {
			t.Fatal("未找到 claim_or_race_gpu Schema")
		}
		// 确认 matchesArgument 拦截超长字符串字段。
		if err := validateToolArguments("unlock_node", map[string]any{
			"node_id": "n1",
			"holder":  strings.Repeat("h", 300),
		}); err == nil {
			t.Fatal("超长 holder 字符串未被 Schema maxLength 拦截")
		}

		// 确认无 id 通知帧在审计方法标签中带有 notification: 前缀。
		var loggedMethod string
		svc := NewService(nil, WithRequestLogger(func(_ context.Context, _ string, method string, _ int, _ int64, _ string) {
			loggedMethod = method
		}))
		r := chi.NewRouter()
		MountMCP(r, svc)
		req := httptest.NewRequest(http.MethodPost, "/mcp", bytes.NewBufferString(`{"jsonrpc":"2.0","method":"tools/call","params":{"name":"exec_code","arguments":{"node_id":"n1","code":"ls"}}}`))
		rec := httptest.NewRecorder()
		r.ServeHTTP(rec, req)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("无 id 通知帧应返 202，实际 %d", rec.Code)
		}
		if !strings.HasPrefix(loggedMethod, "notification:") {
			t.Fatalf("无 id 通知帧审计标签应带 notification: 前缀，实际 %q", loggedMethod)
		}
	})
}
