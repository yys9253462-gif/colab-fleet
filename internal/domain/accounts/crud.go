// 包 accounts 实现账号的新建与局部更新（含独立出口代理与 OAuth 凭据加密落盘）。
package accounts

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// CreateAccount 创建新账号并自动加密托管凭据与独立出口代理。
func (s *Service) CreateAccount(ctx context.Context, input AccountCreateInput, actor string) (*AccountOut, error) {
	return s.createAccount(ctx, input, actor, nil, nil)
}

func (s *Service) createAccount(ctx context.Context, input AccountCreateInput, actor string, binding *oauthBinding, registration *cliRegistration) (*AccountOut, error) {
	alias, err := sanitizeAlias(input.Alias)
	if err != nil {
		return nil, err
	}
	email, err := sanitizeEmail(input.Email)
	if err != nil {
		return nil, err
	}
	tier, err := normalizeTier(input.Tier)
	if err != nil {
		return nil, err
	}
	role, err := normalizeRole(input.Role)
	if err != nil {
		return nil, err
	}
	note, err := sanitizeNote(input.Note)
	if err != nil {
		return nil, err
	}
	if input.CUBalance < 0 || input.CUBalance > MaxSingleBatchGrantedCU || math.IsNaN(input.CUBalance) || math.IsInf(input.CUBalance, 0) {
		return nil, fmt.Errorf("%w：初始计算单元余额须在 0 至 1000000 之间", ErrInvalidInput)
	}

	var cleanProxy, proxyEnc string
	var proxyMasked sql.NullString
	if input.ProxyURL != nil {
		cleanProxy, err = validateProxyURL(*input.ProxyURL)
		if err != nil {
			return nil, err
		}
		if cleanProxy != "" {
			proxyEnc, err = s.vault.Encrypt(cleanProxy)
			if err != nil {
				return nil, fmt.Errorf("加密账号代理配置失败: %w", err)
			}
			proxyMasked = sql.NullString{String: MaskProxyURL(cleanProxy), Valid: true}
		}
	}

	credsEnc := ""
	if len(input.CredentialsJSON) > 0 {
		credsEnc, err = s.vault.EncryptJSON(input.CredentialsJSON)
		if err != nil {
			return nil, fmt.Errorf("加密账号开放授权凭据失败: %w", err)
		}
	}

	accID := "acc-" + uuid.NewString()[:10]
	now := s.now()
	nowISO := formatISOUTC(now)
	initCU := round4(input.CUBalance)

	var created *AccountOut
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		if err := s.lockEmailRegistration(ctx, tx, email); err != nil {
			return err
		}
		if binding != nil && binding.web != nil {
			if err := s.claimWebRegistration(ctx, tx, binding, formatISOUTC(s.now())); err != nil {
				return err
			}
		}
		if registration != nil {
			if core.ResolveRuntimeMode(ctx, tx, s.settings.Mode) != core.ModeLive {
				return fmt.Errorf("%w：运行模式已改变", ErrConflict)
			}
			existingID, err := registration.claim(ctx, tx, email, formatISOUTC(s.now()))
			if err != nil {
				return err
			}
			if existingID != "" {
				if binding != nil && binding.web != nil {
					var conflict bool
					// 历史或导入绑定行可能缺少 google_subject_hash（NULL 或空串），仅在已有非空主体哈希且不一致时拦截。
					err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM google_account_bindings WHERE account_id=? AND (mode<>? OR (COALESCE(google_subject_hash,'')<>'' AND google_subject_hash<>?)))`, existingID, string(binding.mode), binding.subjectHash()).Scan(&conflict)
					if err != nil {
						return err
					}
					if conflict {
						return fmt.Errorf("%w：同邮箱已有不同身份来源的记录", ErrConflict)
					}
					if _, err := tx.ExecContext(ctx, "UPDATE oauth_pkce_sessions SET web_result='already_registered',consumed=1 WHERE session_id=?", binding.sessionID); err != nil {
						return err
					}
				}
				item, err := s.readAccountView(ctx, tx, existingID, now, false)
				if err != nil {
					return err
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				created = item
				return nil
			}
		} else {
			if binding == nil && strings.TrimSpace(email) != "" {
				var dupExists bool
				if err := tx.QueryRowContext(
					ctx,
					`SELECT EXISTS(
						SELECT 1 FROM accounts WHERE LOWER(TRIM(email))=LOWER(TRIM(?))
						UNION ALL
						SELECT 1 FROM google_account_bindings WHERE email_key=LOWER(TRIM(?))
					)`,
					email, email,
				).Scan(&dupExists); err != nil {
					return err
				}
				if dupExists {
					return fmt.Errorf("%w：邮箱「%s」已存在，请勿重复创建账号", ErrConflict, MaskEmail(email))
				}
			} else {
				var alreadyCLI bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM accounts WHERE LOWER(TRIM(email))=LOWER(TRIM(?)) AND `+ManagedCLIAccountSQL+")", email).Scan(&alreadyCLI); err != nil {
					return err
				}
				if alreadyCLI && (binding == nil || binding.targetID == "") {
					return fmt.Errorf("%w：此邮箱已有官方 CLI 账号", ErrConflict)
				}
			}
		}
		if binding != nil {
			if input.CredentialsJSON["mode"] != string(core.ResolveRuntimeMode(ctx, tx, s.settings.Mode)) {
				return fmt.Errorf("%w：运行模式已改变，请重新发起授权", ErrPKCEInvalid)
			}
			// 与账号、余额批次一起提交。任一写入失败时，这次绑定也随事务回滚。
			claim, err := tx.ExecContext(ctx, `UPDATE oauth_pkce_sessions SET consumed=1 WHERE session_id=? AND consumed=0 AND expires_at>?`, binding.sessionID, formatISOUTC(s.now()))
			if err != nil {
				return err
			}
			affected, err := claim.RowsAffected()
			if err != nil {
				return err
			}
			if affected != 1 {
				return fmt.Errorf("%w：该开放授权会话已被使用或已过期", ErrPKCEInvalid)
			}
			if err := s.checkOAuthIdentity(ctx, tx, binding, email, role); err != nil {
				return err
			}
			if binding.targetID != "" {
				if err := binding.register(ctx, tx, binding.targetID, email); err != nil {
					return err
				}
				var curRights string
				if err := tx.QueryRowContext(ctx, `SELECT colab_entitlements FROM accounts WHERE id=?`+s.accountWriteLock(), binding.targetID).Scan(&curRights); err != nil {
					return err
				}
				retainedRights := preserveAsyncQuotaOnReauthorize(curRights)
				if _, err := tx.ExecContext(
					ctx,
					`UPDATE accounts
					 SET credentials_encrypted=?,colab_entitlements=?,
					     sync_revision=sync_revision+1,sync_applied_revision=sync_revision+1,
					     last_error=NULL,
					     status=CASE WHEN status='expired' THEN 'active' ELSE status END,
					     updated_at=?
					 WHERE id=?`,
					credsEnc, retainedRights, nowISO, binding.targetID,
				); err != nil {
					return err
				}
				item, err := s.readAccountView(ctx, tx, binding.targetID, now, false)
				if err != nil {
					return err
				}
				auditActor := strings.TrimSpace(actor)
				if auditActor == "" {
					auditActor = "admin"
				}
				// 与邮箱变更审计一致：在重授权事务提交前原子写入截断边界，采用固定 9 位小数 UTC 保证字典序单调。
				if _, err := tx.ExecContext(
					ctx,
					`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
					 VALUES (?, ?, 'account.reauthorize', ?, 'ok', ?, '{}', ?)`,
					"aud-"+uuid.NewString(), auditActor, binding.targetID,
					fmt.Sprintf("原账号「%s」重新授权", item.Alias),
					s.now().UTC().Format("2006-01-02T15:04:05.000000000Z"),
				); err != nil {
					return err
				}
				if err := tx.Commit(); err != nil {
					return err
				}
				created = item
				return nil
			}
		}

		boundStorage, bindErr := s.validateStorageBindingTx(ctx, tx, input.StorageAccountID, accID)
		if bindErr != nil {
			return bindErr
		}

		if _, execErr := tx.ExecContext(
			ctx,
			`INSERT INTO accounts (
				id, alias, email, tier, role, storage_account_id, status, note,
				proxy_encrypted, proxy_url_masked, credentials_encrypted,
				cu_balance, cu_total_granted, burn_rate_per_hour, created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, 'active', ?, ?, ?, ?, ?, ?, 0.0, ?, ?)`,
			accID, alias, email, tier, role, stringPtrToNull(boundStorage), note,
			proxyEnc, proxyMasked, credsEnc,
			initCU, initCU, nowISO, nowISO,
		); execErr != nil {
			return execErr
		}
		if binding != nil {
			if err := binding.register(ctx, tx, accID, email); err != nil {
				return err
			}
		}

		if initCU > 0 {
			if _, execErr := tx.ExecContext(
				ctx,
				`INSERT INTO cu_batches (id, account_id, granted_cu, remaining_cu, granted_at, expires_at, note, expiry_confirmed)
				 VALUES (?, ?, ?, ?, ?, ?, ?, 1)`,
				"batch-"+uuid.NewString()[:10], accID, initCU, initCU, nowISO, formatISOUTC(now.AddDate(0, 0, 90)), "账号初始余额批次",
			); execErr != nil {
				return execErr
			}
		}

		if registration != nil {
			if _, err := tx.ExecContext(ctx, "UPDATE accounts SET cli_profile_dir=? WHERE id=?", registration.id, accID); err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, "UPDATE cli_account_environments SET result_status='registered',account_id=? WHERE id=?", accID, registration.id); err != nil {
				return err
			}
		}
		item, qErr := s.readAccountView(ctx, tx, accID, now, true)
		if qErr != nil {
			return qErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return commitErr
		}
		created = item
		return nil
	})
	if err != nil {
		return nil, err
	}

	if binding != nil && binding.targetID != "" {
		s.notifyAccountMutated(created.ID)
	} else if created.ID == accID {
		if initCU > 0 {
			s.notifyBatchesChanged()
		}
		s.writeAuditLog(ctx, actor, "account.create", accID, "ok", fmt.Sprintf("新建账号「%s」（%s）", alias, MaskEmail(email)), nil)
	}
	return created, nil
}

// PostgreSQL 在读取账号旧值时锁定该行；SQLite 写事务已由单写连接串行化。
func (s *Service) accountWriteLock() string {
	if s.store.Dialect == db.DialectPostgres {
		return " FOR NO KEY UPDATE OF accounts"
	}
	return ""
}

// UpdateAccount 局部更新指定账号的配置、状态、独立代理或加密凭据。
func (s *Service) UpdateAccount(ctx context.Context, accountID string, input AccountUpdateInput, actor string) (*AccountOut, error) {
	now := s.now()
	nowISO := formatISOUTC(now)

	var updated *AccountOut
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		// 原生授权也是先按邮箱登记，再写账号。各入口保持相同的取锁顺序。
		if input.Email != nil {
			if err := s.lockEmailRegistration(ctx, tx, strings.TrimSpace(*input.Email)); err != nil {
				return err
			}
		}
		var alias, email, tier, role, status, note, proxyEnc, credsEnc, plan string
		var cliManaged, oauthBound bool
		var syncRevision, syncAppliedRevision int64
		var storageID, proxyMasked, cooldownUntil sql.NullString
		scanErr := tx.QueryRowContext(
			ctx,
			`SELECT alias, email, tier, role, storage_account_id, status, note,
			        proxy_encrypted, proxy_url_masked, credentials_encrypted, cooldown_until,
			        sync_revision, sync_applied_revision, google_ai_plan, `+ManagedCLIAccountSQL+`,
			        EXISTS(SELECT 1 FROM google_account_bindings b WHERE b.account_id = accounts.id)
			 FROM accounts WHERE id = ?`+s.accountWriteLock(),
			accountID,
		).Scan(&alias, &email, &tier, &role, &storageID, &status, &note, &proxyEnc, &proxyMasked, &credsEnc, &cooldownUntil, &syncRevision, &syncAppliedRevision, &plan, &cliManaged, &oauthBound)
		if errors.Is(scanErr, sql.ErrNoRows) {
			return ErrNotFound
		}
		if scanErr != nil {
			return scanErr
		}
		emailChanged := input.Email != nil && !strings.EqualFold(strings.TrimSpace(*input.Email), strings.TrimSpace(email))
		if emailChanged || len(input.CredentialsJSON) > 0 {
			if err := checkPendingPublicCreateTx(ctx, tx, accountID); err != nil {
				return err
			}
		}
		if cliManaged && (len(input.CredentialsJSON) > 0 || emailChanged) {
			return fmt.Errorf("%w：CLI 账号身份由原生授权环境管理", ErrConflict)
		}
		if oauthBound && (emailChanged || len(input.CredentialsJSON) > 0) {
			return fmt.Errorf("%w：已绑定 Google 开放授权身份的账号不支持直接修改邮箱或凭据，请重新授权或重建账号", ErrConflict)
		}

		if input.Alias != nil {
			v, err := sanitizeAlias(*input.Alias)
			if err != nil {
				return err
			}
			alias = v
		}
		if input.Email != nil {
			v, err := sanitizeEmail(*input.Email)
			if err != nil {
				return err
			}
			var duplicate bool
			if err := tx.QueryRowContext(
				ctx,
				`SELECT EXISTS(
					SELECT 1 FROM accounts WHERE id<>? AND LOWER(TRIM(email))=LOWER(TRIM(?))
					UNION ALL
					SELECT 1 FROM google_account_bindings WHERE account_id<>? AND email_key=LOWER(TRIM(?))
				)`,
				accountID, v, accountID, v,
			).Scan(&duplicate); err != nil {
				return err
			}
			if duplicate {
				return fmt.Errorf("%w：邮箱「%s」已被其他账号使用，请勿重复配置", ErrConflict, MaskEmail(v))
			}
			email = v
		}
		if emailChanged {
			plan = ""
		}
		if input.GoogleAIPlan != nil {
			v, err := normalizePlan(*input.GoogleAIPlan)
			if err != nil {
				return err
			}
			plan = v
		}
		if input.Tier != nil {
			v, err := normalizeTier(*input.Tier)
			if err != nil {
				return err
			}
			tier = v
		}
		if input.Role != nil {
			v, err := normalizeRole(*input.Role)
			if err != nil {
				return err
			}
			if v == "compute" && role != "compute" {
				var used bool
				if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM accounts WHERE storage_account_id=?)", accountID).Scan(&used); err != nil {
					return err
				}
				if used {
					return fmt.Errorf("%w：请先解除其他账号对此存储号的绑定", ErrConflict)
				}
			}
			if v == "storage" && role != "storage" {
				if err := checkActiveCloudCardsTx(ctx, tx, accountID, alias, "改为纯存储角色"); err != nil {
					return err
				}
				mode, modeErr := core.ReadRuntimeMode(ctx, tx, s.settings.Mode)
				if modeErr != nil {
					return modeErr
				}
				if err := checkComputeReferencesTx(ctx, tx, accountID, mode, status == "active", "改为纯存储角色"); err != nil {
					return err
				}
			}
			role = v
		}
		if input.Status != nil {
			v, err := normalizeStatus(*input.Status)
			if err != nil {
				return err
			}
			status = v
			// 手工将账号状态恢复为活跃时同步清除未到期的限流冷却截止时间，避免库中留下 active + 未来冷却的矛盾状态。
			if status == "active" {
				cooldownUntil = sql.NullString{}
			}
		}
		if input.Note != nil {
			v, err := sanitizeNote(*input.Note)
			if err != nil {
				return err
			}
			note = v
		}
		if input.StorageAccountID != nil {
			bound, err := s.validateStorageBindingTx(ctx, tx, input.StorageAccountID, accountID)
			if err != nil {
				return err
			}
			storageID = stringPtrToNull(bound)
		}
		if input.ClearProxy != nil && *input.ClearProxy {
			proxyEnc = ""
			proxyMasked = sql.NullString{}
		} else if input.ProxyURL != nil {
			cleanProxy, err := validateProxyURL(*input.ProxyURL)
			if err != nil {
				return err
			}
			if cleanProxy == "" {
				proxyEnc = ""
				proxyMasked = sql.NullString{}
			} else {
				enc, encErr := s.vault.Encrypt(cleanProxy)
				if encErr != nil {
					return encErr
				}
				proxyEnc = enc
				proxyMasked = sql.NullString{String: MaskProxyURL(cleanProxy), Valid: true}
			}
		}
		if len(input.CredentialsJSON) > 0 {
			enc, encErr := s.vault.EncryptJSON(input.CredentialsJSON)
			if encErr != nil {
				return encErr
			}
			credsEnc = enc
		}
		if input.ClearCooldown != nil && *input.ClearCooldown {
			cooldownUntil = sql.NullString{}
			if status == "cooldown" {
				status = "active"
			}
		}

		// 换绑邮箱或覆写凭据时推进同步版本号与应用版本号，令所有在途旧同步、旧错误和旧清单缺口回写自然失效。
		if emailChanged || len(input.CredentialsJSON) > 0 {
			nextRev := max(syncRevision, syncAppliedRevision) + 1
			syncRevision = nextRev
			syncAppliedRevision = nextRev
		}

		if _, execErr := tx.ExecContext(
			ctx,
			`UPDATE accounts
			 SET alias = ?, email = ?, tier = ?, role = ?, storage_account_id = ?, status = ?, note = ?,
			     proxy_encrypted = ?, proxy_url_masked = ?, credentials_encrypted = ?, cooldown_until = ?,
			     sync_revision = ?, sync_applied_revision = ?, updated_at = ?,google_ai_plan=?,
 colab_entitlements=CASE WHEN ? THEN '{"verify_owner":true}' ELSE colab_entitlements END
			 WHERE id = ?`,
			alias, email, tier, role, storageID, status, note,
			proxyEnc, proxyMasked, credsEnc, cooldownUntil, syncRevision, syncAppliedRevision, nowISO, plan, emailChanged || len(input.CredentialsJSON) > 0, accountID,
		); execErr != nil {
			return execErr
		}

		if emailChanged {
			auditActor := strings.TrimSpace(actor)
			if auditActor == "" {
				auditActor = "admin"
			}
			// 老版未定位提示未保存原身份。变更与登记同时提交，不回写旧审计，也不记录邮箱；
			// 采用固定 9 位小数 UTC 时间保证同秒整秒与小数秒在降序查询中的字典序严格单调。
			if _, err := tx.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,detail,created_at)
 VALUES(?,?,'account.registered_email_changed',?,'ok','登记邮箱已变更，原身份未定位实例需人工核对',?)`, "aud-"+uuid.NewString(), auditActor, accountID, s.now().UTC().Format("2006-01-02T15:04:05.000000000Z")); err != nil {
				return err
			}
			// 仅在管理员明确变更登记邮箱时允许改写已有身份（含待复核停机云端卡）。拒绝时回滚同一事务中的账号更新。
			const activeCloud = "account_id=? AND mode='live' AND source_type='colab' AND (status IN ('running','warm','orphan') OR (status='stopped' AND verified_stopped=0))"
			if !input.ConfirmNodeOwnerChange {
				var bound bool
				if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE "+activeCloud+")", accountID).Scan(&bound); err != nil {
					return err
				}
				if bound {
					return fmt.Errorf("%w：请先核对原邮箱的云端会话，并确认修改关联显卡的登记身份", ErrConflict)
				}
			} else {
				hash := core.HashToken(strings.ToLower(strings.TrimSpace(email)))
				if _, err := tx.ExecContext(ctx, "UPDATE pool_nodes SET account_owner_hash=?,updated_at=? WHERE "+activeCloud, hash, nowISO, accountID); err != nil {
					return err
				}
			}
		}
		item, qErr := s.readAccountView(ctx, tx, accountID, now, true)
		if qErr != nil {
			return qErr
		}
		if commitErr := tx.Commit(); commitErr != nil {
			return commitErr
		}
		updated = item
		return nil
	})
	if err != nil {
		return nil, err
	}

	s.notifyAccountMutated(accountID)
	s.writeAuditLog(ctx, actor, "account.update", accountID, "ok", fmt.Sprintf("更新账号「%s」配置（状态：%s）", updated.Alias, updated.Status), nil)
	return updated, nil
}

// ClearCooldown 立即清除指定账号的限流冷却状态并恢复可用。
func (s *Service) ClearCooldown(ctx context.Context, accountID, actor string) error {
	cleanID := strings.TrimSpace(accountID)
	nowISO := formatISOUTC(s.now())
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(
			ctx,
			`UPDATE accounts
			 SET cooldown_until = NULL,
			     status = CASE WHEN status = 'cooldown' THEN 'active' ELSE status END,
			     updated_at = ?
			 WHERE id = ?`,
			nowISO, cleanID,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrNotFound
	}
	s.writeAuditLog(ctx, actor, "account.cooldown_cleared", cleanID, "ok", "已人工清除单账号限流冷却状态", nil)
	return nil
}

// ClearAllCooldowns 一键清除全池处于限流冷却或带冷却截止时间的账号状态。
func (s *Service) ClearAllCooldowns(ctx context.Context, actor string) (int64, error) {
	nowISO := formatISOUTC(s.now())
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(
			ctx,
			`UPDATE accounts
			 SET cooldown_until = NULL,
			     status = CASE WHEN status = 'cooldown' THEN 'active' ELSE status END,
			     updated_at = ?
			 WHERE (cooldown_until IS NOT NULL AND cooldown_until <> '') OR status = 'cooldown'`,
			nowISO,
		)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return 0, err
	}
	if affected > 0 {
		s.writeAuditLog(ctx, actor, "account.all_cooldowns_cleared", "accounts", "ok", fmt.Sprintf("已批量清除 %d 个账号的限流冷却状态", affected), nil)
	}
	return affected, nil
}
