package racer

import (
	"context"
	"encoding/json"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 只保存变化的日志，不改动状态、结束时间和统计。迟到的快照不得写回已结束任务。
func (s *Service) flushRunningLog(parent context.Context, id string) {
	if s.store == nil || s.store.SQL == nil {
		return
	}
	s.mu.RLock()
	run := s.activeLogs[id]
	s.mu.RUnlock()
	if run == nil {
		return
	}

	run.flushMu.Lock()
	defer run.flushMu.Unlock()
	now := s.nowUTC()
	s.mu.RLock()
	if s.activeLogs[id] != run || len(run.entries) == 0 || run.entries[len(run.entries)-1].Seq <= run.savedSeq {
		s.mu.RUnlock()
		return
	}
	// 仅次数和最近时间变化时五分钟批量保存一次。新增记录与关键事件不受此限制。
	if run.lastNewSeq <= run.savedSeq && !run.savedAt.IsZero() && now.Before(run.savedAt.Add(5*time.Minute)) {
		s.mu.RUnlock()
		return
	}
	entries := append([]RacerLogEntry(nil), run.entries...)
	s.mu.RUnlock()
	raw, err := json.Marshal(entries)
	if err != nil {
		log.Printf("[星穹二代] 抢卡任务 %s 的运行日志序列化失败", id)
		return
	}
	rawTail, _ := json.Marshal(taskLogTail(entries, listHistoryTaskMaxLogs))
	hasTimeoutMarker := slices.ContainsFunc(entries, func(e RacerLogEntry) bool {
		return e.Type == "release_unconfirmed" && strings.Contains(e.Message, "服务停机排水超时")
	})
	query := `UPDATE racer_tasks SET logs_json=?, logs_tail_json=? WHERE id=? AND mode=? AND (owner_id=? OR (owner_id='' AND suspend_requested=0)) AND ` + UnsettledTaskSQL
	if !hasTimeoutMarker {
		query += ` AND logs_json NOT LIKE '%服务停机排水超时%'`
	}
	ctx, cancel := context.WithTimeout(parent, 2*time.Second)
	defer cancel()
	var affected int64
	err = db.RunWithRetry(ctx, 3, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, query, string(raw), string(rawTail), id, run.mode, s.eventSource)
		if execErr != nil {
			return execErr
		}
		affected, execErr = res.RowsAffected()
		return execErr
	})
	if err != nil {
		log.Printf("[星穹二代] 抢卡任务 %s 的运行日志写入失败，下次会重试", id)
		return
	}
	if affected == 1 {
		run.savedSeq = entries[len(entries)-1].Seq
		run.savedAt = now
	}
}
