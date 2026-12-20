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

var errWinnerEncryption = errors.New("加密胜出节点代理令牌失败")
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
	if errors.Is(err, errWinnerEncryption) {
		return true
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

// 数据库中的标记与管理员放弃操作互斥，退卡实际返回后立即清除。
// 执行者中途退出时，仅在下次成功接管任务所有权时清除原标记。
func (c *continuousRun) setWinnerReleasing(active bool) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	if c.owned == nil {
		c.mu.Unlock()
		return ErrTaskConflict
	}
	before := c.owned.Releasing
	c.owned.Releasing = active
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()

	if err := c.writeCheckpointSnapshot(c.ctx, cp, false); err != nil {
		c.mu.Lock()
		if c.owned != nil {
			c.owned.Releasing = before
		}
		c.mu.Unlock()
		return err
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
	return nil
}

func (c *continuousRun) recoveryRemaining() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owned == nil {
		return 0
	}
	return c.owned.WonAt.Add(winnerRecoveryLimit).Sub(c.svc.nowUTC())
}

// 补登记达到期限时只结束本地任务。写库临时失败时保留所有权并等数据库恢复，不能静默丢掉告警。
func (c *continuousRun) finishUnlocated(reason string) bool {
	root := c.winnerContext()
	for root.Err() == nil {
		ctx, cancel := context.WithTimeout(root, 5*time.Second)
		err := c.svc.endPendingWinner(ctx, c.id, c, reason)
		cancel()
		if err == nil {
			c.mu.Lock()
			cleared := c.owned == nil
			c.mu.Unlock()
			return cleared
		}
		if errors.Is(err, ErrTaskConflict) || errors.Is(err, ErrTaskNotFound) || !sleepWithCancel(root, 5*time.Second) {
			return false
		}
	}
	return false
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
	fallbackAt        time.Time
}

func (old *inactiveWinner) expired(p *pendingWinner, now time.Time) bool {
	if old.lease > now.Unix() {
		return false
	}
	lastBeat, valid := core.ParseUTCTimestamp(old.beat)
	if (old.owner != "" && !valid) || (valid && !lastBeat.Before(now.Add(-staleOwnerLimit))) {
		return false
	}
	since := p.WonAt
	if since.IsZero() {
		// v2.2.42 未记录 WonAt。失联后优先按最后心跳、否则回退按日志末尾时间或创建时间保留完整补登记期限。
		if valid {
			since = lastBeat
		} else if !old.fallbackAt.IsZero() {
			since = old.fallbackAt
		} else {
			return false
		}
	}
	return !now.Before(since.Add(winnerRecoveryLimit))
}

func (s *Service) completePendingWinner(ctx context.Context, id string, run *continuousRun, reason string, old *inactiveWinner) error {
	var ev RacerLogEntry
	var resumed *reviewCheckpoint
	var keepOpenForPeerRecheck bool
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var mode, status, owner, raw, logs, savedTail, createdAt string
		var pending bool
		err = tx.QueryRowContext(ctx, `SELECT mode,status,owner_id,review_json,logs_json,logs_tail_json,COALESCE(created_at,''),CASE WHEN `+PendingWinnerSQL+` THEN 1 ELSE 0 END FROM racer_tasks WHERE id=?`, id).Scan(&mode, &status, &owner, &raw, &logs, &savedTail, &createdAt, &pending)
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
		var entries []RacerLogEntry
		logsCorrupt := false
		if err := json.Unmarshal([]byte(logs), &entries); err != nil {
			logsCorrupt = true
			// 非关键历史损坏不能卡住退场，优先保留独立存储的日志尾部。
			entries = nil
			if json.Unmarshal([]byte(savedTail), &entries) != nil {
				entries = nil
			}
		}
		if old != nil {
			active, e := core.ReadRuntimeMode(ctx, tx, s.mode)
			if e != nil {
				return e
			}
			checkOld := *old
			if checkOld.fallbackAt.IsZero() {
				var latestLog time.Time
				for _, item := range entries {
					for _, rawTS := range []string{item.Timestamp, item.LastTimestamp} {
						if ts, ok := core.ParseUTCTimestamp(rawTS); ok && ts.After(latestLog) && !ts.After(now) {
							latestLog = ts
						}
					}
				}
				if !latestLog.IsZero() {
					checkOld.fallbackAt = latestLog
				} else if ts, ok := core.ParseUTCTimestamp(createdAt); ok {
					checkOld.fallbackAt = ts
				}
			}
			if checkOld.mode != mode || checkOld.owner != owner || mode == string(active) || !checkOld.expired(p, now) {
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
			if p.Releasing {
				return fmt.Errorf("%w，正在核对退卡结果，请稍后再试", ErrTaskConflict)
			}
			actor = "admin"
		} else if owner != run.owner || run.mode != mode || run.owned == nil || p.AccountID != run.owned.AccountID || p.Claim.Endpoint != run.owned.Claim.Endpoint {
			return ErrTaskConflict
		}
		msg := fmt.Sprintf("胜卡端点 %s，%s。", p.Claim.Endpoint, reason)
		msg += "未确认云端已停止，请到 Colab 管理会话人工核对计费。"
		ev = RacerLogEntry{Mode: mode, TaskID: id, Type: "review_alert", AccountID: p.AccountID, Message: msg, Timestamp: now.Format(time.RFC3339Nano)}
		if logsCorrupt {
			ev.Message += " 原任务日志损坏，已保留可读取的记录。"
		}
		entries = taskLogTail(append(entries, ev), MaxTaskLogEntries)
		data, _ := json.Marshal(entries)
		tail, _ := json.Marshal(taskLogTail(entries, listHistoryTaskMaxLogs))
		cp.Owned = nil
		// 只将无法确定归属的端点交给人工。仍在运行时保留原任务和账号席位，
		// 原账号只有连续三次确认端点消失才可重新派发。
		resumed = nil
		keepOpenForPeerRecheck = false
		if cp.Accounts == nil {
			cp.Accounts = make(map[string]*reviewRecord)
		}
		item := cp.Accounts[p.AccountID]
		if item == nil {
			item = &reviewRecord{}
			cp.Accounts[p.AccountID] = item
		}
		item.Claims = slices.DeleteFunc(item.Claims, func(x ReviewClaim) bool { return x.Endpoint == p.Claim.Endpoint })
		if isActiveTaskStatus(status) {
			item.ManualEndpoint = p.Claim.Endpoint
			item.Isolated = true
			item.Until = time.Time{}
			item.Inventory = inventoryFailures{}
			resumed = &cp
		} else if status == "cancelled" && len(openReviewAccounts(cp)) > 0 {
			// 手停待登记胜卡剔除胜卡后仍有同伴未闭合线索：严禁直接写死 finished_at。
			// 执行协程在场时交回 run 汇入统一停止核对；管理员放弃或跨模式超时时释放 owner 交由后台补查接力。
			keepOpenForPeerRecheck = true
			if run != nil {
				resumed = &cp
			}
		}
		next, err := json.Marshal(cp)
		if err != nil {
			return err
		}
		stamp := now.Format(time.RFC3339Nano)
		update := `UPDATE racer_tasks SET review_json=?,logs_json=?,logs_tail_json=?`
		args := []any{string(next), string(data), string(tail)}
		if resumed == nil && !keepOpenForPeerRecheck {
			update += `,status='cancelled',finished_at=?`
			args = append(args, stamp)
		} else if resumed == nil && keepOpenForPeerRecheck {
			update += `,status='cancelled',owner_id='',owner_heartbeat_at=NULL,suspend_requested=CASE WHEN suspend_requested>0 THEN suspend_requested ELSE -1 END`
		} else if old != nil {
			// 原运行模式没有可接管的执行者。保持挂起，切回原模式后再恢复派发。
			update += `,status='queued',owner_id='',owner_heartbeat_at=NULL,
				suspend_requested=CASE WHEN suspend_requested=0 THEN -1 ELSE suspend_requested END`
		}
		update += ` WHERE id=? AND mode=? AND owner_id=? AND status=? AND review_json=? AND ` + PendingWinnerSQL
		args = append(args, id, mode, owner, status, raw)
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
		metadata := map[string]string{"account_id": p.AccountID, "endpoint": p.Claim.Endpoint, "mode": mode}
		if r := cp.Accounts[p.AccountID]; r != nil && r.Baseline != nil && r.Baseline.Owner != "" {
			metadata["owner"] = r.Baseline.Owner
		}
		meta, _ := json.Marshal(metadata)
		_, err = tx.ExecContext(ctx, `INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at) VALUES(?,?,'racer.winner_unlocated',?,'warning',?,?,?)`, "aud-"+uuid.NewString(), actor, id, msg, string(meta), stamp)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return err
	}
	if resumed != nil && run != nil {
		run.mu.Lock()
		run.owned = nil
		run.records = resumed.Accounts
		run.rev++
		run.mu.Unlock()
	}
	if resumed == nil {
		// 待登记胜卡已彻底结清或被管理员放弃：立即唤醒本机与集群其他副本的收尾协程，防止长期占用 activeLogs 报 409。
		s.cancelLocalWinner(id)
		s.publishWinnerSettled(ctx, id)
		if keepOpenForPeerRecheck {
			s.wakeReviewRecovery()
		}
	}
	s.publishTaskEvent(ctx, ev, false)
	return nil
}
