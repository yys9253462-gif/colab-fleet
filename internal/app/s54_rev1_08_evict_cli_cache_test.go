package app

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS54REV108IdentityMismatchEvictsCLICacheAcrossAllPaths 验证 REV1-08：
// 当原生命令行账号处于 60 秒身份核验缓存有效期内在外部被切号时，
// 1. releaseAdoptedCLI（显卡池无名纳管停卡）
// 2. racer_adapter.Release（抢卡复核无名卡释放）
// 3. racer_adapter.Allocate（ZeroCUT4 零余额直连 T4 申请）
// 三条路径捕获外部切号错误后，均必须立即驱逐 60 秒 cliVerifyCache 缓存。
func TestS54REV108IdentityMismatchEvictsCLICacheAcrossAllPaths(t *testing.T) {
	setupSwitched := func(t *testing.T) (*Application, *colabRuntimeBridge, string) {
		t.Helper()
		app, dir := cliRuntimeFixture(t)
		bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
		ctx := t.Context()

		if profile, err := bridge.accountCLI(ctx, "acc-cli-rt"); err != nil || profile == nil {
			t.Fatalf("前置热身 accountCLI 失败：profile=%v err=%v", profile, err)
		}
		bridge.cliVerifyMu.Lock()
		_, cached := bridge.cliVerifyCache["acc-cli-rt"]
		bridge.cliVerifyMu.Unlock()
		if !cached {
			t.Fatal("前置条件失败：accountCLI 未写入 60 秒 cliVerifyCache")
		}
		if err := os.WriteFile(filepath.Join(dir, "fixture-email"), []byte("switched-other@example.invalid"), 0o600); err != nil {
			t.Fatal(err)
		}
		return app, bridge, dir
	}

	assertEvicted := func(t *testing.T, bridge *colabRuntimeBridge, scene string) {
		t.Helper()
		bridge.cliVerifyMu.Lock()
		_, stillCached := bridge.cliVerifyCache["acc-cli-rt"]
		bridge.cliVerifyMu.Unlock()
		if stillCached {
			t.Fatalf("%s 捕获外部切号身份失配后未驱逐 60 秒 cliVerifyCache 缓存", scene)
		}
		if _, err := bridge.accountCLI(t.Context(), "acc-cli-rt"); err == nil {
			t.Fatalf("%s 驱逐缓存后再次调用 accountCLI 不应继续放行旧身份", scene)
		}
	}

	t.Run("releaseAdoptedCLI无名纳管停卡切号驱逐缓存", func(t *testing.T) {
		app, bridge, dir := setupSwitched(t)
		ctx := t.Context()
		now := core.UTCNowISO()
		if _, err := app.Store.SQL.ExecContext(ctx,
			`INSERT INTO pool_nodes(id, name, account_id, gpu_type, status, mode, source_type, colab_endpoint, cli_session_name, last_heartbeat_at, created_at, updated_at)
			 VALUES('node-adopted-1', '无名纳管卡', 'acc-cli-rt', 'T4', 'running', 'live', 'colab', 'm-s-adopted-1', '', ?, ?, ?)`,
			now, now, now); err != nil {
			t.Fatal(err)
		}
		cli, err := colab.NewCLIProfile(os.Getenv("COLAB_NEXUS_CLI_BIN"), dir)
		if err != nil {
			t.Fatal(err)
		}
		_, relErr := bridge.releaseAdoptedCLI(ctx, cli, pool.ReleaseRuntimeRequest{
			NodeID:        "node-adopted-1",
			AccountID:     "acc-cli-rt",
			ColabEndpoint: "m-s-adopted-1",
			Mode:          string(core.ModeLive),
		})
		if relErr == nil {
			t.Fatal("外部切号后 releaseAdoptedCLI 必须返回错误")
		}
		assertEvicted(t, bridge, "releaseAdoptedCLI")
	})

	t.Run("Release抢卡复核无名卡切号驱逐缓存", func(t *testing.T) {
		_, bridge, _ := setupSwitched(t)
		_, relErr := bridge.Release(t.Context(), racer.ReleaseRequest{
			RuntimeID:          "rt-anon-1",
			AccountID:          "acc-cli-rt",
			ColabEndpoint:      "m-s-review-anon-1",
			CLISessionName:     "",
			EnforceDoubleCheck: true,
			Reviewed:           true,
			Mode:               string(core.ModeLive),
		})
		if relErr == nil {
			t.Fatal("外部切号后 Release 无名卡分支必须返回错误")
		}
		assertEvicted(t, bridge, "racer_adapter.Release")
	})

	t.Run("Allocate零余额T4分支切号驱逐缓存", func(t *testing.T) {
		_, bridge, _ := setupSwitched(t)
		_, allocErr := bridge.Allocate(t.Context(), racer.AllocateRequest{
			Mode:        string(core.ModeLive),
			AccountID:   "acc-cli-rt",
			IsDirect:    true,
			ZeroCUT4:    true,
			GPUPriority: []string{"T4"},
		})
		if allocErr == nil {
			t.Fatal("外部切号后 Allocate(ZeroCUT4) 必须返回错误")
		}
		assertEvicted(t, bridge, "racer_adapter.Allocate(ZeroCUT4)")
	})

	t.Run("身份失配判别精确匹配哨兵错误且不误判普通业务错", func(t *testing.T) {
		if !isCLIIdentityMismatchErr(colab.ErrCLIIdentityMismatch) {
			t.Fatal("应命中 colab.ErrCLIIdentityMismatch 哨兵错误")
		}
		if !isCLIIdentityMismatchErr(fmt.Errorf("停卡失败：%w", colab.ErrCLIIdentityMismatch)) {
			t.Fatal("应命中包装后的 colab.ErrCLIIdentityMismatch 错误链")
		}
		if isCLIIdentityMismatchErr(colab.ErrNoCapacity) || isCLIIdentityMismatchErr(errors.New("普通网络超时")) {
			t.Fatal("普通无库存或网络错误不应误判为身份失配")
		}
	})
}
