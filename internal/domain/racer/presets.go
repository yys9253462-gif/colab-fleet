// 本文件实现抢卡策略方案预设库（racer_presets）的查询、新增（含同名 409 与 50 套上限保护）与删除。
package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// ListPresets 按更新时间倒序列出全部已保存的抢卡策略方案预设。
func (s *Service) ListPresets(ctx context.Context) ([]PresetOut, error) {
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, name, description, gpu_tiers_json, min_vram_gb,
		        account_ids_json, poll_interval_seconds, max_rounds, continuous,
		        created_at, updated_at
		 FROM racer_presets
		 ORDER BY updated_at DESC, created_at DESC`,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]PresetOut, 0)
	for rows.Next() {
		p, scanErr := scanPresetRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, p)
	}
	return items, rows.Err()
}

// CreatePreset 保存一套新的并发抢卡策略方案预设（超 50 套拒 400、重名拒 409）。
func (s *Service) CreatePreset(ctx context.Context, req CreatePresetRequest, actor string) (PresetOut, error) {
	name := strings.TrimSpace(req.Name)
	if name == "" || len([]rune(name)) > 60 {
		return PresetOut{}, fmt.Errorf("%w: 预设名称不能为空且不得超过 60 字", ErrInvalidRacerInput)
	}
	tiers := cleanStringList(req.GPUTiers)
	if len(tiers) == 0 {
		return PresetOut{}, fmt.Errorf("%w: 请至少选择一个目标显卡档位", ErrInvalidRacerInput)
	}
	if req.MinVRAMGB < 0 || math.IsNaN(req.MinVRAMGB) || math.IsInf(req.MinVRAMGB, 0) {
		return PresetOut{}, fmt.Errorf("%w: 最低显存门槛不能为负数", ErrInvalidRacerInput)
	}
	if req.MaxRounds < 0 {
		return PresetOut{}, fmt.Errorf("%w: 最大探测轮数不能为负数", ErrInvalidRacerInput)
	}
	// 与 StartTask 的 R01 准入口径一致：先规范化档位并过滤标称显存必不达标的档位，禁止落库必败预设。
	choices := acceptableGPUChoices(tiers, req.MinVRAMGB)
	if len(choices) == 0 {
		if req.MinVRAMGB > 0 {
			return PresetOut{}, fmt.Errorf("%w: 所选档位 %s 的标称显存均低于下限 %g GB，无法启动抢卡。请调低显存下限或加选更大显存的档位", ErrInvalidRacerInput, strings.Join(tiers, " / "), req.MinVRAMGB)
		}
		return PresetOut{}, fmt.Errorf("%w: 所选档位 %s 没有可申请的显卡", ErrInvalidRacerInput, strings.Join(tiers, " / "))
	}
	tiers = choices
	accIDs := cleanStringList(req.AccountIDs)
	interval := req.PollIntervalSeconds
	if interval <= 0 {
		interval = 15.0
	}
	maxRounds := req.MaxRounds
	if maxRounds == 0 && !req.Continuous {
		maxRounds = 20
	}
	contInt := 0
	if req.Continuous {
		contInt = 1
	}

	presetID := "preset-" + uuid.NewString()[:10]
	nowISO := core.UTCNowISO()
	tiersJSON, _ := json.Marshal(tiers)
	accJSON, _ := json.Marshal(accIDs)

	err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		// SQLite 使用即时写事务。PostgreSQL 在检查总数与名称前和其他新增、恢复操作互斥。
		if s.store.Dialect == db.DialectPostgres {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE racer_presets IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		var totalCount int
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(1) FROM racer_presets`).Scan(&totalCount); err != nil {
			return err
		}
		if totalCount >= MaxPresetsLimit {
			return ErrPresetLimit
		}

		var dupID string
		dupErr := tx.QueryRowContext(ctx, `SELECT id FROM racer_presets WHERE LOWER(name) = LOWER(?) LIMIT 1`, name).Scan(&dupID)
		if dupErr == nil {
			return ErrPresetConflict
		}
		if !errors.Is(dupErr, sql.ErrNoRows) {
			return dupErr
		}

		if _, execErr := tx.ExecContext(
			ctx,
			`INSERT INTO racer_presets (
				id, name, description, gpu_tiers_json, min_vram_gb,
				account_ids_json, poll_interval_seconds, max_rounds, continuous,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			presetID, name, strings.TrimSpace(req.Description), string(tiersJSON),
			req.MinVRAMGB, string(accJSON), interval, maxRounds, contInt, nowISO, nowISO,
		); execErr != nil {
			return execErr
		}
		return tx.Commit()
	})
	if err != nil {
		return PresetOut{}, err
	}

	s.writeAudit(ctx, actor, "racer.preset_created", presetID, "ok",
		fmt.Sprintf("新增抢卡策略方案预设「%s」", name), nowISO)

	return PresetOut{
		ID:                  presetID,
		Name:                name,
		Description:         strings.TrimSpace(req.Description),
		GPUTiers:            tiers,
		MinVRAMGB:           req.MinVRAMGB,
		AccountIDs:          accIDs,
		PollIntervalSeconds: interval,
		MaxRounds:           maxRounds,
		Continuous:          req.Continuous,
		CreatedAt:           nowISO,
		UpdatedAt:           nowISO,
	}, nil
}

// DeletePreset 按编号原子删除指定抢卡策略方案预设（不存在返回 ErrPresetNotFound）。
func (s *Service) DeletePreset(ctx context.Context, presetID, actor string) error {
	cleanID := strings.TrimSpace(presetID)
	if cleanID == "" {
		return ErrPresetNotFound
	}
	var name string
	err := s.store.SQL.QueryRowContext(ctx, `SELECT name FROM racer_presets WHERE id = ?`, cleanID).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrPresetNotFound
	}
	if err != nil {
		return err
	}
	err = db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM racer_presets WHERE id = ?`, cleanID)
		if execErr != nil {
			return execErr
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return ErrPresetNotFound
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.writeAudit(ctx, actor, "racer.preset_deleted", cleanID, "ok",
		fmt.Sprintf("删除抢卡策略方案预设「%s」", name), core.UTCNowISO())
	return nil
}

func scanPresetRow(rows *sql.Rows) (PresetOut, error) {
	var (
		p                  PresetOut
		tiersJSON, accJSON string
		contInt            int
	)
	if err := rows.Scan(
		&p.ID, &p.Name, &p.Description, &tiersJSON, &p.MinVRAMGB,
		&accJSON, &p.PollIntervalSeconds, &p.MaxRounds, &contInt,
		&p.CreatedAt, &p.UpdatedAt,
	); err != nil {
		return PresetOut{}, err
	}
	p.Continuous = contInt == 1
	_ = json.Unmarshal([]byte(tiersJSON), &p.GPUTiers)
	_ = json.Unmarshal([]byte(accJSON), &p.AccountIDs)
	if p.GPUTiers == nil {
		p.GPUTiers = []string{}
	}
	if p.AccountIDs == nil {
		p.AccountIDs = []string{}
	}
	return p, nil
}

func cleanStringList(in []string) []string {
	out := make([]string, 0, len(in))
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		v := strings.TrimSpace(raw)
		if v == "" {
			continue
		}
		if _, dup := seen[v]; !dup {
			seen[v] = struct{}{}
			out = append(out, v)
		}
	}
	return out
}
