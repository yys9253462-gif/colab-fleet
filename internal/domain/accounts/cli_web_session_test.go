package accounts

import (
	"context"
	"errors"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestCLIWebLoginNetworkFailureStatusAndRetry(t *testing.T) {
	ctx := t.Context()
	svc, _, _, _ := newTestEnv(t, core.ModeLive)
	t.Cleanup(svc.Shutdown)
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)
	env, err := svc.startCLIEnvironment(ctx, "换证网络故障")
	if err != nil {
		t.Fatal(err)
	}
	dir, err := checkedCLIProfile(svc.settings.DataDir, env.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	const input = "fixture-network-code"
	writeCLIReply(t, dir, "web-login", input+"|timeout@example.invalid")
	if _, err := svc.StartCLIWebLogin(ctx, env.EnvironmentID, false); err != nil {
		t.Fatal(err)
	}
	_, err = svc.SubmitCLIWebLoginCode(ctx, env.EnvironmentID, input)
	if err == nil {
		t.Fatal("上游换证失败不能登记账号")
	}
	var response huma.StatusError
	if !errors.As(mapAccountError(err), &response) || response.GetStatus() != http.StatusBadGateway {
		t.Fatal("上游网络故障应返回 502，不能把输入有效的用户报为请求错误")
	}
	if !strings.Contains(err.Error(), "网络") || strings.Contains(err.Error(), input) || strings.Contains(err.Error(), "https://") {
		t.Fatal("上游失败应给出脱敏后的网络提示")
	}
	state, err := svc.cliEnvironmentStatus(ctx, env.EnvironmentID)
	if err != nil || state.Status != "pending" {
		t.Fatal("换证失败应结束旧进程并允许重新获取链接")
	}
}

func TestCLIWebLoginFullFlowRetryAndShutdown(t *testing.T) {
	ctx := context.Background()
	s, store, _, _ := newTestEnv(t, core.ModeLive)
	defer s.Shutdown()

	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_CLI_BIN", bin)

	// 1. 创建独立环境并注入交互式官方 CLI 夹具。
	env, err := s.startCLIEnvironment(ctx, "WebNativeA5")
	if err != nil {
		t.Fatalf("创建独立环境失败: %v", err)
	}
	dir, err := checkedCLIProfile(s.settings.DataDir, env.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dir, "web-login", "good-code-a5|a5@example.test")
	writeCLIReply(t, dir, "usage", "Current balance: 88.50 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dir, "sessions", "[colab] No active sessions found on server.")

	// 2. 启动网页托管授权，捕获真实格式的谷歌官方授权链接。
	started, err := s.StartCLIWebLogin(ctx, env.EnvironmentID, false)
	if err != nil {
		t.Fatalf("启动网页托管授权失败: %v", err)
	}
	if started.Status != "awaiting_code" || !strings.HasPrefix(started.AuthURL, "https://accounts.google.com/o/oauth2/auth?") || started.LoginRevision != 1 {
		t.Fatalf("启动响应异常: %+v", started)
	}

	// 3. 幂等重入：再次不强制重启地调用 StartCLIWebLogin 应复用同一个活跃进程和同一条链接。
	reused, err := s.StartCLIWebLogin(ctx, env.EnvironmentID, false)
	if err != nil {
		t.Fatalf("幂等复用失败: %v", err)
	}
	if reused.AuthURL != started.AuthURL || reused.LoginRevision != 1 {
		t.Fatalf("幂等复用未保持同一链接或序号: got=%+v want=%+v", reused, started)
	}

	// 4. 提交格式非法的授权码（含换行）：应直接 400 拒绝，且不杀死活着的官方进程。
	if _, err := s.SubmitCLIWebLoginCode(ctx, env.EnvironmentID, "bad\ncode"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("非法格式授权码应返回 ErrInvalidInput，实际: %v", err)
	}
	stillAlive, err := s.StartCLIWebLogin(ctx, env.EnvironmentID, false)
	if err != nil || stillAlive.LoginRevision != 1 {
		t.Fatalf("格式校验失败不应终止活着的授权进程: got=%+v err=%v", stillAlive, err)
	}

	// 5. 提交合法授权码（兼容完整回调链接格式）：自动换证 + 登记账号 + 同步余额。
	completed, err := s.SubmitCLIWebLoginCode(ctx, env.EnvironmentID, "https://sdk.cloud.google.com/applicationdefaultauthcode.html?code=good-code-a5")
	if err != nil {
		t.Fatalf("提交授权码完成绑定失败: %v", err)
	}
	if completed.Status != "registered" || completed.AccountID == "" || !strings.Contains(completed.Message, "已同步") {
		t.Fatalf("登记与同步结果异常: %+v", completed)
	}
	acc, err := s.GetAccount(ctx, completed.AccountID)
	if err != nil || !acc.CLIManaged || acc.CLIWebOAuth || !acc.CUBalanceReported || acc.CUBalance != 88.5 {
		t.Fatalf("登记账号元数据异常: acc=%+v err=%v", acc, err)
	}

	// 6. 错误授权码后自动归位重试 + 强制重生成链接。
	envRetry, err := s.startCLIEnvironment(ctx, "WebNativeRetry")
	if err != nil {
		t.Fatal(err)
	}
	dirRetry, err := checkedCLIProfile(s.settings.DataDir, envRetry.EnvironmentID)
	if err != nil {
		t.Fatal(err)
	}
	writeCLIReply(t, dirRetry, "web-login", "good-code-retry|retry@example.test")
	writeCLIReply(t, dirRetry, "usage", "Current balance: 12.00 compute units\nUsage rate: 0.00/hr\nActive assignments: 0")
	writeCLIReply(t, dirRetry, "sessions", "[colab] No active sessions found on server.")

	r1, err := s.StartCLIWebLogin(ctx, envRetry.EnvironmentID, false)
	if err != nil || r1.LoginRevision != 1 {
		t.Fatalf("首轮启动失败: %+v err=%v", r1, err)
	}
	if _, err := s.SubmitCLIWebLoginCode(ctx, envRetry.EnvironmentID, "wrong-code"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("错码提交应返回 ErrInvalidInput，实际: %v", err)
	}
	stAfterFail, err := s.cliEnvironmentStatus(ctx, envRetry.EnvironmentID)
	if err != nil || stAfterFail.Status != "pending" {
		t.Fatalf("错码失败后状态应恢复 pending，实际: %+v err=%v", stAfterFail, err)
	}

	// 错码恢复后再次获取链接，再测试 forceRestart 与 CancelCLIWebLogin。
	r2, err := s.StartCLIWebLogin(ctx, envRetry.EnvironmentID, false)
	if err != nil || r2.LoginRevision != 2 {
		t.Fatalf("错码后重新获取链接失败: %+v err=%v", r2, err)
	}
	r3, err := s.StartCLIWebLogin(ctx, envRetry.EnvironmentID, true)
	if err != nil || r3.LoginRevision != 3 {
		t.Fatalf("强制重生成链接应递增序号: %+v err=%v", r3, err)
	}
	cancelRes, err := s.CancelCLIWebLogin(ctx, envRetry.EnvironmentID)
	if err != nil || !cancelRes.OK {
		t.Fatalf("取消授权会话失败: %+v err=%v", cancelRes, err)
	}
	stAfterCancel, err := s.cliEnvironmentStatus(ctx, envRetry.EnvironmentID)
	if err != nil || stAfterCancel.Status != "pending" {
		t.Fatalf("取消后状态应回到 pending: %+v err=%v", stAfterCancel, err)
	}

	// 7. 模拟上次崩溃遗留无主 authenticating 僵尸态，验证 StartCLIWebLogin 可自动自愈接管。
	if _, err := store.SQL.ExecContext(ctx, "UPDATE cli_account_environments SET result_status='authenticating' WHERE id=?", envRetry.EnvironmentID); err != nil {
		t.Fatal(err)
	}
	r4, err := s.StartCLIWebLogin(ctx, envRetry.EnvironmentID, false)
	if err != nil || r4.Status != "awaiting_code" || r4.LoginRevision != 4 {
		t.Fatalf("无主 authenticating 僵尸态未能自动自愈: %+v err=%v", r4, err)
	}
	// 验证 Shutdown 立刻清理全部活跃进程并恢复状态。
	s.Shutdown()
	stAfterShutdown, err := s.cliEnvironmentStatus(ctx, envRetry.EnvironmentID)
	if err != nil || stAfterShutdown.Status != "pending" {
		t.Fatalf("Shutdown 后状态应归位 pending: %+v err=%v", stAfterShutdown, err)
	}

	// 8. 过期环境拒绝启动。
	s.clock = func() time.Time { return time.Now().Add(time.Hour) }
	if _, err := s.StartCLIWebLogin(ctx, envRetry.EnvironmentID, false); !errors.Is(err, ErrConflict) {
		t.Fatalf("过期环境应被拒绝，实际: %v", err)
	}
}
