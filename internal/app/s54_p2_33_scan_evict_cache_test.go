package app

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54P233ScanRemoteInventoryEvictsCLICacheOnIdentityMismatch 验证 P2-33：
// 游离卡库存扫描（ScanRemoteInventory）捕获官方命令行身份失配（ErrCLIIdentityMismatch）时，
// 必须同步驱逐该账号的 60 秒身份核验缓存，防止后续复用 accountCLI 路径继续信任已切号的旧身份。
func TestS54P233ScanRemoteInventoryEvictsCLICacheOnIdentityMismatch(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	ctx := t.Context()

	// 第 1 步：通过 accountCLI 正常热身写入 60 秒 cliVerifyCache。
	if profile, err := bridge.accountCLI(ctx, "acc-cli-rt"); err != nil || profile == nil {
		t.Fatalf("初始化 CLI 身份缓存失败：profile=%v err=%v", profile, err)
	}
	bridge.cliVerifyMu.Lock()
	_, cachedBefore := bridge.cliVerifyCache["acc-cli-rt"]
	bridge.cliVerifyMu.Unlock()
	if !cachedBefore {
		t.Fatal("前置条件失败：accountCLI 未写入 60 秒身份核验缓存")
	}

	// 第 2 步：模拟外部手工切换受管目录登录的 Google 账号。
	if err := os.WriteFile(filepath.Join(dir, "fixture-email"), []byte("switched@example.invalid"), 0o600); err != nil {
		t.Fatal(err)
	}

	// 第 3 步：60 秒内触发游离卡库存扫描，捕获 ErrCLIIdentityMismatch。
	_, _, scanErr := bridge.ScanRemoteInventory(ctx, "acc-cli-rt")
	if !errors.Is(scanErr, colab.ErrCLIIdentityMismatch) {
		t.Fatalf("期望 ScanRemoteInventory 返回 ErrCLIIdentityMismatch，实际：%v", scanErr)
	}

	// 第 4 步：断言 60 秒身份核验缓存已被立即驱逐，且随后调用 accountCLI 拒绝继续信任旧身份。
	bridge.cliVerifyMu.Lock()
	_, cachedAfter := bridge.cliVerifyCache["acc-cli-rt"]
	bridge.cliVerifyMu.Unlock()
	if cachedAfter {
		t.Fatal("ScanRemoteInventory 捕获身份失配后未驱逐 60 秒 cliVerifyCache 缓存")
	}
	if _, err := bridge.accountCLI(ctx, "acc-cli-rt"); err == nil {
		t.Fatal("切号后再次调用 accountCLI 不应命中旧缓存放行")
	}
}
