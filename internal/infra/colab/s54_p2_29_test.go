package colab

import (
	"context"
	"strings"
	"testing"
	"time"
)

// TestS54P229StartWebLoginDoesNotTruncateChunkedAuthURL 验证 P2-29：
// 网页托管官方命令行登录在管道分块写入授权链接时，
// 不得人为跨流拼接 "\n" 或在未出现尾端空白/引号边界前提前提取截断的谷歌授权链接。
func TestS54P229StartWebLoginDoesNotTruncateChunkedAuthURL(t *testing.T) {
	const wantFullURL = "https://accounts.google.com/o/oauth2/auth?response_type=code&client_id=764086051850-fixture.apps.googleusercontent.com&redirect_uri=https%3A%2F%2Fsdk.cloud.google.com%2Fapplicationdefaultauthcode.html&scope=openid+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fuserinfo.email+https%3A%2F%2Fwww.googleapis.com%2Fauth%2Fcolaboratory&state=s54-state&access_type=offline&code_challenge=s54_pkce_challenge_0123456789&code_challenge_method=S256"

	for _, tc := range []struct {
		name string
		mode string
	}{
		{"标准错误分块写入且标准输出插花", "p2-29-chunked-stderr"},
		{"标准输出分块写入且标准错误插花", "p2-29-chunked-stdout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			writeCLIState(t, p, "s54-net", tc.mode)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()

			session, err := p.StartWebLogin(ctx, time.Minute)
			if err != nil {
				t.Fatalf("启动分块网页授权失败：%v", err)
			}
			defer session.Close()

			if session.AuthURL() != wantFullURL {
				t.Fatalf("授权链接被管道分块提前截断：\ngot =%q\nwant=%q", session.AuthURL(), wantFullURL)
			}
			if !strings.Contains(session.AuthURL(), "code_challenge=s54_pkce_challenge_0123456789") ||
				!strings.Contains(session.AuthURL(), "access_type=offline") {
				t.Fatalf("授权链接缺少后半段关键参数：%q", session.AuthURL())
			}

			id, err := session.SubmitCode(ctx, "s54-valid-code")
			if err != nil || id.Email != "chunked@example.invalid" {
				t.Fatalf("提交授权码换证失败：id=%+v err=%v", id, err)
			}
		})
	}

	t.Run("结束边界判定与进程退出兜底", func(t *testing.T) {
		partial := "Go to:\n" + wantFullURL[:180]
		if got, ok := extractCompleteOfficialCLIAuthURL(partial, false); ok {
			t.Fatalf("运行中无尾端结束边界时不得提前提取链接：%q", got)
		}
		if got, ok := extractCompleteOfficialCLIAuthURL(wantFullURL, false); ok {
			t.Fatalf("运行中链接紧贴缓冲区末尾时不得提前提取：%q", got)
		}
		if got, ok := extractCompleteOfficialCLIAuthURL(wantFullURL+"\n", false); !ok || got != wantFullURL {
			t.Fatalf("出现换行结束边界后应提取完整链接：ok=%v got=%q", ok, got)
		}
		if got, ok := extractCompleteOfficialCLIAuthURL(wantFullURL, true); !ok || got != wantFullURL {
			t.Fatalf("进程退出后兜底扫描应提取无尾随换行的完整链接：ok=%v got=%q", ok, got)
		}
	})
}
