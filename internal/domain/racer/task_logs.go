package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

// RacerTaskLogs 包含单个任务仍然保留的完整事件记录。
type RacerTaskLogs struct {
	Logs []RacerLogEntry `json:"logs" doc:"该任务已保存的事件，最多 500 条"`
}

// 仅在任务存活期间共享引擎原有的日志缓冲。读快照受 Service.mu 保护，终态持久化后立即移除。
type activeTaskLog struct {
	mode    string
	entries []RacerLogEntry
	latest  RacerLogEntry
}

func (t *RacerTaskOut) applyConcurrency(ev RacerLogEntry) {
	if ev.InFlight == nil || ev.Seq < t.ConcurrencySeq {
		return
	}
	n := *ev.InFlight
	if t.Status != "running" && t.Status != "pending" && t.Status != "queued" {
		n = 0
	}
	t.InFlight = &n
	t.PeakConcurrency = ev.PeakConcurrency
	t.ConcurrencySeq = ev.Seq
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

func (s *Service) readTaskLogs(ctx context.Context, id string) (RacerTaskLogs, error) {
	id = strings.TrimSpace(id)
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return RacerTaskLogs{}, err
	}
	s.mu.RLock()
	if run := s.activeLogs[id]; run != nil && run.mode == string(mode) {
		result := RacerTaskLogs{Logs: append([]RacerLogEntry{}, run.entries...)}
		s.mu.RUnlock()
		return result, nil
	}
	s.mu.RUnlock()
	var raw string
	err = s.store.Reader().QueryRowContext(ctx, "SELECT logs_json FROM racer_tasks WHERE id=? AND mode=?",
		id, string(mode)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return RacerTaskLogs{}, ErrTaskNotFound
	}
	if err != nil {
		return RacerTaskLogs{}, err
	}
	var result RacerTaskLogs
	if err := json.Unmarshal([]byte(raw), &result.Logs); err != nil {
		return RacerTaskLogs{}, fmt.Errorf("解析抢卡记录失败：%w", err)
	}
	if len(result.Logs) > MaxTaskLogEntries {
		result.Logs = result.Logs[len(result.Logs)-MaxTaskLogEntries:]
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
