package training_test

import (
	"context"
	"encoding/base64"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
)

func TestRestartFinishesAlreadyRegisteredTrainingArchive(t *testing.T) {
	for _, tc := range []struct {
		title, notePrefix, drivePath string
		saveDrive                    bool
	}{
		{title: "当前登记", notePrefix: "VoxCPM2 训练任务 "},
		{title: "早期登记", notePrefix: "训练任务 "},
		{title: "已有云盘回执", notePrefix: "VoxCPM2 训练任务 ", saveDrive: true, drivePath: "我的云端硬盘/星穹训练/实测"},
		{title: "旧数据缺少云盘回执", notePrefix: "训练任务 ", saveDrive: true},
	} {
		t.Run(tc.title, func(t *testing.T) {
			ctx := context.Background()
			before, gw, store, node, dir := setup(t)
			job := reviewJob(t, before, "归档中的声音")
			before.Shutdown()
			voiceID := gateway.NewVoiceID()
			voice, err := gw.RegisterTrainedVoice(ctx, voiceID, job.Name, tc.notePrefix+job.ID, "voxcpm2", wav(1, 16000))
			if err != nil {
				t.Fatal(err)
			}
			weight := filepath.Join(gw.VoiceLoraDir(voiceID), "lora_weights.safetensors")
			if err := os.MkdirAll(filepath.Dir(weight), 0o700); err != nil {
				t.Fatal(err)
			}
			const original = "已登记的训练权重"
			if err := os.WriteFile(weight, []byte(original), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(filepath.Dir(weight), "lora_config.json"), []byte("{}"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec("UPDATE training_jobs SET status = 'saving', voice_id = ?, save_drive = ?, drive_path = ? WHERE id = ?", voiceID, tc.saveDrive, tc.drivePath, job.ID); err != nil {
				t.Fatal(err)
			}
			if tc.title != "当前登记" {
				node.failSub = "export" // 已收回的卡无法重新导出，服务器上的完整结果仍应可用。
			}
			after := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
			t.Cleanup(after.Shutdown)
			after.Start(ctx)
			done := waitStatus(t, after, job.ID, training.StatusDone)
			if done.VoiceID != voiceID || done.LoraBytes != int64(len(original)) || done.FinishedAt == "" {
				t.Fatalf("恢复后的归档记录不完整：%+v", done)
			}
			if done.DrivePath != tc.drivePath || tc.saveDrive && tc.drivePath == "" && !strings.Contains(done.Message, "云盘") {
				t.Fatalf("恢复后的云盘结果不准确：路径=%q，消息=%q", done.DrivePath, done.Message)
			}
			profiles, err := gw.ListVoices(ctx)
			if err != nil || len(profiles) != 1 || profiles[0].ID != voice.ID || profiles[0].Note != voice.Note {
				t.Fatalf("恢复改变了原有音色：%v，%v", profiles, err)
			}
			if data, err := os.ReadFile(weight); err != nil || string(data) != original {
				t.Fatalf("恢复改动已登记权重：%v", err)
			}
			node.mu.Lock()
			defer node.mu.Unlock()
			for _, cmd := range node.cmds {
				if strings.Contains(cmd, "voice_train.py export ") {
					t.Fatal("已有服务器归档仍要求显卡再导出一次")
				}
			}
		})
	}
}

type driveArchiveNode struct {
	*fakeNode
	exports atomic.Int32
}

func (n *driveArchiveNode) ExecNodeCommand(ctx context.Context, id, cmd string, timeout time.Duration) (string, string, int, error) {
	out, diag, code, err := n.fakeNode.ExecNodeCommand(ctx, id, cmd, timeout)
	if strings.Contains(cmd, "voice_train.py export ") {
		n.exports.Add(1)
		out = strings.Replace(out, `"files":`, `"drive_path":"我的云端硬盘/星穹训练/回执目录","files":`, 1)
	}
	return out, diag, code, err
}

func TestRestartKeepsDriveReceiptAfterVoiceRegistration(t *testing.T) {
	ctx := context.Background()
	before, gw, store, fake, dir := setup(t)
	job := reviewJob(t, before, "云盘回执归档")
	before.Shutdown()
	if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving', save_drive=1, save_server=1 WHERE id=?", job.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec(`CREATE TRIGGER interrupt_archive BEFORE UPDATE OF status ON training_jobs WHEN NEW.status='done'
		BEGIN SELECT RAISE(FAIL,'模拟任务完成记录未落盘'); END`); err != nil {
		t.Fatal(err)
	}
	node := &driveArchiveNode{fakeNode: fake}
	first := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
	t.Cleanup(first.Shutdown)
	first.Start(ctx)
	deadline := time.Now().Add(3 * time.Second)
	for {
		profiles, err := gw.ListVoices(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if len(profiles) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("首轮归档没有登记音色")
		}
		time.Sleep(10 * time.Millisecond)
	}
	first.Shutdown()
	got, err := first.Get(ctx, job.ID)
	if err != nil || got.Status != training.StatusSaving || got.VoiceID == "" || got.DrivePath != "我的云端硬盘/星穹训练/回执目录" || got.LoraBytes != 4 {
		t.Fatalf("音色已登记时缺少真实归档回执：状态=%s，云盘路径=%q，权重大小=%d，异常=%v", got.Status, got.DrivePath, got.LoraBytes, err)
	}
	if _, err := store.SQL.Exec("DROP TRIGGER interrupt_archive"); err != nil {
		t.Fatal(err)
	}
	after := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
	t.Cleanup(after.Shutdown)
	after.Start(ctx)
	done := waitStatus(t, after, job.ID, training.StatusDone)
	if done.DrivePath != got.DrivePath || done.VoiceID != got.VoiceID || node.exports.Load() != 1 {
		t.Fatalf("恢复未保留云盘回执或生成了重复导出：路径=%q，导出次数=%d", done.DrivePath, node.exports.Load())
	}
}

type gatedArchiveNode struct {
	*fakeNode
	duringDownload func()
}

type archiveRegistry struct {
	gwAdapter
	beforeRegister func(string) error
}

func (r archiveRegistry) RegisterTrainedVoice(ctx context.Context, id, name, note, model string, sample []byte) (training.VoiceProfileRef, error) {
	if err := r.beforeRegister(id); err != nil {
		return training.VoiceProfileRef{}, err
	}
	return r.gwAdapter.RegisterTrainedVoice(ctx, id, name, note, model, sample)
}

func TestTrainingArchiveLateRegistrationConflictPreservesReferencedFiles(t *testing.T) {
	for _, scenario := range []string{"清理本次新目录", "保留已有关联任务", "保留本来就有的目录"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := context.Background()
			before, gw, store, node, dir := setup(t)
			job := reviewJob(t, before, "最后登记前重名")
			other := reviewJob(t, before, "其他任务")
			before.Shutdown()
			target, otherID := gateway.NewVoiceID(), gateway.NewVoiceID()
			if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving',voice_id=? WHERE id=?", target, job.ID); err != nil {
				t.Fatal(err)
			}
			archive := gw.VoiceLoraDir(target)
			if scenario == "保留本来就有的目录" {
				if err := os.MkdirAll(archive, 0o700); err != nil {
					t.Fatal(err)
				}
				for name, data := range map[string]string{"lora_weights.safetensors": "LORA", "lora_config.json": "{}", "原先的文件": "仍在"} {
					if err := os.WriteFile(filepath.Join(archive, name), []byte(data), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			registry := archiveRegistry{gwAdapter{gw}, func(string) error {
				if scenario == "保留已有关联任务" {
					if _, err := store.SQL.Exec("UPDATE training_jobs SET voice_id=? WHERE id=?", target, other.ID); err != nil {
						return err
					}
				}
				_, err := gw.RegisterTrainedVoice(ctx, otherID, job.Name, "刚登记的其他任务", "omnivoice", nil)
				return err
			}}
			after := training.NewService(store, node, nil, registry, dir, core.ModeLive)
			t.Cleanup(after.Shutdown)
			after.Start(ctx)
			waitStatus(t, after, job.ID, training.StatusFailed)
			if scenario == "清理本次新目录" {
				if _, err := os.Stat(archive); !os.IsNotExist(err) {
					t.Fatalf("留下了未被其他记录引用的新目录：%v", err)
				}
			} else {
				if data, err := os.ReadFile(filepath.Join(archive, "lora_weights.safetensors")); err != nil || string(data) != "LORA" {
					t.Fatalf("不应清理已经存在或另有引用的文件：%v", err)
				}
			}
			if scenario == "保留本来就有的目录" {
				if data, err := os.ReadFile(filepath.Join(archive, "原先的文件")); err != nil || string(data) != "仍在" {
					t.Fatalf("错误清除了预存文件：%v", err)
				}
			}
		})
	}
}

func (n *gatedArchiveNode) DownloadFromNode(ctx context.Context, nodeID, path string, w io.Writer) error {
	if strings.HasSuffix(path, "lora_weights.safetensors") {
		n.duringDownload()
	}
	return n.fakeNode.DownloadFromNode(ctx, nodeID, path, w)
}

func TestTrainingArchiveNameClaimedDuringDownload(t *testing.T) {
	for _, existing := range []bool{false, true} {
		title := "本次全新目录"
		if existing {
			title = "保留原有文件"
		}
		t.Run(title, func(t *testing.T) {
			ctx := context.Background()
			before, gw, store, node, dir := setup(t)
			job := reviewJob(t, before, "重名归档")
			before.Shutdown()
			targetID, otherID := gateway.NewVoiceID(), gateway.NewVoiceID()
			targetDir := gw.VoiceLoraDir(targetID)
			prior := filepath.Join(targetDir, "lora_weights.safetensors")
			if existing {
				if err := os.MkdirAll(targetDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(prior, []byte("保留的文件"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving', voice_id=? WHERE id=?", targetID, job.ID); err != nil {
				t.Fatal(err)
			}
			paused, resume := make(chan struct{}), make(chan struct{})
			remote := &gatedArchiveNode{node, func() { close(paused); <-resume }}
			after := training.NewService(store, remote, nil, gwAdapter{gw}, dir, core.ModeLive)
			t.Cleanup(after.Shutdown)
			after.Start(ctx)
			select {
			case <-paused:
			case <-time.After(3 * time.Second):
				close(resume)
				t.Fatal("训练权重未开始下载")
			}
			v, regErr := gw.RegisterTrainedVoice(ctx, otherID, job.Name, "其他任务", "omnivoice", nil)
			close(resume)
			if regErr != nil {
				t.Fatal(regErr)
			}
			waitStatus(t, after, job.ID, training.StatusFailed)
			profiles, err := gw.ListVoices(ctx)
			if err != nil || len(profiles) != 1 || profiles[0].ID != v.ID {
				t.Fatalf("并发登记的音色被更改：%v，%v", profiles, err)
			}
			if existing {
				if data, err := os.ReadFile(prior); err != nil || string(data) != "保留的文件" {
					t.Fatalf("冲突时应保留原文件：%q，%v", data, err)
				}
			} else if _, err := os.Stat(targetDir); !os.IsNotExist(err) {
				t.Fatalf("并发重名时留下了本次任务的孤立目录：%v", err)
			}
		})
	}
}

func TestRestartRepairsIncompleteRegisteredTrainingArchive(t *testing.T) {
	ctx := context.Background()
	before, gw, store, node, dir := setup(t)
	job := reviewJob(t, before, "待补全的归档")
	before.Shutdown()
	voiceID := gateway.NewVoiceID()
	if _, err := gw.RegisterTrainedVoice(ctx, voiceID, job.Name, "VoxCPM2 训练任务 "+job.ID, "voxcpm2", wav(1, 16000)); err != nil {
		t.Fatal(err)
	}
	archive := gw.VoiceLoraDir(voiceID)
	if err := os.MkdirAll(archive, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(archive, "lora_weights.safetensors"), []byte("LORA"), 0o600); err != nil {
		t.Fatal(err)
	}
	// 主权重在，运行所需的配置文件丢失；恢复需要从原显卡补全。
	if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving', voice_id=?, lora_bytes=4 WHERE id=?", voiceID, job.ID); err != nil {
		t.Fatal(err)
	}
	after := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
	t.Cleanup(after.Shutdown)
	after.Start(ctx)
	done := waitStatus(t, after, job.ID, training.StatusDone)
	if done.VoiceID != voiceID || done.LoraBytes != 4 {
		t.Fatalf("恢复后归档不完整：%+v", done)
	}
	if data, err := os.ReadFile(filepath.Join(archive, "lora_config.json")); err != nil || string(data) != "{}" {
		t.Fatalf("恢复后缺少可用的训练配置：%v", err)
	}
}

func TestRestartPreservesUnrelatedVoiceArchive(t *testing.T) {
	for _, tc := range []string{"同名不同编号", "同编号其他训练", "同编号克隆", "同编号不同模型"} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			before, gw, store, node, dir := setup(t)
			job := reviewJob(t, before, "被占用的名字")
			before.Shutdown()
			target := gateway.NewVoiceID()
			owner := target
			note, model := "VoxCPM2 训练任务 "+job.ID, "voxcpm2"
			var err error
			switch tc {
			case "同名不同编号":
				owner = gateway.NewVoiceID()
			case "同编号其他训练":
				note = "VoxCPM2 训练任务 train-ffffffffffff"
			case "同编号不同模型":
				model = "omnivoice"
			}
			if tc == "同编号克隆" {
				var v gateway.VoiceProfile
				v, err = gw.CreateVoice(ctx, gateway.VoiceCreateInput{Name: job.Name, Note: note, AudioB64: base64.StdEncoding.EncodeToString(wav(4, 16000))})
				owner, target = v.ID, v.ID
			} else {
				_, err = gw.RegisterTrainedVoice(ctx, owner, job.Name, note, model, wav(1, 16000))
			}
			if err != nil {
				t.Fatal(err)
			}
			weight := filepath.Join(gw.VoiceLoraDir(owner), "lora_weights.safetensors")
			if err := os.MkdirAll(filepath.Dir(weight), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(weight, []byte("原有内容"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec("UPDATE training_jobs SET status = 'saving', voice_id = ? WHERE id = ?", target, job.ID); err != nil {
				t.Fatal(err)
			}
			after := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
			t.Cleanup(after.Shutdown)
			after.Start(ctx)
			failed := waitStatus(t, after, job.ID, training.StatusFailed)
			if failed.Error == "" {
				t.Fatal("音色归属冲突没有说明")
			}
			if data, err := os.ReadFile(weight); err != nil || string(data) != "原有内容" {
				t.Fatalf("覆盖了其他来源的音色权重：%q，%v", data, err)
			}
			if target != owner {
				if _, err := os.Stat(gw.VoiceLoraDir(target)); !os.IsNotExist(err) {
					t.Fatalf("同名冲突仍生成无所属的权重目录：%v", err)
				}
			}
		})
	}
}
