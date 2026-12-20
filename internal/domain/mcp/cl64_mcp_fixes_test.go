package mcp

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestCL64_B08_04_OverflowChannelIsolatesFakeKeysAndPreservesVerified(t *testing.T) {
	l := newAnonAuthRateLimiter(60)
	now := time.Now()
	l.nowFn = func() time.Time { return now }

	// 填满 1024 个活跃封禁来源
	for i := 0; i < maxUnauthAuditTrackedIPs; i++ {
		ip := fmt.Sprintf("198.51.%d.%d", (i/250)+1, (i%250)+1)
		l.perIP[ip] = anonAuthBucket{windowStart: now, count: 60}
	}

	// 攻击者从网段 A（203.0.113.0/24）用伪造 sk-nexus-* 刷满 20 次失败
	for i := 0; i < 20; i++ {
		ok, _, rel := l.acquireWithKeyHint(fmt.Sprintf("203.0.113.%d", i+1), true)
		if ok {
			rel(true)
		}
	}

	// 1) 来自不同网段 B（192.0.2.50）的合法新来源智能体绝不能被网段 A 伪造密钥饿死！
	okB, retryB, relB := l.acquireWithKeyHint("192.0.2.50", true)
	if !okB {
		t.Fatalf("网段 A 伪造 sk-nexus-* 失败刷满后误饿死了网段 B 的合法智能体！retry=%d", retryB)
	}
	relB(false)

	// 2) 即使同处被攻击网段 A，只要该密钥近期通过鉴权命中 60s 正缓存，仍必须直通放行不被同网段伪造密钥波及！
	const legitKey = "sk-nexus-FAKE-VERIFIED-KEY-0001"
	l.recordVerifiedKey(legitKey)
	okVerified, retryV, relV := l.acquireForKey("203.0.113.200", legitKey)
	if !okVerified {
		t.Fatalf("命中 60s 已验证密钥正缓存的合法智能体被同网段伪造密钥溢出计数饿死！retry=%d", retryV)
	}
	relV(false)
}

func TestCL64_B08_09_AllTrustedXFFDoesNotFallbackToXRealIP(t *testing.T) {
	settings := core.Settings{TrustProxyHeaders: true}
	req := httptest.NewRequest(http.MethodPost, "/mcp", nil)
	req.RemoteAddr = "127.0.0.1:44321"
	// X-Forwarded-For 非空且全为可信代理，同时携带客户端伪造的 X-Real-IP
	req.Header.Set("X-Forwarded-For", "127.0.0.1, ::1")
	req.Header.Set("X-Real-IP", "203.0.113.99")

	got := extractMCPClientSource(req, settings)
	if got != "127.0.0.1" {
		t.Fatalf("全可信 X-Forwarded-For 不得跌落采信未清洗的 X-Real-IP：期望 127.0.0.1，实际 %q", got)
	}
}

func TestCL64_B08_10_MCP403DoesNotPolluteIPAndHolderMax64(t *testing.T) {
	t.Run("已识别密钥403作用域不足不得连坐封禁共享NAT出口IP", func(t *testing.T) {
		ctx := t.Context()
		store, err := db.Open(ctx, filepath.Join(t.TempDir(), "cl64_mcp_403.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = store.Close() })

		const keyWrongScope = "sk-nexus-FAKE-CHAT-ONLY-KEY-0001"
		const keyGoodMCP = "sk-nexus-FAKE-GOOD-MCP-KEY-0002"
		svc := NewService(
			store,
			WithDefaultMode(core.ModeSimulation),
			WithScopedKeyVerifier(func(_ context.Context, rawKey string) (string, bool, int, error) {
				switch rawKey {
				case keyWrongScope:
					return "kid-chat-only", false, http.StatusForbidden, fmt.Errorf("密钥缺少 mcp 作用域")
				case keyGoodMCP:
					return "kid-mcp-ok", false, http.StatusOK, nil
				default:
					return "", false, http.StatusUnauthorized, fmt.Errorf("无效密钥")
				}
			}),
		)
		r := chi.NewRouter()
		MountMCP(r, svc)

		// 同 NAT 出口 198.51.100.77 上，缺作用域的 chat 密钥连发 65 次触发 403
		for i := 0; i < 65; i++ {
			req := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.RemoteAddr = "198.51.100.77:51000"
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Authorization", "Bearer "+keyWrongScope)
			rec := httptest.NewRecorder()
			r.ServeHTTP(rec, req)
			if rec.Code != http.StatusForbidden && rec.Code != http.StatusTooManyRequests {
				t.Fatalf("第 %d 次低权限密钥预期 403/429，实际 %d", i+1, rec.Code)
			}
		}

		// 同 NAT 出口下另一把合法 MCP 密钥必须仍返回 200，绝不被连坐封禁 IP！
		goodReq := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":2,"method":"ping"}`))
		goodReq.RemoteAddr = "198.51.100.77:51001"
		goodReq.Header.Set("Content-Type", "application/json")
		goodReq.Header.Set("Authorization", "Bearer "+keyGoodMCP)
		goodRec := httptest.NewRecorder()
		r.ServeHTTP(goodRec, goodReq)
		if goodRec.Code != http.StatusOK {
			t.Fatalf("已识别密钥的 403 污染了共享 NAT 出口 IP 封禁桶，导致合法 MCP 密钥被误杀：code=%d body=%s", goodRec.Code, goodRec.Body.String())
		}
	})

	t.Run("holder参数Schema上限统一收窄为64字符对齐后端校验", func(t *testing.T) {
		over65 := strings.Repeat("a", 65)
		ok64 := strings.Repeat("a", 64)
		for _, tool := range []string{"claim_or_race_gpu", "unlock_node", "release_node"} {
			argsOver := map[string]any{"holder": over65}
			argsOK := map[string]any{"holder": ok64}
			if tool != "claim_or_race_gpu" {
				argsOver["node_id"] = "node-1"
				argsOK["node_id"] = "node-1"
			}
			if err := validateToolArguments(tool, argsOver); err == nil {
				t.Fatalf("工具 %s 的 holder 传 65 字符应被 Schema 拒绝，实际放行", tool)
			}
			if err := validateToolArguments(tool, argsOK); err != nil {
				t.Fatalf("工具 %s 的 holder 传 64 字符应放行，实际报错：%v", tool, err)
			}
		}
	})
}
