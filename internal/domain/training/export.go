package training

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// save 在显卡上导出结果（含试听），按选择下载到服务器并登记音色、复制到谷歌云盘。
func (s *Service) save(ctx context.Context, j Job) {
	if j.VoiceID == "" {
		j.VoiceID = "voice-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		if err := s.update(ctx, j.ID, "voice_id = ?", j.VoiceID); err != nil {
			s.fail(ctx, j.ID, "保存训练音色编号失败："+err.Error())
			return
		}
	}
	spec := specOf(j.Model)
	var registered bool
	if j.SaveServer {
		var err error
		registered, err = s.registeredArchive(ctx, j, spec)
		if err != nil {
			s.fail(ctx, j.ID, "核对训练音色失败："+err.Error())
			return
		}
		if registered {
			size, err := localArchiveSize(s.voices.VoiceLoraDir(j.VoiceID), spec, j.LoraBytes)
			if err != nil {
				s.fail(ctx, j.ID, "读取已登记训练结果失败："+err.Error())
				return
			}
			if size > 0 {
				var notes []string
				if !s.hasSavedSample(j) {
					notes = append(notes, "该任务的本地试听不可用")
				}
				if j.SaveDrive && j.DrivePath == "" {
					notes = append(notes, "重启前的云盘保存结果未能确认，请到云盘核对")
				}
				s.finishArchive(ctx, j, spec, j.DrivePath, size, notes)
				return
			}
		}
	}
	args := map[string]any{"voice_id": j.VoiceID, "port": s.modelPort(ctx, j.NodeID, spec)}
	if j.SaveDrive && j.DrivePath == "" && !registered {
		args["drive_dir"] = j.Name + "-" + time.Now().In(time.FixedZone("CST", 8*3600)).Format("20060102-1504")
		args["drive_dataset"] = j.DriveDataset
	}
	out, err := s.runScript(ctx, j.NodeID, "export", j.ID, spec, args, 40*time.Minute)
	if err != nil {
		s.fail(ctx, j.ID, "导出训练结果失败："+err.Error())
		return
	}
	var notes []string
	drivePath, _ := out["drive_path"].(string)
	if drivePath == "" {
		drivePath = j.DrivePath
	}
	if de, _ := out["drive_error"].(string); de != "" {
		notes = append(notes, "云盘保存失败："+de)
	}
	if registered && j.SaveDrive && j.DrivePath == "" {
		notes = append(notes, "重启前的云盘保存结果未能确认，请到云盘核对")
	}
	sample, sampleErr := s.publishTrainingSample(ctx, j, out)
	if sampleErr != nil {
		notes = append(notes, sampleErr.Error())
	}
	// 音色登记后即使进程重启，快速恢复也能辨别此次试听是否发布成功。
	if err := s.update(ctx, j.ID, "sample_available = ?", sampleErr == nil); err != nil {
		s.fail(ctx, j.ID, "记录训练试听状态失败："+err.Error())
		return
	}
	var loraBytes int64
	if files, ok := out["files"].(map[string]any); ok {
		if w, ok := files[spec.WeightFile].(map[string]any); ok {
			sz, _ := w["size"].(float64)
			loraBytes = int64(sz)
		}
	}
	if j.SaveServer {
		vdir := s.voices.VoiceLoraDir(j.VoiceID)
		if vdir == "" {
			s.fail(ctx, j.ID, "服务器未配置音色存放目录")
			return
		}
		if err := os.MkdirAll(filepath.Dir(vdir), 0o700); err != nil {
			s.fail(ctx, j.ID, "创建归档父目录失败："+err.Error())
			return
		}
		stage, err := os.MkdirTemp(filepath.Dir(vdir), ".nexus-archive-")
		if err != nil {
			s.fail(ctx, j.ID, "创建归档暂存目录失败："+err.Error())
			return
		}
		defer os.RemoveAll(stage)
		if err := s.downloadLora(ctx, j, out, stage); err != nil {
			s.fail(ctx, j.ID, "下载训练结果到服务器失败："+err.Error())
			return
		}
		// 下载可能持续数十分钟，其他请求可能在这段时间内登记了同名音色。
		registered, err = s.registeredArchive(ctx, j, spec)
		if err != nil {
			s.fail(ctx, j.ID, "核对训练音色失败："+err.Error())
			return
		}
		if !registered {
			// 登记音色后即使进程中断，恢复时也能核对权重大小并保留云盘回执。
			if err := s.update(ctx, j.ID, "lora_bytes = ?, drive_path = ?", loraBytes, drivePath); err != nil {
				s.fail(ctx, j.ID, "保存训练归档信息失败："+err.Error())
				return
			}
		}
		newDirectory, err := publishArchive(stage, vdir, registered)
		if err != nil {
			s.fail(ctx, j.ID, "发布训练权重失败："+err.Error())
			return
		}
		if !registered {
			if _, err := s.voices.RegisterTrainedVoice(ctx, j.VoiceID, j.Name, spec.Label+" 训练任务 "+j.ID, spec.ID, sample); err != nil {
				if newDirectory != nil {
					err = errors.Join(err, s.discardUnregisteredArchive(ctx, j, vdir, newDirectory))
				}
				s.fail(ctx, j.ID, "登记音色失败："+err.Error())
				return
			}
		}
	}
	s.finishArchive(ctx, j, spec, drivePath, loraBytes, notes)
}

func (s *Service) finishArchive(ctx context.Context, j Job, spec ModelSpec, drivePath string, loraBytes int64, notes []string) {
	voiceID := ""
	msg := "已完成"
	if j.SaveServer {
		voiceID = j.VoiceID
		msg = "已完成，可在 " + spec.Label + " 里选择音色「" + j.Name + "」"
	}
	if drivePath != "" {
		msg += "；已存到谷歌云盘：" + drivePath
	}
	if len(notes) > 0 {
		msg += "（" + strings.Join(notes, "；") + "）"
	}
	if err := s.update(ctx, j.ID, "status = ?, message = ?, voice_id = ?, drive_path = ?, lora_bytes = ?, finished_at = ?",
		StatusDone, msg, voiceID, drivePath, loraBytes, core.UTCNowISO()); err != nil {
		slog.Error("记录训练归档完成状态失败", "job", j.ID, "error", err)
	}
}

func (s *Service) downloadLora(ctx context.Context, j Job, out map[string]any, tmp string) error {
	files, _ := out["files"].(map[string]any)
	for name := range files {
		if name == "sample.wav" || !safeFileName.MatchString(name) {
			continue
		}
		f, err := os.Create(filepath.Join(tmp, name))
		if err != nil {
			return err
		}
		dctx, cancel := context.WithTimeout(ctx, 90*time.Minute)
		err = s.nodes.DownloadFromNode(dctx, j.NodeID, remoteJobDir(j.ID)+"/out/"+name, f)
		cancel()
		err = errors.Join(err, f.Close())
		if err != nil {
			return err
		}
		if meta, ok := files[name].(map[string]any); ok {
			want, _ := meta["size"].(float64)
			st, _ := os.Stat(filepath.Join(tmp, name))
			if st == nil || int64(want) != st.Size() {
				return fmt.Errorf("%s 大小不一致，传输不完整", name)
			}
		}
	}
	if size, err := localArchiveSize(tmp, specOf(j.Model), 0); err != nil {
		return err
	} else if size == 0 {
		return errors.New("导出结果缺少训练权重或配置")
	}
	return nil
}

// SegmentAudio 取回某一句切好的录音（供页面试听核对文字）。
func (s *Service) SegmentAudio(ctx context.Context, id string, idx int) ([]byte, error) {
	j, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if j.Status != StatusReview || idx < 0 || idx > 5000 {
		return nil, fmt.Errorf("%w: 当前阶段不能试听切片", ErrConflict)
	}
	var buf bytes.Buffer
	dctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	if err := s.nodes.DownloadFromNode(dctx, j.NodeID, fmt.Sprintf("%s/clips/%04d.wav", remoteJobDir(id), idx), &limitedWriter{w: &buf, n: 2 << 20}); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// Sample 返回训练完成后的试听录音。
func (s *Service) Sample(ctx context.Context, id string) ([]byte, error) {
	job, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}
	if !job.HasSample {
		return nil, ErrNotFound
	}
	b, err := os.ReadFile(filepath.Join(s.jobDir(id), "sample.wav"))
	if err != nil || len(b) == 0 {
		return nil, ErrNotFound
	}
	return b, nil
}

// LoraFile 返回训练结果文件路径（供下载）。
func (s *Service) LoraFile(ctx context.Context, id string) (string, string, error) {
	archive, err := s.openWeightDownload(ctx, id)
	if err != nil {
		return "", "", err
	}
	return archive.file.Name(), archive.name, archive.file.Close()
}

type limitedWriter struct {
	w io.Writer
	n int
}

func (l *limitedWriter) Write(p []byte) (int, error) {
	if len(p) > l.n {
		return 0, errors.New("文件过大")
	}
	l.n -= len(p)
	return l.w.Write(p)
}
