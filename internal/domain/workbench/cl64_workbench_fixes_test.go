// 本文件为 CL64 工作台增量补修的回归测试，覆盖 B08-03、B08-07 与 B08-12。
package workbench

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestCL64B0803WorkbenchRedactsExtendedEnvAndStrictDollarPlaceholder(t *testing.T) {
	raw := strings.Join([]string{
		"COLAB_NEXUS_MASTER_KEY=FAKE-MASTER-KEY-0001",
		"COLAB_NEXUS_ADMIN_PASSWORD=FAKE-ADMIN-PASS-0002",
		"AWS_SECRET_ACCESS_KEY=FAKE-AWS-SEC-0003",
		"WANDB_API_KEY=FAKE-WANDB-0004",
		"TELEGRAM_BOT_TOKEN=123456:FAKE-TG-BOT-0005",
		"POSTGRES_PASSWORD=FAKE-PG-PASS-0006",
		"DB_PASSWORD=FAKE-DB-PASS-0007",
		"REDIS_PASSWORD=FAKE-REDIS-PASS-0008",
		"DEEPSEEK_API_KEY=FAKE-DS-KEY-0009",
		"GEMINI_API_KEY=FAKE-GM-KEY-0010",
		"CF_API_TOKEN=FAKE-CF-TOK-0011",
		`API_KEY=$ecret123`,
		`PASSWORD=$2b$10$FakeBcryptHashValueForTestOnly`,
		`HF_TOKEN='$LITERAL_SINGLE_QUOTE'`,
	}, "\n")

	masked := redactWorkbenchHistoryText(raw)
	for _, leaked := range []string{
		"FAKE-MASTER-KEY-0001",
		"FAKE-ADMIN-PASS-0002",
		"FAKE-AWS-SEC-0003",
		"FAKE-WANDB-0004",
		"FAKE-TG-BOT-0005",
		"FAKE-PG-PASS-0006",
		"FAKE-DB-PASS-0007",
		"FAKE-REDIS-PASS-0008",
		"FAKE-DS-KEY-0009",
		"FAKE-GM-KEY-0010",
		"FAKE-CF-TOK-0011",
		"$ecret123",
		"FakeBcryptHashValueForTestOnly",
		"$LITERAL_SINGLE_QUOTE",
	} {
		if strings.Contains(masked, leaked) {
			t.Fatalf("B08-03 漏脱敏敏感凭据 %q\n脱敏结果:\n%s", leaked, masked)
		}
	}

	// 合法大写环境变量引用与空默认值展开、以及明确的非凭据词元配置键必须保留，避免误伤正常脚本。
	benign := strings.Join([]string{
		`HF_TOKEN="$HF_TOKEN"`,
		`API_KEY="${API_KEY:-}"`,
		`CF_API_TOKEN=${CF_API_TOKEN-}`,
		`PUBLIC_KEY=ssh-ed25519-pub-demo`,
		`MAX_TOKENS=4096`,
		`TOKEN_LIMIT=8192`,
		`TOKEN_TYPE=bearer`,
		`TOKEN_COUNT=128`,
		`EOS_TOKEN=2`,
	}, "\n")
	gotBenign := redactWorkbenchHistoryText(benign)
	if gotBenign != benign {
		t.Fatalf("B08-03 误伤合法环境变量占位或非凭据配置键:\n期望:\n%s\n实际:\n%s", benign, gotBenign)
	}
}

func TestCL64B0807WorkbenchHistoryByteAlignedLimitsAndBoundaryRedaction(t *testing.T) {
	ctx := t.Context()
	// 1. 落库上限须与查询上限严格对齐（stdout <= 32 KiB, stderr <= 16 KiB），先脱敏再按字节截断。
	longOut := strings.Repeat("中", 20000) + "\nDEEPSEEK_API_KEY=FAKE-TAIL-DS-0001"
	longErr := strings.Repeat("错", 10000) + "\nPOSTGRES_PASSWORD=FAKE-TAIL-PG-0002"
	execStub := NodeExecutorFunc(func(_ context.Context, _ NodeTarget, _, _ string, _ time.Duration) (ExecOutput, error) {
		return ExecOutput{ExitCode: 0, Stdout: longOut, Stderr: longErr}, nil
	})
	store, _, svc, _, _ := newR45TestEnv(t, core.ModeLive, execStub)

	if _, err := svc.ExecCode(ctx, "node-r45-a", ExecRequest{Language: "bash", Code: "echo test"}); err != nil {
		t.Fatalf("ExecCode 失败: %v", err)
	}

	var storedOut, storedErr string
	if err := store.SQL.QueryRowContext(ctx,
		`SELECT stdout, stderr FROM workbench_executions WHERE node_id='node-r45-a' ORDER BY created_at DESC, id DESC LIMIT 1`,
	).Scan(&storedOut, &storedErr); err != nil {
		t.Fatalf("查询落库记录失败: %v", err)
	}
	if len(storedOut) > workbenchHistoryMaxStdoutBytes {
		t.Fatalf("B08-07 落库 stdout 字节数超限: got=%d max=%d", len(storedOut), workbenchHistoryMaxStdoutBytes)
	}
	if len(storedErr) > workbenchHistoryMaxStderrBytes {
		t.Fatalf("B08-07 落库 stderr 字节数超限: got=%d max=%d", len(storedErr), workbenchHistoryMaxStderrBytes)
	}
	if !utf8.ValidString(storedOut) || !utf8.ValidString(storedErr) {
		t.Fatalf("B08-07 按字节截断后产生非法 UTF-8 序列")
	}
	if strings.Contains(storedOut+storedErr, "FAKE-TAIL-") {
		t.Fatalf("B08-07 落库残留明文凭据")
	}

	// 2. 模拟升级前遗留的老数据：跨 32768 字节边界摆放完整 JWT，验证 ListExecHistory 读取时不会被 SQL 切半漏脱敏。
	legacyJWT := "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9.eyJzdWIiOiJGQUtFLUxFR0FDWS1KV1QtMDAxIn0.FAKE_SIG_BOUNDARY_9999"
	legacyStdout := strings.Repeat("a", (32<<10)-50) + " " + legacyJWT + "\ntail"
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO workbench_executions (id, node_id, language, code, exit_code, stdout, stderr, duration_ms, mode, created_at)
		VALUES ('wbe-cl64-legacy', 'node-r45-a', 'bash', 'echo legacy', 0, ?, '', 1, 'live', '2099-01-01T00:00:00Z')
	`, legacyStdout); err != nil {
		t.Fatalf("插入老数据失败: %v", err)
	}
	hist, err := svc.ListExecHistory(ctx, "node-r45-a", 5)
	if err != nil {
		t.Fatalf("ListExecHistory 失败: %v", err)
	}
	if len(hist) == 0 || hist[0].ID != "wbe-cl64-legacy" {
		t.Fatalf("未查到老数据记录: %+v", hist)
	}
	if strings.Contains(hist[0].Stdout, "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9") || strings.Contains(hist[0].Stdout, "FAKE_SIG_BOUNDARY") {
		t.Fatalf("B08-07 老数据跨 32 KiB 边界的 JWT 被切半漏脱敏: tail=%q", hist[0].Stdout[len(hist[0].Stdout)-120:])
	}
	if !strings.Contains(hist[0].Stdout, "[已脱敏]") {
		t.Fatalf("B08-07 老数据跨边界 JWT 应被完整替换为 [已脱敏]")
	}
}

func TestCL64B0812WSOriginBlocksHTTPDowngradeWhenPublicBaseURLIsHTTPS(t *testing.T) {
	// 反代终止 TLS 后以明文 HTTP 回源且未开启 TrustProxyHeaders 时，
	// 只要 PublicBaseURL 为同主机 https://，就必须拦截明文 Origin: http://<host> 降级连接。
	svc := NewService(nil, WithOriginSettings(core.Settings{
		PublicBaseURL:     "https://panel.example.com",
		TrustProxyHeaders: false,
	}))

	reqPlain := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-1", nil)
	reqPlain.Host = "panel.example.com"
	reqPlain.Header.Set("Origin", "http://panel.example.com")
	if _, allowed := svc.validateWSOrigin(reqPlain); allowed {
		t.Fatalf("B08-12 PublicBaseURL 为 https://panel.example.com 时必须拦截明文 http://panel.example.com Origin")
	}

	reqHTTPS := httptest.NewRequest(http.MethodGet, "http://panel.example.com/api/workbench/ws/node-1", nil)
	reqHTTPS.Host = "panel.example.com"
	reqHTTPS.Header.Set("Origin", "https://panel.example.com")
	if pats, allowed := svc.validateWSOrigin(reqHTTPS); !allowed || len(pats) != 1 {
		t.Fatalf("B08-12 合法 https://panel.example.com Origin 应放行，实际 allowed=%v pats=%v", allowed, pats)
	}

	// 内网其它明文主机（非 PublicBaseURL 主机）在直连 HTTP 时保持兼容，不受误拦。
	reqLocal := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/workbench/ws/node-1", nil)
	reqLocal.Host = "127.0.0.1:8080"
	reqLocal.Header.Set("Origin", "http://127.0.0.1:8080")
	if _, allowed := svc.validateWSOrigin(reqLocal); !allowed {
		t.Fatalf("B08-12 非 PublicBaseURL 主机的本地 HTTP 同源连接应放行")
	}
}
