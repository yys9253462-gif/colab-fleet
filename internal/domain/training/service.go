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
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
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

	// ownerHeartbeatInterval 多控制面归属租约续约间隔（单测可安全缩窄）。
	ownerHeartbeatInterval = 30 * time.Second
	// staleOwnerTimeout 多控制面任务心跳超时判定阈值（单测可安全缩窄）。
	staleOwnerTimeout = 3 * time.Minute
	// ownerRecoveryInterval 多控制面失联任务后台巡检间隔（单测可安全缩窄）。
	ownerRecoveryInterval = time.Minute
)

func specOf(model string) ModelSpec {
	if m, ok := Models[model]; ok {
		return m
	}
	return Models["voxcpm2"]
}

// prepEntry 记录进行中录音整理任务的取消控制句柄，用于区分用户主动取消与服务优雅停机。
type prepEntry struct {
	mu            sync.Mutex
	cancel        context.CancelFunc
	userCancelled bool
}

func (e *prepEntry) markUserCancelled() {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.userCancelled = true
	cancel := e.cancel
	e.mu.Unlock()
	if cancel != nil {
		cancel()
	}
}

func (e *prepEntry) isUserCancelled() bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.userCancelled
}

// Service 训练任务服务。
type Service struct {
	store   *db.Store
	nodes   NodeOps
	drive   DriveMounter
	voices  VoiceRegistry
	dataDir string
	mode    core.RuntimeMode

	mu               sync.Mutex
	instanceID       string
	clusterOwnership bool
	recoveryStarted  bool
	watching         map[string]bool
	prep             map[string]*prepEntry
	bg               sync.WaitGroup
	stop             chan struct{}
	stopOnce         sync.Once
	baseCtx          context.Context
	baseCancel       context.CancelFunc
}

func NewService(store *db.Store, nodes NodeOps, drive DriveMounter, voices VoiceRegistry, dataDir string, mode core.RuntimeMode) *Service {
	baseCtx, baseCancel := context.WithCancel(context.Background())
	clusterMode := store != nil && store.Dialect == db.DialectPostgres
	s := &Service{
		store:            store,
		drive:            drive,
		voices:           voices,
		dataDir:          filepath.Join(dataDir, "training"),
		mode:             mode,
		instanceID:       "train-ctrl-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		clusterOwnership: clusterMode,
		watching:         map[string]bool{},
		prep:             map[string]*prepEntry{},
		stop:             make(chan struct{}),
		baseCtx:          baseCtx,
		baseCancel:       baseCancel,
	}
	s.nodes = liveTrainingNodes{service: s, remote: nodes}
	return s
}

// SetInstanceID 设置当前控制面实例唯一标识，用于多副本集群下区分训练任务归属。
func (s *Service) SetInstanceID(instanceID string) {
	clean := strings.TrimSpace(instanceID)
	if clean == "" {
		return
	}
	s.mu.Lock()
	s.instanceID = clean
	s.mu.Unlock()
}

// SetClusterOwnership 显式开启或关闭多控制面实例归属保护（PostgreSQL 默认自动开启，SQLite 单机默认关闭）。
func (s *Service) SetClusterOwnership(enabled bool) {
	s.mu.Lock()
	s.clusterOwnership = enabled
	s.mu.Unlock()
}

func (s *Service) getInstanceID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.instanceID
}

func (s *Service) isClusterOwnership() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clusterOwnership
}

// ShutdownContext 返回随服务优雅停机取消的根上下文，供训练协程与外层协同监听。
func (s *Service) ShutdownContext() context.Context {
	return s.baseCtx
}

func (s *Service) isShuttingDown() bool {
	select {
	case <-s.stop:
		return true
	default:
		return s.baseCtx.Err() != nil
	}
}

// HasActiveTrainingOnNode 查询指定节点当前是否存在活跃训练任务（准备中/训练中/归档中）。
// 供显卡池停机、节点重置、自动部署选卡与智能体认领等跨模块互斥护栏统一调用。
func (s *Service) HasActiveTrainingOnNode(ctx context.Context, nodeID string) (bool, error) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" || s.store == nil || s.store.SQL == nil {
		return false, nil
	}
	var cnt int
	err := s.store.SQL.QueryRowContext(
		ctx,
		`SELECT COUNT(1) FROM training_jobs WHERE node_id = ? AND status IN (?, ?, ?)`,
		cleanID, StatusPreparing, StatusTraining, StatusSaving,
	).Scan(&cnt)
	if err != nil {
		return false, err
	}
	return cnt > 0, nil
}

func (s *Service) jobDir(id string) string { return filepath.Join(s.dataDir, id) }
func remoteJobDir(id string) string        { return remoteRoot + "/" + id }

// Start 服务启动后恢复监控未结束的任务，并在多控制面模式下启动失联任务巡检。
func (s *Service) Start(ctx context.Context) {
	if s.isShuttingDown() {
		return
	}
	s.RecoverStaleJobs(ctx)
	if !s.isClusterOwnership() {
		return
	}
	s.mu.Lock()
	if s.recoveryStarted {
		s.mu.Unlock()
		return
	}
	s.recoveryStarted = true
	s.mu.Unlock()
	s.bg.Add(1)
	go func() {
		defer s.bg.Done()
		interval := ownerRecoveryInterval
		if interval <= 0 {
			interval = time.Minute
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-s.baseCtx.Done():
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.RecoverStaleJobs(s.baseCtx)
			}
		}
	}()
}

// RecoverStaleJobs 按实例归属与心跳状态安全恢复本机或失联实例遗留的未结束任务，
// 绝不误杀其他存活控制面副本正在执行的 preparing 任务，也绝不重复拉起同一任务的归档监控。
func (s *Service) RecoverStaleJobs(ctx context.Context) {
	if s.isShuttingDown() {
		return
	}
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil || mode != core.ModeLive {
		return
	}
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT j.id, j.status, COALESCE(j.owner_id, ''), COALESCE(j.owner_heartbeat_at, '')
 FROM training_jobs j LEFT JOIN pool_nodes n ON n.id = j.node_id
 WHERE j.status IN (?, ?, ?) AND (n.id IS NULL OR n.mode = ?)`, StatusPreparing, StatusTraining, StatusSaving, mode)
	if err != nil {
		return
	}
	type pend struct {
		id, status, ownerID, heartbeat string
	}
	var list []pend
	for rows.Next() {
		var p pend
		if rows.Scan(&p.id, &p.status, &p.ownerID, &p.heartbeat) == nil {
			list = append(list, p)
		}
	}
	_ = rows.Close()

	myID := s.getInstanceID()
	clusterMode := s.isClusterOwnership()
	now := time.Now().UTC()
	nowISO := now.Format(time.RFC3339)

	for _, p := range list {
		if s.isShuttingDown() {
			return
		}
		s.mu.Lock()
		localPrep := s.prep[p.id] != nil
		localWatch := s.watching[p.id]
		s.mu.Unlock()
		if (p.status == StatusPreparing && localPrep) || (p.status != StatusPreparing && localWatch) {
			continue
		}

		// 多副本集群模式：若任务归属其他控制面实例且心跳仍在有效租期内，严格跳过绝不误杀或并发归档。
		if clusterMode && p.ownerID != "" && p.ownerID != myID {
			if at, ok := core.ParseUTCTimestamp(p.heartbeat); ok && now.Sub(at) < staleOwnerTimeout {
				continue
			}
		}

		if p.status == StatusPreparing {
			msg := "服务重启打断了录音整理，请删除任务后重新上传"
			if clusterMode && p.ownerID != "" && p.ownerID != myID {
				msg = "原控制面实例失联打断了录音整理，请删除任务后重新上传"
			}
			var changed int64
			err := db.RunWithRetry(ctx, 3, func() error {
				var res sql.Result
				var execErr error
				if clusterMode {
					res, execErr = s.store.SQL.ExecContext(ctx,
						`UPDATE training_jobs
						 SET status = ?, error = ?, message = '', finished_at = ?,
						     owner_id = '', owner_heartbeat_at = '',
						     voice_id = CASE WHEN save_server = 0 THEN '' ELSE voice_id END,
						     updated_at = ?
						 WHERE id = ? AND status = ? AND COALESCE(owner_id, '') = ? AND COALESCE(owner_heartbeat_at, '') = ?`,
						StatusFailed, msg, nowISO, nowISO, p.id, StatusPreparing, p.ownerID, p.heartbeat,
					)
				} else {
					res, execErr = s.store.SQL.ExecContext(ctx,
						`UPDATE training_jobs
						 SET status = ?, error = ?, message = '', finished_at = ?,
						     owner_id = '', owner_heartbeat_at = '',
						     voice_id = CASE WHEN save_server = 0 THEN '' ELSE voice_id END,
						     updated_at = ?
						 WHERE id = ? AND status = ?`,
						StatusFailed, msg, nowISO, nowISO, p.id, StatusPreparing,
					)
				}
				if execErr != nil {
					return execErr
				}
				changed, execErr = res.RowsAffected()
				return execErr
			})
			if err != nil {
				slog.Error("回收中断的录音整理任务失败", "job", p.id, "error", err)
			} else if changed > 0 {
				slog.Warn("训练准备任务已按重启/失联策略回收", "job", p.id, "prev_owner", p.ownerID)
			}
			continue
		}

		// training / saving：通过原子条件更新认领归属权后再启动监控，防止多副本同时拉起重复归档。
		if clusterMode {
			var claimed int64
			err := db.RunWithRetry(ctx, 3, func() error {
				res, execErr := s.store.SQL.ExecContext(ctx,
					`UPDATE training_jobs
					 SET owner_id = ?, owner_heartbeat_at = ?, updated_at = ?
					 WHERE id = ? AND status = ? AND COALESCE(owner_id, '') = ? AND COALESCE(owner_heartbeat_at, '') = ?`,
					myID, nowISO, nowISO, p.id, p.status, p.ownerID, p.heartbeat,
				)
				if execErr != nil {
					return execErr
				}
				claimed, execErr = res.RowsAffected()
				return execErr
			})
			if err != nil || claimed == 0 {
				continue
			}
		} else {
			_ = db.RunWithRetry(ctx, 3, func() error {
				_, execErr := s.store.SQL.ExecContext(ctx,
					`UPDATE training_jobs SET owner_id = ?, owner_heartbeat_at = ? WHERE id = ? AND status = ?`,
					myID, nowISO, p.id, p.status,
				)
				return execErr
			})
		}
		s.watch(p.id)
	}
}

// BeginShutdown 非阻塞提前通知训练服务进入优雅停机态：立即取消根上下文、停止新归档并唤醒等待中的监控与准备协程。
// 供 Application.MarkShuttingDown() 毫秒级触发，绝不阻塞主流程。
func (s *Service) BeginShutdown() {
	s.stopOnce.Do(func() {
		close(s.stop)
		s.baseCancel()
	})
}

// Shutdown 停止后台监控（训练进程在显卡上独立运行，归档任务保留 saving 状态，重启后自动断点续传）。
func (s *Service) Shutdown() {
	_ = s.ShutdownWithTimeout(10 * time.Second)
}

// ShutdownWithTimeout 在指定超时预算内优雅等待训练与云盘挂载后台协程全部收敛，返回是否按时收尾。
func (s *Service) ShutdownWithTimeout(timeout time.Duration) bool {
	s.BeginShutdown()
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	done := make(chan struct{})
	go func() {
		if mounts, ok := s.drive.(interface{ CloseDriveMounts() }); ok {
			mounts.CloseDriveMounts()
		}
		s.bg.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// runOwnerHeartbeat 在任务执行期间周期性续约数据库归属心跳；若归属被回收或任务已退出目标状态，立即触发 onLost 取消本地协程。
func (s *Service) runOwnerHeartbeat(ctx context.Context, id string, expectedStatuses []string, onLost func()) (stop func()) {
	if len(expectedStatuses) == 0 {
		return func() {}
	}
	hbCtx, hbCancel := context.WithCancel(ctx)
	done := make(chan struct{})
	myID := s.getInstanceID()
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(expectedStatuses)), ",")
	query := `UPDATE training_jobs SET owner_heartbeat_at = ? WHERE id = ? AND owner_id = ? AND status IN (` + placeholders + `)`

	go func() {
		defer close(done)
		interval := ownerHeartbeatInterval
		if interval <= 0 {
			interval = 30 * time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-hbCtx.Done():
				return
			case <-ticker.C:
				checkCtx, cancel := context.WithTimeout(hbCtx, 8*time.Second)
				args := make([]any, 0, 3+len(expectedStatuses))
				args = append(args, core.UTCNowISO(), id, myID)
				for _, st := range expectedStatuses {
					args = append(args, st)
				}
				var affected int64
				err := db.RunWithRetry(checkCtx, 2, func() error {
					res, execErr := s.store.SQL.ExecContext(checkCtx, query, args...)
					if execErr != nil {
						return execErr
					}
					affected, execErr = res.RowsAffected()
					return execErr
				})
				cancel()
				if err == nil && affected == 0 && hbCtx.Err() == nil {
					if onLost != nil {
						onLost()
					}
					return
				}
			}
		}
	}()
	return func() {
		hbCancel()
		<-done
	}
}

// releaseOwnerLease 优雅停机退出前主动释放本机持有的任务租约，不改动任务状态（保留 saving/training 供新实例秒级续传）。
func (s *Service) releaseOwnerLease(id string, statuses []string) {
	if s.store == nil || s.store.SQL == nil || len(statuses) == 0 {
		return
	}
	myID := s.getInstanceID()
	placeholders := strings.TrimSuffix(strings.Repeat("?,", len(statuses)), ",")
	query := `UPDATE training_jobs SET owner_id = '', owner_heartbeat_at = '' WHERE id = ? AND owner_id = ? AND status IN (` + placeholders + `)`
	args := make([]any, 0, 2+len(statuses))
	args = append(args, id, myID)
	for _, st := range statuses {
		args = append(args, st)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_ = db.RunWithRetry(ctx, 2, func() error {
		_, err := s.store.SQL.ExecContext(ctx, query, args...)
		return err
	})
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

// 仅允许修改仍处于录音整理中的任务，防止准备阶段迟到的成功或失败回执覆盖已取消状态。
func (s *Service) updatePreparing(ctx context.Context, id, set string, args ...any) error {
	args = append(args, core.UTCNowISO(), id, StatusPreparing)
	return db.RunWithRetry(ctx, 3, func() error {
		res, err := s.store.SQL.ExecContext(ctx, `UPDATE training_jobs SET `+set+`, updated_at = ? WHERE id = ? AND status = ?`, args...)
		if err != nil {
			return err
		}
		changed, err := res.RowsAffected()
		if err == nil && changed == 0 {
			return fmt.Errorf("%w: 录音整理状态已变化，请刷新查看", ErrConflict)
		}
		return err
	})
}

func (s *Service) fail(ctx context.Context, id, msg string) {
	slog.Warn("训练任务失败", "job", id, "error", msg)
	// 仅保存云盘时，预分配的编号只用于显卡生成试听，并不对应服务器音色。
	if err := s.update(ctx, id, `status = ?, error = ?, message = '', finished_at = ?,
		owner_id = '', owner_heartbeat_at = '',
		voice_id = CASE WHEN save_server = 0 THEN '' ELSE voice_id END`, StatusFailed, msg, core.UTCNowISO()); err != nil {
		slog.Error("记录训练失败状态失败", "job", id, "error", err)
	}
}

func (s *Service) failPreparing(ctx context.Context, id, msg string) {
	slog.Warn("录音整理任务失败", "job", id, "error", msg)
	err := s.updatePreparing(ctx, id, `status = ?, error = ?, message = '', finished_at = ?,
		owner_id = '', owner_heartbeat_at = ''`, StatusFailed, msg, core.UTCNowISO())
	if err != nil && !errors.Is(err, ErrConflict) {
		slog.Error("记录录音整理失败状态失败", "job", id, "error", err)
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

// Cancel 停止准备中或训练中的任务。
func (s *Service) Cancel(ctx context.Context, id string) error {
	j, err := s.Get(ctx, id)
	if err != nil {
		return err
	}
	if j.Status == StatusPreparing {
		return s.cancelPreparing(ctx, j)
	}
	if j.Status != StatusTraining {
		return fmt.Errorf("%w: 只能停止准备中或训练中的任务", ErrConflict)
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

// cancelPreparing 立即取消卡住或不再需要的录音整理任务，释放节点占用不再最长锁卡 35 分钟。
func (s *Service) cancelPreparing(ctx context.Context, j Job) error {
	s.mu.Lock()
	entry := s.prep[j.ID]
	s.mu.Unlock()
	if entry != nil {
		entry.markUserCancelled()
	}
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := s.updatePreparing(dbCtx, j.ID,
		"status = ?, message = '已停止', finished_at = ?, owner_id = '', owner_heartbeat_at = ''",
		StatusCancelled, core.UTCNowISO(),
	)
	if errors.Is(err, ErrConflict) {
		latest, readErr := s.Get(dbCtx, j.ID)
		if readErr != nil {
			return readErr
		}
		if latest.Status == StatusCancelled {
			return nil
		}
		return fmt.Errorf("%w: 录音整理已结束，请刷新查看结果", ErrConflict)
	}
	if err != nil {
		return fmt.Errorf("记录取消录音整理状态失败：%w", err)
	}
	return nil
}

func (s *Service) recordStopped(ctx context.Context, id string) error {
	err := s.updateTraining(ctx, id, "status = ?, message = '已停止', finished_at = ?, owner_id = '', owner_heartbeat_at = ''", StatusCancelled, core.UTCNowISO())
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
