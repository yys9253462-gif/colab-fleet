// 本文件实现脱敏系统配置快照导出与「先全量预校验后单事务原子恢复」逻辑（严禁泄露密文及覆写官方内置配方）。
package ledger

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// ExportBackup 导出严格脱敏的系统配置快照（绝不包含任何凭据、密码、私钥、令牌、口令哈希或密文）。
func (s *Service) ExportBackup(ctx context.Context, actor string) (RedactedBackupSnapshot, error) {
	reader, err := s.beginReadSnapshot(ctx)
	if err != nil {
		return RedactedBackupSnapshot{}, err
	}
	defer reader.Rollback()
	settingsView, err := s.readSettings(ctx, reader)
	if err != nil {
		return RedactedBackupSnapshot{}, err
	}

	privacyMask := settingsView.PrivacyMaskDefault
	snap := RedactedBackupSnapshot{
		SchemaVersion: "v2",
		ExportedAt:    s.nowISO(),
		Version:       core.Version,
		Redacted:      true,
		Settings: &BackupSettingsSection{
			Mode:                            settingsView.Mode,
			SiteTitle:                       settingsView.SiteTitle,
			PrivacyMaskDefault:              &privacyMask,
			DefaultProxyMasked:              settingsView.DefaultProxyMasked,
			HasHFToken:                      settingsView.HasHFToken,
			HFTokenMasked:                   settingsView.HFTokenMasked,
			BillingReconcileIntervalSeconds: settingsView.BillingReconcileIntervalSeconds,
			KeepAliveDefaultIntervalSeconds: settingsView.KeepAliveDefaultIntervalSeconds,
			Webhooks:                        settingsView.Webhooks,
		},
	}
	if settingsView.Webhooks == nil {
		snap.Warnings = append(snap.Warnings, "已跳过告警通道配置：已存 JSON 无法解析为通道列表。")
	}
	// 与恢复预校验保持同一口径，跳过历史脏设置字段并记录警告，避免整份快照无法恢复。
	if issue := validateBackupSiteTitle(snap.Settings.SiteTitle); issue != "" {
		snap.Settings.SiteTitle = ""
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("已跳过系统设置中的站点标题，%s。", issue))
	}
	if issue := validateBackupMode(snap.Settings.Mode); issue != "" {
		snap.Settings.Mode = ""
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("已跳过系统设置中的运行模式，%s。", issue))
	}
	if issue := validateBackupReconcileInterval(snap.Settings.BillingReconcileIntervalSeconds); issue != "" {
		snap.Settings.BillingReconcileIntervalSeconds = 0
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("已跳过系统设置中的账单对账周期，%s。", issue))
	}
	if issue := validateBackupKeepAliveInterval(snap.Settings.KeepAliveDefaultIntervalSeconds); issue != "" {
		snap.Settings.KeepAliveDefaultIntervalSeconds = 0
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("已跳过系统设置中的默认保活周期，%s。", issue))
	}

	// 尚未设置网关策略时沿用与推理网关相同的默认值。
	gw := BackupGatewayConfigSection{
		RoutingStrategy:               "cache_aware",
		CircuitBreakerThreshold:       3,
		CircuitBreakerCooldownSeconds: 60,
		MaxRetries:                    2,
		TimeoutSeconds:                300,
	}
	err = reader.QueryRowContext(ctx, `
		SELECT routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds, max_retries, timeout_seconds
		FROM gateway_config WHERE id = 1`,
	).Scan(&gw.RoutingStrategy, &gw.CircuitBreakerThreshold, &gw.CircuitBreakerCooldownSeconds, &gw.MaxRetries, &gw.TimeoutSeconds)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return RedactedBackupSnapshot{}, fmt.Errorf("读取网关策略失败: %w", err)
	}
	if normalized, issue := validateBackupGatewayConfig(gw); issue != "" {
		snap.Warnings = append(snap.Warnings, fmt.Sprintf("已跳过网关策略配置，%s。", issue))
	} else {
		gw.RoutingStrategy = normalized
		snap.GatewayConfig = &gw
	}

	snap.RacerPresets, err = readBackupItems(ctx, reader, &snap.Warnings, `
		SELECT id, name, description, gpu_tiers_json, min_vram_gb, COALESCE(account_ids_json, '[]'), poll_interval_seconds, max_rounds, continuous
		FROM racer_presets ORDER BY updated_at DESC`, func(rows *sql.Rows, item *BackupPresetItem) (string, error) {
		var tiersJSON, accountsJSON string
		var continuous int
		if err := rows.Scan(&item.ID, &item.Name, &item.Description, &tiersJSON, &item.MinVRAMGB,
			&accountsJSON, &item.PollIntervalSeconds, &item.MaxRounds, &continuous); err != nil {
			return "", err
		}
		item.Continuous = continuous == 1
		if err := json.Unmarshal([]byte(tiersJSON), &item.GPUTiers); err != nil {
			return backupRowWarning("抢卡预设", item.ID, "显卡档位字段的 JSON 无法解析"), nil
		}
		if err := json.Unmarshal([]byte(accountsJSON), &item.AccountIDs); err != nil {
			return backupRowWarning("抢卡预设", item.ID, "账号列表字段的 JSON 无法解析"), nil
		}
		if item.AccountIDs == nil {
			item.AccountIDs = []string{}
		}
		presetRedacted := false
		for _, field := range []*string{&item.Name, &item.Description} {
			if clean, hit := sanitizeBackupString(*field); hit {
				presetRedacted = true
				*field = clean
			}
		}
		if issue := item.restoreIssue(); issue != "" {
			return backupRowWarning("抢卡预设", item.ID, issue), nil
		}
		if presetRedacted {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("已对抢卡预设 %q 中的敏感凭据字段执行脱敏处理。", item.ID))
		}
		return "", nil
	})
	if err != nil {
		return RedactedBackupSnapshot{}, fmt.Errorf("读取抢卡预设失败: %w", err)
	}

	snap.WorkbenchSnippets, err = readBackupItems(ctx, reader, &snap.Warnings, `
		SELECT id, title, command, category, description FROM workbench_snippets ORDER BY updated_at DESC`,
		func(rows *sql.Rows, item *BackupSnippetItem) (string, error) {
			if err := rows.Scan(&item.ID, &item.Title, &item.Command, &item.Category, &item.Description); err != nil {
				return "", err
			}
			if issue := item.restoreIssue(); issue != "" {
				return backupRowWarning("工作台书签", item.ID, issue), nil
			}
			if normCat, ok := normalizeBackupSnippetCategory(item.Category); ok {
				item.Category = normCat
			}
			changed := false
			for _, field := range []*string{&item.Title, &item.Command, &item.Description} {
				if clean, hit := sanitizeBackupString(*field); hit {
					changed = true
					*field = clean
				}
			}
			if changed {
				// 脱敏替换占位文本可能微调字符长度，复核单行校验确保导出快照可恢复。
				if issue := item.restoreIssue(); issue != "" {
					return backupRowWarning("工作台书签", item.ID, issue), nil
				}
				snap.Warnings = append(snap.Warnings, fmt.Sprintf("工作台书签 %q 中的疑似凭据已隐藏，恢复后请核对命令。", item.ID))
			}
			return "", nil
		})
	if err != nil {
		return RedactedBackupSnapshot{}, fmt.Errorf("读取工作台书签失败: %w", err)
	}

	snap.CustomRecipes, err = readBackupItems(ctx, reader, &snap.Warnings, `
		SELECT id, name, category, description, default_gpu, estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
		       params_b, default_quant, release_label, source_url, workflow_json, extracted_params_json
		FROM recipes WHERE builtin = 0 ORDER BY created_at DESC`, func(rows *sql.Rows, item *BackupCustomRecipeItem) (string, error) {
		var workflowJSON, paramsJSON string
		if err := rows.Scan(&item.ID, &item.Name, &item.Category, &item.Description, &item.DefaultGPU,
			&item.EstimatedVRAMGB, &item.EstimatedDiskGB, &item.ModelRepo, &item.LicenseName,
			&item.ParamsB, &item.DefaultQuant, &item.ReleaseLabel, &item.SourceURL, &workflowJSON, &paramsJSON); err != nil {
			return "", err
		}
		if err := json.Unmarshal([]byte(workflowJSON), &item.Workflow); err != nil {
			return backupRowWarning("自定义配方", item.ID, "工作流字段的 JSON 无法解析"), nil
		}
		if err := json.Unmarshal([]byte(paramsJSON), &item.ExtractedParams); err != nil {
			return backupRowWarning("自定义配方", item.ID, "提取参数字段的 JSON 无法解析"), nil
		}
		// 严格履行已脱敏导出安全契约：先剥离来源链接内嵌账密并执行全字段脱敏与提取参数白名单清洗，再执行单行恢复校验，
		// 既避免历史含账密链接或扩展参数键被静默丢弃，又确保导出快照 100% 脱敏且可恢复。
		textRedacted := false
		if strippedURL, stripped := stripBackupRecipeSourceURLUserInfo(item.SourceURL); stripped {
			item.SourceURL = strippedURL
			textRedacted = true
		}
		for _, field := range []*string{
			&item.Name,
			&item.Description,
			&item.DefaultGPU,
			&item.LicenseName,
			&item.ReleaseLabel,
			&item.SourceURL,
		} {
			if clean, hit := sanitizeBackupString(*field); hit {
				textRedacted = true
				*field = clean
			}
		}
		wfClean, wfRedacted := sanitizeBackupWorkflow(item.Workflow)
		epClean, epRedacted := sanitizeBackupExtractedParams(item.ExtractedParams)
		epClean, epPruned := pruneBackupExtractedParamKeys(epClean)
		item.Workflow = wfClean
		item.ExtractedParams = epClean
		if issue := item.restoreIssue(); issue != "" {
			return backupRowWarning("自定义配方", item.ID, issue), nil
		}
		if textRedacted || wfRedacted || epRedacted || epPruned {
			snap.Warnings = append(snap.Warnings, fmt.Sprintf("已对自定义配方 %q 中的敏感凭据或扩展字段执行脱敏与清洗处理。", item.ID))
		}
		return "", nil
	})
	if err != nil {
		return RedactedBackupSnapshot{}, fmt.Errorf("读取自定义配方失败: %w", err)
	}

	snap.AccountsSummary, err = readBackupItems(ctx, reader, &snap.Warnings, `
		SELECT id, alias, email, tier, role, status, COALESCE(proxy_url_masked, ''),
		       CASE WHEN credentials_encrypted <> '' OR EXISTS(SELECT 1 FROM cli_account_environments e
		         WHERE e.account_id=accounts.id AND e.id=accounts.cli_profile_dir AND e.result_status='registered') THEN 1 ELSE 0 END
		FROM accounts ORDER BY created_at ASC`, func(rows *sql.Rows, item *BackupAccountSummaryItem) (string, error) {
		var email string
		var hasCredentials int
		if err := rows.Scan(&item.ID, &item.Alias, &email, &item.Tier, &item.Role, &item.Status, &item.ProxyMasked, &hasCredentials); err != nil {
			return "", err
		}
		if strings.TrimSpace(item.ProxyMasked) != "" {
			item.ProxyMasked = MaskProxyURL(item.ProxyMasked)
		}
		item.EmailMasked = MaskEmail(email)
		item.HasCredentials = hasCredentials == 1
		return "", nil
	})
	if err != nil {
		return RedactedBackupSnapshot{}, fmt.Errorf("读取账号摘要失败: %w", err)
	}
	if err := reader.Commit(); err != nil {
		return RedactedBackupSnapshot{}, err
	}

	s.writeAudit(ctx, actor, "system.backup_exported", "system_backup", "ok",
		fmt.Sprintf("导出脱敏系统配置快照（策略预设 %d 套，工作台书签 %d 条，自定义配方 %d 条，脱敏账号摘要 %d 条）",
			len(snap.RacerPresets), len(snap.WorkbenchSnippets), len(snap.CustomRecipes), len(snap.AccountsSummary)), map[string]any{"warnings_count": len(snap.Warnings)})
	return snap, nil
}

func readBackupItems[T any](ctx context.Context, reader *sql.Tx, warnings *[]string, query string, scan func(*sql.Rows, *T) (string, error)) ([]T, error) {
	rows, err := reader.QueryContext(ctx, query)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]T, 0)
	for rows.Next() {
		var item T
		warning, err := scan(rows, &item)
		if err != nil {
			return nil, err
		}
		if warning != "" {
			*warnings = append(*warnings, warning)
			continue
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return items, nil
}

// RestoreBackup 先全量预校验后单事务原子恢复脱敏配置快照，铁血保护官方内置配方（builtin=1）绝不被覆写。
func (s *Service) RestoreBackup(ctx context.Context, snap RedactedBackupSnapshot, actor string) (BackupRestoreResult, error) {
	if !snap.Redacted {
		return BackupRestoreResult{}, ErrUnredactedBackup
	}
	if rawCheck, marshalErr := json.Marshal(snap); marshalErr != nil || len(rawCheck) > maxBackupRestoreBodyBytes {
		return BackupRestoreResult{}, fmt.Errorf("%w: 快照体积超过 16 MiB 安全上限", ErrInvalidLedgerInput)
	}

	// 阶段一：全量静态预校验（零写库，任何异常立即返回 400 杜绝半落库撕裂）。
	if snap.Settings != nil {
		if issue := validateBackupSiteTitle(snap.Settings.SiteTitle); issue != "" {
			return BackupRestoreResult{}, fmt.Errorf("%w: %s", ErrInvalidLedgerInput, issue)
		}
		if issue := validateBackupMode(snap.Settings.Mode); issue != "" {
			return BackupRestoreResult{}, fmt.Errorf("%w: 快照%s：%s", ErrInvalidLedgerInput, issue, strings.ToLower(strings.TrimSpace(snap.Settings.Mode)))
		}
		if issue := validateBackupReconcileInterval(snap.Settings.BillingReconcileIntervalSeconds); issue != "" {
			return BackupRestoreResult{}, fmt.Errorf("%w: 快照%s", ErrInvalidLedgerInput, issue)
		}
		if issue := validateBackupKeepAliveInterval(snap.Settings.KeepAliveDefaultIntervalSeconds); issue != "" {
			return BackupRestoreResult{}, fmt.Errorf("%w: 快照%s", ErrInvalidLedgerInput, issue)
		}
	}

	var normalizedStrategy string
	if snap.GatewayConfig != nil {
		var issue string
		normalizedStrategy, issue = validateBackupGatewayConfig(*snap.GatewayConfig)
		if issue != "" {
			return BackupRestoreResult{}, fmt.Errorf("%w: 快照%s", ErrInvalidLedgerInput, issue)
		}
	}

	if len(snap.RacerPresets) > MaxBackupPresets {
		return BackupRestoreResult{}, fmt.Errorf("%w: 单次恢复最多允许 %d 套抢卡策略预设", ErrInvalidLedgerInput, MaxBackupPresets)
	}
	for idx, p := range snap.RacerPresets {
		if issue := p.restoreIssue(); issue != "" {
			return BackupRestoreResult{}, fmt.Errorf("%w: 第 %d 套抢卡策略预设%s", ErrInvalidLedgerInput, idx+1, issue)
		}
	}

	if len(snap.WorkbenchSnippets) > MaxBackupSnippets {
		return BackupRestoreResult{}, fmt.Errorf("%w: 单次恢复最多允许 %d 条工作台命令书签", ErrInvalidLedgerInput, MaxBackupSnippets)
	}
	for idx, sn := range snap.WorkbenchSnippets {
		if issue := sn.restoreIssue(); issue != "" {
			return BackupRestoreResult{}, fmt.Errorf("%w: 第 %d 条工作台命令书签%s", ErrInvalidLedgerInput, idx+1, issue)
		}
	}

	if len(snap.CustomRecipes) > MaxBackupRecipes {
		return BackupRestoreResult{}, fmt.Errorf("%w: 单次恢复最多允许 %d 条自定义模型配方", ErrInvalidLedgerInput, MaxBackupRecipes)
	}
	for idx, r := range snap.CustomRecipes {
		if issue := r.restoreIssue(); issue != "" {
			return BackupRestoreResult{}, fmt.Errorf("%w: 第 %d 条自定义配方%s", ErrInvalidLedgerInput, idx+1, issue)
		}
	}

	// 阶段二：单事务原子恢复（重试闭包首行重置结果集，防止锁冲突重试时重复累加计数与分节列表）。
	nowISO := s.nowISO()
	warnings := buildBackupRestoreWarnings(snap)
	var res BackupRestoreResult
	gatewayRestored := false

	err := db.RunWithRetry(ctx, 5, func() error {
		res = BackupRestoreResult{
			OK:                      true,
			RestoredSections:        make([]string, 0, 5),
			SkippedBuiltinRecipeIDs: make([]string, 0),
			Warnings:                slices.Clone(warnings),
		}
		gatewayRestored = false

		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		if snap.Settings != nil {
			// 与 UpdateSettings 保持完全一致的字典序写键顺序，避免与并发设置更新在 PostgreSQL 下发生行锁死锁。
			if snap.Settings.BillingReconcileIntervalSeconds >= 60 {
				if err := upsertSettingInTx(ctx, tx, "billing_reconcile_interval_seconds", snap.Settings.BillingReconcileIntervalSeconds, nowISO); err != nil {
					return err
				}
			}
			if snap.Settings.KeepAliveDefaultIntervalSeconds >= 60 {
				if err := upsertSettingInTx(ctx, tx, "keep_alive_default_interval_seconds", snap.Settings.KeepAliveDefaultIntervalSeconds, nowISO); err != nil {
					return err
				}
			}
			// 旧快照缺少该字段时保留当前设置，不把已开启的录屏遮罩悄悄关掉。
			if snap.Settings.PrivacyMaskDefault != nil {
				if err := upsertSettingInTx(ctx, tx, "privacy_mask_default", *snap.Settings.PrivacyMaskDefault, nowISO); err != nil {
					return err
				}
			}
			if m := strings.ToLower(strings.TrimSpace(snap.Settings.Mode)); m == "live" || m == "simulation" {
				if err := upsertSettingInTx(ctx, tx, "runtime_mode", m, nowISO); err != nil {
					return err
				}
			}
			if title := strings.TrimSpace(snap.Settings.SiteTitle); title != "" {
				if err := upsertSettingInTx(ctx, tx, "site_title", title, nowISO); err != nil {
					return err
				}
			}
			res.RestoredSections = append(res.RestoredSections, "settings")
		}

		if snap.GatewayConfig != nil {
			gw := snap.GatewayConfig
			if _, execErr := tx.ExecContext(
				ctx,
				`INSERT INTO gateway_config (
					id, routing_strategy, circuit_breaker_threshold,
					circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at
				) VALUES (1, ?, ?, ?, ?, ?, ?)
				ON CONFLICT(id) DO UPDATE SET
					routing_strategy = excluded.routing_strategy,
					circuit_breaker_threshold = excluded.circuit_breaker_threshold,
					circuit_breaker_cooldown_seconds = excluded.circuit_breaker_cooldown_seconds,
					max_retries = excluded.max_retries,
					timeout_seconds = excluded.timeout_seconds,
					updated_at = excluded.updated_at`,
				normalizedStrategy, gw.CircuitBreakerThreshold, gw.CircuitBreakerCooldownSeconds,
				gw.MaxRetries, gw.TimeoutSeconds, nowISO,
			); execErr != nil {
				return execErr
			}
			res.RestoredSections = append(res.RestoredSections, "gateway_config")
			gatewayRestored = true
		}

		if len(snap.RacerPresets) > 0 {
			// 按名称就地恢复时，与普通预设保存共用写锁，避免并发插入同名异编号的记录。
			if s.store.Dialect == db.DialectPostgres {
				if _, err := tx.ExecContext(ctx, "LOCK TABLE racer_presets IN SHARE ROW EXCLUSIVE MODE"); err != nil {
					return err
				}
			}
			check, err := restoredCountCheck(ctx, tx, "SELECT COUNT(*) FROM racer_presets", "抢卡预设", core.RacerPresetLimit, len(snap.RacerPresets))
			if err != nil {
				return err
			}
			restoredPresetIDs := make(map[string]struct{}, len(snap.RacerPresets))
			for _, p := range snap.RacerPresets {
				cleanID := strings.TrimSpace(p.ID)
				cleanName := strings.TrimSpace(p.Name)
				tiers := cleanBackupStringList(p.GPUTiers)
				tiersRaw, _ := json.Marshal(tiers)
				accs := cleanBackupStringList(p.AccountIDs)
				accsRaw, _ := json.Marshal(accs)
				contInt := 0
				if p.Continuous {
					contInt = 1
				}
				interval := p.PollIntervalSeconds
				if interval <= 0 {
					interval = 15.0
				}
				// 严守抢卡预设同名唯一不变量：若目标库已存在同名异编号预设，优先按名称就地更新绝不产生双胞胎。
				var existingByNameID string
				nameLookupErr := tx.QueryRowContext(
					ctx,
					`SELECT id FROM racer_presets WHERE LOWER(TRIM(name)) = LOWER(TRIM(?)) LIMIT 1`,
					cleanName,
				).Scan(&existingByNameID)
				if nameLookupErr == nil && existingByNameID != "" && existingByNameID != cleanID {
					if _, execErr := tx.ExecContext(
						ctx,
						`UPDATE racer_presets SET
							name = ?, description = ?, gpu_tiers_json = ?, min_vram_gb = ?,
							account_ids_json = ?, poll_interval_seconds = ?, max_rounds = ?,
							continuous = ?, updated_at = ?
						 WHERE id = ?`,
						cleanName, strings.TrimSpace(p.Description), string(tiersRaw), p.MinVRAMGB,
						string(accsRaw), interval, p.MaxRounds, contInt, nowISO, existingByNameID,
					); execErr != nil {
						return execErr
					}
					restoredPresetIDs[existingByNameID] = struct{}{}
					continue
				}
				if nameLookupErr != nil && !errors.Is(nameLookupErr, sql.ErrNoRows) {
					return nameLookupErr
				}
				if _, execErr := tx.ExecContext(
					ctx,
					`INSERT INTO racer_presets (
						id, name, description, gpu_tiers_json, min_vram_gb,
						account_ids_json, poll_interval_seconds, max_rounds, continuous,
						created_at, updated_at
					) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
					ON CONFLICT(id) DO UPDATE SET
						name = excluded.name,
						description = excluded.description,
						gpu_tiers_json = excluded.gpu_tiers_json,
						min_vram_gb = excluded.min_vram_gb,
						account_ids_json = excluded.account_ids_json,
						poll_interval_seconds = excluded.poll_interval_seconds,
						max_rounds = excluded.max_rounds,
						continuous = excluded.continuous,
						updated_at = excluded.updated_at`,
					cleanID, cleanName, strings.TrimSpace(p.Description),
					string(tiersRaw), p.MinVRAMGB, string(accsRaw), interval, p.MaxRounds, contInt, nowISO, nowISO,
				); execErr != nil {
					return execErr
				}
				restoredPresetIDs[cleanID] = struct{}{}
			}
			res.RestoredPresetsCount = len(restoredPresetIDs)
			if err := check(); err != nil {
				return err
			}
			if res.RestoredPresetsCount > 0 {
				res.RestoredSections = append(res.RestoredSections, "racer_presets")
			}
		}

		if len(snap.WorkbenchSnippets) > 0 {
			if s.store.Dialect == db.DialectPostgres {
				if _, err := tx.ExecContext(ctx, "LOCK TABLE workbench_snippets IN SHARE ROW EXCLUSIVE MODE"); err != nil {
					return err
				}
			}
			check, err := restoredCountCheck(ctx, tx, "SELECT COUNT(*) FROM workbench_snippets", "工作台书签", core.WorkbenchSnippetLimit, len(snap.WorkbenchSnippets))
			if err != nil {
				return err
			}
			restoredSnippetIDs := make(map[string]struct{}, len(snap.WorkbenchSnippets))
			for _, sn := range snap.WorkbenchSnippets {
				cleanID := strings.TrimSpace(sn.ID)
				cleanTitle := strings.TrimSpace(sn.Title)
				cat, ok := normalizeBackupSnippetCategory(sn.Category)
				if !ok {
					return fmt.Errorf("%w: 工作台命令书签分类不在合法白名单内", ErrInvalidLedgerInput)
				}
				// 快照里的脱敏占位无法还原原值。同 ID 已存在时保留本地条目，避免完整命令被占位符不可逆覆盖；
				// 跨机新库首次导入含脱敏占位的书签时允许落库并追加补全凭据提醒。
				if backupSnippetHasRedaction(sn) {
					var exists int
					if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM workbench_snippets WHERE id = ?", cleanID).Scan(&exists); err != nil {
						return err
					}
					if exists > 0 {
						res.Warnings = append(res.Warnings, fmt.Sprintf("工作台书签 %q 在快照中含脱敏占位，本地已有同编号条目，已跳过以保留原命令；如需覆盖请手工编辑。", cleanID))
						continue
					}
					res.Warnings = append(res.Warnings, fmt.Sprintf("工作台书签 %q 包含脱敏占位，跨机首次导入后请手工补全真实凭据。", cleanID))
				}
				if _, execErr := tx.ExecContext(
					ctx,
					`INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
					 VALUES (?, ?, ?, ?, ?, ?, ?)
					 ON CONFLICT(id) DO UPDATE SET
						title = excluded.title,
						command = excluded.command,
						category = excluded.category,
						description = excluded.description,
						updated_at = excluded.updated_at`,
					cleanID, cleanTitle, strings.TrimSpace(sn.Command), cat, strings.TrimSpace(sn.Description), nowISO, nowISO,
				); execErr != nil {
					return execErr
				}
				restoredSnippetIDs[cleanID] = struct{}{}
			}
			res.RestoredSnippetsCount = len(restoredSnippetIDs)
			if err := check(); err != nil {
				return err
			}
			if res.RestoredSnippetsCount > 0 {
				res.RestoredSections = append(res.RestoredSections, "workbench_snippets")
			}
		}

		if len(snap.CustomRecipes) > 0 {
			if s.store.Dialect == db.DialectPostgres {
				if _, err := tx.ExecContext(ctx, "LOCK TABLE recipes IN SHARE ROW EXCLUSIVE MODE"); err != nil {
					return err
				}
			}
			check, err := restoredCountCheck(ctx, tx, "SELECT COUNT(*) FROM recipes WHERE builtin=0", "自定义配方", MaxBackupRecipes, len(snap.CustomRecipes))
			if err != nil {
				return err
			}
			restoredRecipeIDs := make(map[string]struct{}, len(snap.CustomRecipes))
			skippedBuiltinSet := make(map[string]struct{})
			for _, r := range snap.CustomRecipes {
				rid := strings.TrimSpace(r.ID)
				var isBuiltin int
				chkErr := tx.QueryRowContext(ctx, `SELECT builtin FROM recipes WHERE id = ?`, rid).Scan(&isBuiltin)
				if chkErr == nil && isBuiltin == 1 {
					// 铁血保护官方内置模型配方，绝不允许被备份快照覆写！
					if _, dup := skippedBuiltinSet[rid]; !dup {
						skippedBuiltinSet[rid] = struct{}{}
						res.SkippedBuiltinRecipeIDs = append(res.SkippedBuiltinRecipeIDs, rid)
					}
					continue
				}
				if chkErr != nil && !errors.Is(chkErr, sql.ErrNoRows) {
					return chkErr
				}
				// 快照里的脱敏占位无法还原原值。同编号自定义配方已存在时保留本地条目，严防脚本、链接与默认令牌被占位符静默覆写；
				// 跨机新库首次导入含脱敏占位的配方时允许落库并追加补全凭据提醒。
				if backupCustomRecipeHasRedaction(r) {
					if chkErr == nil && isBuiltin == 0 {
						res.Warnings = append(res.Warnings, fmt.Sprintf("自定义配方 %q 在快照中含脱敏占位，本地已有同编号配方，已跳过以保留原脚本、链接与凭据；如需覆盖请手工编辑。", rid))
						continue
					}
					res.Warnings = append(res.Warnings, fmt.Sprintf("自定义配方 %q 包含脱敏占位，跨机首次导入后请手工补全脚本、链接或默认参数中的真实凭据。", rid))
				}
				cat := strings.ToLower(strings.TrimSpace(r.Category))
				if cat == "" {
					cat = "custom"
				}
				wfVal := normalizeBackupWorkflow(r.Workflow)
				epVal := normalizeBackupExtractedParams(r.ExtractedParams)
				wfRaw, wfErr := json.Marshal(wfVal)
				if wfErr != nil {
					return fmt.Errorf("%w: 自定义配方工作流配置序列化失败", ErrInvalidLedgerInput)
				}
				epRaw, epErr := json.Marshal(epVal)
				if epErr != nil {
					return fmt.Errorf("%w: 自定义配方提取参数序列化失败", ErrInvalidLedgerInput)
				}
				if _, execErr := tx.ExecContext(
					ctx,
					`INSERT INTO recipes (
						id, name, category, description, builtin, default_gpu,
						estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
						params_b, default_quant, release_label, source_url,
						workflow_json, extracted_params_json, created_at, updated_at
					) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
					ON CONFLICT(id) DO UPDATE SET
						name = excluded.name,
						category = excluded.category,
						description = excluded.description,
						default_gpu = excluded.default_gpu,
						estimated_vram_gb = excluded.estimated_vram_gb,
						estimated_disk_gb = excluded.estimated_disk_gb,
						model_repo = excluded.model_repo,
						license_name = excluded.license_name,
						params_b = excluded.params_b,
						default_quant = excluded.default_quant,
						release_label = excluded.release_label,
						source_url = excluded.source_url,
						workflow_json = excluded.workflow_json,
						extracted_params_json = excluded.extracted_params_json,
						updated_at = excluded.updated_at
					WHERE recipes.builtin = 0`,
					rid, strings.TrimSpace(r.Name), cat, strings.TrimSpace(r.Description),
					strings.TrimSpace(r.DefaultGPU), r.EstimatedVRAMGB, r.EstimatedDiskGB,
					strings.TrimSpace(r.ModelRepo), strings.TrimSpace(r.LicenseName),
					r.ParamsB, strings.TrimSpace(r.DefaultQuant), strings.TrimSpace(r.ReleaseLabel),
					strings.TrimSpace(r.SourceURL), string(wfRaw), string(epRaw), nowISO, nowISO,
				); execErr != nil {
					return execErr
				}
				restoredRecipeIDs[rid] = struct{}{}
			}
			res.RestoredRecipesCount = len(restoredRecipeIDs)
			if err := check(); err != nil {
				return err
			}
			if res.RestoredRecipesCount > 0 {
				res.RestoredSections = append(res.RestoredSections, "custom_recipes")
			}
		}

		return tx.Commit()
	})
	if err != nil {
		return BackupRestoreResult{}, fmt.Errorf("原子恢复配置快照失败: %w", err)
	}
	s.InvalidatePreflightCache()

	if res.RestoredRecipesCount > 0 && s.onRecipesRestored != nil {
		s.onRecipesRestored()
	}
	if gatewayRestored && s.onGatewayConfigRestored != nil {
		s.onGatewayConfigRestored()
	}

	res.Message = fmt.Sprintf("脱敏配置快照已原子恢复（生效分节：%s，策略预设 %d 套，工作台书签 %d 条，自定义配方 %d 条）",
		strings.Join(res.RestoredSections, "、"), res.RestoredPresetsCount, res.RestoredSnippetsCount, res.RestoredRecipesCount)
	s.writeAudit(ctx, actor, "system.backup_restored", "system_backup", "ok", res.Message, map[string]any{
		"restored_sections":         res.RestoredSections,
		"restored_presets_count":    res.RestoredPresetsCount,
		"restored_snippets_count":   res.RestoredSnippetsCount,
		"restored_recipes_count":    res.RestoredRecipesCount,
		"skipped_builtin_recipe_id": res.SkippedBuiltinRecipeIDs,
		"warnings_count":            len(res.Warnings),
	})
	return res, nil
}

func backupTextHasRedaction(raw string) bool {
	return strings.Contains(raw, "[已脱敏]") || strings.Contains(raw, "://***@")
}

func backupValueHasRedaction(v any) bool {
	switch x := v.(type) {
	case string:
		return backupTextHasRedaction(x)
	case []any:
		for _, item := range x {
			if backupValueHasRedaction(item) {
				return true
			}
		}
	case []string:
		for _, item := range x {
			if backupTextHasRedaction(item) {
				return true
			}
		}
	case map[string]any:
		for _, item := range x {
			if backupValueHasRedaction(item) {
				return true
			}
		}
	case []map[string]any:
		for _, item := range x {
			if backupValueHasRedaction(item) {
				return true
			}
		}
	}
	return false
}

// backupSnippetHasRedaction 判断书签字段是否含导出脱敏留下的占位（[已脱敏] 或 ://***@）。
func backupSnippetHasRedaction(sn BackupSnippetItem) bool {
	for _, field := range []string{sn.Title, sn.Command, sn.Description} {
		if backupTextHasRedaction(field) {
			return true
		}
	}
	return false
}

// backupCustomRecipeHasRedaction 递归判断自定义配方名称、说明、来源链接、工作流及提取参数是否含脱敏占位。
func backupCustomRecipeHasRedaction(r BackupCustomRecipeItem) bool {
	for _, field := range []string{r.Name, r.Description, r.SourceURL} {
		if backupTextHasRedaction(field) {
			return true
		}
	}
	return backupValueHasRedaction(r.Workflow) || backupValueHasRedaction(r.ExtractedParams)
}

func buildBackupRestoreWarnings(snap RedactedBackupSnapshot) []string {
	warnings := make([]string, 0, 4)
	if snap.Settings != nil && len(snap.Settings.Webhooks) > 0 {
		warnings = append(warnings, fmt.Sprintf("原快照包含 %d 条外部告警通道（webhooks），因安全脱敏未携带回调密钥，请在「系统设置 → 外部告警」手动重新配置。", len(snap.Settings.Webhooks)))
	} else {
		warnings = append(warnings, "因安全脱敏策略，配置快照不包含外部告警通道密钥、默认出口代理账密、算力账号凭据与代理订阅源，跨机恢复后请按需手动补充。")
	}
	if snap.Settings != nil && strings.TrimSpace(snap.Settings.DefaultProxyMasked) != "" {
		warnings = append(warnings, "原快照记录过全局默认出口代理（已脱敏为掩码），请在「系统设置」重新填写完整代理地址。")
	}
	if snap.Settings != nil && (snap.Settings.HasHFToken || strings.TrimSpace(snap.Settings.HFTokenMasked) != "") {
		warnings = append(warnings, "原快照记录过 HuggingFace 门禁模型访问令牌（已脱敏，未包含明文与密文），跨机恢复后请在「系统设置」重新填写。")
	}
	if len(snap.AccountsSummary) > 0 {
		warnings = append(warnings, fmt.Sprintf("原快照含 %d 个算力账号只读摘要（不含 OAuth/CLI 凭据），请在「账号」重新授权绑定或使用 migrate-v1 迁移。", len(snap.AccountsSummary)))
	}
	return warnings
}
