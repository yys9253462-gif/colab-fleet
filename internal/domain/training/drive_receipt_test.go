package training_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
)

type driveReceiptNode struct {
	*fakeNode
	path, problem string
	interrupt     bool
}

func (n *driveReceiptNode) ExecNodeCommand(ctx context.Context, id, cmd string, wait time.Duration) (string, string, int, error) {
	out, diag, code, err := n.fakeNode.ExecNodeCommand(ctx, id, cmd, wait)
	if !strings.Contains(cmd, "voice_train.py export ") || n.failSub == "export" {
		return out, diag, code, err
	}
	reply := map[string]any{
		"ok": true,
		"files": map[string]any{
			"lora_weights.safetensors": map[string]int{"size": 4},
			"lora_config.json":         map[string]int{"size": 2},
		},
	}
	if n.problem != "" {
		reply["drive_error"] = n.problem
	}
	if n.path != "" {
		reply["drive_path"] = n.path
	}
	data, err := json.Marshal(reply)
	return "__NEXUS_TRAIN__" + string(data), diag, code, err
}

func TestArchiveRequiresConfirmedDriveReceipt(t *testing.T) {
	const path = "我的云端硬盘/星穹训练/演练归档"
	for _, tc := range []struct {
		title               string
		server              bool
		path, problem, note string
	}{
		{"云盘卸载", false, "", "谷歌云盘未挂载", "未挂载"},
		{"回执缺失", false, "", "", "未确认"},
		{"空白路径", false, " \t ", "", "未确认"},
		{"失败且返回部分路径", false, path, "空间不足", "空间不足"},
		{"仅云盘成功", false, path, "", path},
		{"双选云盘失败", true, "", "空间不足", "空间不足"},
		{"双选缺回执", true, "", "", "未确认"},
		{"双选成功", true, path, "", path},
	} {
		t.Run(tc.title, func(t *testing.T) {
			ctx := t.Context()
			before, gw, store, fake, dir := setup(t)
			j := reviewJob(t, before, "回执核对")
			before.Shutdown()
			if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving', save_server=?, save_drive=1, voice_id='voice-012345abcdef' WHERE id=?", tc.server, j.ID); err != nil {
				t.Fatal(err)
			}
			hasReceipt := tc.path == path && tc.problem == ""
			wantStatus := training.StatusDone
			if !tc.server && !hasReceipt {
				wantStatus = training.StatusFailed
			}
			node := &driveReceiptNode{fakeNode: fake, path: tc.path, problem: tc.problem}
			svc := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
			t.Cleanup(svc.Shutdown)
			svc.Start(ctx)
			got := waitStatus(t, svc, j.ID, wantStatus)
			if !tc.server && !hasReceipt {
				if got.Status != training.StatusFailed || !strings.Contains(got.Error, tc.note) || got.Message != "" || got.HasSample {
					t.Errorf("没有唯一保存位置的回执，期望明确失败，得到 %s %q %q", got.Status, got.Message, got.Error)
				}
			} else if got.Status != training.StatusDone || !strings.Contains(got.Message, tc.note) || got.Error != "" {
				t.Errorf("归档结果与回执不符：%s %q %q", got.Status, got.Message, got.Error)
			}
			if got.FinishedAt == "" || got.DrivePath != "" && !hasReceipt || hasReceipt && got.DrivePath != path {
				t.Errorf("错误的归档位置或完成时间：%q %q", got.DrivePath, got.FinishedAt)
			}
			voices, err := gw.ListVoices(ctx)
			if err != nil || tc.server && (len(voices) != 1 || got.VoiceID == "") || !tc.server && (len(voices) != 0 || got.VoiceID != "") {
				t.Errorf("服务器音色登记状态不正确，音色数 %d，编号是否为空 %v，错误 %v", len(voices), got.VoiceID == "", err)
			}
			for _, cmd := range fake.cmds {
				if strings.Contains(cmd, "voice_train.py cleanup ") {
					t.Error("未确认删除前不应清理显卡上的训练结果")
				}
			}
		})
	}
}

func TestDriveOnlyRestartAfterFinalWriteFailure(t *testing.T) {
	ctx := t.Context()
	before, gw, store, fake, dir := setup(t)
	j := reviewJob(t, before, "已完成云盘复制")
	before.Shutdown()
	if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving', save_server=0, save_drive=1 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec("CREATE TRIGGER stop_final_write BEFORE UPDATE OF status ON training_jobs WHEN NEW.status='done' BEGIN SELECT RAISE(FAIL,'模拟完成状态未落盘'); END"); err != nil {
		t.Fatal(err)
	}
	node := &driveReceiptNode{fakeNode: fake, path: "我的云端硬盘/星穹训练/已复制"}
	firstSvc := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
	t.Cleanup(firstSvc.Shutdown)
	firstSvc.Start(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		cur, err := firstSvc.Get(ctx, j.ID)
		if err == nil && cur.DrivePath == node.path && cur.LoraBytes == 4 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("等待云盘回执落库超时：%+v", cur)
		}
		time.Sleep(10 * time.Millisecond)
	}
	firstSvc.Shutdown()
	first, err := firstSvc.Get(ctx, j.ID)
	if err != nil {
		t.Fatal(err)
	}
	if first.Status != training.StatusSaving || first.DrivePath != node.path || first.LoraBytes != 4 {
		t.Errorf("中断前未保留确认过的云盘回执：%s %q %d", first.Status, first.DrivePath, first.LoraBytes)
	}
	if _, err := store.SQL.Exec("DROP TRIGGER stop_final_write"); err != nil {
		t.Fatal(err)
	}
	node.failSub = "export"
	n := len(fake.cmds)
	afterSvc := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
	t.Cleanup(afterSvc.Shutdown)
	afterSvc.Start(ctx)
	after := waitStatus(t, afterSvc, j.ID, training.StatusDone)
	if after.Status != training.StatusDone || after.DrivePath != node.path || after.VoiceID != "" || after.LoraBytes != 4 || len(fake.cmds) != n {
		t.Errorf("重启后不应依赖仍有显卡或重复上传：%s %q %d，新命令数 %d", after.Status, after.DrivePath, after.LoraBytes, len(fake.cmds)-n)
	}
}

// 双选时云盘先保存成功，随后服务器下载中断，不得让已确认的云盘位置随失败一起丢失。
func TestDriveReceiptSurvivesServerDownloadFailure(t *testing.T) {
	ctx := t.Context()
	before, gw, store, fake, dir := setup(t)
	j := reviewJob(t, before, "云盘副本")
	before.Shutdown()
	if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving', save_server=1, save_drive=1 WHERE id=?", j.ID); err != nil {
		t.Fatal(err)
	}
	node := &driveReceiptNode{fakeNode: fake, path: "我的云端硬盘/星穹训练/已复制", interrupt: true}
	svc := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
	t.Cleanup(svc.Shutdown)
	svc.Start(ctx)
	got := waitStatus(t, svc, j.ID, training.StatusFailed)
	if got.Status != training.StatusFailed || !strings.Contains(got.Error, "模拟下载中断") || got.DrivePath != node.path {
		t.Fatalf("服务器保存失败未保留云盘路径：%s %q %q", got.Status, got.DrivePath, got.Error)
	}
}

func (n *driveReceiptNode) DownloadFromNode(ctx context.Context, node, path string, dst io.Writer) error {
	if n.interrupt {
		return errors.New("模拟下载中断")
	}
	return n.fakeNode.DownloadFromNode(ctx, node, path, dst)
}
