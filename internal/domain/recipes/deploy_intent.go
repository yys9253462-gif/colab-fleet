// 包 recipes 的部署预登记意图（WAL）与控制面崩溃重启后的远端孤儿收编逻辑。
package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/deployments"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const deployIntentKeyPrefix = "deploy_intent:"

// deployIntentRecord 记录下发远端启动脚本前预登记的意图元数据（绝不存储任何令牌或明文密钥），
// 用于控制面意外崩溃重启后按远端真实探活结果自动收编孤儿进程或清理残余状态。
type deployIntentRecord struct {
	DepID          string         `json:"dep_id"`
	Kind           string         `json:"kind"` // deploy | reconfigure
	Mode           string         `json:"mode"`
	NodeID         string         `json:"node_id"`
	NodeName       string         `json:"node_name"`
	RecipeID       string         `json:"recipe_id"`
	RecipeName     string         `json:"recipe_name"`
	ModelName      string         `json:"model_name"`
	Port           int            `json:"port"`
	OldPort        int            `json:"old_port,omitempty"`
	OldDepID       string         `json:"old_dep_id,omitempty"`
	ReplacedDepIDs []string       `json:"replaced_dep_ids,omitempty"`
	Params         map[string]any `json:"params,omitempty"`
	Protocol       string         `json:"protocol"`
	EngineType     string         `json:"engine_type,omitempty"`
	AccessURL      string         `json:"access_url"`
	PublicOrigin   string         `json:"public_origin,omitempty"`
	FixedModelKey  bool           `json:"fixed_model_key,omitempty"`
	CreatedAt      string         `json:"created_at"`
	CleanupFailed  bool           `json:"cleanup_failed,omitempty"`
}

func deployIntentKey(depID string) string {
	return deployIntentKeyPrefix + strings.TrimSpace(depID)
}

func (s *Service) recordDeployIntent(ctx context.Context, intent deployIntentRecord) error {
	if s.store == nil || strings.TrimSpace(intent.DepID) == "" {
		return nil
	}
	raw, err := json.Marshal(intent)
	if err != nil {
		return err
	}
	nowISO := s.nowISO()
	key := deployIntentKey(intent.DepID)
	return db.RunWithRetry(ctx, 3, func() error {
		_, execErr := s.store.SQL.ExecContext(ctx, `
INSERT INTO system_settings (key, value_json, updated_at) VALUES (?, ?, ?)
ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
			key, string(raw), nowISO)
		return execErr
	})
}

func deleteDeployIntentInTx(ctx context.Context, tx *sql.Tx, depID string) error {
	if tx == nil || strings.TrimSpace(depID) == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `DELETE FROM system_settings WHERE key = ?`, deployIntentKey(depID))
	return err
}

func (s *Service) deleteDeployIntent(ctx context.Context, depID string) {
	if s.store == nil || strings.TrimSpace(depID) == "" {
		return
	}
	delCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = db.RunWithRetry(delCtx, 3, func() error {
		_, err := s.store.SQL.ExecContext(delCtx, `DELETE FROM system_settings WHERE key = ?`, deployIntentKey(depID))
		return err
	})
}

func (s *Service) markDeployIntentCleanupFailed(ctx context.Context, intent deployIntentRecord) {
	intent.CleanupFailed = true
	markCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	_ = s.recordDeployIntent(markCtx, intent)
}

// RecoverDeployingIntents 扫描并收编控制面崩溃重启后残留的预登记部署意图，返回已收编或已结算的意图条数。
// 对每条意图使用非阻塞节点锁，绝不干扰正在执行中的正常部署或重配请求。
func (s *Service) RecoverDeployingIntents(ctx context.Context) int {
	if s.store == nil || s.store.Reader() == nil || s.executor == nil {
		return 0
	}
	mode := s.currentMode(ctx)
	if mode != string(core.ModeLive) {
		return 0
	}
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT key, value_json FROM system_settings WHERE key LIKE ?`, deployIntentKeyPrefix+"%")
	if err != nil {
		return 0
	}
	type rawIntent struct {
		key string
		val string
	}
	var items []rawIntent
	for rows.Next() {
		var it rawIntent
		if scanErr := rows.Scan(&it.key, &it.val); scanErr == nil {
			items = append(items, it)
		}
	}
	_ = rows.Close()
	if len(items) == 0 {
		return 0
	}

	// 按 node_id 分组（同节点内顺序执行，跨节点有界并发）并施加整体 15 秒总预算，防止单台离线节点拖垮整轮巡检。
	byNode := make(map[string][]deployIntentRecord)
	nodeOrder := make([]string, 0)
	for _, item := range items {
		var intent deployIntentRecord
		if uErr := json.Unmarshal([]byte(item.val), &intent); uErr != nil || strings.TrimSpace(intent.DepID) == "" || strings.TrimSpace(intent.NodeID) == "" {
			_, _ = s.store.SQL.ExecContext(ctx, `DELETE FROM system_settings WHERE key = ?`, item.key)
			continue
		}
		if intent.Mode != mode {
			continue
		}
		if _, exists := byNode[intent.NodeID]; !exists {
			nodeOrder = append(nodeOrder, intent.NodeID)
		}
		byNode[intent.NodeID] = append(byNode[intent.NodeID], intent)
	}
	if len(nodeOrder) == 0 {
		return 0
	}

	budgetCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	const maxNodeWorkers = 4
	sem := make(chan struct{}, maxNodeWorkers)
	var handled atomic.Int64
	var wg sync.WaitGroup
loop:
	for _, nid := range nodeOrder {
		if budgetCtx.Err() != nil {
			break
		}
		nodeIntents := byNode[nid]
		select {
		case <-budgetCtx.Done():
			break loop
		case sem <- struct{}{}:
			if budgetCtx.Err() != nil {
				<-sem
				break loop
			}
		}
		wg.Add(1)
		go func(list []deployIntentRecord) {
			defer wg.Done()
			defer func() { <-sem }()
			for _, it := range list {
				if budgetCtx.Err() != nil {
					return
				}
				if s.recoverSingleDeployIntent(budgetCtx, it) {
					handled.Add(1)
				}
			}
		}(nodeIntents)
	}
	wg.Wait()
	return int(handled.Load())
}

func (s *Service) recoverSingleDeployIntent(ctx context.Context, intent deployIntentRecord) bool {
	if s.nodeLocks != nil {
		unlock, acquired, lockErr := s.nodeLocks.TryLock(ctx, "recipes:node:"+intent.Mode+":"+intent.NodeID, 30*time.Second)
		if lockErr != nil || !acquired {
			// 节点锁正被正常部署/重配持有，绝不干扰。
			return false
		}
		defer unlock()
	}

	// 若主表已有记录（写库已完成但意图键意外残留），直接清理意图键即可。
	var exists int
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM recipe_deployments WHERE id = ?`, intent.DepID).Scan(&exists); err == nil && exists > 0 {
		s.deleteDeployIntent(ctx, intent.DepID)
		return true
	}

	// 核对节点是否仍在线；已删除或停机的节点直接清理过期意图键。
	var nodeStatus string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id = ? AND mode = ?`, intent.NodeID, intent.Mode).Scan(&nodeStatus); err != nil {
		s.deleteDeployIntent(ctx, intent.DepID)
		return true
	}
	if nodeStatus != "running" && nodeStatus != "warm" {
		s.deleteDeployIntent(ctx, intent.DepID)
		return true
	}

	// 已失败并标记 CleanupFailed=true 的残余意图绝不允许被反向收编转正入库（P1-053 / P1-061）：
	// 仅重试清理远端孤儿进程；若同端口已存在合法活跃部署则直接作废该过时意图。
	if intent.CleanupFailed {
		if checkErr := s.checkNodePort(ctx, intent.NodeID, intent.Mode, intent.OldDepID, intent.Port); checkErr != nil {
			s.deleteDeployIntent(ctx, intent.DepID)
			s.writeAudit(ctx, "system", "deployment.intent_cleaned", intent.DepID, "ok", fmt.Sprintf("作废已失败且端口 %d 已有新活跃部署的残留意图（节点 %s）", intent.Port, intent.NodeID))
			return true
		}
		if cleanErr := s.cleanDeploymentPort(ctx, intent.NodeID, intent.Port); cleanErr != nil {
			slog.Warn("后台重试清理失败部署孤儿进程仍失败，保留 CleanupFailed 意图待下次巡检", "dep_id", intent.DepID, "node_id", intent.NodeID, "port", intent.Port, "err", redactSecrets(cleanErr.Error()))
			return false
		}
		if len(intent.ReplacedDepIDs) > 0 {
			targets := make([]deployments.StopTarget, len(intent.ReplacedDepIDs))
			for i, id := range intent.ReplacedDepIDs {
				targets[i].ID = id
			}
			_ = db.RunWithRetry(ctx, 3, func() error {
				tx, txErr := s.store.SQL.BeginTx(ctx, nil)
				if txErr != nil {
					return txErr
				}
				defer func() { _ = tx.Rollback() }()
				_, _ = deployments.StopActiveInTx(ctx, tx, targets)
				if err := deleteDeployIntentInTx(ctx, tx, intent.DepID); err != nil {
					return err
				}
				return tx.Commit()
			})
		} else {
			s.deleteDeployIntent(ctx, intent.DepID)
		}
		_, _ = s.settleGPUChange(ctx, intent.NodeID, intent.Mode, nil)
		s.writeAudit(ctx, "system", "deployment.intent_cleaned", intent.DepID, "ok", fmt.Sprintf("已清理失败部署残余孤儿进程并移除意图（节点 %s 端口 %d）", intent.NodeID, intent.Port))
		return true
	}

	recWF := s.recipeWorkflowForProbe(ctx, intent.RecipeID)
	healthPath := "/v1/models"
	if intent.EngineType == string(catalog.EngineStrata) || intent.EngineType == string(catalog.EngineBasalt) || (intent.Protocol != string(catalog.ProtocolChat) && !isSGLangOmniPipelineOrModel(intent.ModelName, intent.Params, recWF)) {
		healthPath = "/health"
	}
	probeScript, err := runtimes.RenderHealthProbe(runtimes.HealthProbeParams{
		Port:       intent.Port,
		HealthPath: healthPath,
	})
	if err != nil {
		return false
	}
	stdout, _, exitCode, execErr := s.executor.ExecNodeCommand(ctx, intent.NodeID, probeScript, 15*time.Second)
	if execErr != nil || exitCode != 0 {
		// 节点暂时失联，保留意图待下次巡检再探。
		return false
	}
	parsed := ParseLiveProbeOutput(stdout)
	if !parsed.hasHTTPStatus || !parsed.hasProcessState {
		// 探针输出被截断（缺少 HTTP 状态码或进程存活标记），拒绝误判并保留意图待下次重试。
		return false
	}
	// 若端口明确报告了别的模型，说明原部署未成功切管，不能错误收编。
	wrongModel := false
	if parsed.HTTPCode == 200 && len(parsed.ServedModels) > 0 {
		matched := false
		for _, m := range parsed.ServedModels {
			if strings.EqualFold(m, intent.ModelName) {
				matched = true
				break
			}
		}
		if !matched {
			wrongModel = true
		}
	}

	if !parsed.ProcessAlive || wrongModel {
		// 远端孤儿进程已退出或未接管端口：结算可能已停掉的被替换部署（及跨端口/确认已死的重配旧部署），并删除意图键。
		stopSet := make(map[string]bool, len(intent.ReplacedDepIDs)+1)
		targets := make([]deployments.StopTarget, 0, len(intent.ReplacedDepIDs)+1)
		for _, id := range intent.ReplacedDepIDs {
			if id != "" && !stopSet[id] {
				stopSet[id] = true
				targets = append(targets, deployments.StopTarget{ID: id})
			}
		}
		portChanged := intent.OldPort > 0 && intent.OldPort != intent.Port
		if intent.Kind == "reconfigure" && intent.OldDepID != "" && (portChanged || !parsed.ProcessAlive) && !stopSet[intent.OldDepID] {
			stopSet[intent.OldDepID] = true
			targets = append(targets, deployments.StopTarget{ID: intent.OldDepID})
		}
		if len(targets) > 0 {
			_ = db.RunWithRetry(ctx, 3, func() error {
				tx, txErr := s.store.SQL.BeginTx(ctx, nil)
				if txErr != nil {
					return txErr
				}
				defer func() { _ = tx.Rollback() }()
				_, _ = deployments.StopActiveInTx(ctx, tx, targets)
				if err := deleteDeployIntentInTx(ctx, tx, intent.DepID); err != nil {
					return err
				}
				return tx.Commit()
			})
		} else {
			s.deleteDeployIntent(ctx, intent.DepID)
		}
		s.writeAudit(ctx, "system", "deployment.intent_cleaned", intent.DepID, "ok", fmt.Sprintf("重启恢复核实节点 %s 端口 %d 未运行目标模型 %s，已清理预登记意图", intent.NodeID, intent.Port, intent.ModelName))
		return true
	}

	// 同端口换模重配若原部署仍活跃且远端尚在启动中（未返回 HTTP 200 报告模型身份），暂缓收编等待下次巡检确认模型身份。
	if intent.Kind == "reconfigure" && intent.OldDepID != "" && (intent.OldPort == 0 || intent.OldPort == intent.Port) && parsed.HTTPCode != 200 {
		var oldStatus string
		if qErr := s.store.Reader().QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, intent.OldDepID).Scan(&oldStatus); qErr == nil && core.IsActiveDeploymentStatus(oldStatus) {
			return false
		}
	}

	// 收编入库前防御性复核：若同节点同端口已存在非本次替换对象的其他活跃部署，严禁重复收编导致活跃部署膨胀。
	if activeDeps, listErr := s.listNodeActiveDeployments(ctx, intent.NodeID, intent.Mode); listErr == nil {
		ignored := make(map[string]bool, len(intent.ReplacedDepIDs)+1)
		if intent.OldDepID != "" {
			ignored[intent.OldDepID] = true
		}
		for _, rid := range intent.ReplacedDepIDs {
			ignored[rid] = true
		}
		for _, ad := range activeDeps {
			if ad.Port == intent.Port && !ignored[ad.ID] {
				s.deleteDeployIntent(ctx, intent.DepID)
				s.writeAudit(ctx, "system", "deployment.intent_cleaned", intent.DepID, "ok", fmt.Sprintf("节点 %s 端口 %d 已有活跃部署 %s，跳过重复收编并移除意图", intent.NodeID, intent.Port, ad.ID))
				return true
			}
		}
	}

	// 远端确有目标进程存活：复用 classifyLiveStage 判定状态，非 custom/非 SGLang Omni 未报告目标模型前保持 starting 且不写 ready_at。
	allowUnidentified := strings.EqualFold(intent.EngineType, "custom") || isSGLangOmniPipelineOrModel(intent.ModelName, intent.Params, recWF)
	_, _, stageReady, _ := classifyLiveStage(parsed, intent.ModelName, allowUnidentified)
	status := "starting"
	readyAt := ""
	nowISO := s.nowISO()
	if stageReady {
		status = "running"
		readyAt = nowISO
	}
	protocol := intent.Protocol
	if protocol == "" {
		protocol = string(catalog.ProtocolChat)
	}
	baseURL, endpointURL := s.buildGatewayURLs(intent.PublicOrigin, protocol)
	accessURL := intent.AccessURL
	if accessURL == "" {
		accessURL = fmt.Sprintf("http://127.0.0.1:%d", intent.Port)
	}
	paramsMap := intent.Params
	if paramsMap == nil {
		paramsMap = map[string]any{"port": intent.Port}
	}
	paramsBytes, _ := json.Marshal(paramsMap)
	logsBytes, _ := json.Marshal([]string{
		fmt.Sprintf("[%s] 控制面重启后自动发现并收编远端运行中进程（节点 %s 端口 %d）", nowISO, intent.NodeID, intent.Port),
	})
	initTuning := RuntimeTuningConfig{}
	if protocol == string(catalog.ProtocolChat) {
		initTuning.ThinkingMode = "auto"
	}
	tuningBytes, _ := json.Marshal(initTuning)
	scopesBytes, _ := json.Marshal(scopesForProtocol(protocol))
	allowedModels := make([]string, 0, 1)
	if cm := strings.TrimSpace(intent.ModelName); cm != "" {
		allowedModels = append(allowedModels, cm)
	}
	allowedBytes, _ := json.Marshal(allowedModels)
	candidate, _, credErr := s.newModelCredential()
	if credErr != nil {
		slog.Warn("重启收编孤儿部署时生成密钥失败，待下次巡检重试", "dep_id", intent.DepID, "err", redactSecrets(credErr.Error()))
		return false
	}

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()
		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		_, _ = advanceGPURevision(ctx, tx, intent.NodeID, intent.Mode)
		if len(intent.ReplacedDepIDs) > 0 {
			targets := make([]deployments.StopTarget, len(intent.ReplacedDepIDs))
			for i, id := range intent.ReplacedDepIDs {
				targets[i].ID = id
			}
			if _, stopErr := deployments.StopActiveInTx(ctx, tx, targets); stopErr != nil {
				return stopErr
			}
		}
		var k modelCredential
		inheritedKey := false
		if intent.Kind == "reconfigure" && intent.OldDepID != "" {
			var oldModel, oldProto string
			var oldKeyID, oldKeyPrefix sql.NullString
			qErr := tx.QueryRowContext(ctx, `SELECT model_name, gateway_protocol, api_key_id, api_key_prefix FROM recipe_deployments WHERE id = ?`, intent.OldDepID).Scan(&oldModel, &oldProto, &oldKeyID, &oldKeyPrefix)
			if qErr == nil {
				if _, stopErr := tx.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'stopped' WHERE id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, intent.OldDepID); stopErr != nil {
					return stopErr
				}
				oldDepOut := RecipeDeploymentOut{
					ID:             intent.OldDepID,
					Mode:           intent.Mode,
					ModelName:      oldModel,
					TuningProtocol: oldProto,
					GatewayAccess:  &GatewayAccessInfo{APIKeyPrefix: oldKeyPrefix.String},
				}
				if oldKeyID.String != "" {
					idCopy := oldKeyID.String
					oldDepOut.GatewayAccess.APIKeyID = &idCopy
				}
				if plan, pErr := s.planReloadKeyInTx(ctx, tx, oldDepOut, oldKeyID.String, intent.ModelName, true); pErr == nil {
					if applied, aErr := plan.apply(ctx, tx, intent.OldDepID, intent.DepID, oldKeyID.String, intent.ModelName, nowISO, candidate); aErr == nil && applied.id != "" {
						k = applied
						inheritedKey = true
					}
				}
			} else if _, stopErr := deployments.StopActiveInTx(ctx, tx, []deployments.StopTarget{{ID: intent.OldDepID}}); stopErr != nil {
				return stopErr
			}
		} else if intent.OldDepID != "" {
			if _, stopErr := deployments.StopActiveInTx(ctx, tx, []deployments.StopTarget{{ID: intent.OldDepID}}); stopErr != nil {
				return stopErr
			}
		}
		if !inheritedKey {
			if intent.OldDepID != "" {
				if err := deployments.DisableEndedKeysInTx(ctx, tx, intent.OldDepID); err != nil {
					return err
				}
			}
			var kErr error
			k, kErr = s.readModelKeyForUpdate(ctx, tx, intent.Mode, intent.ModelName, "")
			if kErr != nil {
				return kErr
			}
			if k.id == "" || s.validateModelKey(k, intent.ModelName, protocol) != nil {
				fixedMode, fixedModel := "", ""
				if intent.FixedModelKey {
					fixedMode, fixedModel = intent.Mode, intent.ModelName
				}
				k = candidate
				if _, execErr := tx.ExecContext(ctx, `
INSERT INTO gateway_keys (id,name,key_hash,key_prefix,key_encrypted,scopes_json,allowed_models_json,rate_limit_rpm,enabled,created_at,fixed_mode,fixed_model)
VALUES (?, ?, ?, ?, ?, ?, ?, 120, 1, ?, ?, ?)`,
					k.id, fmt.Sprintf("重启收编专属 · %s (%s)", intent.RecipeName, intent.DepID), k.hash, k.prefix, k.encrypted, string(scopesBytes), string(allowedBytes), nowISO, fixedMode, fixedModel); execErr != nil {
					return execErr
				}
			}
		}
		createdAt := intent.CreatedAt
		if createdAt == "" {
			createdAt = nowISO
		}
		if _, execErr := tx.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at, ready_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			intent.DepID, intent.RecipeID, intent.RecipeName, intent.NodeID, intent.NodeName, status,
			string(paramsBytes), accessURL, string(logsBytes), intent.ModelName,
			baseURL, endpointURL, protocol,
			k.id, k.prefix, string(tuningBytes), intent.Mode, createdAt, readyAt); execErr != nil {
			return execErr
		}
		if err := deleteDeployIntentInTx(ctx, tx, intent.DepID); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		slog.Warn("重启收编孤儿部署入库失败，保留意图待下次重试", "dep_id", intent.DepID, "err", redactSecrets(err.Error()))
		return false
	}
	s.bumpNodeEpoch(intent.NodeID)
	s.writeAudit(ctx, "system", "deployment.intent_recovered", intent.DepID, "ok", fmt.Sprintf("控制面重启后已自动收编节点 %s 端口 %d 的运行中模型 %s（状态 %s）", intent.NodeID, intent.Port, intent.ModelName, status))
	return true
}
