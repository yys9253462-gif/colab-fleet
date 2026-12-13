package auth

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 单机 SQLite 保留原有滑动窗口。多副本的 PostgreSQL 通过原子条件更新共享名额。
func (s *Service) shared() bool { return s.store != nil && s.store.Dialect == db.DialectPostgres }

const (
	sqlSharedDeleteExpiredOrZeroLimits = `DELETE FROM control_login_limits WHERE expires_ms <= ? OR attempts <= 0`
	sqlSharedReserveLimit              = `INSERT INTO control_login_limits(source_hash, masked, attempts, expires_ms)
	SELECT ?, ?, 1, ?
	WHERE EXISTS (SELECT 1 FROM control_login_limits WHERE source_hash = ?)
	   OR (SELECT COUNT(*) FROM control_login_limits) < ?
	ON CONFLICT(source_hash) DO UPDATE
	SET attempts = CASE
			WHEN control_login_limits.expires_ms <= ? THEN 1
			ELSE control_login_limits.attempts + 1
		END,
		expires_ms = CASE
			WHEN control_login_limits.expires_ms <= ? THEN EXCLUDED.expires_ms
			ELSE control_login_limits.expires_ms
		END
	WHERE control_login_limits.expires_ms <= ? OR control_login_limits.attempts < ?`
	sqlSharedEvictLimits = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		ORDER BY CASE WHEN attempts < ? THEN 0 ELSE 1 END ASC, expires_ms ASC, source_hash ASC
		LIMIT ?
	)`
)

func (s *Service) sharedAttempt(key string, reserve bool) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	now := time.Now().UnixMilli()
	id := core.HashToken(key)
	if !reserve {
		return s.querySharedLockRetry(ctx, s.store.Reader(), id, now)
	}
	if err := db.RunWithRetry(ctx, 3, func() error {
		_, execErr := s.store.SQL.ExecContext(ctx, sqlSharedDeleteExpiredOrZeroLimits, now)
		return execErr
	}); err != nil {
		return 3
	}
	masked := MaskClientSource(key)
	expiresMS := now + loginWindowDuration.Milliseconds()
	reserved, err := s.tryReserveSharedLimit(ctx, id, masked, now, expiresMS)
	if err != nil {
		return 3
	}
	if reserved {
		return 0
	}
	// 首次预占写入 0 行：先确认该来源是否已入表并达到锁定阈值，避免误伤新合法来源。
	var count int
	var expires int64
	err = s.store.SQL.QueryRowContext(
		ctx,
		"SELECT attempts, expires_ms FROM control_login_limits WHERE source_hash = ? AND expires_ms > ?",
		id, now,
	).Scan(&count, &expires)
	if err == nil {
		if count >= loginMaxFailures {
			return max(1, int((expires-now+999)/1000))
		}
		// 来源尚未锁定（例如并发归还预占或刚重置窗口），再尝试一次预占。
		reserved, err = s.tryReserveSharedLimit(ctx, id, masked, now, expiresMS)
		if err != nil {
			return 3
		}
		if reserved {
			return 0
		}
		return s.querySharedLockRetry(ctx, s.store.SQL, id, now)
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 3
	}
	// 新来源不在限流表中，说明因共享表触及容量上限（2048）未能写入：先清理过期/零值行并按「最老未锁定优先，其次最老」腾槽后重试。
	if err := s.evictSharedLimitsForCapacity(ctx, now); err != nil {
		return 3
	}
	reserved, err = s.tryReserveSharedLimit(ctx, id, masked, now, expiresMS)
	if err != nil {
		return 3
	}
	if reserved {
		return 0
	}
	// 极高并发下若腾出的空位瞬时被他副本占用，仅当当前来源确实已入表且触发锁定时才返回锁定秒数；
	// 对未入表的新合法来源绝不因表满误返锁定码。
	return s.querySharedLockRetry(ctx, s.store.SQL, id, now)
}

func (s *Service) tryReserveSharedLimit(ctx context.Context, id, masked string, now, expiresMS int64) (bool, error) {
	var reserved bool
	err := db.RunWithRetry(ctx, 3, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, sqlSharedReserveLimit,
			id, masked, expiresMS, id, loginMaxTrackedKeys, now, now, now, loginMaxFailures)
		if execErr != nil {
			return execErr
		}
		n, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		reserved = n == 1
		return nil
	})
	return reserved, err
}

func (s *Service) evictSharedLimitsForCapacity(ctx context.Context, now int64) error {
	return db.RunWithRetry(ctx, 3, func() error {
		if _, err := s.store.SQL.ExecContext(ctx, sqlSharedDeleteExpiredOrZeroLimits, now); err != nil {
			return err
		}
		var total int
		if err := s.store.SQL.QueryRowContext(ctx, "SELECT COUNT(*) FROM control_login_limits").Scan(&total); err != nil {
			return err
		}
		if total < loginMaxTrackedKeys {
			return nil
		}
		evictCount := total - loginMaxTrackedKeys + 1
		_, err := s.store.SQL.ExecContext(ctx, sqlSharedEvictLimits, loginMaxFailures, evictCount)
		return err
	})
}

func (s *Service) querySharedLockRetry(ctx context.Context, q *sql.DB, id string, now int64) int {
	var expires int64
	var count int
	err := q.QueryRowContext(
		ctx,
		"SELECT attempts, expires_ms FROM control_login_limits WHERE source_hash = ? AND expires_ms > ?",
		id, now,
	).Scan(&count, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return 0
	}
	if err != nil {
		return 3
	}
	if count < loginMaxFailures {
		return 0
	}
	return max(1, int((expires-now+999)/1000))
}

func (s *Service) sharedFailureCount(key string) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var count int
	err := s.store.SQL.QueryRowContext(
		ctx,
		"SELECT attempts FROM control_login_limits WHERE source_hash = ? AND expires_ms > ?",
		core.HashToken(key), time.Now().UnixMilli(),
	).Scan(&count)
	if err != nil {
		return 0
	}
	return count
}

func (s *Service) releaseSharedLimit(clientKey string) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	id := core.HashToken(clientKey)
	_ = db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(ctx, "UPDATE control_login_limits SET attempts = attempts - 1 WHERE source_hash = ? AND attempts > 0", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "DELETE FROM control_login_limits WHERE source_hash = ? AND attempts <= 0", id); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (s *Service) sharedSnapshot() []LockoutEntry {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	out := []LockoutEntry{}
	now := time.Now().UnixMilli()
	rows, err := s.store.Reader().QueryContext(ctx, "SELECT masked,attempts,expires_ms FROM control_login_limits WHERE expires_ms>? AND attempts>0 ORDER BY attempts DESC,source_hash", now)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var item LockoutEntry
		var expires int64
		if rows.Scan(&item.MaskedSource, &item.FailedAttempts, &expires) != nil {
			break
		}
		item.IsLocked = item.FailedAttempts >= loginMaxFailures
		if item.IsLocked {
			item.RetryAfterSeconds = max(1, int((expires-now+999)/1000))
		}
		out = append(out, item)
	}
	return out
}

func (s *Service) editLimits(q string, args ...any) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var affected int64
	err := db.RunWithRetry(ctx, 3, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, q, args...)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return 0
	}
	return int(affected)
}

func (s *Service) storeTicket(raw, purpose, session string, now, exp time.Time) error {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if _, err := s.store.SQL.ExecContext(ctx, "DELETE FROM control_stream_tickets WHERE expires_ms<=?", now.UnixMilli()); err != nil {
		return err
	}
	res, err := s.store.SQL.ExecContext(ctx, `INSERT INTO control_stream_tickets(ticket_hash,session_hash,purpose,expires_ms)
 SELECT ?,?,?,? WHERE (SELECT COUNT(*) FROM control_stream_tickets) < ?`, core.HashToken(raw), core.HashToken(session), purpose, exp.UnixMilli(), streamTicketMaxItems)
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n != 1 {
		return ErrStreamTicketLimitReached
	}
	return nil
}
