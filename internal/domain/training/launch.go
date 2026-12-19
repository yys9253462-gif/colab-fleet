package training

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const launchTimeout = 15 * time.Minute

func matchesModelDeployLike(modelName, deployLike string) bool {
	needle := strings.Trim(strings.ToLower(strings.TrimSpace(deployLike)), "%")
	if needle == "" {
		return true
	}
	return strings.Contains(strings.ToLower(strings.TrimSpace(modelName)), needle)
}

// matchesModelSpec 依据模型目录内置契约与精确候选用例判定某部署是否支持目标训练模型，
// 防止 Qwen3-TTS-12Hz-1.7B-Base 等仅支持克隆、不支持 LoRA 试听的变体被误命中。
func matchesModelSpec(modelName string, spec ModelSpec) bool {
	trimmed := strings.TrimSpace(modelName)
	if trimmed == "" {
		return false
	}
	if ctrl := catalog.BuiltinAudioControls(trimmed); ctrl.IsKnown() {
		return ctrl.TrainFamily != "" && strings.EqualFold(ctrl.TrainFamily, spec.ID)
	}
	low := strings.ToLower(trimmed)
	if spec.ID == "qwen3tts" && strings.Contains(low, "base") {
		return false
	}
	patterns := spec.DeployLikes
	if len(patterns) == 0 && spec.DeployLike != "" {
		patterns = []string{spec.DeployLike}
	}
	for _, pat := range patterns {
		if matchesModelDeployLike(trimmed, pat) {
			return true
		}
	}
	return false
}

func isTransitionalDeploymentStatus(status string) bool {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "deploying", "starting", "loading", "downloading":
		return true
	default:
		return false
	}
}

// reserveNode 在同一事务内校验节点在线、独占锁、活跃部署冲突及同卡训练占用，并写入整理或训练任务。
// SQLite 使用即时写事务；PostgreSQL 先锁显卡行，使同卡并发请求顺序化，而不同显卡仍可并行。
func (s *Service) reserveNode(ctx context.Context, nodeID string, spec ModelSpec, query string, args ...any) error {
	return s.reserveNodeWithVoiceCheck(ctx, nodeID, spec, "", "", query, args...)
}

// reserveNodeWithVoiceCheck 在 reserveNode 事务保护之上，当 voiceName 非空时额外原子校验服务器音色名
// 未被音色库或其他保存服务器的活跃训练/归档任务占用，防止白耗显卡算力。
func (s *Service) reserveNodeWithVoiceCheck(ctx context.Context, nodeID string, spec ModelSpec, excludeJobID, voiceName, query string, args ...any) error {
	return db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()

		nodeQuery := "SELECT status, mode, COALESCE(lock_holder, '') FROM pool_nodes WHERE id = ?"
		if s.store.Dialect == db.DialectPostgres {
			nodeQuery += " FOR UPDATE"
		}
		var nodeStatus, nodeMode, lockHolder string
		if err := tx.QueryRowContext(ctx, nodeQuery, nodeID).Scan(&nodeStatus, &nodeMode, &lockHolder); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("%w: 找不到这张卡", ErrInvalid)
			}
			return err
		}
		mode, err := core.ReadRuntimeMode(ctx, tx, s.mode)
		if err != nil {
			return err
		}
		if mode != core.ModeLive || nodeMode != string(core.ModeLive) {
			return fmt.Errorf("%w: 演练模式节点不能执行真实训练", ErrInvalid)
		}
		if nodeStatus != "running" && nodeStatus != "warm" {
			return fmt.Errorf("%w: 这张卡当前不在线，无法启动训练", ErrInvalid)
		}
		if holder := strings.TrimSpace(lockHolder); holder != "" {
			return fmt.Errorf("%w: 这张卡当前已被「%s」独占锁定，无法启动训练，请先解锁或更换其他卡", ErrConflict, holder)
		}

		now := time.Now()
		if s.store.Dialect == db.DialectPostgres {
			if err := tx.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
				return err
			}
		}
		var guards int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM training_node_guards WHERE node_id = ? AND expires_at > ?", nodeID, now.Unix()).Scan(&guards); err != nil {
			return err
		}
		if guards != 0 {
			return fmt.Errorf("%w: 这张卡正在执行节点操作，请稍后重试", ErrConflict)
		}

		if cleanVoice := strings.TrimSpace(voiceName); cleanVoice != "" {
			voiceKey := strings.ToLower(cleanVoice)
			if s.store.Dialect == db.DialectPostgres {
				// PostgreSQL 默认读已提交隔离级别下，单卡 pool_nodes 行锁无法互斥跨不同节点并发启动同名服务器音色；
				// 按归一化小写音色名追加事务级咨询锁，保证同名重名校验原子串行且不阻塞不同音色并发。
				if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended(?, 0))", "training_voice_name:"+voiceKey); err != nil {
					return err
				}
			}
			var existingVoices int
			if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM voice_profiles WHERE name_key = ?", voiceKey).Scan(&existingVoices); err != nil {
				return err
			}
			if existingVoices > 0 {
				return fmt.Errorf("%w: 已存在同名音色「%s」", ErrInvalid, cleanVoice)
			}
			var activeSameName int
			if err := tx.QueryRowContext(ctx,
				`SELECT COUNT(*) FROM training_jobs WHERE id <> ? AND LOWER(TRIM(name)) = LOWER(TRIM(?)) AND save_server = 1 AND status IN (?, ?)`,
				excludeJobID, cleanVoice, StatusTraining, StatusSaving,
			).Scan(&activeSameName); err != nil {
				return err
			}
			if activeSameName > 0 {
				return fmt.Errorf("%w: 已有同名音色「%s」正在训练或保存，请等它结束或改用其他名称", ErrConflict, cleanVoice)
			}
		}

		// 校验同卡活跃模型部署冲突：正在启动/下载中的部署，或其他非目标语音模型的在线部署，均会与训练争抢显存。
		depRows, err := tx.QueryContext(ctx,
			`SELECT status, COALESCE(model_name, ''), COALESCE(recipe_name, '')
			 FROM recipe_deployments
			 WHERE node_id = ? AND mode = 'live' AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`,
			nodeID,
		)
		if err != nil {
			return err
		}
		type activeDep struct {
			status, modelName, recipeName string
		}
		var deps []activeDep
		for depRows.Next() {
			var d activeDep
			if scanErr := depRows.Scan(&d.status, &d.modelName, &d.recipeName); scanErr != nil {
				_ = depRows.Close()
				return scanErr
			}
			deps = append(deps, d)
		}
		if err := depRows.Err(); err != nil {
			_ = depRows.Close()
			return err
		}
		_ = depRows.Close()

		if len(deps) == 0 {
			return fmt.Errorf("%w: 目标模型已不在线，请重新部署后再训练", ErrConflict)
		}
		for _, d := range deps {
			label := strings.TrimSpace(d.recipeName)
			if label == "" {
				label = strings.TrimSpace(d.modelName)
			}
			if label == "" {
				label = "未知模型"
			}
			if isTransitionalDeploymentStatus(d.status) {
				return fmt.Errorf("%w: 这张卡上正有模型部署进行中（%s），请等部署完成或停止后再训练", ErrConflict, label)
			}
			if !matchesModelSpec(d.modelName, spec) {
				return fmt.Errorf("%w: 这张卡上还运行着其他活跃模型（%s），继续训练会引发显存冲突，请先停服或更换其他卡", ErrConflict, label)
			}
		}

		var busy int
		if err := tx.QueryRowContext(ctx, "SELECT COUNT(*) FROM training_jobs WHERE node_id = ? AND status IN (?, ?, ?) AND finished_at = ''",
			nodeID, StatusPreparing, StatusTraining, StatusSaving).Scan(&busy); err != nil {
			return err
		}
		if busy > 0 {
			return fmt.Errorf("%w: 这张卡上已有训练任务在进行，请等它结束", ErrConflict)
		}
		res, err := tx.ExecContext(ctx, query, args...)
		if err != nil {
			return err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if count != 1 {
			return fmt.Errorf("%w: 任务状态已变化，请刷新后重试", ErrConflict)
		}
		return tx.Commit()
	})
}

// training 且 started_at 为空表示已保留启动参数，尚未取得远端回执。
func (s *Service) finishPendingLaunch(ctx context.Context, id, status, message, started string) error {
	set := "status = ?, message = ?, started_at = ?"
	if status == StatusReview {
		set += ",owner_id='',owner_heartbeat_at='',owner_token=''"
	}
	return s.updateOwned(ctx, id, StatusTraining, " AND started_at = ''", set, status, message, started)
}

func (s *Service) rejectLaunch(ctx context.Context, id string, cause error) (Job, error) {
	dbCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	msg := "启动未完成，可检查后重试"
	if cause != nil {
		if reason := sanitizeTrainingPublicText(cause.Error(), 240); reason != "" {
			msg = "启动未完成：" + reason
		}
	}
	if err := s.finishPendingLaunch(dbCtx, id, StatusReview, msg, ""); err != nil {
		if !errors.Is(err, ErrConflict) {
			lease, _ := leaseFrom(ctx)
			s.watch(id, lease)
		}
		return Job{}, errors.Join(cause, err)
	}
	return Job{}, cause
}
