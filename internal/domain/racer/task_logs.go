package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

// RacerTaskLogs 包含单个任务仍然保留的完整事件记录。
type RacerTaskLogs struct {
	Truncated bool            `json:"truncated" doc:"任务日志是否已超出留存上限"`
	Logs      []RacerLogEntry `json:"logs" doc:"该任务已保存的事件，最多 500 条"`
}

// 仅在任务存活期间共享引擎原有的日志缓冲。读快照受 Service.mu 保护，终态持久化后立即移除。
type activeTaskLog struct {
	mode       string
	entries    []RacerLogEntry
	latest     RacerLogEntry
	flushMu    sync.Mutex // 单个任务的定时和关键日志写入串行，数据库 I/O 不持有 Service.mu。
	savedSeq   int64
	lastNewSeq int64 // 仅聚合次数变化时定时批量保存
	savedAt    time.Time
}

func (t *RacerTaskOut) applyConcurrency(ev RacerLogEntry) {
	if ev.PeakConcurrency > t.PeakConcurrency {
		t.PeakConcurrency = ev.PeakConcurrency
	}
	if ev.InFlight == nil {
		return
	}
	differentEpoch := t.ConcurrencyEventSource != "" && ev.EventSource != "" && ev.EventSource != t.ConcurrencyEventSource
	if !differentEpoch && ev.Seq < t.ConcurrencySeq {
		return
	}
	n := *ev.InFlight
	if !t.isRunning() {
		n = 0
	}
	t.InFlight = &n
	t.ConcurrencySeq = ev.Seq
	if ev.EventSource != "" {
		t.ConcurrencyEventSource = ev.EventSource
	}
}

type activeConcurrencySnapshot struct {
	mode   string
	latest RacerLogEntry
}

func cloneConcurrencyLogEntry(ev RacerLogEntry) RacerLogEntry {
	if ev.InFlight != nil {
		n := *ev.InFlight
		ev.InFlight = &n
	}
	return ev
}

// snapshotActiveConcurrency 在数据库查询前预拍全部活跃任务的并发快照，
// 配合退出侧“先 persistTaskState 提交、后 unregisterActiveTask 注销”的顺序，消除查询 TOCTOU 竞态。
func (s *Service) snapshotActiveConcurrency() map[string]activeConcurrencySnapshot {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if len(s.activeLogs) == 0 {
		return nil
	}
	snaps := make(map[string]activeConcurrencySnapshot, len(s.activeLogs))
	for id, run := range s.activeLogs {
		if run != nil {
			snaps[id] = activeConcurrencySnapshot{
				mode:   run.mode,
				latest: cloneConcurrencyLogEntry(run.latest),
			}
		}
	}
	return snaps
}

// snapshotTaskConcurrency 在数据库查询前预拍单条活跃任务的并发快照。
func (s *Service) snapshotTaskConcurrency(taskID string) (activeConcurrencySnapshot, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if run := s.activeLogs[taskID]; run != nil {
		return activeConcurrencySnapshot{
			mode:   run.mode,
			latest: cloneConcurrencyLogEntry(run.latest),
		}, true
	}
	return activeConcurrencySnapshot{}, false
}

func applyConcurrencySnapshots(tasks []RacerTaskOut, snaps map[string]activeConcurrencySnapshot) {
	if len(snaps) == 0 {
		return
	}
	for i := range tasks {
		if snap, ok := snaps[tasks[i].ID]; ok && snap.mode == tasks[i].Mode {
			tasks[i].applyConcurrency(snap.latest)
		}
	}
}

// 调度中不为每次计数变化写库。刷新页面时从任务自身的最新事件补齐。
func (s *Service) fillConcurrency(tasks []RacerTaskOut) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for i := range tasks {
		if run := s.activeLogs[tasks[i].ID]; run != nil && run.mode == tasks[i].Mode {
			tasks[i].applyConcurrency(run.latest)
		}
	}
}

// 任务的首条可读事件是 task_started。达到存储上限时据此区分刚好写满和已滚动覆盖。
// Seq 是整台服务共享的随机起点序号，不表示某个任务累计写入的条数。
func logsTruncated(logs []RacerLogEntry, limit int) bool {
	return len(logs) > 0 && (logs[0].TruncatedBefore || len(logs) > limit || (len(logs) == limit && logs[0].Type != "task_started"))
}

func (s *Service) readTaskLogs(ctx context.Context, id string) (RacerTaskLogs, error) {
	id = strings.TrimSpace(id)
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return RacerTaskLogs{}, err
	}
	s.mu.RLock()
	if run := s.activeLogs[id]; run != nil && run.mode == string(mode) {
		result := RacerTaskLogs{Logs: append([]RacerLogEntry{}, run.entries...), Truncated: logsTruncated(run.entries, MaxTaskLogEntries)}
		s.mu.RUnlock()
		return result, nil
	}
	s.mu.RUnlock()
	var raw, savedTail string
	err = s.store.Reader().QueryRowContext(ctx, "SELECT logs_json, logs_tail_json FROM racer_tasks WHERE id=? AND mode=?",
		id, string(mode)).Scan(&raw, &savedTail)
	if errors.Is(err, sql.ErrNoRows) {
		return RacerTaskLogs{}, ErrTaskNotFound
	}
	if err != nil {
		return RacerTaskLogs{}, err
	}
	var result RacerTaskLogs
	if err := json.Unmarshal([]byte(raw), &result.Logs); err != nil {
		// 主日志损坏时回退读取独立维护的 logs_tail_json，避免接口直接报 500 丢失可读尾部。
		result.Logs = nil
		if strings.TrimSpace(savedTail) == "" || json.Unmarshal([]byte(savedTail), &result.Logs) != nil {
			return RacerTaskLogs{}, fmt.Errorf("解析抢卡记录失败：%w", err)
		}
		result.Truncated = true
	} else {
		result.Truncated = logsTruncated(result.Logs, MaxTaskLogEntries)
	}
	if len(result.Logs) > MaxTaskLogEntries {
		result.Logs = taskLogTail(result.Logs, MaxTaskLogEntries)
	}
	if result.Logs == nil {
		result.Logs = []RacerLogEntry{}
	}
	return result, nil
}

func registerTaskLogs(api huma.API, svc *Service, authSvc *auth.Service) {
	type taskLogsInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" minLength:"1" doc:"抢卡任务编号"`
	}
	type taskLogsOutput struct {
		Body RacerTaskLogs
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-racer-task-logs", Method: http.MethodGet,
		Path: "/api/racer/tasks/{id}/logs", Summary: "查看当前模式下单个抢卡任务的保留日志", Tags: []string{"并发抢卡"},
	}, func(ctx context.Context, input *taskLogsInput) (*taskLogsOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		record, err := svc.readTaskLogs(ctx, input.ID)
		if err != nil {
			return nil, mapRacerError(err)
		}
		return &taskLogsOutput{Body: record}, nil
	})
}
