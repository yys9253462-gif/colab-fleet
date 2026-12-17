package colab

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// TestS55M0803StopEndpointVerifiedOfflineAliasReuseAndNonRegexAlias 验证 M08-03：
// 1）目标端点已离线、同账号以相同别名新开他卡时，StopEndpointVerified 必须恢复 4 次快路径确认离线且不误停新卡；
// 2）目标端点登记了不满足 cliName 正则的旧别名（如含空格）时：
//
//	a) 目标端点已离线 -> 4 次快路径确认离线；
//	b) 目标端点仍在线 -> 统一由 resolveVerifiedStopSession 拒绝并输出含「本账号的 CLI 环境没有该实例的匹配会话」文案供上层包 ErrStopNotVerified；
//
// 3）对照正例：目标端点在线且与他卡发生同名冲突时仍严格拒绝停机。
func TestS55M0803StopEndpointVerifiedOfflineAliasReuseAndNonRegexAlias(t *testing.T) {
	readCommands := func(t *testing.T, p *CLIProfile) []string {
		t.Helper()
		raw, err := os.ReadFile(filepath.Join(p.home, "fixture-sync-commands"))
		if err != nil {
			t.Fatalf("读取命令记录失败：%v", err)
		}
		return strings.Fields(strings.TrimSpace(string(raw)))
	}

	t.Run("目标端点已离线但同别名被新卡复用_走4次快路径确认离线且不停新卡", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sync-email", "ops@example.invalid")
		writeCLIState(t, p, "late-guard", "yes")
		writeCLIState(t, p, "sessions", "[work] ep-new | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")

		if err := p.StopEndpointVerified(t.Context(), "ep-old", "work", "ops@example.invalid"); err != nil {
			t.Fatalf("ep-old 已离线、work 被新卡 ep-new 复用时应确认 ep-old 已离线，实际报错：%v", err)
		}
		want := []string{"whoami", "sessions", "usage", "sessions"}
		if got := readCommands(t, p); !slices.Equal(got, want) {
			t.Fatalf("应严格走 4 次离线快路径 %v，实际 %v", want, got)
		}
		if _, err := os.Stat(filepath.Join(p.home, "late-stopped")); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("目标端点已离线时绝不得误停复用同名的新卡")
		}
	})

	t.Run("含空格等不合cliName正则别名_目标端点已离线时走4次快路径", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sync-email", "ops@example.invalid")
		writeCLIState(t, p, "late-guard", "yes")
		writeCLIState(t, p, "sessions", "")

		if err := p.StopEndpointVerified(t.Context(), "ep-old", "work space", "ops@example.invalid"); err != nil {
			t.Fatalf("目标端点已离线时，即使期望别名不满足 cliName 正则也应通过 4 次快路径确认离线，实际：%v", err)
		}
		want := []string{"whoami", "sessions", "usage", "sessions"}
		if got := readCommands(t, p); !slices.Equal(got, want) {
			t.Fatalf("应严格走 4 次离线快路径 %v，实际 %v", want, got)
		}
	})

	t.Run("含空格等不合cliName正则别名_目标端点仍在线时返回标准无匹配会话提示文案", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		writeCLIState(t, p, "sync-email", "ops@example.invalid")
		writeCLIState(t, p, "late-guard", "yes")
		writeCLIState(t, p, "sessions", "[work space] ep-online-space | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")

		err := p.StopEndpointVerified(t.Context(), "ep-online-space", "work space", "ops@example.invalid")
		if err == nil || !errors.Is(err, errCLIWrongSession) || !strings.Contains(err.Error(), "本账号的 CLI 环境没有该实例的匹配会话") {
			t.Fatalf("在线端点别名不合 cliName 正则时，必须返回含标准提示文案的 errCLIWrongSession，实际：%v", err)
		}
	})

	t.Run("对照正例_目标端点在线且与他卡发生同名冲突时拒绝停机", func(t *testing.T) {
		rows := []CLIListedSession{
			{Name: "work", Endpoint: "ep-target", Accelerator: "G4"},
			{Name: "work", Endpoint: "ep-dup", Accelerator: "G4"},
		}
		got, err := resolveVerifiedStopSession(rows, "ep-target", "work")
		if got != nil || !errors.Is(err, errCLIWrongSession) || !strings.Contains(err.Error(), "本账号的 CLI 环境没有该实例的匹配会话") {
			t.Fatalf("在线端点存在同名他卡冲突时必须由 cliStopOwner 拦截，got=%v err=%v", got, err)
		}
	})
}
