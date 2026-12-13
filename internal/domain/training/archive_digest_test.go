package training_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
)

type digestArchiveNode struct {
	*fakeNode
	manifest string
	files    map[string]string
}

func (n *digestArchiveNode) ExecNodeCommand(ctx context.Context, node, cmd string, timeout time.Duration) (string, string, int, error) {
	if strings.Contains(cmd, "voice_train.py export ") {
		return "__NEXUS_TRAIN__" + n.manifest, "", 0, nil
	}
	return n.fakeNode.ExecNodeCommand(ctx, node, cmd, timeout)
}

func (n *digestArchiveNode) DownloadFromNode(_ context.Context, _, path string, dst io.Writer) error {
	data, ok := n.files[filepath.Base(path)]
	if !ok {
		return errors.New("演练文件不存在")
	}
	// 分块写入，让校验覆盖整个传输过程。
	for i := range len(data) {
		if _, err := io.WriteString(dst, data[i:i+1]); err != nil {
			return err
		}
	}
	return nil
}

func TestTrainingArchiveDownloadSHA256(t *testing.T) {
	const weight, config = "lora_weights.safetensors", "lora_config.json"
	for _, scenario := range []string{"正常分块", "无摘要旧清单", "同长错误权重", "同长错误配置", "空摘要", "非字符串摘要", "格式错误", "修复归档时内容不符"} {
		t.Run(scenario, func(t *testing.T) {
			ctx := t.Context()
			before, gw, store, fake, dir := setup(t)
			job := reviewJob(t, before, "摘要演练")
			before.Shutdown()
			voiceID := gateway.NewVoiceID()
			archive := gw.VoiceLoraDir(voiceID)
			repair := scenario == "修复归档时内容不符"
			if repair {
				if _, err := gw.RegisterTrainedVoice(ctx, voiceID, job.Name, "VoxCPM2 训练任务 "+job.ID, "voxcpm2", wav(1, 16000)); err != nil {
					t.Fatal(err)
				}
				if err := os.MkdirAll(archive, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(archive, weight), []byte("原权重"), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := store.SQL.Exec("UPDATE training_jobs SET status='saving', save_server=1, save_drive=0, voice_id=? WHERE id=?", voiceID, job.ID); err != nil {
				t.Fatal(err)
			}
			files := map[string]string{weight: "LORA", config: "{}"}
			meta := map[string]map[string]any{}
			for name, content := range files {
				meta[name] = map[string]any{"size": len(content)}
				if scenario != "无摘要旧清单" {
					meta[name]["sha256"] = fmt.Sprintf("%X", sha256.Sum256([]byte(content)))
				}
			}
			switch scenario {
			case "同长错误权重", "修复归档时内容不符":
				files[weight] = "LORB"
			case "同长错误配置":
				files[config] = "[]"
			case "空摘要":
				meta[weight]["sha256"] = ""
			case "非字符串摘要":
				meta[config]["sha256"] = nil
			case "格式错误":
				meta[weight]["sha256"] = strings.Repeat("g", 64)
			}
			manifest, err := json.Marshal(map[string]any{"ok": true, "files": meta})
			if err != nil {
				t.Fatal(err)
			}
			node := &digestArchiveNode{fakeNode: fake, files: files, manifest: string(manifest)}
			svc := training.NewService(store, node, nil, gwAdapter{gw}, dir, core.ModeLive)
			t.Cleanup(svc.Shutdown)
			svc.Start(ctx)
			wantStatus := training.StatusFailed
			if scenario == "正常分块" || scenario == "无摘要旧清单" {
				wantStatus = training.StatusDone
			}
			got := waitStatus(t, svc, job.ID, wantStatus)
			svc.Shutdown()
			voices, err := gw.ListVoices(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if scenario == "正常分块" || scenario == "无摘要旧清单" {
				if got.Status != training.StatusDone || got.LoraBytes != 4 || len(voices) != 1 {
					t.Fatalf("有效归档未成功登记，状态 %s，音色数 %d", got.Status, len(voices))
				}
				for name, content := range files {
					if actual, err := os.ReadFile(filepath.Join(archive, name)); err != nil || string(actual) != content {
						t.Errorf("有效归档的 %s 内容不符", name)
					}
				}
				return
			}
			if got.Status != training.StatusFailed || !strings.Contains(got.Error, "SHA-256") {
				t.Errorf("应报告摘要校验失败，实际状态 %s", got.Status)
			}
			if repair {
				old, err := os.ReadFile(filepath.Join(archive, weight))
				if err != nil || string(old) != "原权重" || len(voices) != 1 {
					t.Error("校验失败改变了已有归档或音色登记")
				}
			} else if _, err := os.Stat(archive); !errors.Is(err, os.ErrNotExist) || len(voices) != 0 {
				t.Error("校验失败仍发布了归档或登记了音色")
			}
			if paths, err := filepath.Glob(filepath.Join(filepath.Dir(archive), ".nexus-archive-*")); err != nil || len(paths) != 0 {
				t.Error("校验失败残留暂存目录")
			}
		})
	}
}
