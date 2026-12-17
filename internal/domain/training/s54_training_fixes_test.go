package training

import (
	"context"
	"encoding/base64"
	"errors"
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

// TestS54P109CompletedArchiveExemptFromStoppedNodeReclaim 验证 P1-09（P1-33 回归）：
// 节点已确认停机或已删除时，已完成有效归档、仅待写库收尾的 saving 任务绝不被巡检或取消误杀，
// 应走零显卡收尾完成为 done；未完成归档的 saving 任务仍按停机策略安全回收。
func TestS54P109CompletedArchiveExemptFromStoppedNodeReclaim(t *testing.T) {
	t.Run("仅存云盘已有回执在删卡后重启接管应无卡完成为done", func(t *testing.T) {
		node := &deadNode{v27NodeStub: newV27NodeStub()}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-540900000001"
		const drivePath = "我的云端硬盘/星穹训练/已完结云盘"
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, drive_path, lora_bytes, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '云盘已落库', 'node-v27', 'saving', 0, 1, ?, 12, 'released', ?, ?)`,
			jobID, drivePath, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`DELETE FROM pool_nodes WHERE id = 'node-v27'`); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())
		got := s53WaitStatus(svc, jobID, StatusDone, 3*time.Second)
		if got.Status != StatusDone || got.DrivePath != drivePath || got.FinishedAt == "" {
			t.Fatalf("已有云盘回执任务在删卡后重启接管未收尾为 done：status=%s error=%q drive_path=%q", got.Status, got.Error, got.DrivePath)
		}
		if node.calls.Load() != 0 {
			t.Fatalf("零显卡收尾不应向已删节点发命令，实际调用 %d 次", node.calls.Load())
		}
	})

	t.Run("本地已登记且finished_at非空待补写完成态在停卡后巡检应完成为done", func(t *testing.T) {
		node := &deadNode{v27NodeStub: newV27NodeStub()}
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-540900000002"
		voiceID := gateway.NewVoiceID()
		if _, err := gw.RegisterTrainedVoice(t.Context(), voiceID, "待补写音色", "VoxCPM2 训练任务 "+jobID, "voxcpm2", makeTestWAV(1, 16000)); err != nil {
			t.Fatal(err)
		}
		vdir := gw.VoiceLoraDir(voiceID)
		if err := os.MkdirAll(vdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vdir, "lora_weights.safetensors"), []byte("LORA-WEIGHTS"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vdir, "lora_config.json"), []byte(`{"r":32}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, lora_bytes, finished_at, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '待补写音色', 'node-v27', 'saving', 1, 0, ?, 12, ?, 'released', ?, ?)`,
			jobID, voiceID, now, now, now); err != nil {
			t.Fatal(err)
		}
		s53StopNode(t, svc)
		svc.RecoverStaleJobs(t.Context())
		got := s53WaitStatus(svc, jobID, StatusDone, 3*time.Second)
		if got.Status != StatusDone || got.VoiceID != voiceID || got.Error != "" {
			t.Fatalf("本地已登记待补写任务在停卡后巡检未收尾为 done：status=%s error=%q voice_id=%q", got.Status, got.Error, got.VoiceID)
		}
		if node.calls.Load() != 0 {
			t.Fatalf("零显卡收尾不应向已停节点发命令，实际调用 %d 次", node.calls.Load())
		}
	})

	t.Run("本地已登记且权重完整无finished_at在停卡后巡检与取消均不误杀", func(t *testing.T) {
		node := &deadNode{v27NodeStub: newV27NodeStub()}
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-540900000003"
		voiceID := gateway.NewVoiceID()
		if _, err := gw.RegisterTrainedVoice(t.Context(), voiceID, "已登记停卡音色", "VoxCPM2 训练任务 "+jobID, "voxcpm2", makeTestWAV(1, 16000)); err != nil {
			t.Fatal(err)
		}
		vdir := gw.VoiceLoraDir(voiceID)
		if err := os.MkdirAll(vdir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vdir, "lora_weights.safetensors"), []byte("LORA-WEIGHTS"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(vdir, "lora_config.json"), []byte(`{"r":32}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, lora_bytes, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '已登记停卡音色', 'node-v27', 'saving', 1, 0, ?, 12, 'released', ?, ?)`,
			jobID, voiceID, now, now); err != nil {
			t.Fatal(err)
		}
		s53StopNode(t, svc)

		if err := svc.Cancel(t.Context(), jobID); !errors.Is(err, ErrConflict) {
			j, _ := svc.Get(t.Context(), jobID)
			t.Fatalf("已完成归档任务停卡后被 Cancel 误覆写：err=%v status=%s", err, j.Status)
		}
		svc.RecoverStaleJobs(t.Context())
		got := s53WaitStatus(svc, jobID, StatusDone, 3*time.Second)
		if got.Status != StatusDone || got.VoiceID != voiceID {
			t.Fatalf("已登记且权重完整任务停卡后未无卡收尾为 done：status=%s error=%q", got.Status, got.Error)
		}
		dl, err := svc.openWeightDownload(t.Context(), jobID)
		if err != nil {
			t.Fatalf("无卡收尾完成后权重应可正常下载，实际报错：%v", err)
		}
		_ = dl.file.Close()
	})

	t.Run("本地协程在finishArchive退避等待期间节点停机时巡检不误杀", func(t *testing.T) {
		origBase, origMax := finishArchiveRetryBase, finishArchiveMaxRetries
		finishArchiveRetryBase = 60 * time.Millisecond
		finishArchiveMaxRetries = 5
		t.Cleanup(func() {
			finishArchiveRetryBase = origBase
			finishArchiveMaxRetries = origMax
		})

		node := newV27NodeStub()
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-540900000004"
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '退避期停卡音色', 'node-v27', 'saving', 1, 0, 'released', ?, ?)`,
			jobID, now, now); err != nil {
			t.Fatal(err)
		}
		if _, err := store.SQL.Exec(`CREATE TRIGGER block_done_s54_p109 BEFORE UPDATE OF status ON training_jobs
			WHEN NEW.status = 'done' BEGIN SELECT RAISE(FAIL, '模拟写锁暂忙'); END`); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())
		// 等待音色登记完成并进入 finishArchive 退避重试。
		deadline := time.Now().Add(3 * time.Second)
		for {
			voices, err := gw.ListVoices(t.Context())
			if err != nil {
				t.Fatal(err)
			}
			if len(voices) == 1 {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("归档未完成音色登记")
			}
			time.Sleep(10 * time.Millisecond)
		}
		// 退避期节点停机并触发巡检：不应误杀或打断本地 finishArchive。
		s53StopNode(t, svc)
		svc.RecoverStaleJobs(t.Context())
		mid, err := svc.Get(t.Context(), jobID)
		if err != nil {
			t.Fatal(err)
		}
		if mid.Status != StatusSaving {
			t.Fatalf("退避等待期间停卡巡检误杀了已完成登记的归档任务：status=%s error=%q", mid.Status, mid.Error)
		}
		if _, err := store.SQL.Exec(`DROP TRIGGER block_done_s54_p109`); err != nil {
			t.Fatal(err)
		}
		// 若重试仍在进行会自动写 done，若恰好耗尽写下 finished_at 则下轮巡检应完成收尾。
		svc.RecoverStaleJobs(t.Context())
		done := s53WaitStatus(svc, jobID, StatusDone, 3*time.Second)
		if done.Status != StatusDone || strings.TrimSpace(done.VoiceID) == "" {
			t.Fatalf("退避解除后未正常完成为 done：status=%s error=%q", done.Status, done.Error)
		}
	})
}

// TestS54P114LostLaunchIdleCancelAndNoUpdatedAtDrift 验证 P1-14（P1-34 漏口）：
// 1. 启动回执丢失且远端实际空闲（无论旧脚本返 stopped:false 或新版返 idle/already_idle），手动停止均应安全取消释放显卡；
// 2. 启动回执丢失但远端实际已完成（status=done）时，手动停止仍返回冲突保护成果；
// 3. 写入失联待核提示及恢复收到 idle 清提示均不刷新 updated_at，确保 15 分钟自动回退基准不被顺延。
func TestS54P114LostLaunchIdleCancelAndNoUpdatedAtDrift(t *testing.T) {
	t.Run("回执丢失且远端idle返stopped_false时允许安全取消", func(t *testing.T) {
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py cancel ") {
					return resultMark + `{"ok":true,"stopped":false}` + "\n", "", 0, nil
				}
				if strings.Contains(cmd, "voice_train.py status ") {
					return resultMark + `{"ok":true,"state":"idle"}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusTraining, "")
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token='released', message=? WHERE id=?`, lostTransportMessage, testClaimID); err != nil {
			t.Fatal(err)
		}
		if err := svc.Cancel(t.Context(), testClaimID); err != nil {
			t.Fatalf("远端已确认 idle，手动停止不应报假 409：%v", err)
		}
		j, err := svc.Get(t.Context(), testClaimID)
		if err != nil || j.Status != StatusCancelled {
			t.Fatalf("取消后状态应为 cancelled：status=%s err=%v", j.Status, err)
		}
		if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || busy {
			t.Fatalf("取消后节点应已释放：busy=%v err=%v", busy, err)
		}
	})

	t.Run("远端契约直接返idle或already_idle字段时无需二次查状态即允许取消", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			resp string
		}{
			{"新版stopped_true_already_idle", `{"ok":true,"stopped":true,"already_idle":true}`},
			{"新版stopped_false_idle_true", `{"ok":true,"stopped":false,"idle":true}`},
			{"新版stopped_false_state_idle", `{"ok":true,"stopped":false,"state":"idle"}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				var statusCalls atomic.Int32
				base := newV27NodeStub()
				node := &r45ScriptNode{
					v27NodeStub: base,
					execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
						if strings.Contains(cmd, "voice_train.py cancel ") {
							return resultMark + tc.resp + "\n", "", 0, nil
						}
						if strings.Contains(cmd, "voice_train.py status ") {
							statusCalls.Add(1)
							return resultMark + `{"ok":true,"state":"idle"}` + "\n", "", 0, nil
						}
						return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
					},
				}
				svc, _, store, _ := setupV27TrainingFixture(t, node)
				seedClaim(t, svc, StatusTraining, "")
				if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token='released', message=? WHERE id=?`, lostTransportMessage, testClaimID); err != nil {
					t.Fatal(err)
				}
				if err := svc.Cancel(t.Context(), testClaimID); err != nil {
					t.Fatalf("%s 应安全取消，实际：%v", tc.name, err)
				}
				if statusCalls.Load() != 0 {
					t.Fatalf("%s 已明确空闲不应多查 status，实际调用 %d 次", tc.name, statusCalls.Load())
				}
				if j, _ := svc.Get(t.Context(), testClaimID); j.Status != StatusCancelled {
					t.Fatalf("取消后状态=%s", j.Status)
				}
			})
		}
	})

	t.Run("回执丢失但远端实际已done时仍返冲突保护成果", func(t *testing.T) {
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py cancel ") {
					return resultMark + `{"ok":true,"stopped":false}` + "\n", "", 0, nil
				}
				if strings.Contains(cmd, "voice_train.py status ") {
					return resultMark + `{"ok":true,"state":"done","step":200,"total":200}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusTraining, "")
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token='released', message=? WHERE id=?`, lostTransportMessage, testClaimID); err != nil {
			t.Fatal(err)
		}
		if err := svc.Cancel(t.Context(), testClaimID); !errors.Is(err, ErrConflict) {
			t.Fatalf("远端实际已 done 应返回冲突保护成果，实际：%v", err)
		}
		if j, _ := svc.Get(t.Context(), testClaimID); j.Status != StatusTraining {
			t.Fatalf("不应覆写任务状态，当前=%s", j.Status)
		}
	})

	t.Run("写失联提示与恢复idle清提示均不刷新updated_at且15分钟准时回退", func(t *testing.T) {
		origPoll := pollInterval
		pollInterval = 2 * time.Millisecond
		t.Cleanup(func() { pollInterval = origPoll })

		var phase atomic.Int32 // 0: 断连, 1: 恢复且未满15分钟(idle), 2: 满15分钟(idle)
		var statusCalls atomic.Int32
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py status ") {
					statusCalls.Add(1)
					if phase.Load() == 0 {
						return "", "", -1, errors.New("dial tcp: i/o timeout")
					}
					return resultMark + `{"ok":true,"state":"idle"}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusTraining, "")
		reservedAt := time.Date(2026, 12, 17, 10, 0, 0, 0, time.UTC)
		reservedISO := reservedAt.Format(time.RFC3339Nano)
		var clockOffsetSec atomic.Int64
		// 初始在启动后 3 分钟进入断连，写入失联提示。
		clockOffsetSec.Store(int64((3 * time.Minute).Seconds()))
		svc.nowFn = func(context.Context) (time.Time, error) {
			return reservedAt.Add(time.Duration(clockOffsetSec.Load()) * time.Second), nil
		}
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token='released', started_at='', updated_at=? WHERE id=?`, reservedISO, testClaimID); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())

		// 等待连续失联满 9 轮写入 lostTransportMessage。
		deadline := time.Now().Add(3 * time.Second)
		for {
			j, _ := svc.Get(t.Context(), testClaimID)
			if j.Message == lostTransportMessage {
				if j.UpdatedAt != reservedISO {
					t.Fatalf("写失联提示刷新了 updated_at：原=%s 现=%s", reservedISO, j.UpdatedAt)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("等待写入失联提示超时：calls=%d msg=%q", statusCalls.Load(), j.Message)
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 网络在启动后 5 分钟恢复并返回 idle：应清掉失联提示，且仍不刷新 updated_at。
		clockOffsetSec.Store(int64((5 * time.Minute).Seconds()))
		phase.Store(1)
		deadline = time.Now().Add(3 * time.Second)
		for {
			j, _ := svc.Get(t.Context(), testClaimID)
			if j.Message != lostTransportMessage {
				if j.UpdatedAt != reservedISO {
					t.Fatalf("恢复收到 idle 清提示时刷新了 updated_at：原=%s 现=%s", reservedISO, j.UpdatedAt)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("恢复连接收到 idle 后未清除失联提示：msg=%q", j.Message)
			}
			time.Sleep(5 * time.Millisecond)
		}

		// 推进时钟至启动后 15 分 01 秒（按原 reservedAt 已满 15 分钟，但若被 3 分钟时刷新则仅 12 分钟）：必须准时退回 review。
		clockOffsetSec.Store(int64((15*time.Minute + time.Second).Seconds()))
		phase.Store(2)
		got := s53WaitStatus(svc, testClaimID, StatusReview, 3*time.Second)
		if got.Status != StatusReview {
			t.Fatalf("满 15 分钟 launchTimeout 后未准时退回 review：status=%s updated_at=%s", got.Status, got.UpdatedAt)
		}
	})

	t.Run("多控制面下恢复连接收到idle清提示后仍允许手动取消", func(t *testing.T) {
		origPoll := pollInterval
		pollInterval = 2 * time.Millisecond
		t.Cleanup(func() { pollInterval = origPoll })

		var phase atomic.Int32
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py status ") {
					if phase.Load() == 0 {
						return "", "", -1, errors.New("dial tcp: i/o timeout")
					}
					return resultMark + `{"ok":true,"state":"idle"}` + "\n", "", 0, nil
				}
				if strings.Contains(cmd, "voice_train.py cancel ") {
					return resultMark + `{"ok":true,"stopped":false}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		svc.SetClusterOwnership(true)
		seedClaim(t, svc, StatusTraining, "")
		reservedAt := time.Now().UTC()
		svc.nowFn = func(context.Context) (time.Time, error) { return reservedAt.Add(4 * time.Minute), nil }
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token='released', started_at='', updated_at=? WHERE id=?`,
			reservedAt.Format(time.RFC3339Nano), testClaimID); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())
		deadline := time.Now().Add(3 * time.Second)
		for {
			if j, _ := svc.Get(t.Context(), testClaimID); j.Message == lostTransportMessage {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("未进入失联待核")
			}
			time.Sleep(5 * time.Millisecond)
		}
		phase.Store(1)
		deadline = time.Now().Add(3 * time.Second)
		for {
			if j, _ := svc.Get(t.Context(), testClaimID); j.Message == pendingLaunchIdleMessage {
				break
			}
			if time.Now().After(deadline) {
				j, _ := svc.Get(t.Context(), testClaimID)
				t.Fatalf("恢复 idle 未将提示切至 pendingLaunchIdleMessage，实际 message=%q", j.Message)
			}
			time.Sleep(5 * time.Millisecond)
		}
		if err := svc.Cancel(t.Context(), testClaimID); err != nil {
			t.Fatalf("多控制面恢复连接收到 idle 清提示后手动取消应放行，实际：%v", err)
		}
		if j, _ := svc.Get(t.Context(), testClaimID); j.Status != StatusCancelled {
			t.Fatalf("取消后状态=%s", j.Status)
		}
	})
}

// TestS54P154ClusterFreshHeartbeatExemptsStoppedNode 验证 P1-54：
// 多控制面集群模式下，节点已确认停机或已删除时，非协调者副本上未完成归档的 training/saving 任务
// 必须豁免新鲜心跳跳过并立即回收（且不与原副本心跳续约冲突）；已完成有效归档的 saving 任务则保留给原副本收尾。
func TestS54P154ClusterFreshHeartbeatExemptsStoppedNode(t *testing.T) {
	for _, tc := range []struct {
		name     string
		status   string
		deleteIt bool
	}{
		{"集群training停机立即跨副本回收", StatusTraining, false},
		{"集群saving未归档停机立即跨副本回收", StatusSaving, false},
		{"集群saving未归档删卡立即跨副本回收", StatusSaving, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origHB, origPoll := ownerHeartbeatInterval, pollInterval
			ownerHeartbeatInterval = 10 * time.Millisecond
			pollInterval = time.Minute
			t.Cleanup(func() {
				ownerHeartbeatInterval = origHB
				pollInterval = origPoll
			})

			entered := make(chan struct{})
			released := make(chan struct{})
			baseA := newV27NodeStub()
			nodeA := &r45ScriptNode{
				v27NodeStub: baseA,
				execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
					if strings.Contains(cmd, "voice_train.py status ") || strings.Contains(cmd, "voice_train.py export ") {
						select {
						case <-entered:
						default:
							close(entered)
						}
						<-ctx.Done()
						select {
						case <-released:
						default:
							close(released)
						}
						return "", "", -1, ctx.Err()
					}
					return baseA.ExecNodeCommand(ctx, nodeID, cmd, timeout)
				},
			}
			svcA, gw, store, dir := setupV27TrainingFixture(t, nodeA)
			svcA.SetClusterOwnership(true)
			svcA.SetInstanceID("ctrl-replica-a")

			now := core.UTCNowISO()
			jobID := "train-545400000001"
			if _, err := store.SQL.Exec(`INSERT INTO training_jobs
				(id, kind, model, language, name, node_id, status, save_server, started_at, owner_token, created_at, updated_at)
				VALUES (?, 'voice', 'voxcpm2', 'zh', '跨副本停机回收', 'node-v27', ?, 1, ?, 'released', ?, ?)`,
				jobID, tc.status, now, now, now); err != nil {
				t.Fatal(err)
			}
			svcA.RecoverStaleJobs(t.Context())
			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatalf("副本 A 未进入 %s 本地执行", tc.status)
			}

			// 停机或删卡，此时副本 A 仍每 10ms 持续续约新鲜心跳。
			if tc.deleteIt {
				if _, err := store.SQL.Exec(`DELETE FROM pool_nodes WHERE id = 'node-v27'`); err != nil {
					t.Fatal(err)
				}
			} else {
				s53StopNode(t, svcA)
			}

			svcB := NewService(store, &deadNode{v27NodeStub: newV27NodeStub()}, nil, v27TestVoiceRegistry{gw: gw}, dir, core.ModeLive)
			t.Cleanup(svcB.Shutdown)
			svcB.SetClusterOwnership(true)
			svcB.SetInstanceID("ctrl-replica-b")

			svcB.RecoverStaleJobs(t.Context())

			got, err := svcB.Get(t.Context(), jobID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != StatusFailed || got.FinishedAt == "" {
				t.Fatalf("多控制面副本 B 未豁免新鲜心跳回收停机节点 %s 任务：status=%s error=%q", tc.status, got.Status, got.Error)
			}
			if busy, err := svcB.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || busy {
				t.Fatalf("跨副本回收后节点仍被占用：busy=%v err=%v", busy, err)
			}
			select {
			case <-released:
			case <-time.After(2 * time.Second):
				t.Fatal("副本 A 心跳协程未因归属收回而及时中断本地协程")
			}
		})
	}

	t.Run("集群模式下已完成归档的saving任务停机时仍尊重原副本新鲜心跳不误抢占", func(t *testing.T) {
		svcB, _, store, _ := setupV27TrainingFixture(t, &deadNode{v27NodeStub: newV27NodeStub()})
		svcB.SetClusterOwnership(true)
		svcB.SetInstanceID("ctrl-replica-b")
		now := core.UTCNowISO()
		jobID := "train-545400000002"
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, drive_path, lora_bytes, owner_id, owner_token, owner_heartbeat_at, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '跨副本已归档收尾', 'node-v27', 'saving', 0, 1, '我的云端硬盘/星穹训练/已完结', 12, 'ctrl-replica-a', 'tok-live-a', ?, ?, ?)`,
			jobID, now, now, now); err != nil {
			t.Fatal(err)
		}
		s53StopNode(t, svcB)
		svcB.RecoverStaleJobs(t.Context())
		var ownerID, status string
		if err := store.Reader().QueryRow(`SELECT owner_id, status FROM training_jobs WHERE id = ?`, jobID).Scan(&ownerID, &status); err != nil {
			t.Fatal(err)
		}
		if ownerID != "ctrl-replica-a" || status != StatusSaving {
			t.Fatalf("副本 B 误抢占或误杀了副本 A 正在零显卡收尾的已完成归档任务：owner=%q status=%s", ownerID, status)
		}
	})
}

// TestS54P209LaunchingStuckOnStoppedNodeReclaimAndInterrupt 验证 P2-09：
// StartTraining 卡在半开连接（train 或上传清单）且节点确认停机或删除时：
// 1. RecoverStaleJobs 立即回收为 failed 并毫秒级打断本地启动协程（不等待 15 分钟启动超时或 30 秒心跳）；
// 2. 手动 Cancel 立即落盘 cancelled 并毫秒级打断本地启动协程，且不拉起多余 watch；
// 3. 节点在线时保持原有拒绝并发取消与跳过巡检保护。
func TestS54P209LaunchingStuckOnStoppedNodeReclaimAndInterrupt(t *testing.T) {
	for _, tc := range []struct {
		name      string
		byCancel  bool
		deleteIt  bool
		wantState string
	}{
		{"启动半开停机巡检立即回收并打断", false, false, StatusFailed},
		{"启动半开删卡巡检立即回收并打断", false, true, StatusFailed},
		{"启动半开停机手动取消立即打断", true, false, StatusCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			origHB := ownerHeartbeatInterval
			ownerHeartbeatInterval = time.Minute // 禁止依赖心跳协程兜底，必须由 interruptWatch 立即打断
			t.Cleanup(func() { ownerHeartbeatInterval = origHB })

			entered := make(chan struct{})
			canceled := make(chan struct{})
			base := newV27NodeStub()
			node := &r45ScriptNode{
				v27NodeStub: base,
				execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
					if strings.Contains(cmd, "voice_train.py train ") {
						close(entered)
						<-ctx.Done()
						close(canceled)
						return "", "", -1, ctx.Err()
					}
					return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
				},
			}
			svc, _, store, _ := setupV27TrainingFixture(t, node)
			seedClaim(t, svc, StatusReview, "")

			startErrCh := make(chan error, 1)
			go func() {
				_, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true})
				startErrCh <- err
			}()

			select {
			case <-entered:
			case <-time.After(3 * time.Second):
				t.Fatal("StartTraining 未进入远端 train 半开阻塞")
			}

			if tc.deleteIt {
				if _, err := store.SQL.Exec(`DELETE FROM pool_nodes WHERE id = 'node-v27'`); err != nil {
					t.Fatal(err)
				}
			} else {
				s53StopNode(t, svc)
			}

			if tc.byCancel {
				if err := svc.Cancel(t.Context(), testClaimID); err != nil {
					t.Fatalf("停机节点上手动取消启动中任务失败：%v", err)
				}
			} else {
				svc.RecoverStaleJobs(t.Context())
			}

			got, err := svc.Get(t.Context(), testClaimID)
			if err != nil {
				t.Fatal(err)
			}
			if got.Status != tc.wantState || got.FinishedAt == "" {
				t.Fatalf("期望任务进入终态 %s，实际 status=%s finished_at=%q", tc.wantState, got.Status, got.FinishedAt)
			}
			if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || busy {
				t.Fatalf("回收后仍占用节点：busy=%v err=%v", busy, err)
			}

			select {
			case <-canceled:
			case <-time.After(time.Second):
				t.Fatal("未能立即打断半开阻塞的 StartTraining 本地启动协程")
			}
			select {
			case startErr := <-startErrCh:
				if !errors.Is(startErr, ErrConflict) {
					t.Fatalf("被打断的 StartTraining 应返回失租冲突 ErrConflict，实际：%v", startErr)
				}
			case <-time.After(time.Second):
				t.Fatal("StartTraining 协程未及时退出")
			}
			svc.mu.Lock()
			watching := svc.watching[testClaimID]
			launchStopPresent := svc.launching[testClaimID]
			svc.mu.Unlock()
			if watching != "" || launchStopPresent {
				t.Fatalf("启动被打断后不应残留 watch 或 launching 占位：watching=%q launching=%v", watching, launchStopPresent)
			}
		})
	}
}

type s54HookVoiceRegistry struct {
	VoiceRegistry
	onRegister func(ctx context.Context, id, name, note, model string, sample []byte) (VoiceProfileRef, error)
}

func (r s54HookVoiceRegistry) RegisterTrainedVoice(ctx context.Context, id, name, note, model string, sample []byte) (VoiceProfileRef, error) {
	if r.onRegister != nil {
		return r.onRegister(ctx, id, name, note, model, sample)
	}
	return r.VoiceRegistry.RegisterTrainedVoice(ctx, id, name, note, model, sample)
}

// TestS54P260PublishedArchiveLeaseConflictCleanupAndSplitGuard 验证 P2-60：
//  1. publishArchive 发布正式权重目录后，若在 renewLease（第 279/291 行）前遭遇并发停机/取消使任务进入终态，
//     必须清理未登记的正式权重目录，避免 4~8 GiB 孤儿永久泄漏；
//  2. 若任务是被他副本接管仍在 saving，则不误删目录；
//  3. 本地进入发布与登记收尾窗口后，同机停机巡检与取消不拆裂音色库与任务状态。
func TestS54P260PublishedArchiveLeaseConflictCleanupAndSplitGuard(t *testing.T) {
	t.Run("发布目录后第279行续约遇终态冲突应清理孤儿正式目录", func(t *testing.T) {
		for _, termStatus := range []string{StatusCancelled, StatusFailed} {
			t.Run(termStatus, func(t *testing.T) {
				node := newV27NodeStub()
				svc, gw, store, _ := setupV27TrainingFixture(t, node)
				now := core.UTCNowISO()
				jobID := "train-546000000001"
				voiceID := gateway.NewVoiceID()
				vdir := gw.VoiceLoraDir(voiceID)
				if _, err := store.SQL.Exec(`INSERT INTO training_jobs
					(id, kind, model, language, name, node_id, status, save_server, voice_id, owner_token, created_at, updated_at)
					VALUES (?, 'voice', 'voxcpm2', 'zh', '泄漏验证音色', 'node-v27', 'saving', 1, ?, 'released', ?, ?)`,
					jobID, voiceID, now, now); err != nil {
					t.Fatal(err)
				}
				var fired atomic.Bool
				svc.nowFn = func(ctx context.Context) (time.Time, error) {
					// publishArchive 原子建好 vdir 后的首次 renewLease 前，模拟并发停机/取消把任务置为终态。
					if _, err := os.Stat(vdir); err == nil && fired.CompareAndSwap(false, true) {
						_, _ = store.SQL.Exec(`UPDATE training_jobs SET status=?, finished_at=?, owner_id='', owner_heartbeat_at='', owner_token='' WHERE id=?`,
							termStatus, now, jobID)
					}
					return time.Now().UTC(), nil
				}
				svc.RecoverStaleJobs(t.Context())
				svc.bg.Wait()
				if !fired.Load() {
					t.Fatal("测试未命中 publishArchive 后、renewLease 前的竞态注入点")
				}
				if _, err := os.Stat(vdir); !os.IsNotExist(err) {
					t.Fatalf("任务已进入终态 %s 但未清理孤儿权重目录 %s：err=%v", termStatus, vdir, err)
				}
			})
		}
	})

	t.Run("登记失败后第291行续约遇终态冲突应清理孤儿正式目录", func(t *testing.T) {
		node := newV27NodeStub()
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-546000000002"
		voiceID := gateway.NewVoiceID()
		vdir := gw.VoiceLoraDir(voiceID)
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, voice_id, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '登记失败泄漏音色', 'node-v27', 'saving', 1, ?, 'released', ?, ?)`,
			jobID, voiceID, now, now); err != nil {
			t.Fatal(err)
		}
		svc.voices = s54HookVoiceRegistry{
			VoiceRegistry: svc.voices,
			onRegister: func(ctx context.Context, id, name, note, model string, sample []byte) (VoiceProfileRef, error) {
				_, _ = store.SQL.Exec(`UPDATE training_jobs SET status='failed', finished_at=?, owner_id='', owner_heartbeat_at='', owner_token='' WHERE id=?`, now, jobID)
				return VoiceProfileRef{}, errors.New("模拟音色登记超时")
			},
		}
		svc.RecoverStaleJobs(t.Context())
		svc.bg.Wait()
		if _, err := os.Stat(vdir); !os.IsNotExist(err) {
			t.Fatalf("登记失败且任务已终结，未清理孤儿权重目录 %s：err=%v", vdir, err)
		}
	})

	t.Run("被他副本接管仍处于saving时遇续约冲突不得误删正式目录", func(t *testing.T) {
		node := newV27NodeStub()
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-546000000003"
		voiceID := gateway.NewVoiceID()
		vdir := gw.VoiceLoraDir(voiceID)
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, voice_id, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '他副本接管保护', 'node-v27', 'saving', 1, ?, 'released', ?, ?)`,
			jobID, voiceID, now, now); err != nil {
			t.Fatal(err)
		}
		var fired atomic.Bool
		svc.nowFn = func(ctx context.Context) (time.Time, error) {
			if _, err := os.Stat(vdir); err == nil && fired.CompareAndSwap(false, true) {
				_, _ = store.SQL.Exec(`UPDATE training_jobs SET owner_id='other-replica', owner_token='other-tok' WHERE id=?`, jobID)
			}
			return time.Now().UTC(), nil
		}
		svc.RecoverStaleJobs(t.Context())
		svc.bg.Wait()
		if !fired.Load() {
			t.Fatal("测试未命中他副本接管竞态点")
		}
		if _, err := os.Stat(vdir); err != nil {
			t.Fatalf("他副本仍处于 saving 时误删了权重目录：%v", err)
		}
	})

	t.Run("本地进入发布登记收尾期间停机巡检与取消不得拆裂音色与任务状态", func(t *testing.T) {
		node := newV27NodeStub()
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-546000000004"
		voiceID := gateway.NewVoiceID()
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, voice_id, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '登记防分裂音色', 'node-v27', 'saving', 1, ?, 'released', ?, ?)`,
			jobID, voiceID, now, now); err != nil {
			t.Fatal(err)
		}
		entered := make(chan struct{})
		release := make(chan struct{})
		origVoices := svc.voices
		svc.voices = s54HookVoiceRegistry{
			VoiceRegistry: origVoices,
			onRegister: func(ctx context.Context, id, name, note, model string, sample []byte) (VoiceProfileRef, error) {
				close(entered)
				<-release
				return origVoices.RegisterTrainedVoice(ctx, id, name, note, model, sample)
			},
		}
		svc.RecoverStaleJobs(t.Context())
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("未进入音色登记窗口")
		}
		s53StopNode(t, svc)
		svc.RecoverStaleJobs(t.Context())
		if err := svc.Cancel(t.Context(), jobID); !errors.Is(err, ErrConflict) {
			close(release)
			t.Fatalf("本地已发布权重进入登记收尾窗口，停机取消应返回冲突保护一致性，实际 err=%v", err)
		}
		close(release)
		done := s53WaitStatus(svc, jobID, StatusDone, 3*time.Second)
		if done.Status != StatusDone || done.VoiceID != voiceID {
			t.Fatalf("发布登记收尾被打断拆裂：status=%s error=%q voice_id=%q", done.Status, done.Error, done.VoiceID)
		}
		voices, err := gw.ListVoices(t.Context())
		if err != nil || len(voices) != 1 || voices[0].ID != voiceID {
			t.Fatalf("音色库登记异常：voices=%+v err=%v", voices, err)
		}
	})
}

// TestS54P261ExportUnconfirmedMarkFailurePreservesToken 验证 P2-61：
// 导出阶段未确认远端停止时，若写入 pending-export-* 标记遇瞬时数据库错误，
// monitor 退出必须跳过 releaseOwnerLease（禁止将 owner_token 覆写为 'released'），
// 保留原导出令牌供租约过期后巡检按原令牌先确认停止，严禁绕过确认并发二次导出。
func TestS54P261ExportUnconfirmedMarkFailurePreservesToken(t *testing.T) {
	var exportFail atomic.Bool
	exportFail.Store(true)
	var allowStop atomic.Bool
	var exportCalls atomic.Int32
	var cancelCmds atomic.Value

	base := newV27NodeStub()
	node := &r45ScriptNode{
		v27NodeStub: base,
		execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
			if strings.Contains(cmd, "voice_train.py export ") {
				exportCalls.Add(1)
				if exportFail.Load() {
					return "", "", 1, errors.New("模拟导出断连")
				}
			}
			if strings.Contains(cmd, "voice_train.py cancel ") {
				cancelCmds.Store(cmd)
				if !allowStop.Load() {
					return "", "", 1, errors.New("模拟远端暂不可达")
				}
				return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
			}
			return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
		},
	}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusSaving, "")
	if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token = 'released' WHERE id = ?`, testClaimID); err != nil {
		t.Fatal(err)
	}
	// 仅阻断写入 pending-export-* 令牌，放行 releaseOwnerLease 写 'released'，精确复现漏洞窗口。
	if _, err := store.SQL.Exec(`CREATE TRIGGER block_pending_export_mark BEFORE UPDATE OF owner_token ON training_jobs
		WHEN NEW.owner_token LIKE 'pending-export-%'
		BEGIN SELECT RAISE(FAIL, '模拟写待确认令牌瞬时锁忙'); END`); err != nil {
		t.Fatal(err)
	}

	svc.RecoverStaleJobs(t.Context())
	svc.bg.Wait()

	var tokenAfter string
	if err := store.Reader().QueryRow(`SELECT owner_token FROM training_jobs WHERE id = ?`, testClaimID).Scan(&tokenAfter); err != nil {
		t.Fatal(err)
	}
	if tokenAfter == "" || tokenAfter == "released" {
		t.Fatalf("写待确认令牌失败后被 releaseOwnerLease 覆写为 %q，丧失原导出阶段停止确认保护", tokenAfter)
	}
	origToken := tokenAfter

	// 解除数据库瞬时锁并回拨心跳模拟租约过期；此时远端仍未确认停止，下轮巡检严禁绕过确认并发二次导出。
	if _, err := store.SQL.Exec(`DROP TRIGGER block_pending_export_mark`); err != nil {
		t.Fatal(err)
	}
	expiredHB := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano)
	if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_heartbeat_at = ? WHERE id = ?`, expiredHB, testClaimID); err != nil {
		t.Fatal(err)
	}
	svc.RecoverStaleJobs(t.Context())
	svc.bg.Wait()

	if exportCalls.Load() != 1 {
		t.Fatalf("未确认原导出停止前发生并发二次导出：exportCalls=%d", exportCalls.Load())
	}
	cmd, _ := cancelCmds.Load().(string)
	if !strings.Contains(cmd, `"stage":"export"`) || !strings.Contains(cmd, `"token":"`+origToken+`"`) {
		t.Fatalf("下轮巡检未按原导出令牌确认停止：%s", cmd)
	}
	var tokenAfterRetry string
	if err := store.Reader().QueryRow(`SELECT owner_token FROM training_jobs WHERE id = ?`, testClaimID).Scan(&tokenAfterRetry); err != nil {
		t.Fatal(err)
	}
	if tokenAfterRetry == "" || tokenAfterRetry == "released" || !strings.Contains(tokenAfterRetry, origToken) {
		t.Fatalf("二次确认停止失败后令牌应保留原导出令牌，实际 %q", tokenAfterRetry)
	}

	// 远端确认原导出已停止且恢复正常后，巡检才应恢复导出并完成为 done。
	allowStop.Store(true)
	exportFail.Store(false)
	svc.RecoverStaleJobs(t.Context())
	done := s53WaitStatus(svc, testClaimID, StatusDone, 3*time.Second)
	if done.Status != StatusDone || exportCalls.Load() != 2 {
		t.Fatalf("远端确认停止后未安全恢复导出完成：status=%s exportCalls=%d error=%q", done.Status, exportCalls.Load(), done.Error)
	}
}

// TestS54S53P256StandaloneRespectsPrepCancelLeaseAndHeartbeat 验证 S53-P2-56：
// 瑞典单机模式（clusterOwnership=false）下：
// 1. 取消进行中的 preparing 任务时，即使 s.prep[id] 已退出清除或重启后为空，后台 RecoverStaleJobs 也绝不抢占取消租约并误标失败；
// 2. 单机模式同样遵守非空 owner_id 的新鲜心跳，仅在心跳过期（或节点停机/删除）后才回收。
func TestS54S53P256StandaloneRespectsPrepCancelLeaseAndHeartbeat(t *testing.T) {
	t.Run("单机模式重启后取消遗留preparing期间巡检不得抢占误标失败", func(t *testing.T) {
		cancelEntered := make(chan struct{})
		cancelRelease := make(chan struct{})
		var cancelCalls atomic.Int32
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py cancel ") {
					n := cancelCalls.Add(1)
					if n == 1 {
						close(cancelEntered)
						<-cancelRelease
					}
					return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		// 显式确保单机模式（SQLite 默认即为 false）。
		svc.SetClusterOwnership(false)
		now := core.UTCNowISO()
		jobID := "train-545600000001"
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, owner_id, owner_heartbeat_at, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '单机取消保护', 'node-v27', 'preparing', '', '', 'tok-prep-56a', ?, ?)`,
			jobID, now, now); err != nil {
			t.Fatal(err)
		}

		cancelErrCh := make(chan error, 1)
		go func() {
			cancelErrCh <- svc.Cancel(t.Context(), jobID)
		}()

		select {
		case <-cancelEntered:
		case <-time.After(3 * time.Second):
			close(cancelRelease)
			t.Fatal("Cancel 未进入远端 confirmPrepStop")
		}

		// 此时 s.prep[jobID] 为空，且处于单机模式；触发每分钟巡检 RecoverStaleJobs。
		svc.RecoverStaleJobs(t.Context())
		close(cancelRelease)

		if err := <-cancelErrCh; err != nil {
			t.Fatalf("单机模式取消 preparing 遭巡检抢占失败：%v", err)
		}
		if cancelCalls.Load() != 1 {
			t.Fatalf("巡检不应抢占并发起重复远端取消，实际取消次数=%d", cancelCalls.Load())
		}
		got, err := svc.Get(t.Context(), jobID)
		if err != nil || got.Status != StatusCancelled || got.Error != "" {
			t.Fatalf("取消后状态应为 cancelled 且无错误，实际 status=%s error=%q err=%v", got.Status, got.Error, err)
		}
	})

	t.Run("单机模式prep被强杀提前删除s.prep期间巡检不得抢占正在完成的Cancel", func(t *testing.T) {
		prepEntered := make(chan struct{})
		remoteKilled := make(chan struct{})
		prepExited := make(chan struct{})
		cancelEntered := make(chan struct{})
		cancelRelease := make(chan struct{})
		killOnce := sync.OnceFunc(func() { close(remoteKilled) })

		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py prep ") {
					close(prepEntered)
					<-remoteKilled
					return "", "Terminated", 143, nil
				}
				if strings.Contains(cmd, "voice_train.py cancel ") {
					killOnce()
					select {
					case <-cancelEntered:
					default:
						close(cancelEntered)
					}
					<-cancelRelease
					return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, _, _ := setupV27TrainingFixture(t, node)
		svc.SetClusterOwnership(false)

		job, err := svc.Create(t.Context(), CreateInput{
			Name:     "单机强杀不抢占",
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

		cancelErrCh := make(chan error, 1)
		go func() {
			cancelErrCh <- svc.Cancel(t.Context(), job.ID)
		}()

		select {
		case <-cancelEntered:
		case <-time.After(3 * time.Second):
			close(cancelRelease)
			t.Fatal("Cancel 未进入远端确认停止")
		}

		// 等待后台 prepare 协程退出并把 s.prep[job.ID] 删除。
		go func() {
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				svc.mu.Lock()
				_, exists := svc.prep[job.ID]
				svc.mu.Unlock()
				if !exists {
					close(prepExited)
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
		}()
		select {
		case <-prepExited:
		case <-time.After(3 * time.Second):
			close(cancelRelease)
			t.Fatal("prepare 协程未退出清理 s.prep 映射")
		}

		// 即使 s.prep[job.ID] 已删除，isPrepCancelInProgress 仍必须为 true，且巡检不抢占。
		if !svc.isPrepCancelInProgress(job.ID) {
			close(cancelRelease)
			t.Fatal("s.prep 清理后 isPrepCancelInProgress 误退化为 false")
		}
		svc.RecoverStaleJobs(t.Context())
		close(cancelRelease)

		if err := <-cancelErrCh; err != nil {
			t.Fatalf("主动取消被单机巡检打断：%v", err)
		}
		got, err := svc.Get(t.Context(), job.ID)
		if err != nil || got.Status != StatusCancelled || got.Error != "" {
			t.Fatalf("期望 cancelled，实际 status=%s error=%q err=%v", got.Status, got.Error, err)
		}
	})

	t.Run("单机模式遵守外部新鲜心跳且过期后正常回收", func(t *testing.T) {
		svc, _, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
		svc.SetClusterOwnership(false)
		now := core.UTCNowISO()
		jobID := "train-545600000002"
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, owner_id, owner_heartbeat_at, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '单机新鲜心跳', 'node-v27', 'preparing', 'ctrl-other-cancel-1', ?, 'tok-prep-56b', ?, ?)`,
			jobID, now, now, now); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())
		if got, _ := svc.Get(t.Context(), jobID); got.Status != StatusPreparing {
			t.Fatalf("单机模式误抢占新鲜心跳取消租约：status=%s error=%q", got.Status, got.Error)
		}
		expired := time.Now().UTC().Add(-10 * time.Minute).Format(time.RFC3339Nano)
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_heartbeat_at = ? WHERE id = ?`, expired, jobID); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())
		if got, _ := svc.Get(t.Context(), jobID); got.Status != StatusFailed {
			t.Fatalf("心跳过期后单机巡检应正常回收：status=%s error=%q", got.Status, got.Error)
		}
	})
}

// TestS54S53P257StartTrainingVoiceConflictAndDeleteCacheCleanup 验证 S53-P2-57：
//  1. StartTraining 勾选 SaveServer 时必须复核服务器音色库重名（ValidateVoiceName）与同名活跃保存服务器训练任务，
//     在上传清单或消耗显卡算力前即拒绝；仅存谷歌云盘不受服务器同名音色限制；
//  2. save_server=1 的任务在归档失败（未登记音色）后删除任务时，远端 cleanup 必须附带清理未登记的远端私有音色缓存；
//     已登记为服务器音色的任务删除时仍保护远端缓存不误删。
func TestS54S53P257StartTrainingVoiceConflictAndDeleteCacheCleanup(t *testing.T) {
	t.Run("审稿期间音色库已登记同名音色时StartTraining保存服务器应在上传前拒绝", func(t *testing.T) {
		var remoteCalls atomic.Int32
		base := newV27NodeStub()
		base.onUpload = func(ctx context.Context, path string) error {
			remoteCalls.Add(1)
			return nil
		}
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py train ") {
					remoteCalls.Add(1)
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, gw, store, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusReview, "")
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET name = 'VoiceAlpha' WHERE id = ?`, testClaimID); err != nil {
			t.Fatal(err)
		}
		// 审稿期间同音色名（大小写不同）被其他音色抢注。
		if _, err := gw.RegisterTrainedVoice(t.Context(), gateway.NewVoiceID(), "voicealpha", "已存在音色", "voxcpm2", makeTestWAV(1, 16000)); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); !errors.Is(err, ErrInvalid) && !errors.Is(err, ErrConflict) {
			t.Fatalf("音色库已存在同名音色，StartTraining(SaveServer=true) 应提前拒绝，实际 err=%v", err)
		}
		if remoteCalls.Load() != 0 {
			t.Fatalf("重名拦截前发生了远端上传或启动调用，次数=%d", remoteCalls.Load())
		}
		if j, _ := svc.Get(t.Context(), testClaimID); j.Status != StatusReview {
			t.Fatalf("拦截后任务应保持 review，实际=%s", j.Status)
		}
	})

	t.Run("另一节点已有同名保存服务器活跃训练或归档时StartTraining应返冲突", func(t *testing.T) {
		for _, peerStatus := range []string{StatusTraining, StatusSaving} {
			t.Run(peerStatus, func(t *testing.T) {
				var remoteCalls atomic.Int32
				base := newV27NodeStub()
				base.onUpload = func(ctx context.Context, path string) error {
					remoteCalls.Add(1)
					return nil
				}
				node := &r45ScriptNode{
					v27NodeStub: base,
					execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
						if strings.Contains(cmd, "voice_train.py train ") {
							remoteCalls.Add(1)
						}
						return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
					},
				}
				svc, _, store, _ := setupV27TrainingFixture(t, node)
				seedClaim(t, svc, StatusReview, "")
				now := core.UTCNowISO()
				// 另一张卡上已有同名且 save_server=1 的活跃训练/归档任务。
				if _, err := store.SQL.Exec(`INSERT INTO training_jobs
					(id, kind, model, language, name, node_id, status, save_server, created_at, updated_at)
					VALUES ('train-545700000099', 'voice', 'voxcpm2', 'zh', '演示', 'node-other', ?, 1, ?, ?)`,
					peerStatus, now, now); err != nil {
					t.Fatal(err)
				}
				if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); !errors.Is(err, ErrConflict) {
					t.Fatalf("存在同名活跃 %s 保存服务器任务时应返回 ErrConflict，实际 err=%v", peerStatus, err)
				}
				if remoteCalls.Load() != 0 {
					t.Fatalf("同名活跃任务拦截前发生了远端调用，次数=%d", remoteCalls.Load())
				}
			})
		}
	})

	t.Run("仅存谷歌云盘时不受服务器同名音色限制", func(t *testing.T) {
		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "test -d /content/drive/MyDrive") {
					return "MOUNTED\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, gw, _, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusReview, "")
		if _, err := gw.RegisterTrainedVoice(t.Context(), gateway.NewVoiceID(), "演示", "服务器已有同名音色", "voxcpm2", makeTestWAV(1, 16000)); err != nil {
			t.Fatal(err)
		}
		if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: false, SaveDrive: true}); err != nil {
			t.Fatalf("仅存谷歌云盘不应受服务器音色重名拦截，实际 err=%v", err)
		}
	})

	t.Run("save_server归档失败未登记音色删除任务应清远端缓存而已登记音色不误删", func(t *testing.T) {
		for _, registered := range []bool{false, true} {
			name := "归档失败未登记应清理远端音色缓存"
			if registered {
				name = "已完成已登记音色删除任务不误删远端缓存"
			}
			t.Run(name, func(t *testing.T) {
				cleaned := make(chan string, 1)
				base := newV27NodeStub()
				node := &r45ScriptNode{
					v27NodeStub: base,
					execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
						if strings.Contains(cmd, "voice_train.py cleanup ") {
							select {
							case cleaned <- cmd:
							default:
							}
						}
						return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
					},
				}
				svc, gw, store, _ := setupV27TrainingFixture(t, node)
				now := core.UTCNowISO()
				jobID := "train-545700000001"
				voiceID := "voice-5457aabbccdd"
				status := StatusFailed
				if registered {
					status = StatusDone
					if _, err := gw.RegisterTrainedVoice(t.Context(), voiceID, "保留缓存音色", "VoxCPM2 训练任务 "+jobID, "voxcpm2", makeTestWAV(1, 16000)); err != nil {
						t.Fatal(err)
					}
				}
				if _, err := store.SQL.Exec(`INSERT INTO training_jobs
					(id, kind, model, language, name, node_id, status, save_server, voice_id, finished_at, created_at, updated_at)
					VALUES (?, 'voice', 'voxcpm2', 'zh', '保留缓存音色', 'node-v27', ?, 1, ?, ?, ?, ?)`,
					jobID, status, voiceID, now, now, now); err != nil {
					t.Fatal(err)
				}
				if err := svc.Delete(t.Context(), jobID); err != nil {
					t.Fatal(err)
				}
				var cmd string
				select {
				case cmd = <-cleaned:
				case <-time.After(3 * time.Second):
					t.Fatal("Delete 未下发远端 cleanup 命令")
				}
				hasCleanup := strings.Contains(cmd, "_cleanup_tmp_voice_cache") && strings.Contains(cmd, voiceID)
				if !registered && !hasCleanup {
					t.Fatalf("save_server=1 归档失败（未登记）删除任务未清理远端私有音色缓存：\n%s", cmd)
				}
				if registered && hasCleanup {
					t.Fatalf("save_server=1 已登记音色删除任务误清了远端私有音色缓存：\n%s", cmd)
				}
			})
		}
	})
}

// TestS54REV401AtomicReclaimProtectsRegisteredServerVoice 验证 REV4-01（P1-09 并发竞态补强）：
// 即使 RecoverStaleJobs 或 Cancel 在 RegisterTrainedVoice 之前完成快照判定 archiveReady=false，
// 只要原子更新执行瞬间该 save_server=1 任务已在 voice_profiles 登记了 lora 音色（即使 finished_at 仍为空），
// reclaimStoppedNodeJob 与 reclaimCancelledByNodeState 必须在数据库原子层面拒绝覆写，防止状态分裂。
func TestS54REV401AtomicReclaimProtectsRegisteredServerVoice(t *testing.T) {
	t.Run("原子reclaimStoppedNodeJob与reclaimCancelledByNodeState拒绝覆写已登记lora音色的saving任务", func(t *testing.T) {
		for _, mode := range []string{"reclaimStoppedNodeJob_停机", "reclaimStoppedNodeJob_删卡", "reclaimCancelledByNodeState_停机", "reclaimCancelledByNodeState_删卡"} {
			t.Run(mode, func(t *testing.T) {
				svc, gw, store, _ := setupV27TrainingFixture(t, &deadNode{v27NodeStub: newV27NodeStub()})
				now := core.UTCNowISO()
				jobID := "train-544100000001"
				voiceID := gateway.NewVoiceID()
				if _, err := store.SQL.Exec(`INSERT INTO training_jobs
					(id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, owner_id, owner_token, owner_heartbeat_at, finished_at, created_at, updated_at)
					VALUES (?, 'voice', 'voxcpm2', 'zh', '竞态登记保护音色', 'node-v27', 'saving', 1, 0, ?, 'ctrl-a', 'tok-a', ?, '', ?, ?)`,
					jobID, voiceID, now, now, now); err != nil {
					t.Fatal(err)
				}
				// 模拟：同机或跨副本刚快照判定 archiveReady=false，瞬间 RegisterTrainedVoice 已入库 voice_profiles，
				// 但 finishArchive 尚未写入 finished_at，此时节点停机或被删除。
				if _, err := gw.RegisterTrainedVoice(t.Context(), voiceID, "竞态登记保护音色", "VoxCPM2 训练任务 "+jobID, "voxcpm2", makeTestWAV(1, 16000)); err != nil {
					t.Fatal(err)
				}
				isDelete := strings.HasSuffix(mode, "_删卡")
				if isDelete {
					if _, err := store.SQL.Exec(`DELETE FROM pool_nodes WHERE id = 'node-v27'`); err != nil {
						t.Fatal(err)
					}
				} else {
					s53StopNode(t, svc)
				}
				if strings.HasPrefix(mode, "reclaimStoppedNodeJob") {
					changed, err := svc.reclaimStoppedNodeJob(t.Context(), jobID, StatusSaving, "node-v27", "ctrl-a", "tok-a", "", isDelete, !isDelete, now)
					if err != nil {
						t.Fatalf("reclaimStoppedNodeJob 不应报库错：%v", err)
					}
					if changed {
						t.Fatalf("%s 误覆写了已登记 lora 音色的 saving 任务", mode)
					}
				} else {
					j, err := svc.Get(t.Context(), jobID)
					if err != nil {
						t.Fatal(err)
					}
					err = svc.reclaimCancelledByNodeState(t.Context(), j, StatusSaving, "停机取消", isDelete, !isDelete)
					if !errors.Is(err, ErrConflict) {
						t.Fatalf("%s 应被原子护栏拒绝返 ErrConflict，实际 err=%v", mode, err)
					}
				}
				got, err := svc.Get(t.Context(), jobID)
				if err != nil || got.Status != StatusSaving || got.FinishedAt != "" {
					t.Fatalf("已登记音色任务遭误覆写：status=%s finished_at=%q error=%q err=%v", got.Status, got.FinishedAt, got.Error, err)
				}
			})
		}
	})

	t.Run("跨副本并发停机巡检恰在RegisterTrainedVoice完成后落库前不分裂状态且最终完成为done", func(t *testing.T) {
		nodeA := newV27NodeStub()
		svcA, gw, store, _ := setupV27TrainingFixture(t, nodeA)
		svcA.SetClusterOwnership(true)
		svcA.SetInstanceID("ctrl-replica-a")
		now := core.UTCNowISO()
		jobID := "train-544100000002"
		voiceID := gateway.NewVoiceID()
		if _, err := store.SQL.Exec(`INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, owner_token, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '跨副本竞态音色', 'node-v27', 'saving', 1, 0, ?, 'released', ?, ?)`,
			jobID, voiceID, now, now); err != nil {
			t.Fatal(err)
		}

		registeredCh := make(chan struct{})
		allowFinishCh := make(chan struct{})
		origVoices := svcA.voices
		svcA.voices = s54HookVoiceRegistry{
			VoiceRegistry: origVoices,
			onRegister: func(ctx context.Context, id, name, note, model string, sample []byte) (VoiceProfileRef, error) {
				ref, err := origVoices.RegisterTrainedVoice(ctx, id, name, note, model, sample)
				if err == nil {
					close(registeredCh)
					<-allowFinishCh
				}
				return ref, err
			},
		}

		// 启动副本 A 归档，等到 RegisterTrainedVoice 已入库但 finishArchive 尚未落盘。
		svcA.RecoverStaleJobs(t.Context())
		select {
		case <-registeredCh:
		case <-time.After(3 * time.Second):
			close(allowFinishCh)
			t.Fatal("副本 A 未完成 RegisterTrainedVoice")
		}

		// 节点确认停机，副本 B 使用独立本地目录（无共享盘使 archiveReady=false）经由真实 RecoverStaleJobs 执行停机回收：
		// 必须走单步原子护栏拦下且不得误杀已登记音色任务或抢夺副本 A 租约。
		s53StopNode(t, svcA)
		isoDir := t.TempDir()
		svcB := NewService(store, &deadNode{v27NodeStub: newV27NodeStub()}, nil, s55IsolatedLoraDirRegistry{
			VoiceRegistry: v27TestVoiceRegistry{gw: gw},
			localRoot:     filepath.Join(isoDir, "voices"),
		}, isoDir, core.ModeLive)
		t.Cleanup(svcB.Shutdown)
		svcB.SetClusterOwnership(true)
		svcB.SetInstanceID("ctrl-replica-b")

		svcB.RecoverStaleJobs(t.Context())

		snap, err := svcB.Get(t.Context(), jobID)
		if err != nil {
			close(allowFinishCh)
			t.Fatal(err)
		}
		if snap.Status != StatusSaving || snap.FinishedAt != "" {
			close(allowFinishCh)
			t.Fatalf("副本 B 真实 RecoverStaleJobs 突破护栏误杀已登记任务：status=%s finished_at=%q error=%q", snap.Status, snap.FinishedAt, snap.Error)
		}
		if err := svcB.reclaimCancelledByNodeState(t.Context(), snap, StatusSaving, "停机取消", false, true); !errors.Is(err, ErrConflict) {
			close(allowFinishCh)
			t.Fatalf("副本 B 停机原子取消突破护栏误杀已登记任务：err=%v", err)
		}

		// 放行副本 A 完成 finishArchive，最终无分裂收尾为 done。
		close(allowFinishCh)
		done := s53WaitStatus(svcA, jobID, StatusDone, 3*time.Second)
		if done.Status != StatusDone || done.VoiceID != voiceID || done.Error != "" {
			t.Fatalf("跨副本竞态后未完整收尾为 done：status=%s voice_id=%q error=%q", done.Status, done.VoiceID, done.Error)
		}
	})
}

// TestS54REV402ClusterFastRecoveryIdleAllowsCancelWithoutUpdatedAtDrift 验证 REV4-02（P1-14 相邻漏口）：
// 多控制面集群模式下，StartTraining 丢回执转交 monitor 后，若网络立即恢复（从未满 9 轮进入失联待核）
// 且远端 status 首次回报 idle：monitor 应立即写入 pendingLaunchIdleMessage 且不刷新 updated_at，
// 使管理员可在 15 分钟内立刻停止训练释卡（不再被 409 阻塞 15 分钟），且不取消时仍按原基准满 15 分钟自动退回草稿。
func TestS54REV402ClusterFastRecoveryIdleAllowsCancelWithoutUpdatedAtDrift(t *testing.T) {
	t.Run("集群模式丢回执后立即恢复idle放行手动取消且不刷新updated_at", func(t *testing.T) {
		origPoll := pollInterval
		pollInterval = 2 * time.Millisecond
		t.Cleanup(func() { pollInterval = origPoll })

		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py train ") {
					return "", "", -1, errors.New("模拟启动回执瞬断")
				}
				if strings.Contains(cmd, "voice_train.py status ") {
					return resultMark + `{"ok":true,"state":"idle"}` + "\n", "", 0, nil
				}
				if strings.Contains(cmd, "voice_train.py cancel ") {
					return resultMark + `{"ok":true,"stopped":false}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, _, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusReview, "")
		svc.SetClusterOwnership(true)

		reservedAt := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
		var clockOffsetSec atomic.Int64
		svc.nowFn = func(context.Context) (time.Time, error) {
			return reservedAt.Add(time.Duration(clockOffsetSec.Load()) * time.Second), nil
		}

		// StartTraining 丢回执退出并转交 monitor（未经历 9 次断连，从未写入 lostTransportMessage）。
		if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); err == nil {
			t.Fatal("预期 StartTraining 报告启动回执丢失错误")
		}
		reservedISO := reservedAt.Format(time.RFC3339Nano)
		// 推进 1 分钟模拟轮询（远小于 15 分钟 launchTimeout）。
		clockOffsetSec.Store(60)

		deadline := time.Now().Add(3 * time.Second)
		for {
			j, err := svc.Get(t.Context(), testClaimID)
			if err != nil {
				t.Fatal(err)
			}
			if j.Message == pendingLaunchIdleMessage {
				if j.UpdatedAt != reservedISO {
					t.Fatalf("写入空闲待核提示刷新了 updated_at：原=%s 现=%s", reservedISO, j.UpdatedAt)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("集群模式快速恢复 idle 未写入 pendingLaunchIdleMessage：message=%q", j.Message)
			}
			time.Sleep(5 * time.Millisecond)
		}

		if err := svc.Cancel(t.Context(), testClaimID); err != nil {
			t.Fatalf("集群模式已核实远端 idle，手动取消不应再报 409 阻塞 15 分钟，实际：%v", err)
		}
		got, err := svc.Get(t.Context(), testClaimID)
		if err != nil || got.Status != StatusCancelled {
			t.Fatalf("取消后状态应为 cancelled：status=%s err=%v", got.Status, err)
		}
		if busy, err := svc.HasActiveTrainingOnNode(t.Context(), "node-v27"); err != nil || busy {
			t.Fatalf("取消后节点仍被占用：busy=%v err=%v", busy, err)
		}
	})

	t.Run("集群模式快速恢复idle不取消时按原updated_at准时15分钟退回review", func(t *testing.T) {
		origPoll := pollInterval
		pollInterval = 2 * time.Millisecond
		t.Cleanup(func() { pollInterval = origPoll })

		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py status ") {
					return resultMark + `{"ok":true,"state":"idle"}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusTraining, "")
		svc.SetClusterOwnership(true)

		reservedAt := time.Date(2026, 12, 17, 13, 0, 0, 0, time.UTC)
		reservedISO := reservedAt.Format(time.RFC3339Nano)
		var clockOffsetSec atomic.Int64
		clockOffsetSec.Store(int64((2 * time.Minute).Seconds()))
		svc.nowFn = func(context.Context) (time.Time, error) {
			return reservedAt.Add(time.Duration(clockOffsetSec.Load()) * time.Second), nil
		}
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token='released', started_at='', message='正在启动训练', updated_at=? WHERE id=?`,
			reservedISO, testClaimID); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())

		deadline := time.Now().Add(3 * time.Second)
		for {
			j, _ := svc.Get(t.Context(), testClaimID)
			if j.Message == pendingLaunchIdleMessage {
				if j.UpdatedAt != reservedISO {
					t.Fatalf("写入空闲提示刷新了 updated_at：原=%s 现=%s", reservedISO, j.UpdatedAt)
				}
				break
			}
			if time.Now().After(deadline) {
				t.Fatalf("未在快速恢复 idle 时写入 pendingLaunchIdleMessage：message=%q", j.Message)
			}
			time.Sleep(5 * time.Millisecond)
		}
		// 推进时钟到 15 分 01 秒：准时自动退回 review。
		clockOffsetSec.Store(int64((15*time.Minute + time.Second).Seconds()))
		got := s53WaitStatus(svc, testClaimID, StatusReview, 3*time.Second)
		if got.Status != StatusReview {
			t.Fatalf("满 15 分钟未准时退回 review：status=%s updated_at=%s", got.Status, got.UpdatedAt)
		}
	})
}
