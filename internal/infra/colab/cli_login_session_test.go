package colab

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const fixtureOfficialAuthURL = "https://accounts.google.com/o/oauth2/auth?response_type=code&client_id=764086051850-fixture.apps.googleusercontent.com&redirect_uri=https%3A%2F%2Fsdk.cloud.google.com%2Fapplicationdefaultauthcode.html&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcolaboratory&state=fixture-state&access_type=offline&code_challenge=abc123XYZ_fixture_challenge_value_01234567890&code_challenge_method=S256&token_usage=remote"

func runProfileCLIWebLoginFixture(dir, mode string) int {
	switch mode {
	case "pipe-cached", "pipe-success", "pipe-rejected", "pipe-cancel", "pipe-close":
		return runInheritedLoginFixture(dir, mode)
	case "phishing":
		fmt.Fprintln(os.Stderr, "Go to the following link in your browser:")
		fmt.Fprintln(os.Stderr, "https://evil.example.invalid/o/oauth2/auth?response_type=code&client_id=x&redirect_uri=https%3A%2F%2Fevil.example.invalid&scope=openid")
		return 1
	case "interactive":
		fmt.Fprintln(os.Stderr, "Go to the following link in your browser:")
		fmt.Fprintln(os.Stderr)
		fmt.Fprintln(os.Stderr, "    "+fixtureOfficialAuthURL)
		fmt.Fprintln(os.Stderr)
		fmt.Fprint(os.Stderr, "Enter the authorization code: ")
		reader := bufio.NewReader(os.Stdin)
		line, err := reader.ReadString('\n')
		code := strings.TrimSpace(line)
		if err != nil && code == "" {
			fmt.Fprintln(os.Stderr, "EOF reading authorization code")
			return 1
		}
		if code != "valid-fixture-code" {
			fmt.Fprintln(os.Stderr, "oauth2 error: invalid_grant (Malformed auth code)")
			return 1
		}
		// 授权成功后移除交互标记，模拟凭据落盘，后续 whoami 直接返回已登录身份。
		_ = os.Remove(filepath.Join(dir, "fixture-web-login"))
		fmt.Println("Email:  webcli@example.invalid\nScopes: openid https://www.googleapis.com/auth/userinfo.email https://www.googleapis.com/auth/colaboratory")
		return 0
	default:
		return 2
	}
}

func TestExtractOfficialCLIAuthURLAndCode(t *testing.T) {
	urlOut, ok := ExtractOfficialCLIAuthURL("Go to:\n  " + fixtureOfficialAuthURL + "\nEnter code:")
	if !ok || urlOut != fixtureOfficialAuthURL {
		t.Fatalf("提取官方授权链接失败: ok=%v url=%q", ok, urlOut)
	}

	// 非法域名、明文协议与污染 redirect_uri 必须全部拦截。
	badLinks := []string{
		"https://evil.example.com/o/oauth2/auth?response_type=code&client_id=a&redirect_uri=https%3A%2F%2Fsdk.cloud.google.com&scope=openid",
		"http://accounts.google.com/o/oauth2/auth?response_type=code&client_id=a&redirect_uri=https%3A%2F%2Fsdk.cloud.google.com&scope=openid",
		"https://accounts.google.com/o/oauth2/auth?response_type=code&client_id=a&redirect_uri=https%3A%2F%2Fsdk.cloud.google.com%3Fcode%3Dsteal&scope=openid",
		"https://accounts.google.com/o/oauth2/auth?response_type=token&client_id=a&redirect_uri=https%3A%2F%2Fsdk.cloud.google.com&scope=openid",
	}
	for _, bad := range badLinks {
		if got, ok := ExtractOfficialCLIAuthURL(bad); ok {
			t.Fatalf("提取函数未拦截不安全链接: input=%q got=%q", bad, got)
		}
		if got, ok := ValidateOfficialCLIAuthURL(bad); ok {
			t.Fatalf("白名单校验函数未拦截不安全链接: input=%q got=%q", bad, got)
		}
	}

	// 授权码提取正例：纯码与完整回调链接（允许无 state）。
	if code, err := ExtractCLIAuthCode("  4/0ATestCode_123-abc  "); err != nil || code != "4/0ATestCode_123-abc" {
		t.Fatalf("纯授权码提取失败: code=%q err=%v", code, err)
	}
	if code, err := ExtractCLIAuthCode("https://sdk.cloud.google.com/applicationdefaultauthcode.html?code=4%2F0AFromCallback"); err != nil || code != "4/0AFromCallback" {
		t.Fatalf("回调链接授权码提取失败: code=%q err=%v", code, err)
	}

	// 授权码提取反例：空串、换行注入、空格、拒绝授权。
	for _, bad := range []string{"", "   ", "abc\ndef", "abc def", "https://sdk.cloud.google.com/cb?error=access_denied"} {
		if got, err := ExtractCLIAuthCode(bad); err == nil {
			t.Fatalf("非法授权码未被拒绝: input=%q got=%q", bad, got)
		}
	}
}

func TestCLIProfileStartWebLoginSuccessBadCodeAndClose(t *testing.T) {
	ctx := context.Background()

	// 1. 完整正例：捕获官方链接 -> 保持进程存活 -> 喂入回调链接中的授权码 -> 返回身份并释放锁。
	p := fixtureCLIProfile(t)
	writeCLIState(t, p, "web-login", "interactive")

	session, err := p.StartWebLogin(ctx, 2*time.Minute)
	if err != nil {
		t.Fatalf("启动网页托管授权失败: %v", err)
	}
	defer session.Close()

	if session.AuthURL() != fixtureOfficialAuthURL {
		t.Fatalf("捕获的官方授权链接不匹配: got=%q", session.AuthURL())
	}
	if !session.Alive() {
		t.Fatal("捕获授权链接后子进程应当保持存活等待输入授权码")
	}

	identity, err := session.SubmitCode(ctx, "https://sdk.cloud.google.com/applicationdefaultauthcode.html?code=valid-fixture-code")
	if err != nil {
		t.Fatalf("提交合法授权码失败: %v", err)
	}
	if identity.Email != "webcli@example.invalid" {
		t.Fatalf("返回邮箱不匹配: got=%q", identity.Email)
	}
	if session.Alive() {
		t.Fatal("提交成功后子进程应已退出并释放资源")
	}
	// 确认文件操作锁已释放，后续 WhoAmI 可正常执行。
	checkCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if _, err := p.WhoAmI(checkCtx); err != nil {
		t.Fatalf("授权完成后操作锁未释放或身份校验失败: %v", err)
	}

	// 2. 已授权环境直通：直接返回 AlreadyAuthorized。
	alreadySession, err := p.StartWebLogin(ctx, time.Minute)
	if err != nil {
		t.Fatalf("已授权环境启动失败: %v", err)
	}
	if id, already := alreadySession.AlreadyAuthorized(); !already || id.Email != "fixture@example.invalid" {
		t.Fatalf("已授权直通判定失败: already=%v id=%+v", already, id)
	}

	// 3. 错误授权码反例：返回 ErrCLILoginInvalidCode 且释放锁。
	pBad := fixtureCLIProfile(t)
	writeCLIState(t, pBad, "web-login", "interactive")
	badSession, err := pBad.StartWebLogin(ctx, time.Minute)
	if err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if _, err := badSession.SubmitCode(ctx, "wrong-code-xyz"); !errors.Is(err, ErrCLILoginInvalidCode) {
		t.Fatalf("错误授权码应返回 ErrCLILoginInvalidCode，实际: %v", err)
	}
	if badSession.Alive() {
		t.Fatal("提交错误授权码后子进程未退出")
	}

	// 4. 钓鱼链接反例：拦截非谷歌官方域名。
	pPhish := fixtureCLIProfile(t)
	writeCLIState(t, pPhish, "web-login", "phishing")
	if _, err := pPhish.StartWebLogin(ctx, time.Minute); err == nil || !strings.Contains(err.Error(), "未通过谷歌官方域名校验") {
		t.Fatalf("非谷歌官方链接应被安全拦截，实际: %v", err)
	}

	// 5. 主动 Close 回收反例：进程退出且锁可再次获取。
	pClose := fixtureCLIProfile(t)
	writeCLIState(t, pClose, "web-login", "interactive")
	closeSession, err := pClose.StartWebLogin(ctx, time.Minute)
	if err != nil {
		t.Fatalf("启动失败: %v", err)
	}
	if err := closeSession.Close(); err != nil {
		t.Fatalf("关闭会话失败: %v", err)
	}
	select {
	case <-closeSession.Done():
	case <-time.After(3 * time.Second):
		t.Fatal("关闭会话后子进程未及时退出")
	}
	unlock, err := pClose.lock(ctx)
	if err != nil {
		t.Fatalf("关闭会话后操作锁未释放: %v", err)
	}
	unlock()
}
