package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const winnerRecoveryLimit = 30 * time.Minute

var errWinnerStopped = errors.New("该胜卡已在显卡池释放，不再重复登记")

// 只有可证明数据非法或冲突的错误才允许退掉已确定的胜卡。网络、磁盘与未知错误一律保卡。
// 驱动报错可能同时携带包装层的约束错误，优先识别最底层的暂时故障。
func winnerRegistrationRejected(err error) bool {
	if err == nil || db.IsRetryableDBError(err) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return false
	}
	message := strings.ToLower(err.Error())
	for _, hint := range []string{"bad connection", "connection refused", "unexpected eof", "context deadline", "disk i/o error", "database or disk is full", "sqlite_ioerr", "sqlite_full"} {
		if strings.Contains(message, hint) {
			return false
		}
	}
	var pg interface{ SQLState() string }
	if errors.As(err, &pg) {
		return strings.HasPrefix(pg.SQLState(), "22") || strings.HasPrefix(pg.SQLState(), "23")
	}
	var sqlite interface{ Code() int }
	if errors.As(err, &sqlite) {
		code := sqlite.Code() & 255
		return code == 19 || code == 20
	}
	return false
}

// 放弃与远端退卡互斥。退卡最长三分钟，意外退出只保留短期保护，不会阻塞整个补登记期。
func (c *continuousRun) reserveWinnerRelease() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.owned.ReleaseUntil = c.svc.nowUTC().Add(4 * time.Minute)
	return c.saveLocked(c.ctx)
}

func (c *continuousRun) recoveryRemaining() time.Duration {
	return c.owned.WonAt.Add(winnerRecoveryLimit).Sub(c.svc.nowUTC())
}

// 补登记达到期限时只结束本地任务。写库临时失败时保留所有权并等数据库恢复，不能静默丢掉告警。
func (c *continuousRun) finishUnlocated(reason string) {
	root := c.svc.shutdownContext()
	for root.Err() == nil {
		ctx, cancel := context.WithTimeout(root, 5*time.Second)
		err := c.svc.endPendingWinner(ctx, c.id, c, reason)
		cancel()
		if err == nil || errors.Is(err, ErrTaskConflict) || errors.Is(err, ErrTaskNotFound) {
			return
		}
		if !sleepWithCancel(root, 5*time.Second) {
			return
		}
	}
}

// 调用者为 nil 表示管理员主动放弃。只允许当前模式下已停止、未结清的任务。
// 与胜卡入池争抢同一任务行，核验执行者、状态及快照，原子保存告警与人工核对端点。
func (s *Service) endPendingWinner(ctx context.Context, id string, run *continuousRun, reason string) error {
	return s.completePendingWinner(ctx, id, run, reason, nil)
}

// 这份快照来自启动恢复或失联巡检。不能用一份过期的快照结清已重新接管的任务。
type inactiveWinner struct {
	mode, owner, beat string
	lease             int64
}

func (old *inactiveWinner) expired(p *pendingWinner, now time.Time) bool {
	if old.lease > now.Unix() || p.ReleaseUntil.After(now) {
		return false
	}
	lastBeat, valid := core.ParseUTCTimestamp(old.beat)
	if (old.owner != "" && !valid) || (valid && !lastBeat.Before(now.Add(-staleOwnerLimit))) {
		return false
	}
	since := p.WonAt
	if since.IsZero() {
		// v2.2.42 未记录 WonAt。失联后再保留完整的补登记期限。
		if !valid {
			return false
		}
		since = lastBeat
	}
	return !now.Before(since.Add(winnerRecoveryLimit))
}

func (s *Service) completePendingWinner(ctx context.Context, id string, run *continuousRun, reason string, old *inactiveWinner) error {
	var ev RacerLogEntry
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var mode, status, owner, raw, logs, savedTail string
		var pending bool
		err = tx.QueryRowContext(ctx, `SELECT mode,status,owner_id,review_json,logs_json,logs_tail_json,CASE WHEN `+pendingWinnerSQL+` THEN 1 ELSE 0 END FROM racer_tasks WHERE id=?`, id).Scan(&mode, &status, &owner, &raw, &logs, &savedTail, &pending)
		if errors.Is(err, sql.ErrNoRows) {
			return ErrTaskNotFound
		}
		if err != nil {
			return err
		}
		if !pending || status != "cancelled" && !isActiveTaskStatus(status) {
			return fmt.Errorf("%w，当前没有待登记的胜卡", ErrTaskConflict)
		}
		var cp reviewCheckpoint
		if json.Unmarshal([]byte(raw), &cp) != nil || cp.Owned == nil {
			return fmt.Errorf("%w，胜卡记录无法辨认", ErrTaskConflict)
		}
		p := cp.Owned
		actor := "system"
		now := s.nowUTC()
		if old != nil {
			active, e := core.ReadRuntimeMode(ctx, tx, s.mode)
			if e != nil {
				return e
			}
			if old.mode != mode || old.owner != owner || mode == string(active) || !old.expired(p, now) {
				return ErrTaskConflict
			}
		} else if run == nil {
			active, e := core.ReadRuntimeMode(ctx, tx, s.mode)
			if e != nil {
				return e
			}
			if mode != string(active) {
				return racerModeConflict()
			}
			if status != "cancelled" {
				return fmt.Errorf("%w，请先停止该任务", ErrTaskConflict)
			}
			if p.ReleaseUntil.After(now) {
				return fmt.Errorf("%w，正在核对退卡结果，请稍后再试", ErrTaskConflict)
			}
			actor = "admin"
		} else if owner != run.owner || run.mode != mode || run.owned == nil || p.AccountID != run.owned.AccountID || p.Claim.Endpoint != run.owned.Claim.Endpoint {
			return ErrTaskConflict
		}
		msg := fmt.Sprintf("胜卡端点 %s，%s。", p.Claim.Endpoint, reason)
		msg += "未确认云端已停止，请到 Colab 管理会话人工核对计费。"
		ev = RacerLogEntry{Mode: mode, TaskID: id, Type: "review_alert", AccountID: p.AccountID, Message: msg, Timestamp: now.Format(time.RFC3339Nano)}
		var entries []RacerLogEntry
		if err := json.Unmarshal([]byte(logs), &entries); err != nil {
			// 非关键历史损坏不能卡住退场，优先保留独立存储的日志尾部。
			entries = nil
			if json.Unmarshal([]byte(savedTail), &entries) != nil {
				entries = nil
			}
			ev.Message += " 原任务日志损坏，已保留可读取的记录。"
		}
		entries = taskLogTail(append(entries, ev), MaxTaskLogEntries)
		data, _ := json.Marshal(entries)
		tail, _ := json.Marshal(taskLogTail(entries, listHistoryTaskMaxLogs))
		cp.Owned = nil
		if item := cp.Accounts[p.AccountID]; item != nil {
			item.Claims = slices.DeleteFunc(item.Claims, func(x ReviewClaim) bool { return x.Endpoint == p.Claim.Endpoint })
		}
		next, err := json.Marshal(cp)
		if err != nil {
			return err
		}
		stamp := now.Format(time.RFC3339Nano)
		update := `UPDATE racer_tasks SET review_json=?,logs_json=?,logs_tail_json=?,status='cancelled',finished_at=?,suspend_requested=0 WHERE id=? AND mode=? AND owner_id=? AND status=? AND review_json=? AND ` + pendingWinnerSQL
		args := []any{string(next), string(data), string(tail), stamp, id, mode, owner, status, raw}
		if old != nil {
			update += ` AND COALESCE(owner_heartbeat_at,'')=? AND suspend_requested=?`
			args = append(args, old.beat, old.lease)
		}
		r, err := tx.ExecContext(ctx, update, args...)
		if err != nil {
			return err
		}
		if n, e := r.RowsAffected(); e != nil {
			return e
		} else if n != 1 {
			return fmt.Errorf("%w，任务状态已更新，请刷新", ErrTaskConflict)
		}
		meta, _ := json.Marshal(map[string]string{"account_id": p.AccountID, "endpoint": p.Claim.Endpoint, "mode": mode})
		_, err = tx.ExecContext(ctx, `INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at) VALUES(?,?,'racer.winner_unlocated',?,'warning',?,?,?)`, "aud-"+uuid.NewString(), actor, id, msg, string(meta), stamp)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return err
	}
	s.publishTaskEvent(ctx, ev, false)
	return nil
}
