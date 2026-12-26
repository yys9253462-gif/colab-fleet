package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type accountSource struct {
	client                           ColabAPI
	access, profileDir, quotaProject string
	publicV1Beta                     bool
}

func (a accountSource) closeIdle() {
	closeIdleIfSupported(a.client)
}

// 余额同步和权益更新共用原有的身份校验、账号环境及代理选择。
func (s *Service) accountSource(ctx context.Context, accountID, email string, verifyOwner bool) (accountSource, error) {
	profileDir, err := s.NativeCLIProfile(ctx, accountID)
	if err != nil {
		return accountSource{}, err
	}
	var colabClient ColabAPI
	var accessToken, proxyPlain, quotaProject string
	var publicV1Beta bool
	if profileDir != "" {
		// CLI 账号的身份核验、用量与会话同步与运行期调用保持同一出口，避免同一谷歌账号在服务器真实 IP 与代理 IP 间来回切换。
		var egress string
		if egress, err = s.accountEgressProxy(ctx, accountID); err == nil {
			quotaProject, _, _ = s.ResolveAccountQuotaProject(ctx, accountID)
			colabClient, err = s.cliSyncProviderWithQuota(ctx, profileDir, email, egress, quotaProject)
		}
	} else {
		accessToken, proxyPlain, publicV1Beta, err = s.EnsureAccountAccess(ctx, accountID)
		if err == nil {
			if strings.TrimSpace(proxyPlain) == "" {
				proxyPlain, err = s.resolveSystemDefaultProxy(ctx)
			}
			if err == nil && verifyOwner {
				// 登记邮箱变更后，旧授权可能仍有效。只在正式重授权或重新验证同一邮箱后更新。
				oauth, e := s.oauthFactory(s.resolveOAuthConfig(ctx), proxyPlain)
				if e != nil {
					return accountSource{}, fmt.Errorf("%w：无法验证当前登记邮箱，请重新授权", ErrConflict)
				}
				defer closeIdleIfSupported(oauth)
				check, done := context.WithTimeout(ctx, 6*time.Second)
				id, e := oauth.FetchUserInfo(check, accessToken)
				done()
				if e != nil || id == nil || !id.VerifiedEmail || !strings.EqualFold(strings.TrimSpace(id.Email), strings.TrimSpace(email)) {
					return accountSource{}, fmt.Errorf("%w：当前授权与登记邮箱尚未核对一致，请重新授权", ErrConflict)
				}
			}
			if err == nil {
				colabClient, err = s.colabFactory(proxyPlain, publicV1Beta)
			}
		}
	}
	if err != nil {
		return accountSource{}, err
	}

	return accountSource{client: colabClient, access: accessToken, profileDir: profileDir, quotaProject: quotaProject, publicV1Beta: publicV1Beta}, nil
}

// 闲置账号不做常规账单对账，也需要在升级后获得首份资格。这里不扫描实例、不改余额、不触发计费。
func (s *Service) StartEntitlementRefresh(ctx context.Context) {
	timer := time.NewTimer(20 * time.Second)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			if err := s.refreshDueEntitlements(ctx); err != nil && ctx.Err() == nil {
				// 仅记录失败类别，不记录授权信息或命令输出。
				slog.Warn("账号权益定期检查暂未完成，将在下一轮重试")
			}
			timer.Reset(5 * time.Minute)
		}
	}
}

func (s *Service) refreshDueEntitlements(ctx context.Context) error {
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.settings.Mode)
	if err != nil || mode != core.ModeLive {
		return err
	}
	if s.lock != nil {
		release, ok, err := bus.TryLockRenewing(ctx, s.lock, "accounts:entitlements", time.Minute, 30*time.Minute)
		if err != nil || !ok {
			return err
		}
		defer release()
	}
	globalQuota := s.resolveGlobalAsyncQuotaProject(ctx, s.store.Reader())
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id,colab_entitlements,COALESCE(cli_profile_dir,''),`+publicAccountBindingSQL+` FROM accounts WHERE status='active' AND role IN ('compute','hybrid')
 AND (COALESCE(credentials_encrypted,'')<>'' OR `+ManagedCLIAccountSQL+`)
 ORDER BY created_at,id`)
	if err != nil {
		return err
	}
	var ids []string
	now := s.now()
	for rows.Next() {
		var id, raw, cliDir string
		var publicBinding bool
		if err := rows.Scan(&id, &raw, &cliDir, &publicBinding); err != nil {
			rows.Close()
			return err
		}
		c := decodeEntitlements(raw)
		activeQuota := ""
		if strings.TrimSpace(cliDir) != "" && !publicBinding {
			activeQuota, _, _ = resolveAsyncQuotaEffective(c, globalQuota)
		}
		if c.refreshDueForProject(now, activeQuota) {
			ids = append(ids, id)
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range ids {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		call, stop := context.WithTimeout(ctx, s.perAccountTimeout)
		err := s.refreshEntitlement(call, id)
		stop()
		if err != nil && !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			slog.Warn("账号权益刷新未完成，请在账号页查看最近一次同步状态")
		}
	}
	return s.backfillPlans(ctx)
}

func (s *Service) refreshEntitlement(ctx context.Context, id string) error {
	return s.refreshAccountRights(ctx, id, false)
}

// RefreshRacerPermissions 供不限轮数抢卡在等待时补查。沿用账号锁和既有出口，
// 跳过定期刷新间隔，仅取用量和硬件，不请求额外的订阅信息或处理会话清单。
func (s *Service) RefreshRacerPermissions(ctx context.Context, id string) error {
	call, cancel := context.WithTimeout(ctx, s.perAccountTimeout)
	defer cancel()
	return s.refreshAccountRights(call, id, true)
}

func (s *Service) refreshAccountRights(ctx context.Context, id string, waiting bool) error {
	unlock, err := s.lockAccountSync(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.settings.Mode)
	if err != nil || mode != core.ModeLive {
		return err
	}
	var email, raw string
	var revision int64
	err = s.store.Reader().QueryRowContext(ctx, `SELECT email,colab_entitlements,sync_revision FROM accounts WHERE id=? AND status='active' AND role IN ('compute','hybrid')
 AND (cooldown_until IS NULL OR cooldown_until<=?)`, id, formatISOUTC(s.now())).Scan(&email, &raw, &revision)
	if err != nil {
		return err
	}
	cache := decodeEntitlements(raw)
	activeQuota, _, _ := s.ResolveAccountQuotaProject(ctx, id)
	if !waiting && !cache.refreshDueForProject(s.now(), activeQuota) {
		return nil
	}
	probe := !waiting && cache.subscriptionDueForProject(s.now(), activeQuota)
	source, err := s.accountSource(ctx, id, email, cache.VerifyOwner)
	if err == nil {
		defer source.closeIdle()
	}
	var info *colab.CCUInfo
	if err == nil {
		if probe {
			ctx = colab.WithSubscriptionProbe(ctx)
		}
		info, err = source.client.GetCCUInfo(ctx, source.access)
	}
	if errors.Is(ctx.Err(), context.Canceled) {
		return ctx.Err()
	}
	if err != nil {
		if waiting {
			return err
		}
		info = nil
	}
	usedQuota := source.quotaProject
	if usedQuota == "" {
		usedQuota = activeQuota
	}
	value := s.observeEntitlementsWithQuotaProject(ctx, id, cache, info, s.now(), probe, usedQuota)
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer cancel()
	err = db.RunWithRetry(writeCtx, 3, func() error {
		for attempt := 0; attempt < 5; attempt++ {
			tx, txErr := s.store.SQL.BeginTx(writeCtx, nil)
			if txErr != nil {
				return txErr
			}
			var curRaw, curStatus, curEmail string
			var curRev int64
			q := `SELECT colab_entitlements, sync_revision, status, email FROM accounts WHERE id=?`
			if s.store.Dialect == db.DialectPostgres {
				q += ` FOR UPDATE`
			}
			scanErr := tx.QueryRowContext(writeCtx, q, id).Scan(&curRaw, &curRev, &curStatus, &curEmail)
			if errors.Is(scanErr, sql.ErrNoRows) {
				_ = tx.Rollback()
				return nil
			}
			if scanErr != nil {
				_ = tx.Rollback()
				return scanErr
			}
			if curRev != revision || curStatus != "active" || curEmail != email {
				_ = tx.Rollback()
				return nil
			}
			merged, ok := mergeObservedEntitlements(raw, curRaw, value, probe)
			if !ok {
				_ = tx.Rollback()
				return nil
			}
			res, execErr := tx.ExecContext(writeCtx, `UPDATE accounts SET colab_entitlements=? WHERE id=? AND sync_revision=? AND colab_entitlements=? AND status='active' AND email=?`, merged, id, revision, curRaw, email)
			if execErr != nil {
				_ = tx.Rollback()
				return execErr
			}
			affected, affErr := res.RowsAffected()
			if affErr != nil {
				_ = tx.Rollback()
				return affErr
			}
			if affected == 0 {
				_ = tx.Rollback()
				continue
			}
			return tx.Commit()
		}
		return nil
	})
	if err != nil {
		return err
	}
	if !waiting && info != nil && source.profileDir != "" {
		s.maybeSilentEnsureAsyncQuota(ctx, id)
	}
	return nil
}
