package training_test

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type launchNode struct {
	*fakeNode
	launches     atomic.Int32
	onTrain      func(int32) error
	onStatus     func() string
	onCancel     func()
	cancelResult string
	onCleanup    func()
	onManifest   func() error
}

func (n *launchNode) UploadToNode(ctx context.Context, node, path string, content io.Reader) error {
	if strings.HasSuffix(path, "/train_manifest.jsonl") && n.onManifest != nil {
		if err := n.onManifest(); err != nil {
			return err
		}
	}
	return n.fakeNode.UploadToNode(ctx, node, path, content)
}

func (n *launchNode) ExecNodeCommand(ctx context.Context, node, command string, timeout time.Duration) (string, string, int, error) {
	output, stderr, code, err := n.fakeNode.ExecNodeCommand(ctx, node, command, timeout)
	if strings.Contains(command, "voice_train.py train ") {
		attempt := n.launches.Add(1)
		if n.onTrain != nil {
			if err := n.onTrain(attempt); err != nil {
				return "", "", 0, err
			}
		}
	}
	if strings.Contains(command, "voice_train.py status ") && n.onStatus != nil {
		output = "__NEXUS_TRAIN__" + n.onStatus()
	}
	if strings.Contains(command, "voice_train.py cancel ") && n.onCancel != nil {
		n.onCancel()
	}
	if strings.Contains(command, "voice_train.py cancel ") && n.cancelResult != "" {
		output = "__NEXUS_TRAIN__" + n.cancelResult
	}
	if strings.Contains(command, "voice_train.py cleanup ") && n.onCleanup != nil {
		n.onCleanup()
	}
	return output, stderr, code, err
}

func launchFixture(t *testing.T) (*training.Service, *launchNode, func() *training.Service, *db.Store) {
	t.Helper()
	_, gateway, store, fake, dir := setup(t)
	node := &launchNode{fakeNode: fake}
	newService := func() *training.Service {
		service := training.NewService(store, node, nil, gwAdapter{gateway}, dir, core.ModeLive)
		t.Cleanup(service.Shutdown)
		return service
	}
	return newService(), node, newService, store
}

func reviewJob(t *testing.T, service *training.Service, name string) training.Job {
	t.Helper()
	job, err := service.Create(context.Background(), training.CreateInput{
		Name: name, NodeID: "node1", AudioB64: base64.StdEncoding.EncodeToString(wav(62, 16000)),
	})
	if err != nil {
		t.Fatal(err)
	}
	return waitStatus(t, service, job.ID, training.StatusReview)
}

func TestTrainingStartKeepsConfirmedLaunchAfterDisconnect(t *testing.T) {
	service, node, restart, _ := launchFixture(t)
	job := reviewJob(t, service, "已确认的训练")
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	node.onTrain = func(int32) error { cancel(); return nil }
	status := make(chan struct{}, 2)
	node.onStatus = func() string {
		status <- struct{}{}
		return `{"ok":true,"state":"running","step":7,"total":201}`
	}
	if _, err := service.StartTraining(ctx, job.ID, training.StartInput{Steps: 201, SaveServer: true}); err != nil {
		t.Fatalf("异步受理 StartTraining 应成功，实际错误=%v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	var got training.Job
	for {
		var err error
		got, err = service.Get(context.Background(), job.ID)
		if err == nil && got.Status == training.StatusTraining && got.StartedAt != "" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("远端确认后的本地状态=%s，步数=%d，保存到服务器=%t，开始时间=%q，错误=%v", got.Status, got.Steps, got.SaveServer, got.StartedAt, err)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if got.Status != training.StatusTraining || got.StartedAt == "" || got.Steps != 201 || !got.SaveServer {
		t.Fatalf("远端确认后的本地状态=%s，步数=%d，保存到服务器=%t，开始时间=%q", got.Status, got.Steps, got.SaveServer, got.StartedAt)
	}
	for round := 0; round < 2; round++ {
		if round == 1 {
			service.Shutdown()
			restart().Start(context.Background())
		}
		select {
		case <-status:
		case <-time.After(3 * time.Second):
			t.Fatalf("第 %d 次启动服务未监控远端训练", round+1)
		}
	}
	if node.launches.Load() != 1 {
		t.Fatalf("服务恢复时重复启动了训练，共 %d 次", node.launches.Load())
	}
}

func TestTrainingStartReservesNodeBeforeDispatch(t *testing.T) {
	service, node, _, _ := launchFixture(t)
	first := reviewJob(t, service, "第一个草稿")
	second := reviewJob(t, service, "同卡的另一个草稿")
	entered, release := make(chan struct{}), make(chan struct{})
	node.onTrain = func(attempt int32) error {
		if attempt == 1 {
			close(entered)
			<-release
		}
		return nil
	}
	ctx := context.Background()
	input := training.StartInput{Steps: 200, SaveServer: true}
	result := make(chan error, 1)
	go func() {
		_, err := service.StartTraining(ctx, first.ID, input)
		result <- err
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("首次请求未抵达训练节点")
	}
	for _, id := range []string{first.ID, second.ID} {
		if _, err := service.StartTraining(ctx, id, input); !errors.Is(err, training.ErrConflict) {
			t.Errorf("在同一张卡重复启动草稿 %s 应报告占用，实际 %v", id, err)
		}
	}
	if err := service.Cancel(ctx, first.ID); !errors.Is(err, training.ErrConflict) {
		t.Errorf("启动确认前停止任务应提示稍后重试，实际 %v", err)
	}
	close(release)
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if node.launches.Load() != 1 {
		t.Errorf("应只向节点提交一次训练，实际 %d 次", node.launches.Load())
	}
}

func TestTrainingStartCanRetryExplicitRejection(t *testing.T) {
	service, node, _, _ := launchFixture(t)
	job := reviewJob(t, service, "重试被拒的草稿")
	ctx := context.Background()
	in := training.StartInput{Steps: 200, SaveServer: true}
	node.failSub = "train"
	if _, err := service.StartTraining(ctx, job.ID, in); err != nil {
		t.Fatalf("异步受理 StartTraining 应成功，实际 %v", err)
	}
	rejected := waitStatus(t, service, job.ID, training.StatusReview)
	if rejected.Message == "" {
		t.Fatalf("显卡明确拒绝后应写入原因并退回草稿：%#v", rejected)
	}
	node.failSub = ""
	if _, err := service.StartTraining(ctx, job.ID, in); err != nil {
		t.Fatalf("显卡恢复后草稿应可重试：%v", err)
	}
}

func TestTrainingStartReservesDuringManifestUpload(t *testing.T) {
	service, node, _, _ := launchFixture(t)
	job := reviewJob(t, service, "上传中的草稿")
	other := reviewJob(t, service, "正在等待的草稿")
	uploading, release := make(chan struct{}), make(chan struct{})
	var uploads atomic.Int32
	node.onManifest = func() error {
		if uploads.Add(1) == 1 {
			close(uploading)
			<-release
		}
		return errors.New("上传中断")
	}
	ctx := context.Background()
	input := training.StartInput{SaveServer: true}
	if _, err := service.StartTraining(ctx, job.ID, input); err != nil {
		t.Fatalf("异步受理 StartTraining 应成功，实际 %v", err)
	}
	select {
	case <-uploading:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("未开始上传清单")
	}
	if err := service.Cancel(ctx, job.ID); !errors.Is(err, training.ErrConflict) {
		t.Errorf("远端启动前不应接受取消，实际 %v", err)
	}
	if _, err := service.StartTraining(ctx, other.ID, input); !errors.Is(err, training.ErrConflict) {
		t.Errorf("上传期间同卡的其他草稿不应能启动，实际 %v", err)
	}
	if _, err := service.Create(ctx, training.CreateInput{Name: "新整理", NodeID: "node1", AudioB64: base64.StdEncoding.EncodeToString(wav(62, 16000))}); !errors.Is(err, training.ErrConflict) {
		t.Errorf("上传期间同卡上不能新建整理任务，实际 %v", err)
	}
	close(release)
	reverted := waitStatus(t, service, job.ID, training.StatusReview)
	if !strings.Contains(reverted.Message, "上传中断") && !strings.Contains(reverted.Message, "清单") {
		t.Fatalf("上传失败退回草稿后应保留错误提示，实际 message=%q", reverted.Message)
	}
	if node.launches.Load() != 0 {
		t.Fatal("上传失败后仍向远端提交了训练")
	}
	node.onManifest = nil
	if _, err := service.StartTraining(ctx, other.ID, input); err != nil {
		t.Fatalf("上传失败后未释放显卡：%v", err)
	}
}

func TestTrainingStartCannotLaunchDraftBeingDeleted(t *testing.T) {
	service, node, _, _ := launchFixture(t)
	job := reviewJob(t, service, "即将删除的草稿")
	cleaning, release := make(chan struct{}), make(chan struct{})
	node.onCleanup = func() { close(cleaning); <-release }
	ctx := context.Background()
	deleted := make(chan error, 1)
	go func() { deleted <- service.Delete(ctx, job.ID) }()
	select {
	case <-cleaning:
	case <-time.After(3 * time.Second):
		close(release)
		t.Fatal("删除操作未抵达显卡")
	}
	_, err := service.StartTraining(ctx, job.ID, training.StartInput{SaveServer: true})
	close(release)
	if deleteErr := <-deleted; deleteErr != nil {
		t.Fatalf("删除草稿失败：%v", deleteErr)
	}
	if err == nil || node.launches.Load() != 0 {
		t.Fatalf("正在删除的草稿重启了训练，远端调用 %d 次，错误 %v", node.launches.Load(), err)
	}
}

func TestTrainingStartRecoversLostAcknowledgement(t *testing.T) {
	service, node, _, _ := launchFixture(t)
	job := reviewJob(t, service, "回执丢失的训练")
	node.onTrain = func(int32) error { return errors.New("节点应答连接中断") }
	node.onStatus = func() string { return `{"ok":true,"state":"running","step":7,"total":201}` }
	ctx := context.Background()
	input := training.StartInput{Steps: 201, SaveServer: true}
	if _, err := service.StartTraining(ctx, job.ID, input); err != nil {
		t.Fatalf("异步受理 StartTraining 应成功，实际 %v", err)
	}
	if _, err := service.StartTraining(ctx, job.ID, input); !errors.Is(err, training.ErrConflict) {
		t.Fatalf("应保留占用并核实远端，而不是再次启动，实际 %v", err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		got, err := service.Get(ctx, job.ID)
		if err == nil && got.Status == training.StatusTraining && got.StartedAt != "" && got.ProgressStep == 7 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("未能接管确实已经运行的训练")
}

func TestTrainingStartRecoversIdleReservationOnRestart(t *testing.T) {
	service, node, restart, store := launchFixture(t)
	job := reviewJob(t, service, "启动中重启的草稿")
	node.onStatus = func() string { return `{"ok":true,"state":"idle"}` }
	if _, err := store.SQL.Exec("UPDATE training_jobs SET status = 'training', started_at = '', updated_at = ? WHERE id = ?", time.Now().UTC().Add(-time.Hour).Format(time.RFC3339), job.ID); err != nil {
		t.Fatal(err)
	}
	service.Shutdown()
	next := restart()
	next.Start(context.Background())
	waitStatus(t, next, job.ID, training.StatusReview)
	if node.launches.Load() != 0 {
		t.Fatal("服务重启擅自启动了没有下发的训练")
	}
}
