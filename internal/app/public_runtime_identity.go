package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// persistPublicRuntimeIdentity 将公开运行时端点映射持久写入数据库，而不仅仅依赖本地命令行附属文件。
// 保留已退场墓碑（released=1），防止旧附属文件在重启后复活已释放实例；
// 新确认的分配可合法复用已退场端点，但绝不可覆盖尚未退场的其他活跃身份。
// 注意：此处仅落盘公开运行时的稳定身份映射，并不代表本地显卡池节点已完成当前生命周期登记；
// 在新节点正式以 running/warm/orphan 态入池前，账本未决公开运行时闸门仍会持续保护 CU 归属（#54）。
func (b *colabRuntimeBridge) persistPublicRuntimeIdentity(ctx context.Context, accountID, endpoint, runtimeID string) error {
	if b == nil || b.store == nil || b.store.SQL == nil {
		return errors.New("public runtime identity store unavailable")
	}
	accountID = strings.TrimSpace(accountID)
	endpoint = strings.TrimSpace(endpoint)
	runtimeID = strings.TrimSpace(runtimeID)
	if accountID == "" || endpoint == "" || runtimeID == "" {
		return errors.New("invalid public runtime identity")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return db.RunWithRetry(ctx, 3, func() error {
		tx, err := b.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var email string
		q := "SELECT email FROM accounts WHERE id=?"
		if b.store.Dialect == db.DialectPostgres {
			q += " FOR UPDATE"
		}
		if err := tx.QueryRowContext(ctx, q, accountID).Scan(&email); err != nil {
			return err
		}
		owner := strings.TrimSpace(strings.ToLower(email))
		if owner == "" {
			return errors.New("public runtime owner unavailable")
		}
		hash := core.HashToken(owner)
		result, err := tx.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
            (account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
            VALUES (?,?,?,?,0,0,?) ON CONFLICT(account_id,endpoint) DO UPDATE SET
            runtime_id=excluded.runtime_id,owner_hash=excluded.owner_hash,released=0,pending_create=0,updated_at=excluded.updated_at
            WHERE colab_public_runtime_links.released=1 OR
                (colab_public_runtime_links.runtime_id=excluded.runtime_id AND colab_public_runtime_links.owner_hash=excluded.owner_hash)`,
			accountID, endpoint, runtimeID, hash, core.UTCNowISO())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("public runtime identity conflicts with an existing unverified runtime")
		}
		// The ID now has a durable actual endpoint. No anonymous creation
		// remains for that identity after allocation/recovery.
		if _, err := tx.ExecContext(ctx, "UPDATE colab_public_runtime_links SET pending_create=0 WHERE account_id=? AND runtime_id=? AND owner_hash=?", accountID, runtimeID, hash); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// readPublicRuntimeIdentity distinguishes missing from released mappings and
// from unavailable/changed-owner evidence. Never fall back on a DB error.
func (b *colabRuntimeBridge) readPublicRuntimeIdentity(ctx context.Context, accountID, endpoint string) (runtimeID string, found, released bool, err error) {
	if b == nil || b.store == nil || b.store.SQL == nil {
		return "", false, false, errors.New("public runtime identity store unavailable")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	var ownerHash, email string
	var releasedInt int
	err = b.store.SQL.QueryRowContext(ctx, `SELECT l.runtime_id,l.owner_hash,l.released,a.email
        FROM colab_public_runtime_links l JOIN accounts a ON a.id=l.account_id
        WHERE l.account_id=? AND l.endpoint=?`, accountID, endpoint).Scan(&runtimeID, &ownerHash, &releasedInt, &email)
	released = releasedInt != 0
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, false, nil
	}
	if err != nil {
		return "", false, false, err
	}
	if ownerHash != core.HashToken(strings.TrimSpace(strings.ToLower(email))) {
		return "", true, released, errors.New("public runtime identity owner changed")
	}
	return runtimeID, true, released, nil
}

// Retire only the ID actually verified absent, never a replacement allocated
// during an old deletion. Backfill a tombstone for sidecar-only legacy links.
func (b *colabRuntimeBridge) retirePublicRuntimeIdentity(ctx context.Context, accountID, endpoint, expectedID string) error {
	if expectedID == "" {
		return nil
	}
	if b == nil || b.store == nil || b.store.SQL == nil {
		return errors.New("public runtime identity store unavailable")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return db.RunWithRetry(ctx, 3, func() error {
		tx, err := b.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var email string
		q := "SELECT email FROM accounts WHERE id=?"
		if b.store.Dialect == db.DialectPostgres {
			q += " FOR UPDATE"
		}
		if err = tx.QueryRowContext(ctx, q, accountID).Scan(&email); err != nil {
			return err
		}
		owner := strings.ToLower(strings.TrimSpace(email))
		if owner == "" {
			return errors.New("public runtime owner unavailable")
		}
		if _, err = tx.ExecContext(ctx, `INSERT INTO colab_public_runtime_links
            (account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
            VALUES (?,?,?,?,1,0,?) ON CONFLICT(account_id,endpoint) DO UPDATE SET released=1,pending_create=0,updated_at=excluded.updated_at
            WHERE colab_public_runtime_links.runtime_id=excluded.runtime_id AND colab_public_runtime_links.owner_hash=excluded.owner_hash`,
			accountID, endpoint, expectedID, core.HashToken(owner), core.UTCNowISO()); err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, "UPDATE colab_public_runtime_links SET released=1,pending_create=0 WHERE account_id=? AND runtime_id=? AND owner_hash=?", accountID, expectedID, core.HashToken(owner)); err != nil {
			return err
		}
		return tx.Commit()
	})
}

func (b *colabRuntimeBridge) lookupPublicRuntimeIDChecked(ctx context.Context, accountID, endpoint string) (string, error) {
	acc, ep := strings.TrimSpace(accountID), strings.TrimSpace(endpoint)
	if acc == "" || ep == "" {
		return "", nil
	}
	id, found, released, err := b.readPublicRuntimeIdentity(ctx, acc, ep)
	if err != nil {
		return "", fmt.Errorf("%w: public runtime identity lookup: %w", colab.ErrRuntimeCleanupUnconfirmed, err)
	}
	if found {
		if released {
			if strings.HasPrefix(ep, "nexus-") {
				return ep, nil
			}
			return "", nil
		}
		return id, nil
	}
	// Backward compatibility for allocations made before the DB mapping.
	// Read the existing disk sidecar under its lock. A broken mapping is
	// uncertainty, not evidence that an endpoint was only a legacy runtime.
	if strings.HasPrefix(ep, "nexus-") {
		return ep, nil
	}
	if b.accounts == nil {
		return "", fmt.Errorf("%w: account service unavailable", colab.ErrRuntimeCleanupUnconfirmed)
	}
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	dir, dirErr := b.accounts.NativeCLIProfile(lookupCtx, acc)
	if dirErr != nil {
		return "", fmt.Errorf("%w: cannot locate CLI runtime identity directory: %w", colab.ErrRuntimeCleanupUnconfirmed, dirErr)
	}
	if strings.TrimSpace(dir) == "" {
		return "", nil
	}
	var rtID string
	if err := colab.WithPublicRuntimeSidecarLock(dir, func() error {
		doc, ok := readPublicRuntimeSidecarMapLocked(filepath.Join(dir, cliPublicRuntimesSidecarName))
		if !ok {
			return errors.New("existing public runtime sidecar unreadable")
		}
		rtID = strings.TrimSpace(doc[ep])
		return nil
	}); err != nil {
		return "", fmt.Errorf("%w: public runtime sidecar lookup: %w", colab.ErrRuntimeCleanupUnconfirmed, err)
	}
	// Persist the exact mapping before depending on it for release. The
	// source could disappear on account directory moves or after restart.
	if rtID != "" {
		if err := b.persistPublicRuntimeIdentity(ctx, acc, ep, rtID); err != nil {
			return "", fmt.Errorf("%w: cannot persist legacy public runtime identity: %w", colab.ErrRuntimeCleanupUnconfirmed, err)
		}
	}
	return rtID, nil
}

// Public-create intent gate must be durable BEFORE the provider POST,
// including finite tasks which do not maintain a review checkpoint. A lost
// receipt leaves pending_create=1; future tasks cannot use the account.
func (b *colabRuntimeBridge) setPublicCreateIntent(ctx context.Context, accountID, runtimeID string, pending bool) error {
	if !pending {
		return b.retirePublicRuntimeIdentity(ctx, accountID, runtimeID, runtimeID)
	}
	if b == nil || b.store == nil || b.store.SQL == nil {
		return errors.New("public create intent store unavailable")
	}
	if !strings.HasPrefix(runtimeID, "nexus-") || strings.TrimSpace(accountID) == "" {
		return errors.New("invalid public create intent")
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	return db.RunWithRetry(ctx, 3, func() error {
		tx, err := b.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var email string
		q := "SELECT email FROM accounts WHERE id=?"
		if b.store.Dialect == db.DialectPostgres {
			q += " FOR UPDATE"
		}
		if err = tx.QueryRowContext(ctx, q, accountID).Scan(&email); err != nil {
			return err
		}
		owner := strings.TrimSpace(strings.ToLower(email))
		if owner == "" {
			return errors.New("public create owner unavailable")
		}
		hash := core.HashToken(owner)
		// At most one unresolved public POST per account. The account row
		// lock serializes writers across processes; SQLite retries its
		// snapshot contention. Other accounts and legacy channels can race.
		var alreadyPending bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM colab_public_runtime_links WHERE account_id=? AND pending_create=1 AND runtime_id<>?)", accountID, runtimeID).Scan(&alreadyPending); err != nil {
			return err
		}
		if alreadyPending {
			return colab.ErrAllocationClaimBusy
		}
		result, err := tx.ExecContext(ctx, `INSERT INTO colab_public_runtime_links(account_id,endpoint,runtime_id,owner_hash,released,pending_create,updated_at)
            VALUES (?,?,?,?,0,1,?) ON CONFLICT(account_id,endpoint) DO UPDATE SET updated_at=excluded.updated_at
            WHERE colab_public_runtime_links.runtime_id=excluded.runtime_id AND colab_public_runtime_links.owner_hash=excluded.owner_hash AND colab_public_runtime_links.pending_create=1 AND colab_public_runtime_links.released=0`,
			accountID, runtimeID, runtimeID, hash, core.UTCNowISO())
		if err != nil {
			return err
		}
		n, err := result.RowsAffected()
		if err != nil {
			return err
		}
		if n != 1 {
			return errors.New("public create runtime ID already in use")
		}
		return tx.Commit()
	})
}

// PersistPublicRuntimeMapping 满足 pool.PublicIntentVerifier：确认公开创建意向已对应真实在池或新纳管端点，持久化映射并清零 pending_create。
func (b *colabRuntimeBridge) PersistPublicRuntimeMapping(ctx context.Context, accountID, endpoint, runtimeID string) error {
	return b.persistPublicRuntimeIdentity(ctx, strings.TrimSpace(accountID), strings.TrimSpace(endpoint), strings.TrimSpace(runtimeID))
}

// RetirePublicRuntimeIntent 满足 pool.PublicIntentVerifier：在满宽限窗且连续结构化 404 确认无云端实例后，将公开创建意向标记为已退场（pending_create=0, released=1）。
func (b *colabRuntimeBridge) RetirePublicRuntimeIntent(ctx context.Context, accountID, endpoint, runtimeID string) error {
	return b.retirePublicRuntimeIdentity(ctx, strings.TrimSpace(accountID), strings.TrimSpace(endpoint), strings.TrimSpace(runtimeID))
}
