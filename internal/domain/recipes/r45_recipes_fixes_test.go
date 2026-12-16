package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// TestR45SamePortReloadFailureCleansPortAndReturnsCleanupError 验证原地重载失败时同端口守卫完成后必须回收进程，且所有分支均通过 errors.Join 返回清理错误不静默吞错。
func TestR45SamePortReloadFailureCleansPortAndReturnsCleanupError(t *testing.T) {
	t.Run("同端口守卫完成后失败必回收新拉起进程", func(t *testing.T) {
		svc, store, _, _, _, dep := tuningFixture(t)
		cleanupCmd, err := runtimes.RenderPortCleanup(8200)
		if err != nil {
			t.Fatal(err)
		}
		cleanups := 0
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if cmd == cleanupCmd {
				cleanups++
				return "", "", 0, nil
			}
			return runtimes.PortGuardDoneMarker + "\n启动新进程后异常退出", "", 17, nil
		})
		_, err = svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{
			Params:        map[string]any{"steps": 31},
			ForceOverride: true,
		}, "", "test")
		if err == nil {
			t.Fatal("同端口重载失败必须返回错误")
		}
		if cleanups != 1 {
			t.Fatalf("同端口重载在端口守卫完成后失败必须调用端口清理回收新进程，预期 1 次，实际 %d 次", cleanups)
		}
		after := readTuningState(t, store, dep.ID)
		if after.status != "failed" || after.enabledKeys != 0 {
			t.Fatalf("旧进程已杀且重载失败应标为 failed 并停用密钥，实际 status=%s enabledKeys=%d", after.status, after.enabledKeys)
		}
	})

	t.Run("同端口守卫前失败不误杀旧进程", func(t *testing.T) {
		svc, store, _, _, _, dep := tuningFixture(t)
		if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='running' WHERE id=?", dep.ID); err != nil {
			t.Fatal(err)
		}
		cleanupCmd, err := runtimes.RenderPortCleanup(8200)
		if err != nil {
			t.Fatal(err)
		}
		cleanups := 0
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if cmd == cleanupCmd {
				cleanups++
				return "", "", 0, nil
			}
			return "未到达端口守卫即失败", "", 13, nil
		})
		_, err = svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{
			Params:        map[string]any{"steps": 31},
			ForceOverride: true,
		}, "", "test")
		if err == nil {
			t.Fatal("同端口重载失败必须返回错误")
		}
		if cleanups != 0 {
			t.Fatalf("未输出端口守卫完成标记时不得误杀原健康进程，实际清理 %d 次", cleanups)
		}
		after := readTuningState(t, store, dep.ID)
		if after.status != "starting" || after.enabledKeys != 1 {
			t.Fatalf("旧进程状态不确定时应回退 starting 并保留密钥，实际 status=%s enabledKeys=%d", after.status, after.enabledKeys)
		}
	})

	for _, tc := range []struct {
		name   string
		params map[string]any
		port   int
	}{
		{"同端口清理失败不吞错", map[string]any{"steps": 31}, 8200},
		{"换端口清理失败不吞错", map[string]any{"port": 8299}, 8299},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, _, _, _, dep := tuningFixture(t)
			oldCleanup, err := runtimes.RenderPortCleanup(8200)
			if err != nil {
				t.Fatal(err)
			}
			newCleanup, err := runtimes.RenderPortCleanup(tc.port)
			if err != nil {
				t.Fatal(err)
			}
			reloadRan := false
			svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
				// 换端口时第一次清理旧端口需成功，重载之后对目标端口的回收模拟失败（退出码 9）
				if tc.port != 8200 && !reloadRan && cmd == oldCleanup {
					return "", "", 0, nil
				}
				if reloadRan && cmd == newCleanup {
					return "", "模拟清理失败", 9, errors.New("模拟端口清理中断")
				}
				reloadRan = true
				return runtimes.PortGuardDoneMarker, "", 17, errors.New("模拟重载中断")
			})
			_, err = svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{
				Params:        tc.params,
				ForceOverride: true,
			}, "", "test")
			if err == nil {
				t.Fatal("重载失败必须返回错误")
			}
			if !strings.Contains(err.Error(), "退出码 17") || !strings.Contains(err.Error(), "退出码 9") {
				t.Fatalf("清理失败不得静默吞错，应同时包含重载失败（退出码 17）与端口清理失败（退出码 9），实际: %v", err)
			}
		})
	}
}

// TestR45CleanupWindowHeartbeatCannotWriteStaleFullVRAM 验证部署失败、写库失败与重载遇原部署失活三条路径在端口清理完成后才作废在途心跳，防止孤儿显存回写为假满载。
func TestR45CleanupWindowHeartbeatCannotWriteStaleFullVRAM(t *testing.T) {
	runConcurrentHeartbeat := func(t *testing.T, svc *Service, nodeID string) (<-chan pool.HeartbeatResult, <-chan error, func()) {
		t.Helper()
		hbStarted := make(chan struct{})
		hbRelease := make(chan struct{})
		resCh := make(chan pool.HeartbeatResult, 1)
		errCh := make(chan error, 1)
		op := pendingGPUHeartbeat{between: func() {
			close(hbStarted)
			<-hbRelease
		}}
		hbSvc := pool.NewService(svc.store, nil, nil, nil, core.ModeLive, op)
		go func() {
			res, err := hbSvc.HeartbeatNode(context.Background(), nodeID, "test")
			resCh <- res
			errCh <- err
		}()
		select {
		case <-hbStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("等待保活心跳进入采样窗口超时")
		}
		return resCh, errCh, func() { close(hbRelease) }
	}

	t.Run("DeployRecipe下发失败清理窗口内并发心跳不回写假满载", func(t *testing.T) {
		isolateInitialDeployEnvironment(t)
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		node := "node-r45-hb-deploy-fail"
		insertTestNode(t, store, node, "测试卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
		// 先准备一个将被替换的旧部署，确保进入 len(replacedDeps) > 0 分支
		if _, err := svc.DeployRecipe(t.Context(), RecipeDeployRequest{
			RecipeID: "model-voxcpm2", NodeID: &node, Params: map[string]any{"port": 9120},
		}, "", "test"); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=0, gpu_revision=10, gpu_sample_revision=10 WHERE id=?", node); err != nil {
			t.Fatal(err)
		}
		cleanupNew, err := runtimes.RenderPortCleanup(9121)
		if err != nil {
			t.Fatal(err)
		}
		var (
			hbResCh   <-chan pool.HeartbeatResult
			hbErrCh   <-chan error
			releaseHB func()
		)
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if cmd == cleanupNew {
				// 模拟保活心跳恰好在清理端口窗口内签发更大票据并采样到待杀孤儿进程 94 GB 显存
				hbResCh, hbErrCh, releaseHB = runConcurrentHeartbeat(t, svc, node)
				return "", "", 0, nil
			}
			if strings.Contains(cmd, "NEXUS_CLEAN_PORT=9120") {
				return "", "", 0, nil
			}
			return runtimes.PortGuardDoneMarker, "", 1, errors.New("模拟新进程启动失败")
		})
		_, deployErr := svc.DeployRecipe(t.Context(), RecipeDeployRequest{
			RecipeID: "model-voxcpm2", NodeID: &node, ReplaceExisting: true, Params: map[string]any{"port": 9121},
		}, "", "test")
		if deployErr == nil {
			t.Fatal("下发失败应返回错误")
		}
		if releaseHB == nil {
			t.Fatal("未触发目标端口 9121 孤儿清理")
		}
		releaseHB()
		hb := <-hbResCh
		if err := <-hbErrCh; err != nil || !hb.OK {
			t.Fatalf("保活心跳本身应正常完成（仅丢弃陈旧显存）: err=%v hb=%+v", err, hb)
		}
		var used float64
		if err := store.Reader().QueryRow("SELECT vram_used_gb FROM pool_nodes WHERE id=?", node).Scan(&used); err != nil {
			t.Fatal(err)
		}
		if used >= 90 {
			t.Fatalf("清理窗口内的迟到心跳将待杀孤儿显存 %.1f GB 回写为假满载", used)
		}
	})

	t.Run("DeployRecipe写库失败清理窗口内并发心跳不回写假满载", func(t *testing.T) {
		isolateInitialDeployEnvironment(t)
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		node := "node-r45-hb-write-fail"
		insertTestNode(t, store, node, "测试卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
		if _, err := store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=0, gpu_revision=10, gpu_sample_revision=10 WHERE id=?", node); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec("CREATE TRIGGER reject_dep_r45 BEFORE INSERT ON recipe_deployments BEGIN SELECT RAISE(ABORT,'模拟写库失败'); END"); err != nil {
			t.Fatal(err)
		}
		cleanupPort, err := runtimes.RenderPortCleanup(9122)
		if err != nil {
			t.Fatal(err)
		}
		var (
			hbResCh   <-chan pool.HeartbeatResult
			hbErrCh   <-chan error
			releaseHB func()
		)
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if cmd == cleanupPort {
				hbResCh, hbErrCh, releaseHB = runConcurrentHeartbeat(t, svc, node)
				return "", "", 0, nil
			}
			return "ok", "", 0, nil
		})
		_, deployErr := svc.DeployRecipe(t.Context(), RecipeDeployRequest{
			RecipeID: "model-voxcpm2", NodeID: &node, Params: map[string]any{"port": 9122},
		}, "", "test")
		if deployErr == nil {
			t.Fatal("写库触发器拒绝插入应返回错误")
		}
		if releaseHB == nil {
			t.Fatal("写库失败后未触发孤儿端口 9122 清理")
		}
		releaseHB()
		hb := <-hbResCh
		if err := <-hbErrCh; err != nil || !hb.OK {
			t.Fatalf("保活心跳本身应正常完成: err=%v hb=%+v", err, hb)
		}
		var used float64
		if err := store.Reader().QueryRow("SELECT vram_used_gb FROM pool_nodes WHERE id=?", node).Scan(&used); err != nil {
			t.Fatal(err)
		}
		if used >= 90 {
			t.Fatalf("写库失败清理窗口内的迟到心跳将孤儿显存 %.1f GB 回写为假满载", used)
		}
	})

	t.Run("ReconfigureDeployment写库遇原部署失活清理孤儿后并发心跳不回写假满载", func(t *testing.T) {
		svc, store, _, _, _, dep := tuningFixture(t)
		if _, err := store.SQL.Exec("UPDATE pool_nodes SET vram_used_gb=0, gpu_revision=10, gpu_sample_revision=10 WHERE id=?", dep.NodeID); err != nil {
			t.Fatal(err)
		}
		cleanupNew, err := runtimes.RenderPortCleanup(9123)
		if err != nil {
			t.Fatal(err)
		}
		var (
			hbResCh   <-chan pool.HeartbeatResult
			hbErrCh   <-chan error
			releaseHB func()
		)
		calls := 0
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			calls++
			if calls == 2 {
				// 模拟远端重载完成前原部署被其他动作置为 stopped（节点仍在线）
				if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='stopped' WHERE id=?", dep.ID); err != nil {
					t.Fatal(err)
				}
				return "ok", "", 0, nil
			}
			if cmd == cleanupNew {
				hbResCh, hbErrCh, releaseHB = runConcurrentHeartbeat(t, svc, dep.NodeID)
				return "", "", 0, nil
			}
			return "ok", "", 0, nil
		})
		_, recErr := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{
			Params:        map[string]any{"port": 9123},
			ForceOverride: true,
		}, "", "test")
		if !errors.Is(recErr, ErrConflict) {
			t.Fatalf("原部署失活应返回冲突错误，实际: %v", recErr)
		}
		if releaseHB == nil {
			t.Fatal("原部署失活后未触发新端口 9123 孤儿清理")
		}
		releaseHB()
		hb := <-hbResCh
		if err := <-hbErrCh; err != nil || !hb.OK {
			t.Fatalf("保活心跳本身应正常完成: err=%v hb=%+v", err, hb)
		}
		var used float64
		if err := store.Reader().QueryRow("SELECT vram_used_gb FROM pool_nodes WHERE id=?", dep.NodeID).Scan(&used); err != nil {
			t.Fatal(err)
		}
		if used >= 90 {
			t.Fatalf("重载孤儿清理分支未推进显卡版本，窗口内迟到心跳将 %.1f GB 显存回写为假满载", used)
		}
	})
}

// TestR45PersistProbeTransitionRejectsStaleABARace 验证无锁探针在节点代际变化或跨副本 ABA 同态复现后不得反杀部署与专属密钥。
func TestR45PersistProbeTransitionRejectsStaleABARace(t *testing.T) {
	t.Run("同端口重载代际推进保持starting时迟到失败探针不反杀", func(t *testing.T) {
		svc, store, _, _, _, dep := tuningFixture(t)
		probeInFlight := make(chan struct{})
		probeResume := make(chan struct{})
		svc.executor = cleanupExecutorFunc(func(cmd string) (string, string, int, error) {
			if strings.Contains(cmd, "__NEXUS_HTTP__") {
				close(probeInFlight)
				<-probeResume
				return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0", "", 0, nil
			}
			// 模拟同端口重载在端口守卫之前失败，调用 bumpNodeEpoch 与 advanceGPURevision 且部署保持 starting
			return "守卫前连接中断", "", 1, errors.New("模拟瞬断")
		})
		type probeResult struct {
			resp DeploymentLiveStatusResponse
			err  error
		}
		ch := make(chan probeResult, 1)
		go func() {
			r, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
			ch <- probeResult{r, err}
		}()
		select {
		case <-probeInFlight:
		case <-time.After(5 * time.Second):
			t.Fatal("等待旧探针进入远端执行超时")
		}
		_, reloadErr := svc.ReconfigureDeployment(t.Context(), dep.ID, DeploymentReconfigureRequest{
			Params:        map[string]any{"steps": 31},
			ForceOverride: true,
		}, "", "test")
		if reloadErr == nil {
			t.Fatal("预期同端口重载模拟失败")
		}
		close(probeResume)
		got := <-ch
		if got.err != nil {
			t.Fatalf("迟到探针不应报错: %v", got.err)
		}
		after := readTuningState(t, store, dep.ID)
		if after.status != "starting" || after.enabledKeys != 1 {
			t.Fatalf("迟到旧探针反杀了重载后的部署或停用了专属密钥: status=%s enabledKeys=%d stage=%s", after.status, after.enabledKeys, got.resp.Stage)
		}
		if got.resp.Stage == "failed" {
			t.Fatalf("迟到旧探针不得返回 failed 阶段，实际: %+v", got.resp)
		}
	})

	t.Run("跨副本ABA同态复现后迟到失败探针不反杀running部署", func(t *testing.T) {
		svc, store, _, _, _, dep := tuningFixture(t)
		if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='running' WHERE id=?", dep.ID); err != nil {
			t.Fatal(err)
		}
		peer := NewService(store, core.Settings{Mode: core.ModeLive}, catalog.MustLoad(), bus.NewMemoryBus(), cleanupExecutorFunc(func(string) (string, string, int, error) {
			return "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + dep.ModelName, "", 0, nil
		}))
		probeInFlight := make(chan struct{})
		probeResume := make(chan struct{})
		svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			close(probeInFlight)
			<-probeResume
			return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0", "", 0, nil
		})
		type probeResult struct {
			resp DeploymentLiveStatusResponse
			err  error
		}
		ch := make(chan probeResult, 1)
		go func() {
			r, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
			ch <- probeResult{r, err}
		}()
		select {
		case <-probeInFlight:
		case <-time.After(5 * time.Second):
			t.Fatal("等待旧探针进入远端执行超时")
		}
		// 另一副本将部署从 running 暂切至 starting 再恢复回 running（ABA 同态复现），此时本机 nodeEpoch 未变化，仅主库 gpu_sample_revision 前进
		if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='starting' WHERE id=?", dep.ID); err != nil {
			t.Fatal(err)
		}
		peerRes, peerErr := peer.GetDeploymentLiveStatus(t.Context(), dep.ID)
		if peerErr != nil || !peerRes.Ready {
			t.Fatalf("另一副本恢复探测失败: err=%v res=%+v", peerErr, peerRes)
		}
		close(probeResume)
		got := <-ch
		if got.err != nil {
			t.Fatalf("迟到探针不应报错: %v", got.err)
		}
		after := readTuningState(t, store, dep.ID)
		if after.status != "running" || after.enabledKeys != 1 {
			t.Fatalf("跨副本 ABA 同态复现后迟到旧探针反杀了存活部署或停用了密钥: status=%s enabledKeys=%d stage=%s", after.status, after.enabledKeys, got.resp.Stage)
		}
		if got.resp.Stage == "failed" {
			t.Fatalf("迟到旧探针不得返回 failed 阶段，实际: %+v", got.resp)
		}
	})

	t.Run("正向对照带显卡遥测的新鲜失败探针正常转failed并回写显存", func(t *testing.T) {
		svc, store, _, _, _, dep := tuningFixture(t)
		// 模拟刚部署完 gpu_revision == gpu_sample_revision 的标准初始状态
		if _, err := store.SQL.Exec("UPDATE pool_nodes SET gpu_revision=12, gpu_sample_revision=12, vram_used_gb=80 WHERE id=?", dep.NodeID); err != nil {
			t.Fatal(err)
		}
		svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			return "__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0\n__NEXUS_LOG_START__\nCUDA out of memory\n__NEXUS_LOG_END__\n__NEXUS_GPU__:98304,512,0,35", "", 0, nil
		})
		res, err := svc.GetDeploymentLiveStatus(t.Context(), dep.ID)
		if err != nil {
			t.Fatalf("正常失败探针不应报错: %v", err)
		}
		after := readTuningState(t, store, dep.ID)
		if after.status != "failed" || after.enabledKeys != 0 || res.Stage != "failed" {
			t.Fatalf("带显卡遥测的正常失败探针应落库 failed 并停用密钥，实际 status=%s keys=%d stage=%s", after.status, after.enabledKeys, res.Stage)
		}
		var used float64
		if err := store.Reader().QueryRow("SELECT vram_used_gb FROM pool_nodes WHERE id=?", dep.NodeID).Scan(&used); err != nil {
			t.Fatal(err)
		}
		if used != 0.5 {
			t.Fatalf("新鲜失败探针附带的显卡显存读数应正常回写为 0.5 GB，实际 %.2f GB", used)
		}
	})
}

// TestR45StopAndFailedReloadWithConcurrentNodeShutdownAndFailedTerminal 验证并发节点停机时停服幂等、失败重配温和冲突不报 500，且停服不碰已失败部署。
func TestR45StopAndFailedReloadWithConcurrentNodeShutdownAndFailedTerminal(t *testing.T) {
	t.Run("并发节点停机后StopDeployment幂等返回不报409", func(t *testing.T) {
		ctx := t.Context()
		svc, store, deps := runningStopFixture(t, 9130)
		dep := deps[0]
		svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			tx, err := store.SQL.BeginTx(ctx, nil)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Rollback()
			// 模拟真实节点停机事务：同时将 pool_nodes 置为 stopped 并级联停服部署
			if _, err := tx.ExecContext(ctx, "UPDATE pool_nodes SET status='stopped' WHERE id=?", dep.NodeID); err != nil {
				t.Fatal(err)
			}
			if _, err := pool.CascadeStopNodeDeploymentsInTx(ctx, tx, dep.NodeID, "节点停机", core.UTCNowISO()); err != nil {
				t.Fatal(err)
			}
			if err := tx.Commit(); err != nil {
				t.Fatal(err)
			}
			return "", "", 0, nil
		})
		res, err := svc.StopDeployment(ctx, dep.ID, "test")
		if err != nil {
			t.Fatalf("并发节点停机后停服应幂等成功，不应返回 409 冲突，实际 err=%v", err)
		}
		if !res.OK || !res.AlreadyStopped || res.DisabledRoutesCount != 0 {
			t.Fatalf("并发节点停机后应幂等返回已停服且路由变更数为 0，实际: %+v", res)
		}
		if count := stopAuditCount(t, store, dep.ID); count != 0 {
			t.Fatalf("并发节点停机后不应新增停服成功审计，实际 %d 条", count)
		}
	})

	t.Run("并发节点停机后markDeploymentAfterFailedReload走温和冲突分支不报500", func(t *testing.T) {
		ctx := t.Context()
		svc, store, _, _, _, dep := tuningFixture(t)
		if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='running' WHERE id=?", dep.ID); err != nil {
			t.Fatal(err)
		}
		// 模拟真实节点停机事务：节点离线与级联停服同事务提交
		tx, err := store.SQL.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tx.ExecContext(ctx, "UPDATE pool_nodes SET status='stopped' WHERE id=?", dep.NodeID); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if _, err := pool.CascadeStopNodeDeploymentsInTx(ctx, tx, dep.NodeID, "节点停机", core.UTCNowISO()); err != nil {
			tx.Rollback()
			t.Fatal(err)
		}
		if err := tx.Commit(); err != nil {
			t.Fatal(err)
		}

		markErr := svc.markDeploymentAfterFailedReload(ctx, dep.ID, true, "测试并发停机")
		if !errors.Is(markErr, ErrConflict) || errors.Is(markErr, errReloadWriteFailed) {
			t.Fatalf("并发节点停机应命中温和冲突分支（ErrConflict），绝不能包成 errReloadWriteFailed，实际: %v", markErr)
		}
		mapped := mapServiceError(markErr)
		var statusErr huma.StatusError
		if !errors.As(mapped, &statusErr) || statusErr.GetStatus() != http.StatusConflict {
			t.Fatalf("并发节点停机错误应映射为 409 而非 500，实际: %v", mapped)
		}
		var detail string
		if err := store.Reader().QueryRow("SELECT detail FROM audit_logs WHERE action='deployment.reconfigure_failed' ORDER BY created_at DESC LIMIT 1").Scan(&detail); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(detail, "已不再运行") {
			t.Fatalf("审计记录应说明原部署已不再运行，实际: %s", detail)
		}
	})

	t.Run("StopDeployment对failed终态部署不发远端清理且不改写状态", func(t *testing.T) {
		ctx := t.Context()
		svc, store, _, _, _, dep := tuningFixture(t)
		if _, err := store.SQL.Exec("UPDATE recipe_deployments SET status='failed' WHERE id=?", dep.ID); err != nil {
			t.Fatal(err)
		}
		remoteCalls := 0
		svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			remoteCalls++
			return "", "", 0, nil
		})
		res, err := svc.StopDeployment(ctx, dep.ID, "test")
		if err != nil {
			t.Fatalf("对已失败终态部署调用停服应平滑返回，实际 err=%v", err)
		}
		if remoteCalls != 0 {
			t.Fatalf("对已处于 failed 终态的部署严禁下发远端端口清理命令，实际下发 %d 次", remoteCalls)
		}
		if !res.OK || !res.AlreadyStopped || res.CurrentStatus != "failed" || res.DisabledRoutesCount != 0 {
			t.Fatalf("failed 终态停服响应异常: %+v", res)
		}
		var dbStatus string
		if err := store.Reader().QueryRow("SELECT status FROM recipe_deployments WHERE id=?", dep.ID).Scan(&dbStatus); err != nil {
			t.Fatal(err)
		}
		if dbStatus != "failed" {
			t.Fatalf("failed 终态部署不得被停服接口篡改为 %s", dbStatus)
		}
	})
}

// TestR45CustomProtocolImageVideoAndRotateKeyFrozenProtocol 验证自定义配方声明图像/视频协议不丢弃，且重签密钥固定沿用部署固化协议作用域。
func TestR45CustomProtocolImageVideoAndRotateKeyFrozenProtocol(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _, execStub, _ := setupTestEnv(t, core.ModeLive)
	node := "node-r45-proto"
	insertTestNode(t, store, node, "协议验证卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

	cases := []struct {
		name         string
		proto        string
		wantScope    string
		wantEndpoint string
		port         int
	}{
		{"自定义图像协议", string(catalog.ProtocolImage), "images", "/v1/images/generations", 8311},
		{"自定义视频协议", string(catalog.ProtocolVideo), "videos", "/v1/videos/generations", 8312},
	}
	var imgRecipeID, imgDepID string
	for _, tc := range cases {
		rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            tc.name,
			Category:        "custom",
			EstimatedVRAMGB: 8,
			EstimatedDiskGB: 12,
			WorkflowJSON: map[string]any{
				"engine":           "custom",
				"gateway_protocol": tc.proto,
				"model_id":         "org/" + tc.wantScope + "-demo",
				"port":             tc.port,
				"start_command":    "python3 serve.py --port {port}",
			},
		}, "test")
		if err != nil {
			t.Fatalf("导入 %s 失败: %v", tc.name, err)
		}
		dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: rec.ID,
			NodeID:   &node,
		}, "https://gw.example.test", "test")
		if err != nil {
			t.Fatalf("部署 %s 失败: %v", tc.name, err)
		}
		if dep.TuningProtocol != tc.proto || dep.GatewayAccess == nil || dep.GatewayAccess.Protocol != tc.proto {
			t.Fatalf("%s 协议被静默丢弃: tuning=%s gw=%+v", tc.name, dep.TuningProtocol, dep.GatewayAccess)
		}
		if !strings.HasSuffix(dep.GatewayAccess.EndpointURL, tc.wantEndpoint) {
			t.Fatalf("%s 网关路径失配: got=%s wantSuffix=%s", tc.name, dep.GatewayAccess.EndpointURL, tc.wantEndpoint)
		}
		var scopesRaw string
		if err := store.Reader().QueryRow("SELECT scopes_json FROM gateway_keys WHERE id=?", *dep.GatewayAccess.APIKeyID).Scan(&scopesRaw); err != nil {
			t.Fatal(err)
		}
		var scopes []string
		_ = json.Unmarshal([]byte(scopesRaw), &scopes)
		if !slices.Equal(scopes, []string{tc.wantScope}) {
			t.Fatalf("%s 专属密钥作用域失配: got=%v want=[%s]", tc.name, scopes, tc.wantScope)
		}
		// 实时探测应探 /health 而非 /v1/models（设置探针返回目标模型健康响应，保持部署处于活跃态供后续重签密钥验证）
		execStub.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:org/" + tc.wantScope + "-demo\n"
		before := len(execStub.calls)
		if _, err := svc.GetDeploymentLiveStatus(ctx, dep.ID); err != nil {
			t.Fatalf("%s 探测失败: %v", tc.name, err)
		}
		if len(execStub.calls) <= before || !strings.Contains(execStub.calls[len(execStub.calls)-1], "/health") {
			t.Fatalf("%s 探针应探测 /health 而非 /v1/models", tc.name)
		}
		if tc.proto == string(catalog.ProtocolImage) {
			imgRecipeID, imgDepID = rec.ID, dep.ID
		}
	}

	// 修改自定义配方分类与协议为 llm / openai-chat 后，对存量图像部署重签密钥必须仍签发 ["images"] 作用域
	newCat := "llm"
	if _, err := svc.UpdateCustomRecipe(ctx, imgRecipeID, RecipePatchRequest{
		Category: &newCat,
		WorkflowJSON: map[string]any{
			"engine":           "custom",
			"gateway_protocol": "openai-chat",
			"model_id":         "org/images-demo",
			"port":             8311,
			"start_command":    "python3 serve.py --port {port}",
		},
	}, "test"); err != nil {
		t.Fatalf("更新自定义配方失败: %v", err)
	}
	rotated, err := svc.RotateDeploymentKey(ctx, imgDepID, true, "https://gw.example.test", "test")
	if err != nil {
		t.Fatalf("重签专属密钥失败: %v", err)
	}
	var rotatedScopesRaw string
	if err := store.Reader().QueryRow("SELECT scopes_json FROM gateway_keys WHERE id=?", *rotated.GatewayAccess.APIKeyID).Scan(&rotatedScopesRaw); err != nil {
		t.Fatal(err)
	}
	var rotatedScopes []string
	_ = json.Unmarshal([]byte(rotatedScopesRaw), &rotatedScopes)
	if !slices.Equal(rotatedScopes, []string{"images"}) {
		t.Fatalf("重签密钥未沿用部署固化协议 openai-image 的作用域，实际 scopes=%v", rotatedScopes)
	}
}

// TestR45RecipesSecretRedactionAndRuneTrimSnippet 验证配方域全部凭据脱敏覆盖率与按字符切片不破坏中文多字节字符。
func TestR45RecipesSecretRedactionAndRuneTrimSnippet(t *testing.T) {
	// 全部使用明显拼接假占位符，避免真实凭据入库
	fakeSecrets := []struct {
		label  string
		sample string
		needle string
	}{
		{"通用sk密钥", "sk-" + "FAKE000012345678", "FAKE000012345678"},
		{"网关密钥", "sk-nexus-" + "FAKE0000ABCD", "FAKE0000ABCD"},
		{"HF令牌", "hf_" + "FAKE0000HFTOKEN", "FAKE0000HFTOKEN"},
		{"GitHub旧令牌", "ghp_" + "FAKE0000GHTOKEN", "FAKE0000GHTOKEN"},
		{"GitHub细粒度令牌", "github_pat_" + "FAKE0000PATTOKEN", "FAKE0000PATTOKEN"},
		{"谷歌客户端密文", "GOCSPX-" + "FAKE0000GOOGSEC", "FAKE0000GOOGSEC"},
		{"谷歌多段访问令牌", "ya29." + "FAKE0000.MULTI.SEGMENT_TOK", "MULTI.SEGMENT_TOK"},
		{"谷歌刷新令牌", "1//" + "0FAKE0000REFRESH_TOK", "0FAKE0000REFRESH_TOK"},
		{"云访问标识AKIA", "AKIA" + "0000FAKE0000TEST", "0000FAKE0000TEST"},
		{"云临时标识ASIA", "ASIA" + "0000FAKE0000TEMP", "0000FAKE0000TEMP"},
		{"会话令牌nxs", "nxs_" + "FAKE0000SESSION", "FAKE0000SESSION"},
		{"流票据nxt", "nxt_" + "FAKE0000TICKET", "FAKE0000TICKET"},
		{"标准JWT", "eyJ" + "hbGciOiJIUzI1NiJ9.eyJ" + "zdWIiOiJ0ZXN0In0.FAKE" + "SIG0000", "FAKESIG0000"},
		{"Bearer头", "Bearer " + "FAKE0000BEARERTOK", "FAKE0000BEARERTOK"},
		{"Basic头", "Basic " + "RkFLRTAwMDA6UEFTUw==", "RkFLRTAwMDA6UEFTUw=="},
		{"接口密钥头", "x-api-key: " + "FAKE0000HEADERKEY", "FAKE0000HEADERKEY"},
		{"客户端密文参数", "client_secret=" + "FAKE0000CSECRET", "FAKE0000CSECRET"},
		{"代理查询票据", "https://rt.example.test/p?colab-runtime-proxy-token=" + "FAKE0000PROXYTOK" + "&v=1", "FAKE0000PROXYTOK"},
		{"数据库带密串", "postgres://" + "appuser:FAKE0000DBPASS@db.example.test:5432/nexus", "FAKE0000DBPASS"},
		{"代理带密串", "socks5h://" + "proxyu:FAKE0000PXPASS@proxy.example.test:1080", "FAKE0000PXPASS"},
		{"libpq密码参数", "host=db.local password='" + "FAKE\\'0000PGPASS" + "' sslpassword=" + "FAKE0000SSLPASS", "FAKE0000SSLPASS"},
	}

	t.Run("trimSnippet按字符切片且先脱敏后截断", func(t *testing.T) {
		cn := "中文报错信息一二三四五六七八九十"
		got := trimSnippet(cn, 6)
		if !utf8.ValidString(got) || got != "中文报错信息..." {
			t.Fatalf("trimSnippet 必须按字符切片并保持合法 UTF-8，实际 %q", got)
		}
		// 凭据紧贴截断边界时必须先脱敏再截断，绝不漏出凭据前缀
		boundary := strings.Repeat("甲", 15) + " " + "GOCSPX-" + "FAKE0000BOUNDARY999"
		gotBoundary := trimSnippet(boundary, 22)
		if !utf8.ValidString(gotBoundary) || strings.Contains(gotBoundary, "GOCSPX-") || strings.Contains(gotBoundary, "FAKE0000") {
			t.Fatalf("截断边界上的凭据未能完整脱敏: %q", gotBoundary)
		}
		// 正常日志文案不应误伤
		benign := "https://huggingface.co/Qwen/Qwen4 disk-space-12345678 exit code=1"
		if gotBenign := trimSnippet(benign, 200); gotBenign != benign {
			t.Fatalf("正常日志文案被误脱敏: got=%q want=%q", gotBenign, benign)
		}
	})

	t.Run("配方导出与工具函数全量脱敏", func(t *testing.T) {
		ctx := t.Context()
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		var lines []string
		for _, item := range fakeSecrets {
			lines = append(lines, item.label+"="+item.sample)
		}
		joined := strings.Join(lines, "\n")

		// 1. trimSnippet 与 nonEmptyLines 逐类校验
		for _, item := range fakeSecrets {
			if out := trimSnippet("err: "+item.sample, 200); strings.Contains(out, item.needle) {
				t.Errorf("trimSnippet 未脱敏 %s: %q", item.label, out)
			}
			for _, ln := range nonEmptyLines("line: " + item.sample) {
				if strings.Contains(ln, item.needle) {
					t.Errorf("nonEmptyLines 未脱敏 %s: %q", item.label, ln)
				}
			}
			parsed := parseNodeResetOutput("stdout: " + item.sample + "\n" + runtimes.NodeResetDoneMarker)
			for _, ln := range parsed.Logs {
				if strings.Contains(ln, item.needle) {
					t.Errorf("parseNodeResetOutput 未脱敏 %s: %q", item.label, ln)
				}
			}
		}

		// 2. 导出配方模板脱敏校验
		rec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
			Name:            "脱敏验证配方",
			Category:        "custom",
			Description:     "含假凭据 " + "GOCSPX-" + "FAKE0000DESC99",
			EstimatedVRAMGB: 8,
			EstimatedDiskGB: 12,
			WorkflowJSON: map[string]any{
				"engine":        "custom",
				"model_id":      "org/redact-test",
				"port":          8000,
				"start_command": "echo " + joined,
			},
		}, "test")
		if err != nil {
			t.Fatal(err)
		}
		exp, err := svc.ExportRecipeTemplate(ctx, rec.ID)
		if err != nil {
			t.Fatal(err)
		}
		rawExp, _ := json.Marshal(exp)
		expStr := string(rawExp)
		if strings.Contains(expStr, "FAKE0000DESC99") {
			t.Errorf("ExportRecipeTemplate 未脱敏配方描述中的凭据: %s", expStr)
		}
		for _, item := range fakeSecrets {
			if strings.Contains(expStr, item.needle) {
				t.Errorf("ExportRecipeTemplate 未脱敏 %s（残留 %q）", item.label, item.needle)
			}
		}
	})

	t.Run("ResetNode失败与成功日志以及SearchHubModels异常体均脱敏", func(t *testing.T) {
		ctx := t.Context()
		svc, store, _, _, _, _ := setupTestEnv(t, core.ModeLive)
		node := "node-r45-redact"
		insertTestNode(t, store, node, "脱敏重置卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())
		fakeTok := "GOCSPX-" + "FAKE0000RESETERR"
		fakePG := "postgres://" + "admin:FAKE0000RESETPG@db.example.test:5432/app"
		fakeHubTok := "github_pat_" + "FAKE0000HUBBODY"

		// 1. ResetNode 失败报错脱敏
		var mu sync.Mutex
		failReset := true
		svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			mu.Lock()
			f := failReset
			mu.Unlock()
			if f {
				return "out " + fakeTok, "stderr " + fakePG + " " + fakeTok, 1, errors.New("tunnel " + fakePG)
			}
			return "stdout " + fakeTok + "\n__NEXUS_RESET_KILLED__:0\n__NEXUS_RESET_DONE__\n", "stderr " + fakePG, 0, nil
		})
		_, resetErr := svc.ResetNode(ctx, node, NodeResetRequest{}, "test")
		if resetErr == nil {
			t.Fatal("预期 ResetNode 返回失败")
		}
		if strings.Contains(resetErr.Error(), "FAKE0000RESETERR") || strings.Contains(resetErr.Error(), "FAKE0000RESETPG") {
			t.Fatalf("ResetNode 失败错误泄露凭据: %v", resetErr)
		}

		// 2. ResetNode 成功返回 Logs（stdout + stderr）脱敏
		mu.Lock()
		failReset = false
		mu.Unlock()
		okRes, err := svc.ResetNode(ctx, node, NodeResetRequest{}, "test")
		if err != nil {
			t.Fatalf("ResetNode 成功路径意外报错: %v", err)
		}
		allLogs := strings.Join(okRes.Logs, "\n")
		if strings.Contains(allLogs, "FAKE0000RESETERR") || strings.Contains(allLogs, "FAKE0000RESETPG") {
			t.Fatalf("ResetNode 返回 Logs 泄露凭据: %s", allLogs)
		}

		// 3. SearchHubModels 上游非 200 响应体脱敏
		badHub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte("上游拒绝访问：" + fakeHubTok + " 代理 " + fakePG))
		}))
		defer badHub.Close()
		svc.SetHubEndpointsForTest(badHub.URL, badHub.URL, badHub.Client())
		_, hubErr := svc.SearchHubModels(ctx, "qwen", "llm", "downloads", 5, false)
		if hubErr == nil {
			t.Fatal("预期 SearchHubModels 返回 401 上游错误")
		}
		if strings.Contains(hubErr.Error(), "FAKE0000HUBBODY") || strings.Contains(hubErr.Error(), "FAKE0000RESETPG") {
			t.Fatalf("SearchHubModels 上游报错泄露凭据: %v", hubErr)
		}

		// 4. DeployRecipe 下发失败返回错误脱敏
		svc.executor = cleanupExecutorFunc(func(string) (string, string, int, error) {
			return "out " + fakeTok, "err " + fakePG, 1, errors.New("ssh " + fakePG + " " + fakeTok)
		})
		_, depErr := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID: "model-voxcpm2",
			NodeID:   &node,
			Params:   map[string]any{"port": 8399},
		}, "", "test")
		if depErr == nil {
			t.Fatal("预期 DeployRecipe 下发失败返回错误")
		}
		if strings.Contains(depErr.Error(), "FAKE0000RESETERR") || strings.Contains(depErr.Error(), "FAKE0000RESETPG") {
			t.Fatalf("DeployRecipe 失败报错泄露凭据: %v", depErr)
		}
	})
}
