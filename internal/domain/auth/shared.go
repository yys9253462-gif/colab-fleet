package auth

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 单机 SQLite 保留内存滑动窗口；多副本 PostgreSQL 通过共享控制表与安全行锁协同防爆破与流票据。
func (s *Service) shared() bool { return s.store != nil && s.store.Dialect == db.DialectPostgres }

func isSQLiteDriver(conn *sql.DB) bool {
	if conn == nil {
		return false
	}
	return strings.Contains(strings.ToLower(fmt.Sprintf("%T", conn.Driver())), "sqlite")
}

// isRealPostgres 区分真实 PostgreSQL 驱动与单测中借 SQLite 模拟的共享方言路径。
func (s *Service) isRealPostgres() bool {
	return s.shared() && s.store.SQL != nil && !isSQLiteDriver(s.store.SQL)
}

const (
	sharedOpTimeout          = 5 * time.Second
	sharedBatchDeleteLimit   = 128
	sharedReserveMaxRounds   = 4
	sharedFullCapBackoffMax  = 30
	sharedLimitAdvisoryKey1  = 1852143733
	sharedLimitAdvisoryKey2  = 29
	sharedTicketAdvisoryKey1 = 1852143733
	sharedTicketAdvisoryKey2 = 30
	sharedPrivHashPrefix     = "priv:"

	// 按主键有序分批清理过期防爆破主表行（严格排除 priv: 预留桶），真实 PG 附加 SKIP LOCKED 消除死锁。
	sqlSharedDeleteExpiredLimitsOrderedPG = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE source_hash NOT LIKE 'priv:%' AND expires_ms <= ?
		ORDER BY source_hash ASC
		LIMIT ?
		FOR UPDATE SKIP LOCKED
	)`
	sqlSharedDeleteExpiredLimitsOrdered = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE source_hash NOT LIKE 'priv:%' AND expires_ms <= ?
		ORDER BY source_hash ASC
		LIMIT ?
	)`

	// 按主键有序分批清理过期预留桶行（priv: 前缀独立限额 256 槽）。
	sqlSharedDeleteExpiredPrivLimitsOrderedPG = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE source_hash LIKE 'priv:%' AND expires_ms <= ?
		ORDER BY source_hash ASC
		LIMIT ?
		FOR UPDATE SKIP LOCKED
	)`
	sqlSharedDeleteExpiredPrivLimitsOrdered = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE source_hash LIKE 'priv:%' AND expires_ms <= ?
		ORDER BY source_hash ASC
		LIMIT ?
	)`

	// 原子预占主表一次失败名额并实施滑动续期：容量计数严格排除 priv: 预留桶，防预留桶挤占主表 2048 槽。
	sqlSharedReserveLimit = `INSERT INTO control_login_limits(source_hash, masked, attempts, expires_ms)
	SELECT ?, ?, 1, ?
	WHERE EXISTS (SELECT 1 FROM control_login_limits WHERE source_hash = ?)
	   OR (SELECT COUNT(*) FROM control_login_limits WHERE source_hash NOT LIKE 'priv:%') < ?
	ON CONFLICT(source_hash) DO UPDATE
	SET attempts = CASE
			WHEN control_login_limits.expires_ms <= ? THEN 1
			ELSE control_login_limits.attempts + 1
		END,
		expires_ms = EXCLUDED.expires_ms
	WHERE control_login_limits.expires_ms <= ? OR control_login_limits.attempts < ?`

	// 原子预占跨副本共享预留桶一次失败名额（独立 256 槽上限，不挤占主表 2048 计数）。
	sqlSharedReservePrivLimit = `INSERT INTO control_login_limits(source_hash, masked, attempts, expires_ms)
	SELECT ?, ?, 1, ?
	WHERE EXISTS (SELECT 1 FROM control_login_limits WHERE source_hash = ?)
	   OR (SELECT COUNT(*) FROM control_login_limits WHERE source_hash LIKE 'priv:%') < ?
	ON CONFLICT(source_hash) DO UPDATE
	SET attempts = CASE
			WHEN control_login_limits.expires_ms <= ? THEN 1
			ELSE control_login_limits.attempts + 1
		END,
		expires_ms = EXCLUDED.expires_ms
	WHERE control_login_limits.expires_ms <= ? OR control_login_limits.attempts < ?`

	// 满表淘汰严格保护所有有效已锁定行、当前请求来源本身以及全部 priv: 预留桶。
	sqlSharedEvictUnlockedLimitsPG = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE source_hash NOT LIKE 'priv:%' AND attempts < ? AND source_hash <> ?
		ORDER BY attempts ASC, expires_ms ASC, source_hash ASC
		LIMIT ?
		FOR UPDATE SKIP LOCKED
	)`
	sqlSharedEvictUnlockedLimits = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE source_hash NOT LIKE 'priv:%' AND attempts < ? AND source_hash <> ?
		ORDER BY attempts ASC, expires_ms ASC, source_hash ASC
		LIMIT ?
	)`

	// 共享预留桶满 256 槽时仅淘汰未锁定预留行。
	sqlSharedEvictUnlockedPrivLimitsPG = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE source_hash LIKE 'priv:%' AND attempts < ? AND source_hash <> ?
		ORDER BY attempts ASC, expires_ms ASC, source_hash ASC
		LIMIT ?
		FOR UPDATE SKIP LOCKED
	)`
	sqlSharedEvictUnlockedPrivLimits = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE source_hash LIKE 'priv:%' AND attempts < ? AND source_hash <> ?
		ORDER BY attempts ASC, expires_ms ASC, source_hash ASC
		LIMIT ?
	)`

	// 一键清空活跃防爆破记录时按主键有序分批删除，降低并发登录下的行锁反转死锁风险。
	sqlSharedClearActiveLimitsOrderedPG = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE expires_ms > ? AND attempts > 0
		ORDER BY source_hash ASC
		LIMIT ?
		FOR UPDATE SKIP LOCKED
	)`
	sqlSharedClearActiveLimitsOrdered = `DELETE FROM control_login_limits
	WHERE source_hash IN (
		SELECT source_hash
		FROM control_login_limits
		WHERE expires_ms > ? AND attempts > 0
		ORDER BY source_hash ASC
		LIMIT ?
	)`

	// 流票据清理过期行同样按主键有序分批删除。
	sqlSharedDeleteExpiredTicketsOrderedPG = `DELETE FROM control_stream_tickets
	WHERE ticket_hash IN (
		SELECT ticket_hash
		FROM control_stream_tickets
		WHERE expires_ms <= ?
		ORDER BY ticket_hash ASC
		LIMIT ?
		FOR UPDATE SKIP LOCKED
	)`
	sqlSharedDeleteExpiredTicketsOrdered = `DELETE FROM control_stream_tickets
	WHERE ticket_hash IN (
		SELECT ticket_hash
		FROM control_stream_tickets
		WHERE expires_ms <= ?
		ORDER BY ticket_hash ASC
		LIMIT ?
	)`
)

type sqlExecer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

type sqlQueryRower interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

func deriveSharedContext(ctx context.Context) (context.Context, context.CancelFunc) {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithTimeout(ctx, sharedOpTimeout)
}

func (s *Service) sharedCheckRateLimit(ctx context.Context, key string) (int, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	id := core.HashToken(normalizeLimitKey(key))
	return s.querySharedLockRetry(opCtx, s.store.Reader(), id, time.Now().UnixMilli())
}

func sharedPrivSourceHash(privKey string) string {
	return sharedPrivHashPrefix + core.HashToken(privKey)
}

func (s *Service) sharedCheckIPv6Slash48Limit(ctx context.Context, q sqlQueryRower, id, masked string, now int64) (int, error) {
	// 若本 /64 来源本身已在有效窗口内，不阻断其原有桶计数，仅拦截同 /48 下新开 /64 子网。
	var selfExp int64
	err := q.QueryRowContext(ctx, "SELECT expires_ms FROM control_login_limits WHERE source_hash = ? AND expires_ms > ?", id, now).Scan(&selfExp)
	if err == nil {
		return 0, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	var lockedSubnets int
	var minExp sql.NullInt64
	err = q.QueryRowContext(
		ctx,
		`SELECT COUNT(1), MIN(expires_ms)
		 FROM control_login_limits
		 WHERE source_hash NOT LIKE 'priv:%' AND masked = ? AND expires_ms > ? AND attempts >= ?`,
		masked, now, loginMaxFailures,
	).Scan(&lockedSubnets, &minExp)
	if err != nil {
		return 0, err
	}
	if lockedSubnets < loginMaxLockedIPv6SubnetsPer48 {
		return 0, nil
	}
	wait := 3
	if minExp.Valid && minExp.Int64 > now {
		wait = max(1, int((minExp.Int64-now+999)/1000))
		if wait > sharedFullCapBackoffMax {
			wait = sharedFullCapBackoffMax
		}
	}
	return wait, nil
}

// sharedReserveAttempt 在共享防爆破表中原子预占一次失败名额。
// 硬不变量：仅当本次请求已可靠写入或递增计数时才返回 (0, nil)；
// 遇来源已锁定、同 IPv6 /48 聚合触发拦截或全表被已锁定行占满时返回 (retrySec > 0, nil)；
// 遇数据库异常或竞争耗尽时返回真实错误，严禁返回 0 放行或把库错伪装为 429。
func (s *Service) sharedReserveAttempt(ctx context.Context, key string) (int, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	cleanKey := normalizeLimitKey(key)
	id := core.HashToken(cleanKey)
	masked := MaskClientSource(cleanKey)
	_, isV6 := ipv6Prefix48(cleanKey)

	for round := 0; round < sharedReserveMaxRounds; round++ {
		now := time.Now().UnixMilli()
		expiresMS := now + loginWindowDuration.Milliseconds()

		if isV6 {
			v6Retry, v6Err := s.sharedCheckIPv6Slash48Limit(opCtx, s.store.SQL, id, masked, now)
			if v6Err != nil {
				return 0, v6Err
			}
			if v6Retry > 0 {
				return v6Retry, nil
			}
		}

		reserved, err := s.tryReserveSharedLimit(opCtx, id, masked, now, expiresMS)
		if err != nil {
			return 0, err
		}
		if reserved {
			s.invalidateLockedCountCache()
			return 0, nil
		}

		// 首次预占未写入：先查本来源是否已入表并处于活跃锁定状态。
		var count int
		var expires int64
		err = s.store.SQL.QueryRowContext(
			opCtx,
			"SELECT attempts, expires_ms FROM control_login_limits WHERE source_hash = ?",
			id,
		).Scan(&count, &expires)
		if err == nil {
			if expires > now && count >= loginMaxFailures {
				return max(1, int((expires-now+999)/1000)), nil
			}
			// 并发刚归还预占或原窗口刚到期，直接进入下一轮重新预占。
			continue
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, err
		}

		// 新来源尚未入表，说明共享表已达容量上限：在单事务内有序清过期、按优先级淘汰未锁定行并原子写入。
		reserved, retrySec, err := s.evictAndReserveSharedLimit(opCtx, id, masked, now, expiresMS)
		if err != nil {
			return 0, err
		}
		if reserved {
			s.invalidateLockedCountCache()
			return 0, nil
		}
		if retrySec > 0 {
			return retrySec, nil
		}
	}

	// 有限轮次仍未能完成预占：复查是否已锁定，绝不失效放行返回 0。
	retry, err := s.querySharedLockRetry(opCtx, s.store.SQL, id, time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	if retry > 0 {
		return retry, nil
	}
	return 0, fmt.Errorf("%w: 共享防爆破表高并发竞争未完成记账", ErrRateLimitUnavailable)
}

func (s *Service) tryReserveSharedLimit(ctx context.Context, id, masked string, now, expiresMS int64) (bool, error) {
	var reserved bool
	err := db.RunWithRetry(ctx, 3, func() error {
		var execErr error
		reserved, execErr = execSharedReserveLimit(ctx, s.store.SQL, id, masked, now, expiresMS)
		return execErr
	})
	return reserved, err
}

func execSharedReserveLimit(ctx context.Context, q sqlExecer, id, masked string, now, expiresMS int64) (bool, error) {
	res, err := q.ExecContext(ctx, sqlSharedReserveLimit,
		id, masked, expiresMS, id, loginMaxTrackedKeys, now, now, loginMaxFailures)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

func (s *Service) deleteExpiredSharedLimitsTx(ctx context.Context, tx *sql.Tx, now int64) error {
	query := sqlSharedDeleteExpiredLimitsOrdered
	if s.isRealPostgres() {
		query = sqlSharedDeleteExpiredLimitsOrderedPG
	}
	maxBatches := (loginMaxTrackedKeys / sharedBatchDeleteLimit) + 4
	for i := 0; i < maxBatches; i++ {
		res, err := tx.ExecContext(ctx, query, now, sharedBatchDeleteLimit)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n < sharedBatchDeleteLimit {
			return nil
		}
	}
	return nil
}

func (s *Service) evictAndReserveSharedLimit(ctx context.Context, id, masked string, now, expiresMS int64) (reserved bool, retrySec int, err error) {
	err = db.RunWithRetry(ctx, 3, func() error {
		reserved = false
		retrySec = 0

		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		// 真实 PostgreSQL 在满表冷路径加事务级咨询锁，避免多连接互相争抢同一空槽。
		if s.isRealPostgres() {
			if _, lockErr := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(?, ?)", sharedLimitAdvisoryKey1, sharedLimitAdvisoryKey2); lockErr != nil {
				return lockErr
			}
		}

		if delErr := s.deleteExpiredSharedLimitsTx(ctx, tx, now); delErr != nil {
			return delErr
		}

		// 淘汰前先尝试直接预约：若并发伙伴已将本来源入表或清过期已腾出空位，直接递增记账并提交，避免后续淘汰误删自身行。
		ok, resErr := execSharedReserveLimit(ctx, tx, id, masked, now, expiresMS)
		if resErr != nil {
			return resErr
		}
		if ok {
			if commitErr := tx.Commit(); commitErr != nil {
				return commitErr
			}
			reserved = true
			return nil
		}

		// 未写入时先核验本来源是否已被并发请求锁定，已锁定则直接返回剩余等待秒数，不再执行无意义淘汰。
		retry, qErr := s.querySharedLockRetry(ctx, tx, id, now)
		if qErr != nil {
			return qErr
		}
		if retry > 0 {
			if commitErr := tx.Commit(); commitErr != nil {
				return commitErr
			}
			retrySec = retry
			return nil
		}

		var total int
		if cntErr := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash NOT LIKE 'priv:%'").Scan(&total); cntErr != nil {
			return cntErr
		}

		if total >= loginMaxTrackedKeys {
			evictNeed := total - loginMaxTrackedKeys + 1
			evictQuery := sqlSharedEvictUnlockedLimits
			if s.isRealPostgres() {
				evictQuery = sqlSharedEvictUnlockedLimitsPG
			}
			res, evictErr := tx.ExecContext(ctx, evictQuery, loginMaxFailures, id, evictNeed)
			if evictErr != nil {
				return evictErr
			}
			evicted, affErr := res.RowsAffected()
			if affErr != nil {
				return affErr
			}
			if total-int(evicted) >= loginMaxTrackedKeys {
				// 全部容量均已被仍在有效期内的已锁定攻击源占满：严禁淘汰已锁定行，返回短时全局保护退避。
				var minExp sql.NullInt64
				if minErr := tx.QueryRowContext(ctx, "SELECT MIN(expires_ms) FROM control_login_limits WHERE source_hash NOT LIKE 'priv:%' AND expires_ms > ?", now).Scan(&minExp); minErr != nil {
					return minErr
				}
				wait := 3
				if minExp.Valid && minExp.Int64 > now {
					wait = max(1, int((minExp.Int64-now+999)/1000))
					if wait > sharedFullCapBackoffMax {
						wait = sharedFullCapBackoffMax
					}
				}
				if commitErr := tx.Commit(); commitErr != nil {
					return commitErr
				}
				retrySec = wait
				return nil
			}
		}

		ok, resErr = execSharedReserveLimit(ctx, tx, id, masked, now, expiresMS)
		if resErr != nil {
			return resErr
		}
		if ok {
			if commitErr := tx.Commit(); commitErr != nil {
				return commitErr
			}
			reserved = true
			return nil
		}

		// 同一事务内若未能插入，检查是否已被并发锁定。
		retry, qErr = s.querySharedLockRetry(ctx, tx, id, now)
		if qErr != nil {
			return qErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return commitErr
		}
		retrySec = retry
		return nil
	})
	return reserved, retrySec, err
}

func (s *Service) querySharedLockRetry(ctx context.Context, q sqlQueryRower, id string, now int64) (int, error) {
	var expires int64
	var count int
	err := q.QueryRowContext(
		ctx,
		"SELECT attempts, expires_ms FROM control_login_limits WHERE source_hash = ? AND expires_ms > ?",
		id, now,
	).Scan(&count, &expires)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	if count < loginMaxFailures {
		return 0, nil
	}
	return max(1, int((expires-now+999)/1000)), nil
}

func (s *Service) sharedFailureCount(ctx context.Context, key string) (int, error) {
	return s.sharedFailureCountByHash(ctx, core.HashToken(normalizeLimitKey(key)))
}

func (s *Service) sharedFailureCountByHash(ctx context.Context, sourceHash string) (int, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	var count int
	err := s.store.SQL.QueryRowContext(
		opCtx,
		"SELECT attempts FROM control_login_limits WHERE source_hash = ? AND expires_ms > ?",
		sourceHash, time.Now().UnixMilli(),
	).Scan(&count)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Service) sharedCheckPrivilegedRateLimit(ctx context.Context, privKey string) (int, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	return s.querySharedLockRetry(opCtx, s.store.Reader(), sharedPrivSourceHash(privKey), time.Now().UnixMilli())
}

func (s *Service) deleteExpiredSharedPrivLimitsTx(ctx context.Context, tx *sql.Tx, now int64) error {
	query := sqlSharedDeleteExpiredPrivLimitsOrdered
	if s.isRealPostgres() {
		query = sqlSharedDeleteExpiredPrivLimitsOrderedPG
	}
	maxBatches := (privilegedMaxTrackedKeys / sharedBatchDeleteLimit) + 4
	for i := 0; i < maxBatches; i++ {
		res, err := tx.ExecContext(ctx, query, now, sharedBatchDeleteLimit)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n < sharedBatchDeleteLimit {
			return nil
		}
	}
	return nil
}

func execSharedReservePrivLimit(ctx context.Context, q sqlExecer, id, masked string, now, expiresMS int64) (bool, error) {
	res, err := q.ExecContext(ctx, sqlSharedReservePrivLimit,
		id, masked, expiresMS, id, privilegedMaxTrackedKeys, now, now, loginMaxFailures)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return n == 1, nil
}

// sharedReservePrivilegedAttempt 在共享防爆破表中为本机回环或已认证改密预占独立 priv: 预留桶（256 槽，跨副本强一致且不挤占主表 2048 槽）。
func (s *Service) sharedReservePrivilegedAttempt(ctx context.Context, privKey string, extraBase int) (int, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	id := sharedPrivSourceHash(privKey)
	masked := maskPrivBucketKey(privKey)

	applyExtraBase := func(expiresMS int64) error {
		if extraBase <= 0 {
			return nil
		}
		cnt, err := s.sharedFailureCountByHash(opCtx, id)
		if err != nil {
			return err
		}
		if cnt+extraBase >= loginMaxFailures && cnt < loginMaxFailures {
			return db.RunWithRetry(opCtx, 3, func() error {
				_, execErr := s.store.SQL.ExecContext(
					opCtx,
					`UPDATE control_login_limits SET attempts = ?, expires_ms = ? WHERE source_hash = ? AND attempts < ?`,
					loginMaxFailures, expiresMS, id, loginMaxFailures,
				)
				return execErr
			})
		}
		return nil
	}

	for round := 0; round < sharedReserveMaxRounds; round++ {
		now := time.Now().UnixMilli()
		expiresMS := now + loginWindowDuration.Milliseconds()

		var reserved bool
		err := db.RunWithRetry(opCtx, 3, func() error {
			var execErr error
			reserved, execErr = execSharedReservePrivLimit(opCtx, s.store.SQL, id, masked, now, expiresMS)
			return execErr
		})
		if err != nil {
			return 0, err
		}
		if reserved {
			if err := applyExtraBase(expiresMS); err != nil {
				return 0, err
			}
			return 0, nil
		}

		retry, qErr := s.querySharedLockRetry(opCtx, s.store.SQL, id, now)
		if qErr != nil {
			return 0, qErr
		}
		if retry > 0 {
			return retry, nil
		}

		var evictReserved bool
		var evictRetry int
		err = db.RunWithRetry(opCtx, 3, func() error {
			evictReserved = false
			evictRetry = 0
			tx, txErr := s.store.SQL.BeginTx(opCtx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()

			if s.isRealPostgres() {
				if _, lockErr := tx.ExecContext(opCtx, "SELECT pg_advisory_xact_lock(?, ?)", sharedLimitAdvisoryKey1, sharedLimitAdvisoryKey2+1); lockErr != nil {
					return lockErr
				}
			}
			if delErr := s.deleteExpiredSharedPrivLimitsTx(opCtx, tx, now); delErr != nil {
				return delErr
			}
			ok, resErr := execSharedReservePrivLimit(opCtx, tx, id, masked, now, expiresMS)
			if resErr != nil {
				return resErr
			}
			if ok {
				if commitErr := tx.Commit(); commitErr != nil {
					return commitErr
				}
				evictReserved = true
				return nil
			}
			rSec, rErr := s.querySharedLockRetry(opCtx, tx, id, now)
			if rErr != nil {
				return rErr
			}
			if rSec > 0 {
				if commitErr := tx.Commit(); commitErr != nil {
					return commitErr
				}
				evictRetry = rSec
				return nil
			}
			var total int
			if cntErr := tx.QueryRowContext(opCtx, "SELECT COUNT(*) FROM control_login_limits WHERE source_hash LIKE 'priv:%'").Scan(&total); cntErr != nil {
				return cntErr
			}
			if total >= privilegedMaxTrackedKeys {
				evictNeed := total - privilegedMaxTrackedKeys + 1
				evictQuery := sqlSharedEvictUnlockedPrivLimits
				if s.isRealPostgres() {
					evictQuery = sqlSharedEvictUnlockedPrivLimitsPG
				}
				res, evictErr := tx.ExecContext(opCtx, evictQuery, loginMaxFailures, id, evictNeed)
				if evictErr != nil {
					return evictErr
				}
				evicted, affErr := res.RowsAffected()
				if affErr != nil {
					return affErr
				}
				if total-int(evicted) >= privilegedMaxTrackedKeys {
					if commitErr := tx.Commit(); commitErr != nil {
						return commitErr
					}
					evictRetry = 3
					return nil
				}
			}
			ok, resErr = execSharedReservePrivLimit(opCtx, tx, id, masked, now, expiresMS)
			if resErr != nil {
				return resErr
			}
			if ok {
				if commitErr := tx.Commit(); commitErr != nil {
					return commitErr
				}
				evictReserved = true
				return nil
			}
			rSec, rErr = s.querySharedLockRetry(opCtx, tx, id, now)
			if rErr != nil {
				return rErr
			}
			if commitErr := tx.Commit(); commitErr != nil {
				return commitErr
			}
			evictRetry = rSec
			return nil
		})
		if err != nil {
			return 0, err
		}
		if evictReserved {
			if err := applyExtraBase(expiresMS); err != nil {
				return 0, err
			}
			return 0, nil
		}
		if evictRetry > 0 {
			return evictRetry, nil
		}
	}
	retry, err := s.querySharedLockRetry(opCtx, s.store.SQL, id, time.Now().UnixMilli())
	if err != nil {
		return 0, err
	}
	if retry > 0 {
		return retry, nil
	}
	return 0, fmt.Errorf("%w: 共享预留防爆破桶高并发竞争未完成记账", ErrRateLimitUnavailable)
}

func (s *Service) sharedLockPrivilegedBucket(ctx context.Context, privKey string, expiresMS int64) {
	base := ctx
	if base == nil {
		base = context.Background()
	}
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 3*time.Second)
	defer cancel()
	id := sharedPrivSourceHash(privKey)
	masked := maskPrivBucketKey(privKey)
	_ = db.RunWithRetry(opCtx, 3, func() error {
		_, err := s.store.SQL.ExecContext(
			opCtx,
			`INSERT INTO control_login_limits(source_hash, masked, attempts, expires_ms)
			 VALUES (?, ?, ?, ?)
			 ON CONFLICT(source_hash) DO UPDATE SET attempts = EXCLUDED.attempts, expires_ms = EXCLUDED.expires_ms`,
			id, masked, loginMaxFailures, expiresMS,
		)
		return err
	})
}

func (s *Service) sharedReleaseLimitByHash(ctx context.Context, id, maskedLabel string) {
	base := ctx
	if base == nil {
		base = context.Background()
	}
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 3*time.Second)
	defer cancel()
	if err := db.RunWithRetry(opCtx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(opCtx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if _, err := tx.ExecContext(opCtx, "UPDATE control_login_limits SET attempts = attempts - 1 WHERE source_hash = ? AND attempts > 0", id); err != nil {
			return err
		}
		if _, err := tx.ExecContext(opCtx, "DELETE FROM control_login_limits WHERE source_hash = ? AND attempts <= 0", id); err != nil {
			return err
		}
		return tx.Commit()
	}); err != nil {
		log.Printf("[星穹二代] 归还共享防爆破预占名额失败（来源=%s）：%v", maskedLabel, err)
	}
	s.invalidateLockedCountCache()
}

func (s *Service) sharedReleasePrivilegedReservation(ctx context.Context, privKey string) {
	s.sharedReleaseLimitByHash(ctx, sharedPrivSourceHash(privKey), maskPrivBucketKey(privKey))
}

func (s *Service) sharedClearPrivilegedFailures(ctx context.Context, privKey string) error {
	base := ctx
	if base == nil {
		base = context.Background()
	}
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 3*time.Second)
	defer cancel()
	id := sharedPrivSourceHash(privKey)
	return db.RunWithRetry(opCtx, 3, func() error {
		_, err := s.store.SQL.ExecContext(opCtx, "DELETE FROM control_login_limits WHERE source_hash = ?", id)
		return err
	})
}

func (s *Service) releaseSharedLimit(ctx context.Context, clientKey string) {
	s.sharedReleaseLimitByHash(ctx, core.HashToken(normalizeLimitKey(clientKey)), MaskClientSource(clientKey))
}

func (s *Service) clearSharedLoginFailures(ctx context.Context, clientKey string) error {
	base := ctx
	if base == nil {
		base = context.Background()
	}
	// 脱离父请求取消信号，避免登录或改密成功提交后客户端瞬断导致失败计数残留、合法管理员被反锁 5 分钟。
	opCtx, cancel := context.WithTimeout(context.WithoutCancel(base), 3*time.Second)
	defer cancel()
	id := core.HashToken(normalizeLimitKey(clientKey))
	err := db.RunWithRetry(opCtx, 3, func() error {
		_, execErr := s.store.SQL.ExecContext(opCtx, "DELETE FROM control_login_limits WHERE source_hash = ?", id)
		return execErr
	})
	if err == nil {
		s.invalidateLockedCountCache()
	}
	return err
}

func (s *Service) sharedActiveLockedCount(ctx context.Context) (int, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	var count int
	err := s.store.Reader().QueryRowContext(
		opCtx,
		"SELECT COUNT(1) FROM control_login_limits WHERE source_hash NOT LIKE 'priv:%' AND expires_ms > ? AND attempts >= ?",
		time.Now().UnixMilli(), loginMaxFailures,
	).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Service) sharedTotalActiveLockedCount(ctx context.Context) (int, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	var count int
	err := s.store.Reader().QueryRowContext(
		opCtx,
		"SELECT COUNT(1) FROM control_login_limits WHERE expires_ms > ? AND attempts >= ?",
		time.Now().UnixMilli(), loginMaxFailures,
	).Scan(&count)
	if err != nil {
		return 0, err
	}
	return count, nil
}

func (s *Service) sharedSnapshot(ctx context.Context) ([]LockoutEntry, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	now := time.Now().UnixMilli()
	rows, err := s.store.Reader().QueryContext(
		opCtx,
		"SELECT masked, attempts, expires_ms FROM control_login_limits WHERE expires_ms > ? AND attempts > 0 ORDER BY attempts DESC, source_hash",
		now,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := make([]LockoutEntry, 0)
	for rows.Next() {
		var item LockoutEntry
		var expires int64
		if scanErr := rows.Scan(&item.MaskedSource, &item.FailedAttempts, &expires); scanErr != nil {
			return nil, scanErr
		}
		item.IsLocked = item.FailedAttempts >= loginMaxFailures
		if item.IsLocked {
			item.RetryAfterSeconds = max(1, int((expires-now+999)/1000))
		}
		out = append(out, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *Service) sharedClearAllLockouts(ctx context.Context) (int, error) {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	now := time.Now().UnixMilli()
	query := sqlSharedClearActiveLimitsOrdered
	if s.isRealPostgres() {
		query = sqlSharedClearActiveLimitsOrderedPG
	}

	var cleared int64
	maxBatches := ((loginMaxTrackedKeys + privilegedMaxTrackedKeys) / sharedBatchDeleteLimit) + 4
	for i := 0; i < maxBatches; i++ {
		var batch int64
		err := db.RunWithRetry(opCtx, 3, func() error {
			res, execErr := s.store.SQL.ExecContext(opCtx, query, now, sharedBatchDeleteLimit)
			if execErr != nil {
				return execErr
			}
			n, affErr := res.RowsAffected()
			if affErr != nil {
				return affErr
			}
			batch = n
			return nil
		})
		if err != nil {
			return 0, err
		}
		cleared += batch
		if batch < sharedBatchDeleteLimit {
			break
		}
	}

	// 顺带有序清理残留的已过期主表与预留桶行，但不计入活跃清除条数；若失败仅告警不影响已完成的活跃清理。
	if cleanErr := db.RunWithRetry(opCtx, 2, func() error {
		tx, txErr := s.store.SQL.BeginTx(opCtx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		if err := s.deleteExpiredSharedLimitsTx(opCtx, tx, now); err != nil {
			return err
		}
		if err := s.deleteExpiredSharedPrivLimitsTx(opCtx, tx, now); err != nil {
			return err
		}
		return tx.Commit()
	}); cleanErr != nil {
		log.Printf("[星穹二代] 清理已过期共享防爆破记录告警（不影响已完成活跃清理）：%v", cleanErr)
	}
	s.invalidateLockedCountCache()
	return int(cleared), nil
}

func (s *Service) deleteExpiredSharedTicketsTx(ctx context.Context, tx *sql.Tx, now int64) error {
	query := sqlSharedDeleteExpiredTicketsOrdered
	if s.isRealPostgres() {
		query = sqlSharedDeleteExpiredTicketsOrderedPG
	}
	maxBatches := (streamTicketMaxItems / sharedBatchDeleteLimit) + 4
	for i := 0; i < maxBatches; i++ {
		res, err := tx.ExecContext(ctx, query, now, sharedBatchDeleteLimit)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if n < sharedBatchDeleteLimit {
			return nil
		}
	}
	return nil
}

func (s *Service) storeTicket(ctx context.Context, raw, purpose, session string, now, exp time.Time) error {
	opCtx, cancel := deriveSharedContext(ctx)
	defer cancel()
	ticketHash := core.HashToken(raw)
	sessionHash := core.HashToken(session)
	nowMS := now.UnixMilli()
	expMS := exp.UnixMilli()

	return db.RunWithRetry(opCtx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(opCtx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		// 真实 PostgreSQL 用事务级咨询锁严格保证多副本并发下不突破 2048 配额上限且避免删插死锁。
		if s.isRealPostgres() {
			if _, lockErr := tx.ExecContext(opCtx, "SELECT pg_advisory_xact_lock(?, ?)", sharedTicketAdvisoryKey1, sharedTicketAdvisoryKey2); lockErr != nil {
				return lockErr
			}
		}

		if err := s.deleteExpiredSharedTicketsTx(opCtx, tx, nowMS); err != nil {
			return err
		}
		res, err := tx.ExecContext(
			opCtx,
			`INSERT INTO control_stream_tickets(ticket_hash, session_hash, purpose, expires_ms)
			 SELECT ?, ?, ?, ? WHERE (SELECT COUNT(*) FROM control_stream_tickets) < ?`,
			ticketHash, sessionHash, purpose, expMS, streamTicketMaxItems,
		)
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
		return tx.Commit()
	})
}
