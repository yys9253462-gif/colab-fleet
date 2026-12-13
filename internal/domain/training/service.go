package training

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	remoteRoot     = "/content/nexus_train"
	minSourceSec   = 60
	maxSourceSec   = 15 * 60
	maxSourceBytes = 45 << 20 // 15 分钟 24kHz 单声道 16 位约 43 MB
	pollInterval   = 20 * time.Second
	resultMark     = "__NEXUS_TRAIN__"
)

var (
	jobIDRe = regexp.MustCompile(`^train-[a-f0-9]{12}$`)
)

func specOf(model string) ModelSpec {
	if m, ok := Models[model]; ok {
		return m
	}
	return Models["voxcpm2"]
}

// Service 训练任务服务。
type Service struct {
	store   *db.Store
	nodes   NodeOps
	drive   DriveMounter
	voices  VoiceRegistry
	dataDir string
	mode    core.RuntimeMode

	mu       sync.Mutex
	watching map[string]bool
	bg       sync.WaitGroup
	stop     chan struct{}
}

func NewService(store *db.Store, nodes NodeOps, drive DriveMounter, voices VoiceRegistry, dataDir string, mode core.RuntimeMode) *Service {
	s := &Service{store: store, drive: drive, voices: voices, dataDir: filepath.Join(dataDir, "training"),
		mode: mode, watching: map[string]bool{}, stop: make(chan struct{})}
	s.nodes = liveTrainingNodes{service: s, remote: nodes}
	return s
}

func (s *Service) jobDir(id string) string { return filepath.Join(s.dataDir, id) }
func remoteJobDir(id string) string        { return remoteRoot + "/" + id }

// Start 服务启动后恢复监控未结束的任务。
func (s *Service) Start(ctx context.Context) {
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil || mode != core.ModeLive {
		return
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT j.id, j.status FROM training_jobs j LEFT JOIN pool_nodes n ON n.id=j.node_id
 WHERE j.status IN (?, ?, ?) AND (n.id IS NULL OR n.mode = ?)`, StatusPreparing, StatusTraining, StatusSaving, mode)
	if err != nil {
		return
	}
	type pend struct{ id, status string }
	var list []pend
	for rows.Next() {
		var p pend
		if rows.Scan(&p.id, &p.status) == nil {
			list = append(list, p)
		}
	}
	_ = rows.Close()
	for _, p := range list {
		if p.status == StatusPreparing {
			s.fail(ctx, p.id, "服务重启打断了录音整理，请删除任务后重新上传")
			continue
		}
		s.watch(p.id)
	}
}

// Shutdown 停止后台监控（训练进程在显卡上独立运行，不受影响，重启后自动接着监控）。
func (s *Service) Shutdown() {
	if mounts, ok := s.drive.(interface{ CloseDriveMounts() }); ok {
		mounts.CloseDriveMounts()
	}
	select {
	case <-s.stop:
	default:
		close(s.stop)
	}
	done := make(chan struct{})
	go func() { s.bg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
	}
}

func (s *Service) update(ctx context.Context, id, set string, args ...any) error {
	args = append(args, core.UTCNowISO(), id)
	return db.RunWithRetry(ctx, 3, func() error {
		_, e := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET `+set+`, updated_at = ? WHERE id = ?`, args...)
		return e
	})
}

// 轮询和停止命令的回执都可能迟到，只允许它们修改仍在训练中的任务。
func (s *Service) updateTraining(ctx context.Context, id, set string, args ...any) error {
	args = append(args, core.UTCNowISO(), id, StatusTraining)
	return db.RunWithRetry(ctx, 3, func() error {
		res, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET `+set+`, updated_at = ? WHERE id = ? AND status = ?`, args...)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err == nil && changed == 0 {
			return fmt.Errorf("%w: 训练状态已变化，请刷新查看", ErrConflict)
		}
		return err
	})
}

func (s *Service) fail(ctx context.Context, id, msg string) {
	slog.Warn("训练任务失败", "job", id, "error", msg)
	// 仅保存云盘时，预分配的编号只用于显卡生成试听，并不对应服务器音色。
	if err := s.update(ctx, id, `status = ?, error = ?, message = '', finished_at = ?,
		voice_id = CASE WHEN save_server = 0 THEN '' ELSE voice_id END`, StatusFailed, msg, core.UTCNowISO()); err != nil {
		slog.Error("记录训练失败状态失败", "job", id, "error", err)
	}
}

const jobCols = `j.id, j.kind, j.model, j.language, j.name, j.node_id, COALESCE(n.name, ''), j.status, j.message, j.source_seconds, j.segments_json, j.steps,
	j.save_server, j.save_drive, j.drive_dataset, j.progress_step, j.progress_total, j.loss, j.error, j.voice_id, j.drive_path,
	j.lora_bytes, j.started_at, j.finished_at, j.created_at, j.updated_at, j.sample_available`

func (s *Service) scanJob(row interface{ Scan(...any) error }, withSegments bool) (Job, error) {
	var j Job
	var segs string
	var ss, sd, dd int
	err := row.Scan(&j.ID, &j.Kind, &j.Model, &j.Language, &j.Name, &j.NodeID, &j.NodeName, &j.Status, &j.Message, &j.SourceSeconds, &segs, &j.Steps,
		&ss, &sd, &dd, &j.ProgressStep, &j.ProgressTotal, &j.Loss, &j.Error, &j.VoiceID, &j.DrivePath,
		&j.LoraBytes, &j.StartedAt, &j.FinishedAt, &j.CreatedAt, &j.UpdatedAt, &j.samplePublished)
	if err != nil {
		return j, err
	}
	j.SaveServer, j.SaveDrive, j.DriveDataset = ss == 1, sd == 1, dd == 1
	var list []Segment
	_ = json.Unmarshal([]byte(segs), &list)
	j.SegmentCount = len(list)
	if withSegments {
		j.Segments = list
	}
	j.HasSample = j.Status == StatusDone && s.hasSavedSample(j)
	return j, nil
}

func (s *Service) Get(ctx context.Context, id string) (Job, error) {
	if !jobIDRe.MatchString(id) {
		return Job{}, ErrNotFound
	}
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return Job{}, err
	}
	j, err := s.scanJob(s.store.Reader().QueryRowContext(ctx, `SELECT `+jobCols+` FROM training_jobs j LEFT JOIN pool_nodes n ON n.id = j.node_id WHERE j.id = ? AND (n.id IS NULL OR n.mode = ?)`, id, mode), true)
	if errors.Is(err, sql.ErrNoRows) {
		return Job{}, ErrNotFound
	}
	return j, err
}

func (s *Service) List(ctx context.Context) ([]Job, error) {
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT `+jobCols+` FROM training_jobs j LEFT JOIN pool_nodes n ON n.id = j.node_id WHERE n.id IS NULL OR n.mode = ? ORDER BY j.created_at DESC LIMIT 100`, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Job{}
	for rows.Next() {
		j, err := s.scanJob(rows, false)
		if err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// Cancel 停止训练。
func (s *Service) Cancel(ctx context.Context, id string) error {
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.Status != StatusTraining {
		return fmt.Errorf("%w: 只能停止训练中的任务", ErrConflict)
	}
	if j.StartedAt == "" {
		return fmt.Errorf("%w: 正在确认训练是否启动，请稍后重试", ErrConflict)
	}
	out, err := s.runScript(ctx, j.NodeID, "cancel", id, specOf(j.Model), nil, 2*time.Minute)
	if err != nil {
		return err
	}
	if stopped, ok := out["stopped"].(bool); ok && !stopped {
		return fmt.Errorf("%w: 显卡上的训练已结束，请刷新查看结果", ErrConflict)
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err = s.recordStopped(dbCtx, id)
	if err != nil && !errors.Is(err, ErrConflict) {
		return fmt.Errorf("显卡已确认停止训练，记录停止状态失败：%w", err)
	}
	return err
}

func (s *Service) recordStopped(ctx context.Context, id string) error {
	err := s.updateTraining(ctx, id, "status = ?, message = '已停止', finished_at = ?", StatusCancelled, core.UTCNowISO())
	if errors.Is(err, ErrConflict) {
		// 轮询可能已在停止请求返回前记录了同一份停止回执。
		job, readErr := s.Get(ctx, id)
		if readErr != nil {
			return readErr
		}
		if job.Status == StatusCancelled {
			return nil
		}
	}
	return err
}

// Delete 删除任务记录、服务器上的录音与试听，并尽力清理显卡上的临时文件；已登记的音色不受影响。
func (s *Service) Delete(ctx context.Context, id string) error {
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	var res sql.Result
	err = db.RunWithRetry(ctx, 3, func() error {
		var writeErr error
		res, writeErr = s.store.SQL.ExecContext(ctx, `DELETE FROM training_jobs WHERE id = ? AND status NOT IN (?, ?, ?)`,
			id, StatusPreparing, StatusTraining, StatusSaving)
		return writeErr
	})
	if err != nil {
		return err
	}
	count, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if count == 0 {
		return fmt.Errorf("%w: 任务进行中，请先停止", ErrConflict)
	}
	cctx, cancel := context.WithTimeout(ctx, 90*time.Second)
	_, _ = s.runScript(cctx, j.NodeID, "cleanup", id, specOf(j.Model), nil, 80*time.Second)
	cancel()
	_ = os.RemoveAll(s.jobDir(id))
	return nil
}
