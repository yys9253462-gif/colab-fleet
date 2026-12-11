package training_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 从已收到启动回执的任务恢复；各用例控制远端回执到达顺序。
func confirmedTraining(t *testing.T) (*training.Service, *launchNode, *db.Store, string) {
	t.Helper()
	service, node, _, store := launchFixture(t)
	job := reviewJob(t, service, "正在训练的声音")
	if _, err := store.SQL.Exec("UPDATE training_jobs SET status = 'training', started_at = created_at, save_server = 1 WHERE id = ?", job.ID); err != nil {
		t.Fatal(err)
	}
	return service, node, store, job.ID
}

func TestTrainingCancelRecordsConfirmedStopAfterDisconnect(t *testing.T) {
	service, node, _, id := confirmedTraining(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node.onCancel = cancel
	if err := service.Cancel(ctx, id); err != nil {
		t.Fatal(err)
	}
	job, err := service.Get(context.Background(), id)
	if err != nil || job.Status != training.StatusCancelled || job.FinishedAt == "" {
		t.Fatalf("显卡已确认停止，面板仍显示 %q，结束时间 %q，错误 %v", job.Status, job.FinishedAt, err)
	}
}

func TestTrainingPollRecoversRemoteCancellation(t *testing.T) {
	for _, delayed := range []bool{false, true} {
		name := "丢失停止回执后重启"
		if delayed {
			name = "轮询早于停止回执"
		}
		t.Run(name, func(t *testing.T) {
			service, node, _, id := confirmedTraining(t)
			ctx := context.Background()
			node.onStatus = func() string { return `{"ok":true,"state":"cancelled"}` }
			observe := func() {
				service.Start(ctx)
				waitStatus(t, service, id, training.StatusCancelled)
			}
			if delayed {
				node.onCancel = observe
				if err := service.Cancel(ctx, id); err != nil {
					t.Fatalf("轮询已经确认同一次停止，取消请求应成功：%v", err)
				}
			} else {
				observe()
			}
		})
	}
}

func TestTrainingCancelRecognizesAlreadyFinishedRemote(t *testing.T) {
	service, node, _, id := confirmedTraining(t)
	node.cancelResult = `{"ok":true,"stopped":false}`
	ctx := context.Background()
	if err := service.Cancel(ctx, id); !errors.Is(err, training.ErrConflict) {
		t.Fatalf("远端任务已结束应返回状态冲突，实际 %v", err)
	}
	node.onStatus = func() string { return `{"ok":true,"state":"done","total":200}` }
	service.Start(ctx)
	waitStatus(t, service, id, training.StatusDone)
}

func TestTrainingCancelReportsLocalWriteFailure(t *testing.T) {
	service, _, store, id := confirmedTraining(t)
	if _, err := store.SQL.Exec(`CREATE TRIGGER reject_cancel BEFORE UPDATE OF status ON training_jobs
		WHEN NEW.status = 'cancelled' BEGIN SELECT RAISE(FAIL, '取消记录写入失败'); END`); err != nil {
		t.Fatal(err)
	}
	if err := service.Cancel(context.Background(), id); err == nil || !strings.Contains(err.Error(), "取消记录写入失败") {
		t.Fatalf("远端已停止但本地写入失败，应返回原因，实际 %v", err)
	}
}

func holdResponse(t *testing.T) (func(), func(), func()) {
	t.Helper()
	entered, release := make(chan struct{}), make(chan struct{})
	resume := sync.OnceFunc(func() { close(release) })
	t.Cleanup(resume)
	return func() { close(entered); <-release }, func() {
		t.Helper()
		select {
		case <-entered:
		case <-time.After(3 * time.Second):
			t.Fatal("未收到预期的远端命令")
		}
	}, resume
}

func TestTrainingCancelledIgnoresInFlightStatus(t *testing.T) {
	for _, state := range []string{"done", "running", "failed"} {
		t.Run(state, func(t *testing.T) {
			service, node, _, id := confirmedTraining(t)
			pause, wait, resume := holdResponse(t)
			node.onStatus = func() string {
				pause()
				return `{"ok":true,"state":"` + state + `","step":199,"total":200}`
			}
			ctx := context.Background()
			service.Start(ctx)
			wait()
			if err := service.Cancel(ctx, id); err != nil {
				t.Fatal(err)
			}
			resume()
			service.Shutdown()
			job, err := service.Get(ctx, id)
			if err != nil || job.Status != training.StatusCancelled || job.Message != "已停止" || job.ProgressStep != 0 || job.VoiceID != "" {
				t.Errorf("迟到的 %s 回执改变了已停止的任务：状态=%s，进度=%d，消息=%q，音色=%q，错误=%v", state, job.Status, job.ProgressStep, job.Message, job.VoiceID, err)
			}
			node.mu.Lock()
			defer node.mu.Unlock()
			for _, cmd := range node.cmds {
				if strings.Contains(cmd, "voice_train.py export ") {
					t.Fatal("已停止的任务仍向显卡发送了导出命令")
				}
			}
		})
	}
}

func TestTrainingLateCancelPreservesCompletedArchive(t *testing.T) {
	service, node, _, id := confirmedTraining(t)
	pause, wait, resume := holdResponse(t)
	node.onCancel = pause
	node.onStatus = func() string { return `{"ok":true,"state":"done","total":200}` }
	ctx := context.Background()
	result := make(chan error, 1)
	go func() { result <- service.Cancel(ctx, id) }()
	wait()
	service.Start(ctx)
	before := waitStatus(t, service, id, training.StatusDone)
	resume()
	if err := <-result; !errors.Is(err, training.ErrConflict) {
		t.Errorf("任务已归档，迟到的取消应报告状态冲突，实际 %v", err)
	}
	after, err := service.Get(ctx, id)
	if err != nil || after.Status != training.StatusDone || after.VoiceID != before.VoiceID {
		t.Errorf("取消回执破坏了已归档的任务：状态=%s，音色=%q，错误=%v", after.Status, after.VoiceID, err)
	}
}

func TestTrainingDoesNotExportWithoutSavingTransition(t *testing.T) {
	service, node, store, id := confirmedTraining(t)
	if _, err := store.SQL.Exec(`CREATE TRIGGER reject_saving BEFORE UPDATE OF status ON training_jobs
		WHEN NEW.status = 'saving' BEGIN SELECT RAISE(FAIL, '归档状态写入失败'); END`); err != nil {
		t.Fatal(err)
	}
	pause, wait, resume := holdResponse(t)
	node.onStatus = func() string {
		pause()
		return `{"ok":true,"state":"done","total":200}`
	}
	ctx := context.Background()
	service.Start(ctx)
	wait()
	resume()
	service.Shutdown()
	job, err := service.Get(ctx, id)
	if err != nil || job.Status != training.StatusTraining || job.VoiceID != "" {
		t.Fatalf("尚未取得归档权限却处理了权重：状态=%s，音色=%q，错误=%v", job.Status, job.VoiceID, err)
	}
}
