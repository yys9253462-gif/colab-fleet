// 包 accounts 实现 90 天滚动有效期的计算单元批次查询、追加、过期清理与先进先出冲销。
package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// MaxSingleBatchGrantedCU 限制单笔手动补录计算单元批次的合理上限，防止误输入天文数字污染全池续航预测。
const MaxSingleBatchGrantedCU = 1_000_000.0

func computeDaysLeft(expiresAtISO string, now time.Time) int {
	exp, ok := parseISOUTC(expiresAtISO)
	if !ok {
		return 0
	}
	diffSec := exp.Sub(now).Seconds()
	if diffSec <= 0 {
		return 0
	}
	days := int(math.Ceil(diffSec / 86400.0))
	if days < 1 {
		return 1
	}
	return days
}

type cuBatchRawRow struct {
	id          string
	grantedCU   float64
	remainingCU float64
	grantedAt   string
	expiresAt   string
	note        string
}

// loadAllAccountBatchesMap 一次性批量读取全池账号计算单元批次，消除 ListAccounts 的 1+N 串行查库。
func loadAllAccountBatchesMap(ctx context.Context, exec sqlExecutor) (map[string][]cuBatchRawRow, error) {
	rows, err := exec.QueryContext(
		ctx,
		`SELECT account_id, id, granted_cu, remaining_cu, granted_at, expires_at, note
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
		if scanErr := rows.Scan(&accID, &r.id, &r.grantedCU, &r.remainingCU, &r.grantedAt, &r.expiresAt, &r.note); scanErr != nil {
			return nil, scanErr
		}
		grouped[accID] = append(grouped[accID], r)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return grouped, nil
}

// evaluateAccountBatchesReadOnly 纯内存只读核算单个账号的有效计算单元余额、临期额度与是否需要按需回写落库。
func evaluateAccountBatchesReadOnly(
	rawRows []cuBatchRawRow,
	curAccountBal float64,
	now time.Time,
) (activeTotal, expiringSoon float64, items []CUBatchOut, needsPersist bool) {
	if len(rawRows) == 0 {
		return round4(math.Max(0, curAccountBal)), 0, []CUBatchOut{}, false
	}

	items = make([]CUBatchOut, 0, len(rawRows))
	for _, r := range rawRows {
		rem := math.Max(0, r.remainingCU)
		expTime, hasExp := parseISOUTC(r.expiresAt)
		normExp := r.expiresAt
		if hasExp {
			normExp = formatISOUTC(expTime)
			if normExp != r.expiresAt {
				needsPersist = true
			}
		}
		isExpired := hasExp && !expTime.After(now)
		daysLeft := computeDaysLeft(normExp, now)

		if isExpired && rem > 0 {
			needsPersist = true
			rem = 0
		}
		if !isExpired && rem > 0 {
			activeTotal += rem
			if daysLeft <= ExpiringSoonDays {
				expiringSoon += rem
			}
		}
		if isExpired {
			daysLeft = 0
		}
		items = append(items, CUBatchOut{
			ID:          r.id,
			GrantedCU:   round4(r.grantedCU),
			RemainingCU: round4(rem),
			GrantedAt:   r.grantedAt,
			ExpiresAt:   normExp,
			DaysLeft:    daysLeft,
			Note:        r.note,
		})
	}

	activeTotal = round4(activeTotal)
	expiringSoon = round4(expiringSoon)
	if math.Abs(curAccountBal-activeTotal) > 0.0001 {
		needsPersist = true
	}
	return activeTotal, expiringSoon, items, needsPersist
}

// inspectAccountCUFromBatchesReadOnly 纯只读计算账号有效计算单元余额与即将到期额度（零 UPDATE、零写事务）。
// 仅当发现存在尚未归零的已过期批次或 accounts.cu_balance 确实存在偏差时，返回 needsPersist=true 供调用方按需落库。
func inspectAccountCUFromBatchesReadOnly(
	ctx context.Context,
	exec sqlExecutor,
	accountID string,
	curAccountBal float64,
	now time.Time,
) (activeTotal, expiringSoon float64, items []CUBatchOut, needsPersist bool, err error) {
	rows, err := exec.QueryContext(
		ctx,
		`SELECT id, granted_cu, remaining_cu, granted_at, expires_at, note
		 FROM cu_batches
		 WHERE account_id = ?
		 ORDER BY expires_at ASC, granted_at ASC`,
		accountID,
	)
	if err != nil {
		return 0, 0, nil, false, fmt.Errorf("只读查询账号计算单元批次失败: %w", err)
	}
	rawRows := make([]cuBatchRawRow, 0)
	for rows.Next() {
		var r cuBatchRawRow
		if scanErr := rows.Scan(&r.id, &r.grantedCU, &r.remainingCU, &r.grantedAt, &r.expiresAt, &r.note); scanErr != nil {
			_ = rows.Close()
			return 0, 0, nil, false, scanErr
		}
		rawRows = append(rawRows, r)
	}
	if closeErr := rows.Close(); closeErr != nil {
		return 0, 0, nil, false, closeErr
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, false, err
	}

	activeTotal, expiringSoon, items, needsPersist = evaluateAccountBatchesReadOnly(rawRows, curAccountBal, now)
	return activeTotal, expiringSoon, items, needsPersist, nil
}

// syncAccountCUFromBatchesExec 清理已过期批次并重算账号有效计算单元余额与 14 天内到期额度。
func syncAccountCUFromBatchesExec(ctx context.Context, exec sqlExecutor, accountID string, now time.Time) (activeTotal, expiringSoon float64, items []CUBatchOut, err error) {
	rows, err := exec.QueryContext(
		ctx,
		`SELECT id, granted_cu, remaining_cu, granted_at, expires_at, note
		 FROM cu_batches
		 WHERE account_id = ?
		 ORDER BY expires_at ASC, granted_at ASC`,
		accountID,
	)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("查询账号计算单元批次失败: %w", err)
	}
	type batchRow struct {
		id          string
		grantedCU   float64
		remainingCU float64
		grantedAt   string
		expiresAt   string
		note        string
	}
	rawRows := make([]batchRow, 0)
	for rows.Next() {
		var r batchRow
		if scanErr := rows.Scan(&r.id, &r.grantedCU, &r.remainingCU, &r.grantedAt, &r.expiresAt, &r.note); scanErr != nil {
			_ = rows.Close()
			return 0, 0, nil, scanErr
		}
		rawRows = append(rawRows, r)
	}
	if err := rows.Close(); err != nil {
		return 0, 0, nil, err
	}
	if err := rows.Err(); err != nil {
		return 0, 0, nil, err
	}

	if len(rawRows) == 0 {
		var bal float64
		scanErr := exec.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = ?`, accountID).Scan(&bal)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return 0, 0, []CUBatchOut{}, nil
		}
		if scanErr != nil {
			return 0, 0, nil, scanErr
		}
		return round4(math.Max(0, bal)), 0, []CUBatchOut{}, nil
	}

	items = make([]CUBatchOut, 0, len(rawRows))
	expiredIDs := make([]string, 0)
	type expNormUpdate struct {
		id  string
		exp string
	}
	normUpdates := make([]expNormUpdate, 0)
	for _, r := range rawRows {
		rem := math.Max(0, r.remainingCU)
		expTime, hasExp := parseISOUTC(r.expiresAt)
		normExp := r.expiresAt
		if hasExp {
			normExp = formatISOUTC(expTime)
			if normExp != r.expiresAt {
				normUpdates = append(normUpdates, expNormUpdate{id: r.id, exp: normExp})
			}
		}
		isExpired := hasExp && !expTime.After(now)
		daysLeft := computeDaysLeft(normExp, now)

		if isExpired && rem > 0 {
			expiredIDs = append(expiredIDs, r.id)
			rem = 0
		}
		if !isExpired && rem > 0 {
			activeTotal += rem
			if daysLeft <= ExpiringSoonDays {
				expiringSoon += rem
			}
		}
		if isExpired {
			daysLeft = 0
		}
		items = append(items, CUBatchOut{
			ID:          r.id,
			GrantedCU:   round4(r.grantedCU),
			RemainingCU: round4(rem),
			GrantedAt:   r.grantedAt,
			ExpiresAt:   normExp,
			DaysLeft:    daysLeft,
			Note:        r.note,
		})
	}

	// 将历史迁移的非标准空格时间戳统一规范为 YYYY-MM-DDTHH:MM:SSZ，杜绝 SQL 字典序比较与 Go 解析分叉。
	for _, nu := range normUpdates {
		if _, execErr := exec.ExecContext(ctx, `UPDATE cu_batches SET expires_at = ? WHERE id = ?`, nu.exp, nu.id); execErr != nil {
			return 0, 0, nil, execErr
		}
	}
	for _, id := range expiredIDs {
		if _, execErr := exec.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu = 0.0 WHERE id = ?`, id); execErr != nil {
			return 0, 0, nil, execErr
		}
	}

	activeTotal = round4(activeTotal)
	expiringSoon = round4(expiringSoon)
	nowISO := formatISOUTC(now)
	if _, execErr := exec.ExecContext(
		ctx,
		`UPDATE accounts SET cu_balance = ?, updated_at = ? WHERE id = ? AND ABS(cu_balance - ?) > 0.0001`,
		activeTotal, nowISO, accountID, activeTotal,
	); execErr != nil {
		return 0, 0, nil, execErr
	}
	return activeTotal, expiringSoon, items, nil
}

// deductCUFIFOExec 按到期时间升序（90 天先进先出）冲销账号计算单元批次。
func deductCUFIFOExec(ctx context.Context, exec sqlExecutor, accountID string, amount float64, now time.Time) (float64, error) {
	if amount <= 0 {
		bal, _, _, err := syncAccountCUFromBatchesExec(ctx, exec, accountID, now)
		return bal, err
	}
	if _, _, _, err := syncAccountCUFromBatchesExec(ctx, exec, accountID, now); err != nil {
		return 0, err
	}

	rows, err := exec.QueryContext(
		ctx,
		`SELECT id, remaining_cu, expires_at
		 FROM cu_batches
		 WHERE account_id = ? AND remaining_cu > 0
		 ORDER BY expires_at ASC, granted_at ASC`,
		accountID,
	)
	if err != nil {
		return 0, err
	}
	type remRow struct {
		id        string
		remaining float64
		expiresAt string
	}
	batches := make([]remRow, 0)
	for rows.Next() {
		var r remRow
		if scanErr := rows.Scan(&r.id, &r.remaining, &r.expiresAt); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		batches = append(batches, r)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return 0, err
	}

	toDeduct := round4(amount)
	if len(batches) > 0 {
		for _, b := range batches {
			if toDeduct <= 0.00001 {
				break
			}
			if exp, ok := parseISOUTC(b.expiresAt); ok && !exp.After(now) {
				continue
			}
			take := math.Min(b.remaining, toDeduct)
			nextRem := round4(math.Max(0, b.remaining-take))
			if _, execErr := exec.ExecContext(ctx, `UPDATE cu_batches SET remaining_cu = ? WHERE id = ?`, nextRem, b.id); execErr != nil {
				return 0, execErr
			}
			toDeduct = round4(math.Max(0, toDeduct-take))
		}
		newBal, _, _, err := syncAccountCUFromBatchesExec(ctx, exec, accountID, now)
		return newBal, err
	}

	var curBal float64
	if err := exec.QueryRowContext(ctx, `SELECT cu_balance FROM accounts WHERE id = ?`, accountID).Scan(&curBal); err != nil {
		return 0, err
	}
	nextBal := round4(math.Max(0, curBal-toDeduct))
	if _, err := exec.ExecContext(ctx, `UPDATE accounts SET cu_balance = ?, updated_at = ? WHERE id = ?`, nextBal, formatISOUTC(now), accountID); err != nil {
		return 0, err
	}
	return nextBal, nil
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
				`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
				 VALUES (?, ?, ?, ?, ?, ?, ?)`,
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
			`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note)
			 VALUES (?, ?, ?, ?, ?, ?, ?)`,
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
		return tx.Commit()
	})
	if err != nil {
		return nil, err
	}

	s.notifyBatchesChanged()
	s.writeAuditLog(ctx, actor, "account.batch_add", accountID, "ok", fmt.Sprintf("为账号追加 %.4f 计算单元批次（有效期 %d 天）", granted, validDays), nil)
	return &CUBatchOut{
		ID:          batchID,
		GrantedCU:   granted,
		RemainingCU: granted,
		GrantedAt:   nowISO,
		ExpiresAt:   expiresISO,
		DaysLeft:    validDays,
		Note:        note,
	}, nil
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

		// 统一采用 round4 规整写回累计授信、当前有效余额并同步校准观测余额基准，杜绝浮尾漂移及下次同步误记假系统外变动。
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE accounts
			 SET cu_balance = ?, cu_total_granted = ?, last_cu_observed_balance = ?, updated_at = ?
			 WHERE id = ?`,
			activeBal, nextTotalGranted, activeBal, nowISO, cleanAcc,
		); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, err
	}
	s.notifyBatchesChanged()
	s.writeAuditLog(ctx, actor, "account.batch_deleted", cleanAcc, "ok", fmt.Sprintf("删除计算单元批次 %s（原授信 %.4f CU，重算后余额 %.4f CU）", cleanBatch, deletedGranted, activeBal), nil)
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
		if err := s.lockBatchAccount(ctx, tx, cleanAcc); err != nil {
			return err
		}

		rows, qErr := tx.QueryContext(
			ctx,
			`SELECT id, remaining_cu, expires_at FROM cu_batches WHERE account_id = ?`,
			cleanAcc,
		)
		if qErr != nil {
			return fmt.Errorf("查询待清理算力批次失败: %w", qErr)
		}
		deleteIDs := make([]string, 0)
		keptCount := 0
		for rows.Next() {
			var id, expRaw string
			var rem float64
			if scanErr := rows.Scan(&id, &rem, &expRaw); scanErr != nil {
				_ = rows.Close()
				return scanErr
			}
			expTime, hasExp := parseISOUTC(expRaw)
			isExpired := hasExp && !expTime.After(now)
			if isExpired || rem <= 0 {
				deleteIDs = append(deleteIDs, id)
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

		for _, bid := range deleteIDs {
			res, delErr := tx.ExecContext(ctx, `DELETE FROM cu_batches WHERE id = ? AND account_id = ?`, bid, cleanAcc)
			if delErr != nil {
				return delErr
			}
			if n, _ := res.RowsAffected(); n > 0 {
				deleted += int(n)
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
			if _, upErr := tx.ExecContext(
				ctx,
				`UPDATE accounts SET cu_balance = ?, last_cu_observed_balance = ?, updated_at = ? WHERE id = ?`,
				activeBal, activeBal, nowISO, cleanAcc,
			); upErr != nil {
				return upErr
			}
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, err
	}
	if deleted > 0 {
		s.notifyBatchesChanged()
		s.writeAuditLog(ctx, actor, "account.batches_expired_pruned", cleanAcc, "ok", fmt.Sprintf("已清理账号 %d 笔已过期或已耗尽的历史算力批次", deleted), map[string]any{"deleted": deleted})
	}
	return deleted, nil
}
