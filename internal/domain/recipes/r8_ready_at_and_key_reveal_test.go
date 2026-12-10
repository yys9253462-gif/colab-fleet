// 本文件为阶段 B 专项单测：覆盖部署 ready_at 首次原子冻结与不覆写、elapsed_seconds 精确计算、以及部署/重签专属密钥静态加密落盘与解密回显。
package recipes

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestR8DeploymentReadyAtFreezeAndNoOverwriteOnSubsequentProbes 验证首次就绪/失败原子写入 ready_at、二次探活绝不覆写、刷新精准回显冻结耗时。
func TestR8DeploymentReadyAtFreezeAndNoOverwriteOnSubsequentProbes(t *testing.T) {
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	ctx := context.Background()

	curTime := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	svc.SetNowFuncForTest(func() time.Time { return curTime })
	insertTestNode(t, store, "node-r8-timing", "G4-A5", "G4-Blackwell-96GB", 96, 236, "live", curTime.Format("2006-01-02T15:04:05Z"))

	// 1. T0 部署成功进入 starting，初始 ready_at 为空、elapsed_seconds 为 0
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "", "admin")
	if err != nil {
		t.Fatalf("部署测试模型失败：%v", err)
	}
	if dep.ReadyAt != "" || dep.ElapsedSeconds != 0 {
		t.Fatalf("刚发起部署时 ready_at 应为空且 elapsed_seconds=0，实际 ready_at=%q elapsed=%d", dep.ReadyAt, dep.ElapsedSeconds)
	}

	// 2. T0 + 45s 仍在启动加载（未就绪）：ready_at 仍为空，elapsed_seconds 实时为 45
	curTime = curTime.Add(45 * time.Second)
	executor.probeStdout = "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n正在加载显存...\n__NEXUS_LOG_END__"
	liveLoading, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil {
		t.Fatalf("启动中探活失败：%v", err)
	}
	if liveLoading.Ready || liveLoading.ReadyAt != "" || liveLoading.ElapsedSeconds != 45 {
		t.Fatalf("启动中预期 ready=false ready_at='' elapsed=45，实际 ready=%v ready_at=%q elapsed=%d",
			liveLoading.Ready, liveLoading.ReadyAt, liveLoading.ElapsedSeconds)
	}

	// 3. T0 + 215s 首次探活就绪：必须原子写入 ready_at 并精准冻结 elapsed_seconds = 215
	curTime = time.Date(2026, 12, 10, 10, 3, 35, 0, time.UTC)
	wantReadyAt := "2026-12-10T10:03:35Z"
	executor.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName
	liveReady1, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil {
		t.Fatalf("首次就绪探活失败：%v", err)
	}
	if !liveReady1.Ready || liveReady1.ReadyAt != wantReadyAt || liveReady1.ElapsedSeconds != 215 {
		t.Fatalf("首次就绪预期 ready_at=%q elapsed=215，实际 ready=%v ready_at=%q elapsed=%d",
			wantReadyAt, liveReady1.Ready, liveReady1.ReadyAt, liveReady1.ElapsedSeconds)
	}

	// 4. T0 + 600s（10 分钟后）再次探活：ready_at 绝不能被覆写，elapsed_seconds 必须持续冻结在 215！
	curTime = time.Date(2026, 12, 10, 10, 10, 0, 0, time.UTC)
	liveReady2, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil {
		t.Fatalf("二次探活失败：%v", err)
	}
	if liveReady2.ReadyAt != wantReadyAt || liveReady2.ElapsedSeconds != 215 {
		t.Fatalf("二次探活不得覆写首次 ready_at 或改变冻结耗时（期望 %q / 215），实际 %q / %d",
			wantReadyAt, liveReady2.ReadyAt, liveReady2.ElapsedSeconds)
	}

	// 5. 刷新列表 ListDeployments 仍完整回显持久化 ready_at 与冻结耗时 215 秒
	list, err := svc.ListDeployments(ctx, 20, false, "")
	if err != nil || len(list) == 0 {
		t.Fatalf("查询部署列表失败：err=%v len=%d", err, len(list))
	}
	if list[0].ReadyAt != wantReadyAt || list[0].ElapsedSeconds != 215 {
		t.Fatalf("ListDeployments 刷新未回显持久化耗时（期望 %q / 215），实际 %q / %d",
			wantReadyAt, list[0].ReadyAt, list[0].ElapsedSeconds)
	}

	// 6. 首次失败场景同样原子冻结 ready_at，且历史无 ready_at 的已停服记录返回 elapsed=0
	curTime = time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC)
	depFail, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3", ReplaceExisting: true}, "", "admin")
	if err != nil {
		t.Fatalf("部署失败场景测试模型失败：%v", err)
	}
	curTime = curTime.Add(38 * time.Second)
	executor.probeStdout = "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0\n__NEXUS_LOG_START__\nCUDA out of memory\n__NEXUS_LOG_END__"
	liveFail, err := svc.GetDeploymentLiveStatus(ctx, depFail.ID)
	if err != nil {
		t.Fatalf("失败探活报错：%v", err)
	}
	if liveFail.Stage != "failed" || liveFail.ReadyAt != "2026-12-10T11:00:38Z" || liveFail.ElapsedSeconds != 38 {
		t.Fatalf("首次失败预期冻结 ready_at=2026-12-10T11:00:38Z elapsed=38，实际 stage=%q ready_at=%q elapsed=%d",
			liveFail.Stage, liveFail.ReadyAt, liveFail.ElapsedSeconds)
	}

	// 历史无 ready_at 且已停服记录必须返回 elapsed_seconds = 0
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'stopped', ready_at = '' WHERE id = ?`, dep.ID); err != nil {
		t.Fatalf("构造历史停服记录失败：%v", err)
	}
	stoppedLive, err := svc.GetDeploymentLiveStatus(ctx, dep.ID)
	if err != nil || stoppedLive.ElapsedSeconds != 0 || stoppedLive.ReadyAt != "" {
		t.Fatalf("历史无 ready_at 已停服记录预期 elapsed=0，实际 err=%v ready_at=%q elapsed=%d",
			err, stoppedLive.ReadyAt, stoppedLive.ElapsedSeconds)
	}
}

// TestR8DeploymentKeyStaticEncryptionAdminRevealRotateAndLegacyCompat 验证部署与重签密钥静态加密写库、刷新自动解密明文及老空密文兼容。
func TestR8DeploymentKeyStaticEncryptionAdminRevealRotateAndLegacyCompat(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := context.Background()
	vault := core.NewVaultWithSecret(t.TempDir(), "FAKE-RECIPES-R8-VAULT-SECRET-TEST-ONLY")
	svc.SetVault(vault)

	insertTestNode(t, store, "node-r8-key", "G4-Sim", "G4-Blackwell-96GB", 96, 236, "simulation", core.UTCNowISO())

	// 1. 新建部署：核查 gateway_keys.key_encrypted 存 AES-256-GCM 密文（绝不含明文 sk-nexus-）
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{RecipeID: "model-minimax-h3"}, "https://colab.test", "admin")
	if err != nil {
		t.Fatalf("演练部署模型失败：%v", err)
	}
	if dep.GatewayAccess == nil || dep.GatewayAccess.APIKey == nil || dep.GatewayAccess.APIKeyID == nil {
		t.Fatalf("新建部署响应应返回专属密钥明文与编号：%+v", dep.GatewayAccess)
	}
	origRawKey := *dep.GatewayAccess.APIKey
	origKeyID := *dep.GatewayAccess.APIKeyID

	var storedEnc string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(key_encrypted, '') FROM gateway_keys WHERE id = ?`, origKeyID).Scan(&storedEnc); err != nil {
		t.Fatalf("查询落库 key_encrypted 失败：%v", err)
	}
	if storedEnc == "" || !strings.HasPrefix(storedEnc, "v2gcm:") || strings.Contains(storedEnc, origRawKey) || strings.Contains(storedEnc, "sk-nexus-") {
		t.Fatalf("gateway_keys.key_encrypted 必须为静态密文且绝不含明文密钥，实际=%q", storedEnc)
	}

	// 模拟用户刷新「我的在线模型」页面调用 ListDeployments：必须自动解密回填明文并写入客户端代码片段
	listed, err := svc.ListDeployments(ctx, 20, false, "https://colab.test")
	if err != nil || len(listed) != 1 {
		t.Fatalf("查询部署列表失败：err=%v len=%d", err, len(listed))
	}
	if listed[0].GatewayAccess == nil || listed[0].GatewayAccess.APIKey == nil || *listed[0].GatewayAccess.APIKey != origRawKey {
		t.Fatalf("刷新 ListDeployments 必须自动解密回显完整明文密钥（期望 %q），实际=%+v", origRawKey, listed[0].GatewayAccess)
	}
	if !strings.Contains(listed[0].GatewayAccess.CurlExample, origRawKey) {
		t.Fatalf("刷新后的 cURL 示例应携带完整明文密钥，实际=%s", listed[0].GatewayAccess.CurlExample)
	}

	// 2. 重签专属密钥（RotateDeploymentKey）：新密钥同样静态加密写库，且刷新列表自动解密回填新明文
	rotated, err := svc.RotateDeploymentKey(ctx, dep.ID, true, "https://colab.test", "admin")
	if err != nil {
		t.Fatalf("重签专属密钥失败：%v", err)
	}
	if rotated.GatewayAccess == nil || rotated.GatewayAccess.APIKey == nil || rotated.GatewayAccess.APIKeyID == nil {
		t.Fatalf("重签响应缺少新密钥信息：%+v", rotated.GatewayAccess)
	}
	newRawKey := *rotated.GatewayAccess.APIKey
	newKeyID := *rotated.GatewayAccess.APIKeyID
	if newRawKey == origRawKey || newKeyID == origKeyID {
		t.Fatalf("重签应生成全新密钥与新编号")
	}

	var rotatedEnc string
	if err := store.SQL.QueryRowContext(ctx, `SELECT COALESCE(key_encrypted, '') FROM gateway_keys WHERE id = ?`, newKeyID).Scan(&rotatedEnc); err != nil {
		t.Fatalf("查询重签密钥密文失败：%v", err)
	}
	if !strings.HasPrefix(rotatedEnc, "v2gcm:") || strings.Contains(rotatedEnc, newRawKey) {
		t.Fatalf("重签密钥必须静态加密落盘，实际=%q", rotatedEnc)
	}
	listedAfterRotate, err := svc.ListDeployments(ctx, 20, false, "https://colab.test")
	if err != nil || len(listedAfterRotate) != 1 || listedAfterRotate[0].GatewayAccess.APIKey == nil || *listedAfterRotate[0].GatewayAccess.APIKey != newRawKey {
		t.Fatalf("重签后刷新 ListDeployments 应回显新明文 %q，实际=%+v", newRawKey, listedAfterRotate)
	}

	// 3. 历史空密文老密钥兼容：置空 key_encrypted 后安全回退 APIKey == nil 且保留前缀不报错
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET key_encrypted = '' WHERE id = ?`, newKeyID); err != nil {
		t.Fatalf("置空历史老密钥密文失败：%v", err)
	}
	listedLegacy, err := svc.ListDeployments(ctx, 20, false, "https://colab.test")
	if err != nil || len(listedLegacy) != 1 {
		t.Fatalf("历史空密文部署列表查询不应失败：err=%v len=%d", err, len(listedLegacy))
	}
	if listedLegacy[0].GatewayAccess.APIKey != nil || listedLegacy[0].GatewayAccess.APIKeyPrefix == "" {
		t.Fatalf("历史空密文应安全回退 APIKey=nil 并保留前缀，实际=%+v", listedLegacy[0].GatewayAccess)
	}

	// 4. 损坏密文安全降级不报错
	if _, err := store.SQL.ExecContext(ctx, `UPDATE gateway_keys SET key_encrypted = 'v2gcm:corrupted-cipher' WHERE id = ?`, newKeyID); err != nil {
		t.Fatalf("写入损坏密文失败：%v", err)
	}
	listedCorrupt, err := svc.ListDeployments(ctx, 20, false, "https://colab.test")
	if err != nil || len(listedCorrupt) != 1 || listedCorrupt[0].GatewayAccess.APIKey != nil {
		t.Fatalf("密文损坏应静默降级为 APIKey=nil 且绝不报错：err=%v item=%+v", err, listedCorrupt)
	}
}
