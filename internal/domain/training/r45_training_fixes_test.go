// 本文件对模型训练域统一修复波次 2A 的全部 5 项高危（P1）与 3 项中危（P2）缺陷执行真实行为回归验证。
package training

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// TestR45P1StageTimeoutAndDisconnectConfirmRemoteStop 验证 P1-1：
// 1. runScript 内部必须为 timeout 参数派生带截止时间的子上下文，即使外层 ctx 无超时也能在 export 超时时取消；
// 2. prep 与 export 无论超时还是通道中断（即使外层 ctx.Err()==nil），都必须无条件尝试远端阶段取消；
// 3. 若远端取消未获得明确 stopped=true 回执，failPreparing/fail 不得提前释放节点占用，交由失联巡检按原阶段令牌确认停止后再回收。
func TestR45P1StageTimeoutAndDisconnectConfirmRemoteStop(t *testing.T) {
	t.Run("export无外层截止时间时仍派生超时子上下文并无条件取消远端阶段", func(t *testing.T) {
		var sawDeadline atomic.Bool
		var cancelCount atomic.Int32
		var cancelToken atomic.Value

		base := newV27NodeStub()
		node := r33Node{base, func(cmd string) (string, error) { return "", nil }}
		_ = node
		custom := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, _ string, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py export ") {
					if _, ok := ctx.Deadline(); ok {
						sawDeadline.Store(true)
					}
					// 模拟通道中断错误（外层 ctx 未取消）。
					return "", "", 1, errors.New("模拟导出通道断链")
				}
				if strings.Contains(cmd, "voice_train.py cancel ") {
					cancelCount.Add(1)
					cancelToken.Store(cmd)
					return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, "node-v27", cmd, timeout)
			},
		}
		svc, _, _, _ := setupV27TrainingFixture(t, custom)
		lease := ownerLease{owner: "ctrl-a", token: "tok-export-deadline"}
		// 外层 ctx 刻意不设截止时间，模拟 monitor->save 的真实调用。
		_, err := svc.runScript(lease.bind(context.Background()), "node-v27", "export", testClaimID, Models["voxcpm2"], map[string]any{"voice_id": "voice-0123456789ab"}, 5*time.Second)
		if err == nil {
			t.Fatal("导出断链应返回错误")
		}
		if !sawDeadline.Load() {
			t.Fatal("runScript 未为 timeout 派生带截止时间的子上下文")
		}
		if cancelCount.Load() != 1 {
			t.Fatalf("export 通道中断未无条件触发远端阶段取消，实际取消次数=%d", cancelCount.Load())
		}
		cmd, _ := cancelToken.Load().(string)
		if !strings.Contains(cmd, `"stage":"export"`) || !strings.Contains(cmd, `"token":"tok-export-deadline"`) {
			t.Fatalf("远端取消未携带原始导出阶段令牌：%s", cmd)
		}
	})

	t.Run("export真实超时触发子上下文过期并无条件取消远端阶段", func(t *testing.T) {
		var cancelCount atomic.Int32
		base := newV27NodeStub()
		custom := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py export ") {
					<-ctx.Done()
					return "", "", 1, ctx.Err()
				}
				if strings.Contains(cmd, "voice_train.py cancel ") {
					cancelCount.Add(1)
					return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, _, _ := setupV27TrainingFixture(t, custom)
		lease := ownerLease{owner: "ctrl-a", token: "tok-export-real-to"}
		_, err := svc.runScript(lease.bind(context.Background()), "node-v27", "export", testClaimID, Models["voxcpm2"], map[string]any{"voice_id": "voice-0123456789ab"}, 40*time.Millisecond)
		if err == nil || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
			t.Fatalf("export 真实超时应触发子上下文超时报错，实际：%v", err)
		}
		if cancelCount.Load() != 1 {
			t.Fatalf("export 真实超时后未触发远端阶段取消，实际次数=%d", cancelCount.Load())
		}
	})

	t.Run("prep断链且取消未确认停止时保留节点占用直至巡检按原令牌确认停止", func(t *testing.T) {
		var allowStop atomic.Bool
		var cancelCmds sync.Map
		var cancelCount atomic.Int32

		base := newV27NodeStub()
		custom := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py prep ") {
					// 模拟隧道异常断链，此时外层 ctx.Err() 仍为 nil。
					return "", "", 1, errors.New("模拟整理隧道中断")
				}
				if strings.Contains(cmd, "voice_train.py cancel ") {
					n := cancelCount.Add(1)
					cancelCmds.Store(n, cmd)
					if !allowStop.Load() {
						return "", "", 1, errors.New("模拟节点暂不可达")
					}
					return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, _, _ := setupV27TrainingFixture(t, custom)
		job, err := svc.Create(t.Context(), CreateInput{
			Name:     "断链保占用音色",
			NodeID:   "node-v27",
			AudioB64: base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000)),
		})
		if err != nil {
			t.Fatal(err)
		}
		// 等待后台 prepare 协程退出。
		svc.bg.Wait()

		if cancelCount.Load() == 0 {
			t.Fatal("prep 通道断链后未尝试远端取消")
		}
		// 尚未获明确停止回执前，绝不能标为 failed 或提前释放节点占用。
		got, err := svc.Get(t.Context(), job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != StatusPreparing {
			t.Fatalf("未确认远端停止前误释放任务状态：期望 %s，实际 %s (error=%q)", StatusPreparing, got.Status, got.Error)
		}
		if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || !busy {
			t.Fatalf("未确认远端停止前提前释放节点占用：busy=%v err=%v", busy, err)
		}
		// 节点仍不可达时巡检一次，仍须保持占用。
		svc.RecoverStaleJobs(t.Context())
		if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || !busy {
			t.Fatalf("巡检仍未确认停止却释放了节点占用：busy=%v err=%v", busy, err)
		}
		// 节点恢复并返回明确 stopped=true 回执后，巡检按原令牌回收任务并释放节点。
		allowStop.Store(true)
		svc.RecoverStaleJobs(t.Context())
		after, err := svc.Get(t.Context(), job.ID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != StatusFailed || after.FinishedAt == "" {
			t.Fatalf("巡检确认停止后应回收为 failed 并记录结束时间，实际 %+v", after)
		}
		if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || busy {
			t.Fatalf("巡检确认停止后未释放节点占用：busy=%v err=%v", busy, err)
		}
	})

	t.Run("export断链且取消未确认停止时保留节点占用直至巡检按原令牌确认停止", func(t *testing.T) {
		var allowStop atomic.Bool
		var cancelCount atomic.Int32
		var lastCancelCmd atomic.Value

		base := newV27NodeStub()
		custom := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py export ") {
					return "", "", 1, errors.New("模拟导出网络超时断链")
				}
				if strings.Contains(cmd, "voice_train.py cancel ") {
					cancelCount.Add(1)
					lastCancelCmd.Store(cmd)
					if !allowStop.Load() {
						return "", "", 1, errors.New("模拟取消无回执")
					}
					return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, custom)
		seedClaim(t, svc, StatusSaving, "")
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token = 'released' WHERE id = ?`, testClaimID); err != nil {
			t.Fatal(err)
		}

		svc.RecoverStaleJobs(t.Context())
		svc.bg.Wait()

		if cancelCount.Load() == 0 {
			t.Fatal("export 失败后未尝试远端阶段取消")
		}
		got, err := svc.Get(t.Context(), testClaimID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != StatusSaving || got.FinishedAt != "" {
			t.Fatalf("export 未确认远端停止前提前标为结束：status=%s finished_at=%q error=%q", got.Status, got.FinishedAt, got.Error)
		}
		if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || !busy {
			t.Fatalf("export 未确认停止前提前释放节点占用：busy=%v err=%v", busy, err)
		}

		// 允许取消返回明确回执后，巡检按原 export 阶段令牌确认停止并释放节点。
		allowStop.Store(true)
		svc.RecoverStaleJobs(t.Context())
		after, err := svc.Get(t.Context(), testClaimID)
		if err != nil {
			t.Fatal(err)
		}
		if after.Status != StatusFailed || after.FinishedAt == "" {
			t.Fatalf("export 巡检确认停止后应回收为 failed，实际 %+v", after)
		}
		if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || busy {
			t.Fatalf("export 巡检确认停止后未释放节点占用：busy=%v err=%v", busy, err)
		}
		cmd, _ := lastCancelCmd.Load().(string)
		if !strings.Contains(cmd, `"stage":"export"`) {
			t.Fatalf("export 巡检取消命令未指定 export 阶段：%s", cmd)
		}
	})
}

// TestR45P1CancelPreparingNoRaceWithRemoteKill 验证 P1-2：
// 当远端 stop_stage 立即强杀 prep 导致后台整理协程在 cancel 返回前就收到非零退出码时，
// 无论同副本还是跨副本取消，都不得被 failPreparing 抢先写为 failed 导致 Cancel 返 409。
func TestR45P1CancelPreparingNoRaceWithRemoteKill(t *testing.T) {
	for _, crossReplica := range []bool{false, true} {
		name := "同副本远端立即强杀prep无竞态"
		if crossReplica {
			name = "跨副本远端立即强杀prep无竞态"
		}
		t.Run(name, func(t *testing.T) {
			prepEntered := make(chan struct{})
			remoteKilled := make(chan struct{})
			prepReturned := make(chan struct{})
			killOnce := sync.OnceFunc(func() { close(remoteKilled) })

			base := newV27NodeStub()
			node := &r45ScriptNode{
				v27NodeStub: base,
				execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
					if strings.Contains(cmd, "voice_train.py prep ") {
						close(prepEntered)
						// 模拟真实远端：不依赖本地 ctx，仅在远端 cancel 强杀后立刻以非零码返回。
						<-remoteKilled
						defer close(prepReturned)
						return "", "Terminated", 143, nil
					}
					if strings.Contains(cmd, "voice_train.py cancel ") {
						// 先模拟远端发 SIGTERM 打断 prep 通道，并等 prep 协程处理完退出逻辑，再返回 cancel 回执。
						killOnce()
						select {
						case <-prepReturned:
						case <-time.After(2 * time.Second):
						}
						time.Sleep(40 * time.Millisecond)
						return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
					}
					return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
				},
			}

			svcA, gw, store, dir := setupV27TrainingFixture(t, node)
			svcA.SetClusterOwnership(true)
			svcA.SetInstanceID("replica-a")

			job, err := svcA.Create(t.Context(), CreateInput{
				Name:     "取消竞态音色",
				NodeID:   "node-v27",
				AudioB64: base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000)),
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-prepEntered:
			case <-time.After(3 * time.Second):
				t.Fatal("后台准备未进入远端 prep 阶段")
			}

			cancelSvc := svcA
			if crossReplica {
				svcB := NewService(store, node, nil, v27TestVoiceRegistry{gw: gw}, dir, core.ModeLive)
				t.Cleanup(svcB.Shutdown)
				svcB.SetClusterOwnership(true)
				svcB.SetInstanceID("replica-b")
				cancelSvc = svcB
			}

			if err := cancelSvc.Cancel(t.Context(), job.ID); err != nil {
				t.Fatalf("主动取消 preparing 任务被竞态打断（期望成功，实际报错）：%v", err)
			}
			svcA.bg.Wait()

			got, err := svcA.Get(t.Context(), job.ID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != StatusCancelled || got.Error != "" || got.FinishedAt == "" {
				t.Fatalf("取消后被误写为异常状态：status=%s error=%q finished_at=%q", got.Status, got.Error, got.FinishedAt)
			}
			if busy, err := svcA.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || busy {
				t.Fatalf("取消后仍占用节点：busy=%v err=%v", busy, err)
			}
		})
	}
}

// TestR45P1CancelReclaimsDeletedOrVerifiedStoppedNode 验证 P1-3：
// 节点已删除或已确认停机（status='stopped' AND verified_stopped=1）时：
// 1. 取消卡在上传/切句中的 preparing 任务必须直接本地收回并立即打断本地阻塞，不返 400、不留 25 分钟僵尸态；
// 2. 取消训练中任务同样跳过远端在线探测直接置为 cancelled；
// 3. 未确认停机（verified_stopped=0）节点仍须拒止不提前释放。
func TestR45P1CancelReclaimsDeletedOrVerifiedStoppedNode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		deleteIt bool
		verified int
		wantOK   bool
	}{
		{name: "节点已删除允许本地取消整理与训练", deleteIt: true, wantOK: true},
		{name: "节点已确认停机允许本地取消整理与训练", verified: 1, wantOK: true},
		{name: "节点未确认停机拒绝盲目释放", verified: 0, wantOK: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			prepEntered := make(chan struct{})
			prepCanceled := make(chan struct{})
			var remoteCancelCalled atomic.Int32

			base := newV27NodeStub()
			node := &r45ScriptNode{
				v27NodeStub: base,
				execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
					if strings.Contains(cmd, "voice_train.py prep ") {
						close(prepEntered)
						<-ctx.Done()
						close(prepCanceled)
						return "", "", 1, ctx.Err()
					}
					if strings.Contains(cmd, "voice_train.py cancel ") {
						remoteCancelCalled.Add(1)
					}
					return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
				},
			}
			svc, _, store, _ := setupV27TrainingFixture(t, node)
			job, err := svc.Create(t.Context(), CreateInput{
				Name:     "僵尸收回音色",
				NodeID:   "node-v27",
				AudioB64: base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000)),
			})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-prepEntered:
			case <-time.After(3 * time.Second):
				t.Fatal("未进入 prep 阶段")
			}

			// 将节点切换为已删除 / 已确认停机 / 未确认停机。
			if tc.deleteIt {
				if _, err := store.SQL.Exec(`DELETE FROM pool_nodes WHERE id = 'node-v27'`); err != nil {
					t.Fatal(err)
				}
			} else {
				if _, err := store.SQL.Exec(`UPDATE pool_nodes SET status = 'stopped', verified_stopped = ? WHERE id = 'node-v27'`, tc.verified); err != nil {
					t.Fatal(err)
				}
			}

			err = svc.Cancel(t.Context(), job.ID)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("期望本地收回取消成功，实际失败：%v", err)
				}
				select {
				case <-prepCanceled:
				case <-time.After(2 * time.Second):
					t.Fatal("本地收回取消未立即打断阻塞中的 prepare 协程")
				}
				got, getErr := svc.Get(t.Context(), job.ID)
				if getErr != nil || got.Status != StatusCancelled || got.FinishedAt == "" {
					t.Fatalf("本地收回取消后状态异常：%+v err=%v", got, getErr)
				}
				if remoteCancelCalled.Load() != 0 {
					t.Fatalf("已删/已确认停机节点不应发起远端取消命令，实际调用 %d 次", remoteCancelCalled.Load())
				}
				if delErr := svc.Delete(t.Context(), job.ID); delErr != nil {
					t.Fatalf("取消后应可直接删除任务，实际：%v", delErr)
				}
			} else {
				if err == nil {
					t.Fatal("未确认停机节点不应允许跳过远端核实直接取消")
				}
				got, _ := svc.Get(t.Context(), job.ID)
				if got.Status != StatusPreparing {
					t.Fatalf("未确认停机拒绝取消后任务状态应保持 preparing，实际 %s", got.Status)
				}
				// 清理阻塞协程避免测试退出卡顿。
				svc.Shutdown()
				return
			}

			// 同场景验证训练中（StatusTraining）任务遇到节点已删除/已确认停机可直接本地取消。
			trainID := "train-334455667788"
			now := core.UTCNowISO()
			if _, err := store.SQL.Exec(
				`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, started_at, created_at, updated_at)
				 VALUES (?, 'voice', 'voxcpm2', 'zh', '训练中停卡音色', 'node-v27', 'training', ?, ?, ?)`,
				trainID, now, now, now,
			); err != nil {
				t.Fatal(err)
			}
			if err := svc.Cancel(t.Context(), trainID); err != nil {
				t.Fatalf("训练中任务遇已删/已确认停机节点取消应成功，实际：%v", err)
			}
			gotTrain, err := svc.Get(t.Context(), trainID)
			if err != nil || gotTrain.Status != StatusCancelled || gotTrain.FinishedAt == "" {
				t.Fatalf("训练中任务本地取消后状态异常：%+v err=%v", gotTrain, err)
			}
		})
	}

	t.Run("节点已确认停机时巡检可主动中断本机挂起的prepare破除25分钟僵尸态", func(t *testing.T) {
		prepEntered := make(chan struct{})
		prepCanceled := make(chan struct{})
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py prep ") {
					close(prepEntered)
					<-ctx.Done()
					close(prepCanceled)
					return "", "", 1, ctx.Err()
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		svc.SetClusterOwnership(true)
		job, err := svc.Create(t.Context(), CreateInput{
			Name:     "巡检破僵尸音色",
			NodeID:   "node-v27",
			AudioB64: base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000)),
		})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case <-prepEntered:
		case <-time.After(3 * time.Second):
			t.Fatal("未进入 prep 阶段")
		}
		if _, err := store.SQL.Exec(`UPDATE pool_nodes SET status = 'stopped', verified_stopped = 1 WHERE id = 'node-v27'`); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())
		select {
		case <-prepCanceled:
		case <-time.After(2 * time.Second):
			t.Fatal("巡检未中断已停机节点上挂起的本机 prepare 协程")
		}
		got, err := svc.Get(t.Context(), job.ID)
		if err != nil || got.Status != StatusFailed || !strings.Contains(got.Error, "已确认停机") {
			t.Fatalf("巡检回收已停机节点准备任务结果异常：%+v err=%v", got, err)
		}
	})
}

// TestR45P1ControlPlaneDiskSpaceValidation 验证 P1-4 磁盘空间校验：
// 1. 导出前目标卷低于安全保留阈值时直接拒绝，不浪费显卡执行远端 export；
// 2. 下载前可用空间不足以容纳声明权重总大小与安全保留阈值之和时，在发起 DownloadFromNode 前拦截；
// 3. 空间充足及真实系统磁盘探针正常放行。
func TestR45P1ControlPlaneDiskSpaceValidation(t *testing.T) {
	t.Run("真实操作系统磁盘探针返回正值可用空间", func(t *testing.T) {
		avail, err := availableDiskBytes(t.TempDir())
		if err != nil || avail == 0 {
			t.Fatalf("真实磁盘空间探针异常：avail=%d err=%v", avail, err)
		}
	})

	t.Run("导出前剩余空间低于安全预留阈值时直接拦截且不触发远端export", func(t *testing.T) {
		node := newV27NodeStub()
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		svc.diskFreeBytesFn = func(string) (uint64, error) { return 100 << 20, nil } // 仅剩 100 MiB < 512 MiB
		seedClaim(t, svc, StatusSaving, "")
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token = 'released' WHERE id = ?`, testClaimID); err != nil {
			t.Fatal(err)
		}
		svc.Start(t.Context())
		failed := waitJobStatus(t, svc, testClaimID, StatusFailed)
		if !strings.Contains(failed.Error, "控制面磁盘剩余空间不足") {
			t.Fatalf("导出前磁盘不足报错不明确：%q", failed.Error)
		}
		if node.exportCalls.Load() != 0 {
			t.Fatalf("磁盘不足时不应继续调用远端 export，实际调用 %d 次", node.exportCalls.Load())
		}
	})

	t.Run("下载权重前空间不足以覆盖文件大小加预留阈值时在传输前拦截", func(t *testing.T) {
		var dlCalls atomic.Int32
		node := newV27NodeStub()
		node.onDownload = func(ctx context.Context, path string, w io.Writer) error {
			dlCalls.Add(1)
			return errors.New("空间不足时不应触发下载")
		}
		svc, _, _, _ := setupV27TrainingFixture(t, node)
		svc.diskFreeBytesFn = func(string) (uint64, error) { return 600 << 20, nil } // 600 MiB < 200 MiB + 512 MiB
		out := map[string]any{
			"files": map[string]any{
				"lora_weights.safetensors": map[string]any{"size": float64(200 << 20)},
				"lora_config.json":         map[string]any{"size": float64(1024)},
			},
		}
		err := svc.downloadLora(t.Context(), Job{ID: testClaimID, NodeID: "node-v27", Model: "voxcpm2"}, out, t.TempDir())
		if err == nil || !strings.Contains(err.Error(), "控制面磁盘剩余空间不足") {
			t.Fatalf("downloadLora 空间不足应报错拦截，实际：%v", err)
		}
		if dlCalls.Load() != 0 {
			t.Fatalf("空间不足拦截前发生了远端下载，次数=%d", dlCalls.Load())
		}
	})
}

// TestR45P1CleanupOrphansSourceWavAndRemoteVoiceCache 验证 P1-4（暂存清理、source.wav 清理、仅存云盘远端缓存清理）：
func TestR45P1CleanupOrphansSourceWavAndRemoteVoiceCache(t *testing.T) {
	t.Run("UploadToNode成功后立即清理本地source.wav", func(t *testing.T) {
		svc, _, _, _ := setupV27TrainingFixture(t, newV27NodeStub())
		job, err := svc.Create(t.Context(), CreateInput{
			Name:     "上传后清原录音",
			NodeID:   "node-v27",
			AudioB64: base64.StdEncoding.EncodeToString(makeTestWAV(65, 16000)),
		})
		if err != nil {
			t.Fatal(err)
		}
		waitJobStatus(t, svc, job.ID, StatusReview)
		srcPath := filepath.Join(svc.jobDir(job.ID), "source.wav")
		if _, err := os.Stat(srcPath); !os.IsNotExist(err) {
			t.Fatalf("UploadToNode 成功进入 review 后本地 source.wav 仍残留：%v", err)
		}
	})

	t.Run("服务启动自动清理未被引用的孤儿暂存目录与试听临时文件", func(t *testing.T) {
		svc, gw, _, dir := setupV27TrainingFixture(t, newV27NodeStub())
		loraRoot := filepath.Dir(gw.VoiceLoraDir("voice-000000000000"))
		orphanStage := filepath.Join(loraRoot, ".nexus-archive-orphan1")
		orphanPrev := filepath.Join(loraRoot, ".nexus-archive-orphan2-previous")
		keepVoice := gw.VoiceLoraDir("voice-abcdef123456")
		for _, d := range []string{orphanStage, orphanPrev, keepVoice} {
			if err := os.MkdirAll(d, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(d, "data.bin"), []byte("payload"), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		orphanJobDir := filepath.Join(dir, "training", "train-0123456789ab")
		if err := os.MkdirAll(orphanJobDir, 0o700); err != nil {
			t.Fatal(err)
		}
		orphanPart := filepath.Join(orphanJobDir, ".sample-crash123.part")
		keepSample := filepath.Join(orphanJobDir, "sample.wav")
		if err := os.WriteFile(orphanPart, []byte("partial"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keepSample, []byte("real"), 0o600); err != nil {
			t.Fatal(err)
		}

		// 崩溃残留早于启动清理宽限期，回拨修改时间。
		for _, p := range []string{orphanStage, orphanPrev, orphanPart} {
			old := time.Now().Add(-time.Hour)
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		svc.Start(t.Context())

		for _, gone := range []string{orphanStage, orphanPrev, orphanPart} {
			if _, err := os.Stat(gone); !os.IsNotExist(err) {
				t.Fatalf("服务启动未清理孤儿暂存文件或目录 %s：%v", gone, err)
			}
		}
		for _, kept := range []string{keepVoice, keepSample} {
			if _, err := os.Stat(kept); err != nil {
				t.Fatalf("服务启动误删了正常业务文件 %s：%v", kept, err)
			}
		}
	})

	t.Run("集群模式存在其他存活副本活跃归档时不误删其暂存目录与试听临时文件", func(t *testing.T) {
		svc, gw, store, dir := setupV27TrainingFixture(t, newV27NodeStub())
		svc.SetClusterOwnership(true)
		svc.SetInstanceID("replica-b")
		seedClaim(t, svc, StatusSaving, "replica-a")
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token = 'tok-live-a' WHERE id = ?`, testClaimID); err != nil {
			t.Fatal(err)
		}
		loraRoot := filepath.Dir(gw.VoiceLoraDir("voice-000000000000"))
		activeStage := filepath.Join(loraRoot, ".nexus-archive-active-a")
		if err := os.MkdirAll(activeStage, 0o700); err != nil {
			t.Fatal(err)
		}
		activeJobDir := filepath.Join(dir, "training", testClaimID)
		if err := os.MkdirAll(activeJobDir, 0o700); err != nil {
			t.Fatal(err)
		}
		activePart := filepath.Join(activeJobDir, ".sample-active.part")
		if err := os.WriteFile(activePart, []byte("downloading"), 0o600); err != nil {
			t.Fatal(err)
		}

		svc.cleanupOrphanArtifacts(t.Context())

		if _, err := os.Stat(activeStage); err != nil {
			t.Fatalf("误删了其他存活副本正在写入的归档暂存目录：%v", err)
		}
		if _, err := os.Stat(activePart); err != nil {
			t.Fatalf("误删了其他存活副本正在写入的试听临时文件：%v", err)
		}
	})

	t.Run("save_server为0时远端导出命令携带私有音色缓存安全清理而save_server为1时不清理", func(t *testing.T) {
		for _, saveServer := range []bool{false, true} {
			name := "仅存云盘清理远端音色缓存"
			if saveServer {
				name = "存服务器保留远端音色缓存"
			}
			t.Run(name, func(t *testing.T) {
				var capturedExportCmd atomic.Value
				base := newV27NodeStub()
				base.drivePathOut = "我的云端硬盘/星穹训练/测试目录"
				node := &r45ScriptNode{
					v27NodeStub: base,
					execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
						if strings.Contains(cmd, "voice_train.py export ") {
							capturedExportCmd.Store(cmd)
						}
						return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
					},
				}
				svc, _, store, _ := setupV27TrainingFixture(t, node)
				jobID := "train-998877665544"
				now := core.UTCNowISO()
				if _, err := store.SQL.Exec(
					`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, created_at, updated_at)
					 VALUES (?, 'voice', 'voxcpm2', 'zh', '缓存回收测试', 'node-v27', 'saving', ?, 1, 'voice-123456abcdef', ?, ?)`,
					jobID, b2i(saveServer), now, now,
				); err != nil {
					t.Fatal(err)
				}
				svc.Start(t.Context())
				waitJobStatus(t, svc, jobID, StatusDone)

				cmd, _ := capturedExportCmd.Load().(string)
				if cmd == "" {
					t.Fatal("未捕获到远端 export 命令")
				}
				hasCleanup := strings.Contains(cmd, "_cleanup_tmp_voice_cache") && strings.Contains(cmd, "voice-123456abcdef")
				if !saveServer && !hasCleanup {
					t.Fatalf("save_server=0 导出命令未包含远端私有音色缓存安全清理逻辑：\n%s", cmd)
				}
				if saveServer && hasCleanup {
					t.Fatalf("save_server=1 不应在导出后删除远端私有音色缓存：\n%s", cmd)
				}
			})
		}
	})
}

// TestR45P1RunnerTailTextAndErrorsRedactSecrets 验证 P1-6（#1657 第 1 项训练域脱敏）：
// tailText、runScript 报错与 monitor 失败落库均须对各类敏感凭据做完整脱敏，绝不将明文写入库表或日志。
func TestR45P1RunnerTailTextAndErrorsRedactSecrets(t *testing.T) {
	// 全部采用显式测试假值占位，严禁出现真实凭据。
	fakeSamples := []struct {
		label  string
		secret string
		line   string
	}{
		{"网关密钥", "sk-nexus-fake0000testonly", "err token=sk-nexus-fake0000testonly failed"},
		{"通用模型密钥", "sk-fake0000testonly9999", "upstream key sk-fake0000testonly9999 rejected"},
		{"谷歌客户端密文", "GOCSPX-fake0000testonly", "oauth GOCSPX-fake0000testonly invalid"},
		{"谷歌访问令牌", "ya29.fake0000.testonly.seg3", "auth ya29.fake0000.testonly.seg3 expired"},
		{"谷歌刷新令牌", "1//fake0000testonly9999", "refresh 1//fake0000testonly9999 failed"},
		{"代码平台细粒度令牌", "github_pat_fake0000testonly", "git github_pat_fake0000testonly denied"},
		{"云访问密钥", "AKIA0000TESTONLYFAKE", "aws AKIA0000TESTONLYFAKE error"},
		{"请求头鉴权", "fake-bearer-testonly", "Authorization: Bearer fake-bearer-testonly"},
		{"接口密钥头", "fake-xapi-testonly", "x-api-key: fake-xapi-testonly"},
		{"代理查询令牌", "fake-runtime-tok-only", "https://rt.example.test/ws?colab-runtime-proxy-token=fake-runtime-tok-only&x=1"},
		{"带密数据库连接串", "fake-db-pass-only", "postgres://tester:fake-db-pass-only@db.example.test:5432/app?sslpassword=fake-ssl-pass-only"},
	}

	var rawBuf strings.Builder
	for _, s := range fakeSamples {
		rawBuf.WriteString(s.line)
		rawBuf.WriteByte('\n')
	}
	redacted := tailText(rawBuf.String(), 1200)
	for _, s := range fakeSamples {
		if strings.Contains(redacted, s.secret) {
			t.Errorf("tailText 未脱敏 %s（明文 %q 泄露）：%s", s.label, s.secret, redacted)
		}
	}
	if !strings.Contains(redacted, "[已脱敏]") {
		t.Fatalf("tailText 脱敏结果缺少占位符：%s", redacted)
	}

	// 验证即使在截断边界处先脱敏再截断，也不会因半截切片漏出凭据后半段。
	boundary := "prefix " + "Bearer fake-boundary-secret-0000111122223333"
	gotBoundary := tailText(boundary, 25)
	if strings.Contains(gotBoundary, "0000111122223333") || strings.Contains(gotBoundary, "secret") {
		t.Fatalf("tailText 在截断边界未先脱敏再切片，泄露后半段凭据：%q", gotBoundary)
	}

	// 验证 monitor 收到含凭据的 error_tail 写入 training_jobs.error 前已完整脱敏。
	base := newV27NodeStub()
	node := &r45ScriptNode{
		v27NodeStub: base,
		execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
			if strings.Contains(cmd, "voice_train.py status ") {
				payload, _ := json.Marshal(map[string]any{
					"ok":         true,
					"state":      "failed",
					"error_tail": "curl -H 'x-api-key: fake-xapi-db-only' https://rt.example.test/?colab-runtime-proxy-token=fake-rt-db-only sk-fake0000dbonly99",
				})
				return resultMark + string(payload) + "\n", "", 0, nil
			}
			return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
		},
	}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusTraining, "")
	if _, err := store.SQL.Exec(`UPDATE training_jobs SET started_at = created_at, owner_token = 'released' WHERE id = ?`, testClaimID); err != nil {
		t.Fatal(err)
	}
	svc.Start(t.Context())
	failed := waitJobStatus(t, svc, testClaimID, StatusFailed)
	for _, leak := range []string{"fake-xapi-db-only", "fake-rt-db-only", "sk-fake0000dbonly99"} {
		if strings.Contains(failed.Error, leak) {
			t.Fatalf("training_jobs.error 落库包含未脱敏凭据 %q：%s", leak, failed.Error)
		}
	}
}

// TestR45P2Fixes 验证全部 3 项中危（P2）缺陷：
// 1. publishTrainingSample 在任务目录缺失时先创建目录再落盘试听；
// 2. monitor 收到 state="done" 补写 progress_total 与 started_at；
// 3. 并发 Delete 对已不存在记录返回 ErrNotFound（404）而非 ErrConflict（409）。
func TestR45P2Fixes(t *testing.T) {
	t.Run("任务目录缺失时publishTrainingSample自动建目录成功发布试听", func(t *testing.T) {
		svc, _, _, _ := setupV27TrainingFixture(t, newV27NodeStub())
		j := Job{ID: "train-5566778899aa", NodeID: "node-v27", Model: "voxcpm2"}
		// 刻意不预先创建 svc.jobDir(j.ID)，模拟多控制面跨副本归档或恢复库后目录缺失。
		sampleBytes := makeTestWAV(1, 16000)
		out := map[string]any{
			"files": map[string]any{
				"sample.wav": map[string]any{"size": float64(len(sampleBytes))},
			},
		}
		got, err := svc.publishTrainingSample(t.Context(), j, out)
		if err != nil {
			t.Fatalf("缺失任务目录时 publishTrainingSample 应自动创建目录并成功，实际失败：%v", err)
		}
		if !bytes.Equal(got, sampleBytes) {
			t.Fatalf("发布的试听字节与期望不一致：got=%d want=%d", len(got), len(sampleBytes))
		}
	})

	t.Run("监控首轮即达done时补齐progress_total与started_at", func(t *testing.T) {
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py status ") {
					return resultMark + `{"ok":true,"state":"done","step":150,"total":150,"loss":0.25}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-77889900aabb"
		// 模拟 qwen3tts 初始 progress_total=3（轮数）且 started_at 为空（启动回执丢失）。
		if _, err := store.SQL.Exec(
			`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, steps, progress_total, started_at, created_at, updated_at)
			 VALUES (?, 'voice', 'voxcpm2', 'zh', '首轮完成音色', 'node-v27', 'training', 1, 3, 3, '', ?, ?)`,
			jobID, now, now,
		); err != nil {
			t.Fatal(err)
		}
		svc.Start(t.Context())
		done := waitJobStatus(t, svc, jobID, StatusDone)
		if done.ProgressStep != 150 || done.ProgressTotal != 150 {
			t.Fatalf("完成态漏写总步数：step=%d total=%d（期望 150/150）", done.ProgressStep, done.ProgressTotal)
		}
		if done.StartedAt == "" {
			t.Fatal("完成态漏补 started_at 开始时间")
		}
	})

	t.Run("旧监控尚未退出清理时s.watching按租约令牌不吞新租约监控", func(t *testing.T) {
		statusCalled := make(chan struct{}, 1)
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py status ") {
					select {
					case statusCalled <- struct{}{}:
					default:
					}
					return resultMark + `{"ok":true,"state":"done","step":50,"total":50,"loss":0.2}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusTraining, "A")
		newLease := ownerLease{owner: "A", token: "tok-new-monitor"}
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_id = ?, owner_token = ?, started_at = created_at WHERE id = ?`,
			newLease.owner, newLease.token, testClaimID); err != nil {
			t.Fatal(err)
		}
		// 模拟旧监控仍在 defer releaseOwnerLease/stopHB 窗口，s.watching 尚未删除旧令牌。
		svc.mu.Lock()
		svc.watching[testClaimID] = "tok-old-exiting"
		svc.mu.Unlock()

		// 新租约调用 watch 必须覆盖旧令牌并真正拉起新监控，绝不能被旧令牌静默吞掉。
		svc.watch(testClaimID, newLease)
		select {
		case <-statusCalled:
		case <-time.After(3 * time.Second):
			t.Fatal("旧监控占位令牌吞掉了新租约的 watch 启动")
		}
		waitJobStatus(t, svc, testClaimID, StatusDone)
	})

	t.Run("publishArchive删旧备份失败仅打告警不判任务失败且留待启动回收", func(t *testing.T) {
		origRm := removeArchiveBackupFn
		var blockedBackup atomic.Value
		removeArchiveBackupFn = func(p string) error {
			blockedBackup.Store(p)
			return errors.New("模拟旧备份删除遇文件锁失败")
		}
		t.Cleanup(func() { removeArchiveBackupFn = origRm })

		node := newV27NodeStub()
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		voiceID := gateway.NewVoiceID()
		jobID := "train-aabb11223344"
		now := core.UTCNowISO()
		if _, err := gw.RegisterTrainedVoice(t.Context(), voiceID, "修复备份告警音色", "VoxCPM2 训练任务 "+jobID, "voxcpm2", makeTestWAV(1, 16000)); err != nil {
			t.Fatal(err)
		}
		targetDir := gw.VoiceLoraDir(voiceID)
		if err := os.MkdirAll(targetDir, 0o700); err != nil {
			t.Fatal(err)
		}
		// 缺 lora_config.json，触发修复覆盖已有归档分支（进入 backup 替换与删旧备份路径）。
		if err := os.WriteFile(filepath.Join(targetDir, "lora_weights.safetensors"), []byte("OLD"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(
			`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, voice_id, lora_bytes, created_at, updated_at)
			 VALUES (?, 'voice', 'voxcpm2', 'zh', '修复备份告警音色', 'node-v27', 'saving', 1, ?, ?, ?, ?)`,
			jobID, voiceID, len(node.weightData), now, now,
		); err != nil {
			t.Fatal(err)
		}
		svc.Start(t.Context())
		done := waitJobStatus(t, svc, jobID, StatusDone)
		if done.Error != "" {
			t.Fatalf("删旧备份失败不应将已切换成功的修复归档判失败：%+v", done)
		}
		if data, err := os.ReadFile(filepath.Join(targetDir, "lora_weights.safetensors")); err != nil || string(data) != string(node.weightData) {
			t.Fatalf("新权重未正确原子生效：%q err=%v", data, err)
		}
		backupPath, _ := blockedBackup.Load().(string)
		if backupPath == "" {
			t.Fatal("测试未命中修复归档删旧备份路径")
		}
		if _, err := os.Stat(backupPath); err != nil {
			t.Fatalf("预期旧备份目录暂时留存等待孤儿回收：%v", err)
		}
		// 恢复删除函数并调用启动清理，残留的 -previous 旧备份必须被自动回收。
		removeArchiveBackupFn = origRm
		// 遗留旧备份早于启动清理宽限期，回拨修改时间。
		if old := time.Now().Add(-time.Hour); os.Chtimes(backupPath, old, old) != nil {
			t.Fatal("回拨旧备份修改时间失败")
		}
		svc.cleanupOrphanArtifacts(t.Context())
		if _, err := os.Stat(backupPath); !os.IsNotExist(err) {
			t.Fatalf("孤儿清理未回收遗留旧备份目录 %s：%v", backupPath, err)
		}
	})

	t.Run("并发Delete在记录已被删时返回ErrNotFound而非ErrConflict", func(t *testing.T) {
		svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
		// 多轮 6 并发压测确保高概率同时穿过 Get 后撞上 DELETE count==0，绝不得返回 ErrConflict。
		for round := 0; round < 8; round++ {
			id := "train-cc000000000" + string(rune('0'+round))
			now := core.UTCNowISO()
			if _, err := store.SQL.Exec(
				`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, created_at, updated_at)
				 VALUES (?, 'voice', 'voxcpm2', 'zh', '并发删测试', 'node-v27', 'done', ?, ?)`,
				id, now, now,
			); err != nil {
				t.Fatal(err)
			}
			const workers = 6
			start := make(chan struct{})
			errs := make(chan error, workers)
			for i := 0; i < workers; i++ {
				go func() {
					<-start
					errs <- svc.Delete(t.Context(), id)
				}()
			}
			close(start)
			var okCnt, notFoundCnt, conflictCnt int
			for i := 0; i < workers; i++ {
				err := <-errs
				switch {
				case err == nil:
					okCnt++
				case errors.Is(err, ErrNotFound):
					notFoundCnt++
				case errors.Is(err, ErrConflict):
					conflictCnt++
				default:
					t.Fatalf("第 %d 轮并发删除返回意外错误：%v", round, err)
				}
			}
			if okCnt != 1 || notFoundCnt != workers-1 || conflictCnt != 0 {
				t.Fatalf("第 %d 轮并发删除结果异常：成功=%d 不存在=%d 冲突=%d", round, okCnt, notFoundCnt, conflictCnt)
			}
		}
		// 验证任务进行中时 DELETE 影响 0 行仍返回 ErrConflict（409）。
		seedClaim(t, svc, StatusTraining, "")
		if err := svc.Delete(t.Context(), testClaimID); !errors.Is(err, ErrConflict) {
			t.Fatalf("进行中任务删除应返回 ErrConflict，实际：%v", err)
		}
	})
}

type r45ScriptNode struct {
	*v27NodeStub
	execFn func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error)
}

func (n *r45ScriptNode) ExecNodeCommand(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
	if n.execFn != nil {
		return n.execFn(ctx, nodeID, cmd, timeout)
	}
	return n.v27NodeStub.ExecNodeCommand(ctx, nodeID, cmd, timeout)
}
