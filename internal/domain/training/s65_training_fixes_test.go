package training

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// TestS65TrainingFixesT01ToT05 回归验证跨目录独占承接的训练域全部 5 项修复：
// - P1-072 (T-01)：cancelOnlineSaving 在强杀远端 export 前先原子夺取/作废数据库租约，阻止后台 save() 抢写 failed 引发 409；
// - P1-073 (T-02)：确认训练域 maxSampleBytes 保持 8 MiB 口径；
// - P1-074 (T-03)：pythonCmd("prep") 在半残 venv 存在时先安全清理并以 --clear 自愈重建，不永久卡死；
// - P1-075 (T-04)：数据库已登记 voice_profiles 但本地权重缺失且无他副本新鲜租约时，回收与取消可破除 saving 永久死锁；
// - P2-069 (T-05)：启动回执丢失满 launchTimeout 退回草稿前先下发远端 cancel 屏障，阻断滞后孤儿训练。
func TestS65TrainingFixesT01ToT05(t *testing.T) {
	t.Run("T-01_cancelOnlineSaving先夺租约防后台save抢写failed引发409", func(t *testing.T) {
		ctx := t.Context()
		entered := make(chan struct{})
		killed := make(chan struct{})
		saveFinished := make(chan struct{})

		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(execCtx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py stage ") && strings.Contains(cmd, `"stage":"export"`) {
					select {
					case <-entered:
					default:
						close(entered)
					}
					select {
					case <-killed:
						// 模拟远端 export 被 confirmStageStop 强杀后，旧 save() 立即返回非零错误抢写 failed。
						return "", "terminated by cancel", 143, errors.New("export killed by cancel")
					case <-execCtx.Done():
						return "", "", -1, execCtx.Err()
					}
				}
				if strings.Contains(cmd, "voice_train.py cancel ") && strings.Contains(cmd, `"stage":"export"`) {
					select {
					case <-killed:
					default:
						close(killed)
					}
					// 故意给旧 save() 留出时间窗口尝试抢写 failed；由于租约已先被原子夺走，旧 save() 必须被拒绝。
					time.Sleep(80 * time.Millisecond)
					return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(execCtx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		now := core.UTCNowISO()
		jobID := "train-650100000001"
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', 'T01抢写竞态', 'node-v27', 'saving', 1, 0, ?, ?)`,
			jobID, now, now); err != nil {
			t.Fatal(err)
		}
		svc.Start(ctx)
		go func() {
			<-killed
			time.Sleep(150 * time.Millisecond)
			close(saveFinished)
		}()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("归档任务未进入远端 export 阶段")
		}
		if err := svc.Cancel(ctx, jobID); err != nil {
			t.Fatalf("T-01：cancelOnlineSaving 先夺租约后不应被后台 save() 抢写 failed 导致 409，实际 err=%v", err)
		}
		<-saveFinished
		got, err := svc.Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != StatusCancelled {
			t.Fatalf("取消后任务终态必须为 cancelled（绝非 failed），实际 status=%s error=%q", got.Status, got.Error)
		}
	})

	t.Run("T-02_训练域试听体积上限维持8MiB", func(t *testing.T) {
		if maxSampleBytes != 8<<20 {
			t.Fatalf("maxSampleBytes 应保持 8 MiB，实际 %d", maxSampleBytes)
		}
	})

	t.Run("T-03_prep半残虚拟环境先安全清理并以--clear重建", func(t *testing.T) {
		cmd := pythonCmd("prep", specOf("voxcpm2"))
		for _, want := range []string{`[ ! -L "$E" ]`, `rm -rf -- "$E"`, `uv venv -q --clear --python 3.11 "$E"`} {
			if !strings.Contains(cmd, want) {
				t.Errorf("pythonCmd(prep) 缺少半残 venv 自愈逻辑 %q：\n%s", want, cmd)
			}
		}
	})

	t.Run("T-04_已登记但本地权重缺失且无活跃租约时回收与取消不永久死锁", func(t *testing.T) {
		ctx := t.Context()
		svc, gw, store, _ := setupV27TrainingFixture(t, &deadNode{v27NodeStub: newV27NodeStub()})
		staleTime := time.Now().UTC().Add(-2 * time.Hour).Format(time.RFC3339Nano)
		jobID := "train-650400000001"
		voiceID := gateway.NewVoiceID()
		if _, err := store.SQL.ExecContext(ctx, `INSERT INTO training_jobs
			(id, kind, model, language, name, node_id, status, save_server, save_drive, voice_id, owner_id, owner_token, owner_heartbeat_at, finished_at, created_at, updated_at)
			VALUES (?, 'voice', 'voxcpm2', 'zh', '损坏权重卡死任务', 'node-v27', 'saving', 1, 0, ?, '', 'released', '', '', ?, ?)`,
			jobID, voiceID, staleTime, staleTime); err != nil {
			t.Fatal(err)
		}
		if _, err := gw.RegisterTrainedVoice(ctx, voiceID, "损坏权重卡死任务", "VoxCPM2 训练任务 "+jobID, "voxcpm2", makeTestWAV(1, 16000)); err != nil {
			t.Fatal(err)
		}
		// 确保磁盘权重目录缺失（模拟本地权重丢失或损坏）。
		_ = os.RemoveAll(filepath.Join(gw.VoiceLoraDir(voiceID)))
		s53StopNode(t, svc)

		svc.RecoverStaleJobs(ctx)
		got, err := svc.Get(ctx, jobID)
		if err != nil {
			t.Fatal(err)
		}
		if got.Status != StatusFailed {
			t.Fatalf("T-04：本地权重缺失且无活跃租约的 saving 任务停机巡检应成功回收破除死锁，实际 status=%s", got.Status)
		}
	})

	t.Run("T-05_启动超时退回草稿前必须先下发远端取消屏障", func(t *testing.T) {
		origPoll := pollInterval
		pollInterval = 2 * time.Millisecond
		t.Cleanup(func() { pollInterval = origPoll })

		var cancelCalled atomic.Bool
		var failCancel atomic.Bool
		failCancel.Store(true)

		base := newV27NodeStub()
		node := &r45ScriptNode{
			v27NodeStub: base,
			execFn: func(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
				if strings.Contains(cmd, "voice_train.py status ") {
					return resultMark + `{"ok":true,"state":"idle"}` + "\n", "", 0, nil
				}
				if strings.Contains(cmd, "voice_train.py cancel ") {
					cancelCalled.Store(true)
					if failCancel.Load() {
						return "", "cancel rpc timeout", -1, errors.New("cancel timeout")
					}
					return resultMark + `{"ok":true,"stopped":true}` + "\n", "", 0, nil
				}
				return base.ExecNodeCommand(ctx, nodeID, cmd, timeout)
			},
		}
		svc, _, store, _ := setupV27TrainingFixture(t, node)
		seedClaim(t, svc, StatusTraining, "")
		reservedAt := time.Date(2026, 12, 19, 10, 0, 0, 0, time.UTC)
		reservedISO := reservedAt.Format(time.RFC3339Nano)
		svc.nowFn = func(context.Context) (time.Time, error) {
			return reservedAt.Add(launchTimeout + 10*time.Second), nil
		}
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_token='released', started_at='', updated_at=? WHERE id=?`, reservedISO, testClaimID); err != nil {
			t.Fatal(err)
		}
		svc.RecoverStaleJobs(t.Context())

		// 1. 远端 cancel 屏障失败期间，不得提前释放节点占位退回草稿。
		deadline := time.Now().Add(2 * time.Second)
		for !cancelCalled.Load() && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if !cancelCalled.Load() {
			t.Fatal("T-05：满 launchTimeout 准备退回草稿前未向远端下发 cancel 取消屏障")
		}
		time.Sleep(40 * time.Millisecond)
		mid, err := svc.Get(t.Context(), testClaimID)
		if err != nil {
			t.Fatal(err)
		}
		if mid.Status != StatusTraining {
			t.Fatalf("远端取消屏障未成功时不得退回草稿，实际 status=%s", mid.Status)
		}

		// 2. 放行远端 cancel 屏障后，应立即安全退回 review。
		failCancel.Store(false)
		got := s53WaitStatus(svc, testClaimID, StatusReview, 3*time.Second)
		if got.Status != StatusReview {
			t.Fatalf("远端取消屏障确认后应退回 review，实际 status=%s", got.Status)
		}
	})
}
