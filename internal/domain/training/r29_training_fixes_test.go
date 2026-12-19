// 本文件对本轮模型训练域补齐的租约时钟基准、启动失租保护、独立短超时孤儿清理、
// 非完成态权重下载拦阻、仅存云盘可选试听失败保成果与远端准备环境锁执行真实行为回归验证。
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
)

func TestR29TrainingSharedClockIgnoresHostSkewAndRetriesTransientClockError(t *testing.T) {
	oldInterval, oldTimeout := ownerHeartbeatInterval, staleOwnerTimeout
	ownerHeartbeatInterval = 15 * time.Millisecond
	staleOwnerTimeout = 3 * time.Minute
	t.Cleanup(func() {
		ownerHeartbeatInterval = oldInterval
		staleOwnerTimeout = oldTimeout
	})

	svcA, gw, store, dir := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, svcA, StatusSaving, "A")
	leaseA := svcA.newLease()
	// 共享数据库时间故意相对本机墙钟偏移 +2 小时，验证两副本均以数据库共享时钟为准而非各自墙钟。
	sharedBase := time.Now().UTC().Add(2 * time.Hour)
	var clockCalls atomic.Int32
	sharedClock := func(context.Context) (time.Time, error) {
		if clockCalls.Add(1) == 1 {
			return time.Time{}, errors.New("database is locked (SQLITE_BUSY)")
		}
		return sharedBase, nil
	}
	svcA.nowFn = sharedClock

	oldHB := sharedBase.Add(-10 * time.Minute).Format(time.RFC3339Nano)
	if _, err := store.SQL.Exec(
		`UPDATE training_jobs SET owner_id = ?, owner_token = ?, owner_heartbeat_at = ? WHERE id = ?`,
		leaseA.owner, leaseA.token, oldHB, testClaimID,
	); err != nil {
		t.Fatal(err)
	}

	var lost atomic.Bool
	stopHB := svcA.runOwnerHeartbeat(leaseA.bind(t.Context()), testClaimID, []string{StatusSaving}, func() {
		lost.Store(true)
	})
	defer stopHB()

	// 验证即使首次 SharedUTC 遇瞬时锁错，心跳重试闭包仍能重新读取共享时钟并刷新 owner_heartbeat_at。
	deadline := time.Now().Add(2 * time.Second)
	var updatedHB string
	for time.Now().Before(deadline) {
		if err := store.Reader().QueryRow(`SELECT owner_heartbeat_at FROM training_jobs WHERE id = ?`, testClaimID).Scan(&updatedHB); err != nil {
			t.Fatal(err)
		}
		if updatedHB != oldHB {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if updatedHB == oldHB {
		t.Fatal("心跳首次时钟读取遇瞬时错误后未在重试内刷新数据库时钟并续租")
	}
	if lost.Load() {
		t.Fatal("单次瞬时时钟错误不应误触发失租取消")
	}

	// 副本 B 以同一共享数据库时钟巡检（即使本机墙钟与库时间相差 2 小时），必须识别副本 A 心跳新鲜而跳过抢占。
	nodeB := newV27NodeStub()
	svcB := NewService(store, nodeB, nil, v27TestVoiceRegistry{gw: gw}, dir, core.ModeLive)
	t.Cleanup(svcB.Shutdown)
	svcB.SetClusterOwnership(true)
	svcB.SetInstanceID("B")
	svcB.nowFn = func(context.Context) (time.Time, error) { return sharedBase.Add(30 * time.Second), nil }
	svcB.RecoverStaleJobs(t.Context())
	if nodeB.exportCalls.Load() != 0 {
		t.Fatalf("同一共享时钟下副本 B 误抢占了副本 A 活跃归档任务，导出次数=%d", nodeB.exportCalls.Load())
	}
}

func TestR29TrainingStartLeaseLostSkipsDuplicateWatch(t *testing.T) {
	oldInterval := ownerHeartbeatInterval
	ownerHeartbeatInterval = 15 * time.Millisecond
	t.Cleanup(func() { ownerHeartbeatInterval = oldInterval })

	baseNode := newV27NodeStub()
	entered := make(chan struct{})
	canceled := make(chan struct{})
	node := &startLeaseLostNode{
		v27NodeStub: baseNode,
		onTrain: func(ctx context.Context) error {
			close(entered)
			<-ctx.Done()
			close(canceled)
			return ctx.Err()
		},
	}
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	seedClaim(t, svc, StatusReview, "")

	if _, err := svc.StartTraining(t.Context(), testClaimID, StartInput{SaveServer: true}); err != nil {
		t.Fatalf("异步受理 StartTraining 应立即成功，实际 %v", err)
	}

	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("StartTraining 未进入远端 train 启动阶段")
	}
	// 模拟副本 B 接管了归属，副本 A 心跳失租后必须立即取消后台启动协程且不得拉起重复 watch。
	if _, err := store.SQL.Exec(`UPDATE training_jobs SET owner_id = 'B', owner_token = 'other-token' WHERE id = ?`, testClaimID); err != nil {
		t.Fatal(err)
	}
	select {
	case <-canceled:
	case <-time.After(3 * time.Second):
		t.Fatal("启动期失去租约后后台启动协程未及时退出")
	}
	deadline := time.Now().Add(3 * time.Second)
	for {
		svc.mu.Lock()
		launching := svc.launching[testClaimID]
		watching := svc.watching[testClaimID] != ""
		svc.mu.Unlock()
		if !launching {
			if watching {
				t.Fatal("启动期已失租，不应再拉起本地 watch 监控协程")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("启动期失租后 launching 占位未及时释放")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

type startLeaseLostNode struct {
	*v27NodeStub
	onTrain func(ctx context.Context) error
}

func (n *startLeaseLostNode) ExecNodeCommand(ctx context.Context, nodeID, cmd string, timeout time.Duration) (string, string, int, error) {
	if strings.Contains(cmd, "voice_train.py train ") && n.onTrain != nil {
		return "", "", 1, n.onTrain(ctx)
	}
	return n.v27NodeStub.ExecNodeCommand(ctx, nodeID, cmd, timeout)
}

func TestR29TrainingArchiveDiscardSurvivesCanceledContext(t *testing.T) {
	svc, gw, _, _ := setupV27TrainingFixture(t, newV27NodeStub())
	seedClaim(t, svc, StatusSaving, "A")
	voiceID := "voice-a1b2c3d40001"
	targetDir := gw.VoiceLoraDir(voiceID)
	stageDir := filepath.Join(filepath.Dir(targetDir), ".nexus-stage-r29")
	if err := os.MkdirAll(stageDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stageDir, "lora_weights.safetensors"), []byte("BIG-WEIGHT"), 0o600); err != nil {
		t.Fatal(err)
	}
	createdInfo, err := publishArchive(stageDir, targetDir, false)
	if err != nil || createdInfo == nil {
		t.Fatalf("发布新目录失败: info=%v err=%v", createdInfo, err)
	}

	// 传入已取消上下文（模拟停机取消或 RegisterTrainedVoice 刚耗尽超时），验证清理仍成功移除孤儿目录。
	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := svc.discardUnregisteredArchive(canceledCtx, Job{ID: testClaimID, VoiceID: voiceID}, targetDir, createdInfo); err != nil {
		t.Fatalf("已取消上下文下清理未登记目录失败: %v", err)
	}
	if _, err := os.Stat(targetDir); !os.IsNotExist(err) {
		t.Fatalf("未登记目录未被清理，存在泄露风险: err=%v", err)
	}
}

func TestR29TrainingWeightDownloadRejectsNonDoneStatus(t *testing.T) {
	svc, gw, store, _ := setupV27TrainingFixture(t, newV27NodeStub())
	voiceID := "voice-a1b2c3d40002"
	dir := gw.VoiceLoraDir(voiceID)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "lora_weights.safetensors"), []byte("LORA-DATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	seedClaim(t, svc, StatusSaving, "A")
	if _, err := store.SQL.Exec(`UPDATE training_jobs SET voice_id = ?, lora_bytes = 9 WHERE id = ?`, voiceID, testClaimID); err != nil {
		t.Fatal(err)
	}

	for _, status := range []string{StatusPreparing, StatusTraining, StatusSaving, StatusFailed, StatusCancelled} {
		if _, err := store.SQL.Exec(`UPDATE training_jobs SET status = ? WHERE id = ?`, status, testClaimID); err != nil {
			t.Fatal(err)
		}
		if dl, err := svc.openWeightDownload(t.Context(), testClaimID); !errors.Is(err, ErrNotFound) {
			if dl.file != nil {
				_ = dl.file.Close()
			}
			t.Fatalf("状态 %s 尚未完成不应允许下载权重，实际 err=%v", status, err)
		}
	}
	if _, err := store.SQL.Exec(`UPDATE training_jobs SET status = ? WHERE id = ?`, StatusDone, testClaimID); err != nil {
		t.Fatal(err)
	}
	dl, err := svc.openWeightDownload(t.Context(), testClaimID)
	if err != nil {
		t.Fatalf("done 状态下载权重应成功，实际 err=%v", err)
	}
	_ = dl.file.Close()
}

func TestR29TrainingDriveOnlyPreservesArchiveWhenSampleMarkWriteFails(t *testing.T) {
	node := newV27NodeStub()
	node.drivePathOut = "我的云端硬盘/星穹训练/试听写错仍保云盘"
	svc, _, store, _ := setupV27TrainingFixture(t, node)
	now := core.UTCNowISO()
	jobID := "train-f1f2f3f4f5f6"
	if _, err := store.SQL.Exec(
		`INSERT INTO training_jobs (id, kind, model, language, name, node_id, status, save_server, save_drive, created_at, updated_at)
		 VALUES (?, 'voice', 'voxcpm2', 'zh', '仅云盘保成果', 'node-v27', 'saving', 0, 1, ?, ?)`,
		jobID, now, now,
	); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(svc.jobDir(jobID), 0o700); err != nil {
		t.Fatal(err)
	}
	// 模拟记录可选试听可用标记时发生数据库报错，但主状态写 done 正常。
	if _, err := store.SQL.Exec(`CREATE TRIGGER reject_sample_true BEFORE UPDATE OF sample_available ON training_jobs
		WHEN NEW.sample_available = 1
		BEGIN
			SELECT RAISE(FAIL, '模拟写试听标记失败');
		END`); err != nil {
		t.Fatal(err)
	}

	svc.Start(t.Context())
	done := waitJobStatus(t, svc, jobID, StatusDone)
	if done.DrivePath != node.drivePathOut {
		t.Fatalf("仅存云盘任务应保留已确认云盘路径，实际 %+v", done)
	}
}

func TestR29TrainingPrepCommandUsesStageAndFlock(t *testing.T) {
	svc, node, job := auditTrainingService(t)
	ctx := svc.newLease().bind(t.Context())
	if _, err := svc.runScript(ctx, job.NodeID, "prep", job.ID, specOf(job.Model), map[string]any{"language": "auto"}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if len(node.commands) == 0 {
		t.Fatal("未发出远端 prep 命令")
	}
	cmd := node.commands[len(node.commands)-1]
	if !strings.Contains(cmd, "voice_train.py stage ") {
		t.Fatalf("prep 命令缺少独立会话进程组 stage 包装：%s", cmd)
	}
	if !strings.Contains(cmd, "flock -x") {
		t.Fatalf("prep 命令缺少虚拟环境创建 flock 文件锁防并发写坏：%s", cmd)
	}
}
