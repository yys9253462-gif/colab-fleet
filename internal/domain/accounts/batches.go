// 包 accounts 实现 90 天滚动有效期的计算单元批次查询、追加、过期清理与先进先出冲销。
package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/cu"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// MaxSingleBatchGrantedCU 限制单笔手动补录计算单元批次的合理上限，防止误输入天文数字污染全池续航预测。
const MaxSingleBatchGrantedCU = 1_000_000.0

type cuBatchRawRow struct {
	id              string
	grantedCU       float64
	remainingCU     float64
	grantedAt       string
	expiresAt       string
	note            string
	expiryConfirmed bool
}

// loadAllAccountBatchesMap 读出原始批次，保证导出时不校准到期日和金额。
func loadAllAccountBatchesMap(ctx context.Context, exec sqlExecutor) (map[string][]cuBatchRawRow, error) {
	rows, err := exec.QueryContext(
		ctx,
		`SELECT account_id, id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed
		 FROM cu_batches
		 ORDER BY expires_at ASC, granted_at ASC`,
	)
	if err != nil {
		return nil, fmt.Errorf("批量查询全池账号计算单元批次失败: %w", err)
	}
	defer rows.Close()

	grouped := make(map[string][]cuBatchRawRow)
	for rows.Next() {
		var accID string
		var r cuBatchRawRow
		var confirmed int
		if scanErr := rows.Scan(&accID, &r.id, &r.grantedCU, &r.remainingCU, &r.grantedAt, &r.expiresAt, &r.note, &confirmed); scanErr != nil {
			return nil, scanErr
		}
		r.expiryConfirmed = confirmed != 0
		grouped[accID] = append(grouped[accID], r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return grouped, nil
}

func batchItems(bs cu.Batches) []CUBatchOut {
	items := make([]CUBatchOut, 0, len(bs))
	for _, b := range bs {
		items = append(items, CUBatchOut{
			ID: b.ID, GrantedCU: round4(b.GrantedCU), RemainingCU: round4(b.RemainingCU),
			GrantedAt: b.GrantedAt, ExpiresAt: b.ExpiresAt, DaysLeft: b.DaysLeft,
			ExpiryConfirmed: b.ExpiryConfirmed, Note: b.Note,
		})
	}
	return items
}

func evaluateAccountBatchesReadOnly(rows []cuBatchRawRow, balance float64, now time.Time) (float64, float64, []CUBatchOut, bool) {
	bs := make(cu.Batches, len(rows))
	for i, b := range rows {
		bs[i] = cu.Batch{
			ID: b.id, GrantedCU: b.grantedCU, RemainingCU: b.remainingCU,
			GrantedAt: b.grantedAt, ExpiresAt: b.expiresAt, Note: b.note,
			ExpiryConfirmed: b.expiryConfirmed,
		}
	}
	bs.Prepare(now)
	return accountBatchSummary(bs, balance)
}

func accountBatchSummary(bs cu.Batches, balance float64) (float64, float64, []CUBatchOut, bool) {
	active, soon := bs.Totals(balance)
	return active, soon, batchItems(bs), bs.NeedsWrite(balance, active)
}

func inspectAccountCUFromBatchesReadOnly(ctx context.Context, exec sqlExecutor, accountID string, balance float64, now time.Time) (float64, float64, []CUBatchOut, bool, error) {
	bs, err := cu.Load(ctx, exec, accountID, now)
	if err != nil {
		return 0, 0, nil, false, err
	}
	active, soon, items, dirty := accountBatchSummary(bs, balance)
	return active, soon, items, dirty, nil
}

// syncAccountCUFromBatchesExec 进入写事务后重读，避免覆盖等待锁时收到的新批次。
func syncAccountCUFromBatchesExec(ctx context.Context, exec sqlExecutor, accountID string, now time.Time) (float64, float64, []CUBatchOut, error) {
	bs, active, soon, err := cu.Settle(ctx, exec, accountID, 0, now)
	if err != nil {
		return 0, 0, nil, err
	}
	return active, soon, batchItems(bs), nil
}

func deductCUFIFOExec(ctx context.Context, exec sqlExecutor, accountID string, amount float64, now time.Time) (float64, error) {
	_, balance, _, err := cu.Settle(ctx, exec, accountID, amount, now)
	return balance, err
}

// 先锁账号，再计算需要写回的批次余额。普通的只读展示无需调用。
func (s *Service) lockBatchAccount(ctx context.Context, tx *sql.Tx, accountID string) error {
	var id string
	err := tx.QueryRowContext(ctx, "SELECT id FROM accounts WHERE id=?"+s.accountWriteLock(), accountID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNotFound
	}
	return err
}

// ListBatches 查询指定账号的全部 90 天计算单元批次并自动清理过期额度。
func (s *Service) ListBatches(ctx context.Context, accountID string) (*AccountBatchesSummary, error) {
	reader := s.store.Reader()
	var currentBalance float64
	err := reader.QueryRowContext(ctx, "SELECT cu_balance FROM accounts WHERE id=?", accountID).Scan(&currentBalance)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	activeBal, expiringSoon, items, needsPersist, err := inspectAccountCUFromBatchesReadOnly(ctx, reader, accountID, currentBalance, s.now())
	if err != nil {
		return nil, err
	}
	if needsPersist {
		// 等待写连接期间可能收到充值或官方同步，进入事务后重新计算。
		err = db.RunWithRetry(ctx, 5, func() error {
			tx, txErr := s.store.SQL.BeginTx(ctx, nil)
			if txErr != nil {
				return txErr
			}
			defer tx.Rollback()
			if err := s.lockBatchAccount(ctx, tx, accountID); err != nil {
				return err
			}
			var syncErr error
			activeBal, expiringSoon, items, syncErr = syncAccountCUFromBatchesExec(ctx, tx, accountID, s.now())
			if syncErr != nil {
				return syncErr
			}
			return tx.Commit()
		})
		if err != nil {
			return nil, err
		}
	}
	return &AccountBatchesSummary{
		AccountID:      accountID,
		ActiveBalance:  activeBal,
		ExpiringSoonCU: expiringSoon,
		Total:          len(items),
		Items:          items,
	}, nil
}

// AddBatch 为指定账号追加一笔带 90 天（或自定义 1~365 天）滚动有效期的计算单元批次。
func (s *Service) AddBatch(ctx context.Context, accountID string, input AddBatchInput, actor string) (*CUBatchOut, error) {
	if input.GrantedCU <= 0 || math.IsNaN(input.GrantedCU) || math.IsInf(input.GrantedCU, 0) {
		return nil, fmt.Errorf("%w：新增计算单元数量必须大于 0", ErrInvalidInput)
	}
	granted := round4(input.GrantedCU)
	if granted <= 0 {
		return nil, fmt.Errorf("%w：新增计算单元数量经四位小数规整后不得小于 0.0001", ErrInvalidInput)
	}
	if granted > MaxSingleBatchGrantedCU {
		return nil, fmt.Errorf("%w：单笔新增计算单元数量不得超过 %.0f", ErrInvalidInput, MaxSingleBatchGrantedCU)
	}
	validDays := input.ValidDays
	if validDays == 0 {
		validDays = 90
	}
	if validDays < 1 || validDays > 365 {
		return nil, fmt.Errorf("%w：计算单元有效天数必须在 1 至 365 天之间", ErrInvalidInput)
	}
	note, err := sanitizeNote(input.Note)
	if err != nil {
		return nil, err
	}
	if note == "" {
		note = "新增算力充值包"
	}

	now := s.now()
	nowISO := formatISOUTC(now)
	expiresISO := formatISOUTC(now.AddDate(0, 0, validDays))
	batchID := "batch-" + uuid.NewString()[:10]

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		var curBal, totalGranted float64
		scanErr := tx.QueryRowContext(
			ctx,
			`SELECT cu_balance, cu_total_granted FROM accounts WHERE id = ?`+s.accountWriteLock(),
			accountID,
		).Scan(&curBal, &totalGranted)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if scanErr != nil {
			return scanErr
		}

		// 若账号此前存在裸余额但尚无批次记录，先补一笔继承结转批次，避免新批入库覆盖丢失原有余额。
		var existingCnt int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM cu_batches WHERE account_id = ?`, accountID).Scan(&existingCnt); err != nil {
			return err
		}
		if existingCnt == 0 && curBal > 0 {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
				 VALUES (?, ?, ?, ?, ?, ?, ?, 0)`,
				"batch-"+uuid.NewString()[:10],
				accountID,
				round4(curBal),
				round4(curBal),
				nowISO,
				formatISOUTC(now.AddDate(0, 0, 90)),
				"初始余额结转批次",
			); err != nil {
				return err
			}
		}

		if _, err := tx.ExecContext(
			ctx,
			`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
			 VALUES (?, ?, ?, ?, ?, ?, ?, 1)`,
			batchID, accountID, granted, granted, nowISO, expiresISO, note,
		); err != nil {
			return err
		}
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE accounts SET cu_total_granted = ?, updated_at = ? WHERE id = ?`,
			round4(totalGranted+granted), nowISO, accountID,
		); err != nil {
			return err
		}
		if _, _, _, err := syncAccountCUFromBatchesExec(ctx, tx, accountID, now); err != nil {
			return err
		}
		// 手工入批只改本地余额，记入观测快照，下次同步计算官方变化时剔除。
		if err := addManualBatchDeltaTx(ctx, tx, accountID, granted, batchID); err != nil {
			return err
		}
		if err := writeAuditLogInTx(ctx, tx, actor, "account.batch_add", accountID, "ok", fmt.Sprintf("为账号追加 %.4f 计算单元批次（有效期 %d 天）", granted, validDays), nil, now); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}

	s.notifyBatchesChanged()
	return &CUBatchOut{
		ID:              batchID,
		GrantedCU:       granted,
		RemainingCU:     granted,
		GrantedAt:       nowISO,
		ExpiresAt:       expiresISO,
		DaysLeft:        validDays,
		ExpiryConfirmed: true,
		Note:            note,
	}, nil
}

// ConfirmBatchExpiry records an explicitly verified deadline for a historical
// or automatically synchronized batch. Unknown dates are never inferred.
// Repeating the same confirmation is safe; a different already-confirmed
// date is rejected to avoid silently changing expiry or resurrecting CU.
func (s *Service) ConfirmBatchExpiry(ctx context.Context, accountID, batchID, expiresAt, actor string) (float64, error) {
	cleanAcc, cleanBatch := strings.TrimSpace(accountID), strings.TrimSpace(batchID)
	if cleanAcc == "" || cleanBatch == "" {
		return 0, ErrNotFound
	}
	expires, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(expiresAt))
	if err != nil {
		return 0, fmt.Errorf("%w: 到期时间必须是带时区的有效 RFC3339 时间", ErrInvalidInput)
	}
	now := s.now()
	var activeBalance float64
	changed := false
	err = db.RunWithRetry(ctx, 5, func() error {
		changed = false
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if err := s.lockBatchAccount(ctx, tx, cleanAcc); err != nil {
			return err
		}
		var grantedRaw, oldExpiry string
		var confirmed int
		if err := tx.QueryRowContext(ctx, `SELECT granted_at,expires_at,expiry_confirmed FROM cu_batches WHERE id=? AND account_id=?`, cleanBatch, cleanAcc).Scan(&grantedRaw, &oldExpiry, &confirmed); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNotFound
			}
			return err
		}
		granted, valid := parseISOUTC(grantedRaw)
		if !valid || !expires.After(granted) {
			return fmt.Errorf("%w: 到期时间必须晚于批次授信时间", ErrInvalidInput)
		}
		if confirmed != 0 {
			old, valid := parseISOUTC(oldExpiry)
			if !valid || !expires.Equal(old) {
				return fmt.Errorf("%w: 已确认的到期时间不能直接替换", ErrConflict)
			}
		} else {
			expiryISO := expires.UTC().Format(time.RFC3339Nano)
			res, err := tx.ExecContext(ctx, `UPDATE cu_batches SET expires_at=?,expiry_confirmed=1 WHERE id=? AND account_id=? AND expiry_confirmed=0`, expiryISO, cleanBatch, cleanAcc)
			if err != nil {
				return err
			}
			if n, err := res.RowsAffected(); err != nil {
				return err
			} else if n != 1 {
				return ErrConflict
			}
			if err := writeAuditLogInTx(ctx, tx, actor, "account.batch_expiry_confirmed", cleanAcc, "ok", "已人工确认算力批次真实到期时间", map[string]any{"batch_id": cleanBatch, "expires_at": expiryISO}, now); err != nil {
				return err
			}
			changed = true
		}
		activeBalance, _, _, err = syncAccountCUFromBatchesExec(ctx, tx, cleanAcc, now)
		if err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, err
	}
	if changed {
		s.notifyBatchesChanged()
	}
	return activeBalance, nil
}

// DeleteBatch 删除指定账号下错误补录或不需要的计算单元批次，并重新汇总最新有效余额与观测基准。
func (s *Service) DeleteBatch(ctx context.Context, accountID, batchID, actor string) (float64, error) {
	cleanAcc := strings.TrimSpace(accountID)
	cleanBatch := strings.TrimSpace(batchID)
	if cleanAcc == "" || cleanBatch == "" {
		return 0, ErrNotFound
	}
	now := s.now()
	nowISO := formatISOUTC(now)

	var activeBal float64
	var deletedGranted float64
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		if err := s.lockBatchAccount(ctx, tx, cleanAcc); err != nil {
			return err
		}
		var exists int
		if scanErr := tx.QueryRowContext(
			ctx,
			`SELECT 1 FROM cu_batches WHERE id = ? AND account_id = ?`,
			cleanBatch, cleanAcc,
		).Scan(&exists); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return scanErr
		}

		// 先执行到期清零与手工到期释放，再重读最新的 cu_total_granted 与待删批次 granted_cu，
		// 避免删批事务内并发触发的 ReleaseManualExpiry 扣减被过期前的旧值覆写。
		balBefore, _, _, err := syncAccountCUFromBatchesExec(ctx, tx, cleanAcc, now)
		if err != nil {
			return err
		}
		var curTotalGranted float64
		if scanErr := tx.QueryRowContext(
			ctx,
			`SELECT cu_total_granted FROM accounts WHERE id = ?`,
			cleanAcc,
		).Scan(&curTotalGranted); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return scanErr
		}
		if scanErr := tx.QueryRowContext(
			ctx,
			`SELECT granted_cu FROM cu_batches WHERE id = ? AND account_id = ?`,
			cleanBatch, cleanAcc,
		).Scan(&deletedGranted); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return scanErr
		}
		res, delErr := tx.ExecContext(ctx, `DELETE FROM cu_batches WHERE id = ? AND account_id = ?`, cleanBatch, cleanAcc)
		if delErr != nil {
			return delErr
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrNotFound
		}

		nextTotalGranted := round4(math.Max(0, curTotalGranted-round4(deletedGranted)))
		var leftCnt int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM cu_batches WHERE account_id = ?`, cleanAcc).Scan(&leftCnt); err != nil {
			return err
		}
		if leftCnt == 0 {
			activeBal = 0
		} else {
			bal, _, _, syncErr := syncAccountCUFromBatchesExec(ctx, tx, cleanAcc, now)
			if syncErr != nil {
				return syncErr
			}
			activeBal = round4(bal)
		}
		// 删批造成的本地余额减少记入观测快照，并从本周期手工批次追踪名单移出已删批号，下次同步不会因此吞掉一次真实下降。
		if err := updateManualBatchSnapshotTx(ctx, tx, cleanAcc, activeBal-round4(balBefore), "", cleanBatch); err != nil {
			return err
		}

		// 统一采用 round4 规整写回累计授信与当前有效余额。官方观测基准 last_cu_observed_balance 只由官方同步写入，
		// 删批属于本地操作，改写它会让下次同步吞掉一次真实下降。
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE accounts
			 SET cu_balance = ?, cu_total_granted = ?, updated_at = ?
			 WHERE id = ?`,
			activeBal, nextTotalGranted, nowISO, cleanAcc,
		); err != nil {
			return err
		}
		if err := writeAuditLogInTx(ctx, tx, actor, "account.batch_deleted", cleanAcc, "ok", fmt.Sprintf("删除计算单元批次 %s（原授信 %.4f CU，重算后余额 %.4f CU）", cleanBatch, deletedGranted, activeBal), nil, now); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, err
	}
	s.notifyBatchesChanged()
	return activeBal, nil
}

// DeleteExpiredBatches 一键安全清理指定账号下已过期或剩余额度已归零的历史计算单元批次（绝不误删仍在有效期且有余额的批次）。
func (s *Service) DeleteExpiredBatches(ctx context.Context, accountID, actor string) (int, error) {
	cleanAcc := strings.TrimSpace(accountID)
	if cleanAcc == "" {
		return 0, ErrNotFound
	}
	now := s.now()
	nowISO := formatISOUTC(now)
	deleted := 0

	err := db.RunWithRetry(ctx, 5, func() error {
		deleted = 0
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		var curTotalGranted float64
		if scanErr := tx.QueryRowContext(
			ctx,
			`SELECT cu_total_granted FROM accounts WHERE id = ?`+s.accountWriteLock(),
			cleanAcc,
		).Scan(&curTotalGranted); scanErr != nil {
			if errors.Is(scanErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return scanErr
		}
		// 先按当前时刻落库到期清零，本周期未印证手工批次的到期额随之抵减手工净变动与累计授信，再删除。
		if _, _, _, err := syncAccountCUFromBatchesExec(ctx, tx, cleanAcc, now); err != nil {
			return err
		}
		// 重读到期清零后的最新累计授信与手工追踪名单，确保已耗尽（remaining_cu<=0）的未印证手工批同样扣减 cu_total_granted 且不双减。
		var snapRaw sql.NullString
		if scanErr := tx.QueryRowContext(
			ctx,
			`SELECT cu_total_granted, last_cu_official_snapshot FROM accounts WHERE id = ?`,
			cleanAcc,
		).Scan(&curTotalGranted, &snapRaw); scanErr != nil {
			return scanErr
		}
		trackedManualIDs := make(map[string]float64)
		if snapRaw.Valid && strings.TrimSpace(snapRaw.String) != "" {
			var snap officialBalanceSnapshot
			if json.Unmarshal([]byte(snapRaw.String), &snap) == nil {
				for _, mid := range snap.ManualBatchIDs {
					if mid != "" {
						trackedManualIDs[mid] = snap.ManualBatchAmounts[mid]
					}
				}
			}
		}

		rows, qErr := tx.QueryContext(
			ctx,
			`SELECT id, granted_cu, remaining_cu, expires_at, expiry_confirmed FROM cu_batches WHERE account_id = ?`,
			cleanAcc,
		)
		if qErr != nil {
			return fmt.Errorf("查询待清理算力批次失败: %w", qErr)
		}
		type deleteCandidate struct {
			id      string
			granted float64
			rem     float64
		}
		deleteItems := make([]deleteCandidate, 0)
		keptCount := 0
		for rows.Next() {
			var id, expRaw string
			var granted, rem float64
			var confirmed int
			if scanErr := rows.Scan(&id, &granted, &rem, &expRaw, &confirmed); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			// 仅清理已耗尽或已手工确认到期（expiry_confirmed=1）且过期的批次，绝不误删未确认到期日的有效余额批次。
			if (confirmed != 0 && cu.Expired(expRaw, now)) || cu.Round(rem) <= 0 {
				deleteItems = append(deleteItems, deleteCandidate{id: id, granted: round4(granted), rem: round4(rem)})
			} else {
				keptCount++
			}
		}
		if closeErr := rows.Close(); closeErr != nil {
			return closeErr
		}
		if rErr := rows.Err(); rErr != nil {
			return rErr
		}

		unwoundManualGranted := 0.0
		for _, item := range deleteItems {
			res, delErr := tx.ExecContext(ctx, `DELETE FROM cu_batches WHERE id = ? AND account_id = ?`, item.id, cleanAcc)
			if delErr != nil {
				return delErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				deleted += int(n)
				if trackedAmt, isManual := trackedManualIDs[item.id]; isManual {
					unwind := item.granted
					if trackedAmt > 0 && trackedAmt < unwind {
						unwind = round4(trackedAmt)
					}
					if unwind > 0 {
						unwoundManualGranted = round4(unwoundManualGranted + unwind)
					}
				}
				// 同步从当前观测快照的手工追踪名单中移出已物理删除的批次编号，避免残留悬空旧批号。
				if snapErr := updateManualBatchSnapshotTx(ctx, tx, cleanAcc, 0, "", item.id); snapErr != nil {
					return snapErr
				}
			}
		}

		if deleted > 0 {
			var activeBal float64
			if keptCount > 0 {
				bal, _, _, syncErr := syncAccountCUFromBatchesExec(ctx, tx, cleanAcc, now)
				if syncErr != nil {
					return syncErr
				}
				activeBal = round4(bal)
			} else {
				activeBal = 0
			}
			nextTotalGranted := round4(math.Max(0, curTotalGranted-unwoundManualGranted))
			// 官方观测基准 last_cu_observed_balance 只由官方同步写入，清理本地历史批次绝不得覆写。
			if _, upErr := tx.ExecContext(
				ctx,
				`UPDATE accounts SET cu_balance = ?, cu_total_granted = ?, updated_at = ? WHERE id = ?`,
				activeBal, nextTotalGranted, nowISO, cleanAcc,
			); upErr != nil {
				return upErr
			}
			if err := writeAuditLogInTx(ctx, tx, actor, "account.batches_expired_pruned", cleanAcc, "ok", fmt.Sprintf("已清理账号 %d 笔已过期或已耗尽的历史算力批次", deleted), map[string]any{"deleted": deleted}, now); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, err
	}
	if deleted > 0 {
		s.notifyBatchesChanged()
	}
	return deleted, nil
}
