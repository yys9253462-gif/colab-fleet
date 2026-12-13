package auth

import (
	"context"
	"database/sql"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"time"
)

// 单机 SQLite 保留原有滑动窗口。多副本的 PostgreSQL 通过原子条件更新共享名额。
func (s *Service) shared() bool { return s.store != nil && s.store.Dialect == db.DialectPostgres }

func (s *Service) sharedAttempt(key string, reserve bool) int {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	now := time.Now().UnixMilli()
	id := core.HashToken(key)
	if reserve {
		if _, err := s.store.SQL.ExecContext(ctx, "DELETE FROM control_login_limits WHERE expires_ms<=?", now); err != nil {
			return 3
		}
		res, err := s.store.SQL.ExecContext(ctx, `INSERT INTO control_login_limits(source_hash,masked,attempts,expires_ms)
    SELECT ?,?,1,? WHERE EXISTS (SELECT 1 FROM control_login_limits WHERE source_hash=?) OR (SELECT count(*) FROM control_login_limits) < ?
    ON CONFLICT(source_hash) DO UPDATE SET attempts=control_login_limits.attempts+1
    WHERE control_login_limits.attempts < ?`, id, MaskClientSource(key), now+loginWindowDuration.Milliseconds(), id, loginMaxTrackedKeys, loginMaxFailures)
		if err != nil {
			return 3
		}
		if n, e := res.RowsAffected(); e == nil && n == 1 {
			return 0
		}
	}
	var expires int64
	var count int
	err := s.store.Reader().QueryRowContext(ctx, "SELECT attempts, expires_ms FROM control_login_limits WHERE source_hash=? AND expires_ms>?", id, now).Scan(&count, &expires)
	if errors.Is(err, sql.ErrNoRows) && !reserve {
		return 0
	}
	if err != nil {
		return 3
	}
	if count < loginMaxFailures && !reserve {
		return 0
	}
	return max(1, int((expires-now+999)/1000))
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
	res, err := s.store.SQL.ExecContext(ctx, q, args...)
	if err != nil {
		return 0
	}
	n, _ := res.RowsAffected()
	return int(n)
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
	if n, e := res.RowsAffected(); e != nil || n != 1 {
		return errors.New("待使用的流票据过多，请稍后重试")
	}
	return nil
}
