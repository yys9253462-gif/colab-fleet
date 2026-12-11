package training_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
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

type optionalSampleNode struct {
	*fakeNode
	data      []byte
	scenario  string
	drivePath string
	downloads atomic.Int32
}

func (n *optionalSampleNode) ExecNodeCommand(ctx context.Context, node, cmd string, wait time.Duration) (string, string, int, error) {
	out, diag, code, err := n.fakeNode.ExecNodeCommand(ctx, node, cmd, wait)
	if !strings.Contains(cmd, "voice_train.py export ") {
		return out, diag, code, err
	}
	files := map[string]any{"lora_weights.safetensors": map[string]int{"size": 4}, "lora_config.json": map[string]int{"size": 2}}
	if n.scenario != "本次没有试听文件" {
		meta := map[string]any{"size": len(n.data)}
		if n.scenario != "旧清单无摘要" {
			meta["sha256"] = fmt.Sprintf("%x", sha256.Sum256(n.data))
		}
		files["sample.wav"] = meta
	}
	result := map[string]any{"ok": true, "files": files}
	if n.drivePath != "" {
		result["drive_path"] = n.drivePath
	}
	if n.scenario == "本次生成失败但远端有旧文件" {
		result["sample_error"] = "测试合成失败"
	}
	b, _ := json.Marshal(result)
	return "__NEXUS_TRAIN__" + string(b), diag, code, err
}

func (n *optionalSampleNode) DownloadFromNode(ctx context.Context, node, path string, w io.Writer) error {
	if !strings.HasSuffix(path, "/out/sample.wav") {
		return n.fakeNode.DownloadFromNode(ctx, node, path, w)
	}
	n.downloads.Add(1)
	switch n.scenario {
	case "传输中断":
		_, _ = w.Write(n.data[:20])
		return errors.New("模拟传输中断")
	case "传输截短未报错":
		_, err := w.Write(n.data[:len(n.data)-10])
		return err
	case "同长旧试听":
		previous := bytes.Clone(n.data)
		previous[len(previous)-1] ^= 1
		_, err := w.Write(previous)
		return err
	case "关闭临时文件失败":
		if _, err := w.Write(n.data); err != nil {
			return err
		}
		return w.(io.Closer).Close()
	}
	_, err := w.Write(n.data)
	return err
}

func TestOptionalTrainingSamplePublishesOnlyCurrentArchive(t *testing.T) {
	for _, scenario := range []string{"新试听正常替换", "旧清单无摘要", "本次生成失败但远端有旧文件", "本次没有试听文件", "传输中断", "传输截短未报错", "同长旧试听", "关闭临时文件失败", "目标无法替换", "任务目录不可写入文件"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			before, gw, store, fake, dir := setup(t)
			job := reviewJob(t, before, "演练音色")
			before.Shutdown()
			jobDir := filepath.Join(dir, "training", job.ID)
			samplePath := filepath.Join(jobDir, "sample.wav")
			old, latest := wav(1, 16000), wav(1, 24000)
			if scenario == "目标无法替换" {
				if err := os.Mkdir(samplePath, 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(samplePath, "保留的文件"), old, 0600); err != nil {
					t.Fatal(err)
				}
			} else if scenario == "任务目录不可写入文件" {
				if err := os.Rename(jobDir, jobDir+"-原目录"); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(jobDir, []byte("占位"), 0600); err != nil {
					t.Fatal(err)
				}
			} else if err := os.WriteFile(samplePath, old, 0600); err != nil {
				t.Fatal(err)
			}
			if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving',save_server=1 WHERE id=?", job.ID); err != nil {
				t.Fatal(err)
			}
			node := &optionalSampleNode{fakeNode: fake, scenario: scenario, data: latest}
			svc := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
			t.Cleanup(svc.Shutdown)
			svc.Start(ctx)
			done := waitStatus(t, svc, job.ID, training.StatusDone)
			weight, err := os.ReadFile(filepath.Join(gw.VoiceLoraDir(done.VoiceID), "lora_weights.safetensors"))
			if err != nil || string(weight) != "LORA" || done.LoraBytes != 4 {
				t.Fatal("可用训练权重未归档")
			}
			got, sampleErr := svc.Sample(ctx, done.ID)
			voice, voiceErr := gw.VoiceAudio(ctx, done.VoiceID)
			if scenario == "新试听正常替换" || scenario == "旧清单无摘要" {
				if !done.HasSample || sampleErr != nil || voiceErr != nil || !bytes.Equal(got, latest) || !bytes.Equal(voice, latest) {
					t.Error("本次训练试听和音色库应同时提供新 WAV")
				}
			} else {
				if !strings.Contains(done.Message, "试听") {
					t.Error("权重已完成，但没有说明试听不可用")
				}
				if done.HasSample || !errors.Is(sampleErr, training.ErrNotFound) || len(got) != 0 {
					t.Errorf("错误展示了未发布的试听：has_sample=%v，返回 %d 字节", done.HasSample, len(got))
				}
				if !errors.Is(voiceErr, gateway.ErrVoiceNotFound) || len(voice) != 0 {
					t.Error("音色库登记了过时或不完整的试听")
				}
				if (scenario == "本次生成失败但远端有旧文件" || scenario == "本次没有试听文件") && node.downloads.Load() != 0 {
					t.Error("导出回执并未确认试听仍然尝试下载")
				}
			}
			if scenario == "目标无法替换" {
				if saved, err := os.ReadFile(filepath.Join(samplePath, "保留的文件")); err != nil || !bytes.Equal(saved, old) {
					t.Error("损坏或清理了不属于本次写入的文件")
				}
			}
			if leftovers, _ := filepath.Glob(filepath.Join(jobDir, "*part*")); len(leftovers) != 0 {
				t.Errorf("留下 %d 个下载临时文件", len(leftovers))
			}
			if scenario == "传输中断" {
				if prior, err := os.ReadFile(samplePath); err != nil || !bytes.Equal(prior, old) {
					t.Error("下载中断改变了此前已存在的任务文件")
				}
				svc.Shutdown()
				if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving' WHERE id=?", job.ID); err != nil {
					t.Fatal(err)
				}
				restarted := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
				t.Cleanup(restarted.Shutdown)
				restarted.Start(ctx)
				again := waitStatus(t, restarted, job.ID, training.StatusDone)
				if again.HasSample || !strings.Contains(again.Message, "试听") || again.VoiceID != done.VoiceID || node.downloads.Load() != 1 {
					t.Error("重启后失去了试听不可用回执或重新下载了已登记归档")
				}
			}
		})
	}
}

func TestDriveOnlyTrainingArchiveKeepsItsSampleReceipt(t *testing.T) {
	for _, scenario := range []string{"新试听正常替换", "传输中断"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			before, gw, store, fake, dir := setup(t)
			job := reviewJob(t, before, "仅云盘")
			before.Shutdown()
			if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving',save_server=0,save_drive=1 WHERE id=?", job.ID); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "training", job.ID, "sample.wav"), wav(1, 16000), 0600); err != nil {
				t.Fatal(err)
			}
			node := &optionalSampleNode{fakeNode: fake, scenario: scenario, data: wav(1, 24000), drivePath: "仅用于测试的云盘回执"}
			svc := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
			t.Cleanup(svc.Shutdown)
			svc.Start(ctx)
			done := waitStatus(t, svc, job.ID, training.StatusDone)
			if done.DrivePath != node.drivePath || done.VoiceID != "" {
				t.Error("试听状态影响了仅云盘归档")
			}
			data, err := svc.Sample(ctx, done.ID)
			if scenario == "新试听正常替换" {
				if err != nil || !done.HasSample || !bytes.Equal(data, node.data) {
					t.Error("仅云盘任务已发布的试听不可用")
				}
			} else if done.HasSample || !errors.Is(err, training.ErrNotFound) || !strings.Contains(done.Message, "试听") {
				t.Error("仅云盘任务误报已损坏或旧的试听")
			}
			voices, err := gw.ListVoices(ctx)
			if err != nil || len(voices) != 0 {
				t.Error("仅云盘任务不应登记服务器音色")
			}
		})
	}
}

func TestRestartKeepsLegacyConfirmedTrainingSample(t *testing.T) {
	ctx := t.Context()
	before, gw, store, node, dir := setup(t)
	job := reviewJob(t, before, "旧版可用试听")
	before.Shutdown()
	voiceID := gateway.NewVoiceID()
	local, registered := wav(1, 16000), wav(1, 24000)
	if _, err := gw.RegisterTrainedVoice(ctx, voiceID, job.Name, "VoxCPM2 训练任务 "+job.ID, "voxcpm2", registered); err != nil {
		t.Fatal(err)
	}
	archive := gw.VoiceLoraDir(voiceID)
	if err := os.MkdirAll(archive, 0700); err != nil {
		t.Fatal(err)
	}
	for name, b := range map[string][]byte{"lora_weights.safetensors": []byte("LORA"), "lora_config.json": []byte("{}")} {
		if err := os.WriteFile(filepath.Join(archive, name), b, 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "training", job.ID, "sample.wav"), local, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving',voice_id=?,save_server=1 WHERE id=?", voiceID, job.ID); err != nil {
		t.Fatal(err)
	}
	node.failSub = "export"
	after := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
	t.Cleanup(after.Shutdown)
	after.Start(ctx)
	done := waitStatus(t, after, job.ID, training.StatusDone)
	got, err := after.Sample(ctx, done.ID)
	if !done.HasSample || err != nil || !bytes.Equal(local, got) {
		t.Error("旧版已确认任务试听被改变")
	}
	voice, err := gw.VoiceAudio(ctx, voiceID)
	if err != nil || !bytes.Equal(registered, voice) {
		t.Error("重启修复覆盖了已经登记的音色")
	}
	if err := os.WriteFile(filepath.Join(dir, "training", job.ID, "sample.wav"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	empty, err := after.Get(ctx, job.ID)
	if err != nil || empty.HasSample {
		t.Error("零字节文件不能显示为可试听")
	}
	if _, err := after.Sample(ctx, job.ID); !errors.Is(err, training.ErrNotFound) {
		t.Error("零字节试听应报告不可用")
	}
}
