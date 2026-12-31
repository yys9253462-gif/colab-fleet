// 包 recipes 的远端模型就绪度监测、单卡 nvidia-smi 实时遥测解析与节点表回写逻辑。
package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/deployments"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// LiveProbeParsed 表示从远端探针标准输出解析出的结构化状态与显卡遥测。
type LiveProbeParsed struct {
	StartupProgress *DeploymentStartupProgress
	InferenceSpeed  *DeploymentInferenceSpeed
	HTTPCode        int
	hasHTTPStatus   bool
	ProcessAlive    bool
	hasProcessState bool
	ServedModels    []string
	SemanticStatus  string // "" | "ok" | "fail" | "skip"
	SemanticReason  string
	SemanticDetail  string
	Logs            []string
	rawLogs         []string
	VRAMUsedGB      *float64
	VRAMTotalGB     *float64
	VRAMPercent     *float64
	GPUUtilPercent  *float64
	GPUTemperatureC *float64
}

// GetDeploymentLiveStatus 只读探测单个部署的实时启动阶段、脱敏日志与单卡 nvidia-smi 遥测并回写 pool_nodes。
func (s *Service) GetDeploymentLiveStatus(ctx context.Context, depID string) (DeploymentLiveStatusResponse, error) {
	dep, err := s.getDeploymentOut(ctx, depID, "", nil)
	if err != nil {
		return DeploymentLiveStatusResponse{}, err
	}
	if dep.Mode != s.currentMode(ctx) {
		return DeploymentLiveStatusResponse{}, ErrNotFound
	}
	port := resolveDeploymentPort(dep.Params, nil, derefString(dep.AccessURL), dep.TuningProtocol)
	nowTime := s.nowUTC()
	now := nowTime.Format("2006-01-02T15:04:05Z")
	readyAt := strings.TrimSpace(dep.ReadyAt)

	if dep.Status == "stopped" || dep.Status == "failed" {
		return currentDeploymentStatus(dep, port, nowTime, false), nil
	}

	beginSample := func() (uint64, gpuProbeTicket, []string, error) {
		epoch := s.nodeEpoch(dep.NodeID)
		ticket, err := s.issueGPUProbe(ctx, dep.NodeID)
		if err != nil {
			return epoch, ticket, nil, err
		}
		active, err := s.nodeActiveDeploymentIDs(ctx, dep.NodeID, dep.Mode)
		return epoch, ticket, active, err
	}
	if dep.Mode == string(core.ModeSimulation) {
		probeEpoch, ticket, activeBefore, snapshotErr := beginSample()
		total := 24.0
		used := 0.0
		_ = s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(vram_total_gb, 0), COALESCE(vram_used_gb, 0) FROM pool_nodes WHERE id = ?`, dep.NodeID).Scan(&total, &used)
		if total <= 0 {
			total = 24.0
		}
		if used <= 0 {
			if rec, rErr := s.GetRecipe(ctx, dep.RecipeID); rErr == nil && rec.EstimatedVRAMGB > 0 {
				used = minFloat(rec.EstimatedVRAMGB, total*0.85)
			} else {
				used = total * 0.25
			}
		}
		used = roundTo(minFloat(used, total), 2)
		total = roundTo(total, 2)
		pct := roundTo(minFloat(100.0, maxFloat(0.0, (used/total)*100.0)), 1)
		util, temp := 24.0, 38.0
		// 演练模式探活同样安全回写 pool_nodes 显存与利用率，并在首次就绪时原子持久化 ready_at（二次探活绝不覆写）。
		if snapshotErr != nil || !s.writeBackNodeGPUGuarded(ctx, dep, probeEpoch, activeBefore, ticket, &used, &total, &util, &temp) {
			latest, err := s.getDeploymentOut(ctx, depID, "", nil)
			if err != nil {
				return DeploymentLiveStatusResponse{}, err
			}
			return currentDeploymentStatus(latest, port, s.nowUTC(), false), nil
		}
		if readyAt == "" {
			if pReadyAt, pErr := s.persistReadyAtIfEmpty(ctx, dep.ID, now); pErr == nil && pReadyAt != "" {
				readyAt = pReadyAt
			}
		}
		return DeploymentLiveStatusResponse{
			DeploymentID: dep.ID, NodeID: dep.NodeID, ModelName: dep.ModelName, Mode: dep.Mode,
			Stage: "ready", StageLabel: "已就绪", Ready: true, ProcessAlive: true, Port: port, LatencyMS: 12,
			RecentLogs: []string{"[离线演练] 仿真模型服务运行正常"}, Hint: "离线演练模型已就绪，可直接测试。",
			VRAMUsedGB: &used, VRAMTotalGB: &total, VRAMPercent: &pct, GPUUtilPercent: &util, GPUTemperatureC: &temp,
			ReadyAt: readyAt, ElapsedSeconds: computeDeploymentElapsedSeconds(dep.CreatedAt, readyAt, "running", nowTime),
			CheckedAt: now,
		}, nil
	}

	recWF := s.recipeWorkflowForProbe(ctx, dep.RecipeID)
	healthPath := "/v1/models"
	if dep.EngineType == string(catalog.EngineStrata) || dep.EngineType == string(catalog.EngineBasalt) || (dep.TuningProtocol != string(catalog.ProtocolChat) && !isSGLangOmniPipelineOrModel(dep.ModelName, dep.Params, recWF)) {
		healthPath = "/health"
	}
	var speedEngine string
	if dep.TuningProtocol == string(catalog.ProtocolChat) {
		switch dep.EngineType {
		case string(catalog.EngineLlamaServer), string(catalog.EngineVLLM), string(catalog.EngineBasalt):
			speedEngine = dep.EngineType
		case string(catalog.EngineStrata):
			if strings.EqualFold(extractStringParam(dep.Params, recWF, "strata_family", ""), "q4_lite") {
				speedEngine = "strata-q4-lite"
			} else {
				speedEngine = string(catalog.EngineStrata)
			}
		}
	}
	expectedLog := expectedLogFileForDeployment(dep, port)
	semanticSupported := speedEngine == string(catalog.EngineLlamaServer) || speedEngine == string(catalog.EngineStrata) || speedEngine == "strata-q4-lite"
	semanticProbe := semanticSupported && s.semanticProbeDue(dep.ID, dep.Status, nowTime)
	probeScript, err := runtimes.RenderHealthProbe(runtimes.HealthProbeParams{
		Port:            port,
		HealthPath:      healthPath,
		ExpectedLogFile: expectedLog,
		SpeedEngine:     speedEngine,
		SpeedModel:      dep.ModelName,
		SemanticProbe:   semanticProbe,
	})
	if err != nil {
		return DeploymentLiveStatusResponse{}, err
	}
	if s.executor == nil {
		return DeploymentLiveStatusResponse{
			DeploymentID: dep.ID, NodeID: dep.NodeID, ModelName: dep.ModelName, Mode: dep.Mode,
			Stage: "unknown", StageLabel: "未挂载执行器", Ready: false, ProcessAlive: false, Port: port,
			RecentLogs: []string{}, Hint: "当前控制面未配置远端隧道执行器。",
			ReadyAt: readyAt, ElapsedSeconds: computeDeploymentElapsedSeconds(dep.CreatedAt, readyAt, dep.Status, nowTime),
			CheckedAt: now,
		}, nil
	}

	probeEpoch, ticket, activeBefore, snapshotErr := beginSample()
	t0 := time.Now()
	stdout, _, exitCode, execErr := s.executor.ExecNodeCommand(ctx, dep.NodeID, probeScript, 20*time.Second)
	latMS := int(time.Since(t0).Milliseconds())
	nowTime = s.nowUTC()
	now = nowTime.Format(time.RFC3339)
	if execErr != nil || exitCode != 0 {
		return DeploymentLiveStatusResponse{
			DeploymentID: dep.ID, NodeID: dep.NodeID, ModelName: dep.ModelName, Mode: dep.Mode,
			Stage: "unknown", StageLabel: "探测异常", Ready: false, ProcessAlive: false, Port: port, LatencyMS: latMS,
			RecentLogs: []string{}, Hint: "远端探针执行超时或节点离线，请稍后重试。",
			ReadyAt: readyAt, ElapsedSeconds: computeDeploymentElapsedSeconds(dep.CreatedAt, readyAt, dep.Status, nowTime),
			CheckedAt: now,
		}, nil
	}

	parsed := ParseLiveProbeOutput(stdout)
	// 暂时探活超时的在线模型不能重放启动期旧进度。
	if readyAt != "" || dep.Status == "running" || dep.Status == "deployed" {
		parsed.StartupProgress = nil
	}
	allowUnidentifiedHTTP200 := strings.EqualFold(dep.EngineType, "custom") || isSGLangOmniPipelineOrModel(dep.ModelName, dep.Params, recWF)
	stage, label, ready, hint := classifyLiveStage(parsed, dep.ModelName, allowUnidentifiedHTTP200)
	nextStatus := dep.Status
	shouldResetFails := false
	shouldResetSemanticFails := false
	deferFailDecision := false
	deferSemanticFail := false
	isOnlineStatus := dep.Status == "running" || dep.Status == "deployed"
	if core.IsActiveDeploymentStatus(dep.Status) {
		switch {
		case ready:
			shouldResetFails = true
			if parsed.SemanticStatus == "ok" {
				shouldResetSemanticFails = true
			}
			nextStatus = "running"
		case stage == "failed":
			// 在线运行态对非确凿崩溃的语义探活失败（如单次瞬时 http_500 / empty_output / embedded_error）引入连续 2 次防误杀耐受，
			// 避免健康在线模型被单次抖动永久置 failed 并停用密钥；启动就绪门禁与确凿崩溃（peg_native_500 / nan_logits / nan_collapse / degenerate_repeat / garbage_repeat）仍立即拦截。
			if isOnlineStatus && parsed.SemanticStatus == "fail" && !isDefinitiveSemanticCrash(parsed.SemanticReason) {
				deferSemanticFail = true
			} else {
				shouldResetFails = true
				shouldResetSemanticFails = true
				nextStatus = "failed"
			}
		case isOnlineStatus && stage != "unknown":
			// 引擎明确进入崩溃重载（HTTP 503 或语义探活报告 reloading）时立即切回 starting 隔离旧就绪态，绝不继续按可用放行；
			// 其余满载推流/长推理偶发超时（HTTP 000）或普通非 200 且进程仍存活时，保持连续 3 次防抖策略。
			if parsed.HTTPCode == 503 || (parsed.SemanticStatus == "skip" && strings.EqualFold(parsed.SemanticReason, "reloading")) {
				shouldResetFails = true
				shouldResetSemanticFails = true
				nextStatus = "starting"
			} else if parsed.ProcessAlive && parsed.HTTPCode != 200 {
				deferFailDecision = true
			} else {
				shouldResetFails = true
				shouldResetSemanticFails = true
				nextStatus = "starting"
			}
		}
	}
	// 在线运行态遇一般性语义失败时，先核验数据库状态与节点代际未变更，再原子递增连续失败计数；
	// 首次失败保持在线不停用密钥并解除冷却等待复检，连续满 2 次再确认置 failed 停用密钥。
	if deferSemanticFail {
		var current string
		if qErr := s.store.Reader().QueryRowContext(ctx, `SELECT status, COALESCE(ready_at, '') FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&current, &readyAt); qErr != nil {
			return DeploymentLiveStatusResponse{}, qErr
		}
		if current != dep.Status || s.nodeEpoch(dep.NodeID) != probeEpoch {
			dep.Status, dep.ReadyAt = current, readyAt
			dep.Logs = nil
			return currentDeploymentStatus(dep, port, s.nowUTC(), false), nil
		}
		semFails := s.recordSemanticFailure(dep.ID)
		if semFails < semanticTransientFailThreshold {
			nextStatus = dep.Status
			stage = "ready"
			label = "已就绪"
			ready = true
			hint = fmt.Sprintf("推理语义探活偶发异常（%s，连续失败 %d/%d 次），暂保持在线并将在下次复检确认。", parsed.SemanticReason, semFails, semanticTransientFailThreshold)
			s.clearSemanticProbeCooldown(dep.ID)
		} else {
			shouldResetFails = true
			shouldResetSemanticFails = true
			nextStatus = "failed"
		}
	}
	// 高负载进程存活但端口未响应时，先核验数据库状态与节点代际未变更，再原子递增连续失败计数，消除高并发探活竞态（A23-08）。
	if deferFailDecision {
		var current string
		if qErr := s.store.Reader().QueryRowContext(ctx, `SELECT status, COALESCE(ready_at, '') FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&current, &readyAt); qErr != nil {
			return DeploymentLiveStatusResponse{}, qErr
		}
		if current != dep.Status || s.nodeEpoch(dep.NodeID) != probeEpoch {
			dep.Status, dep.ReadyAt = current, readyAt
			dep.Logs = nil
			return currentDeploymentStatus(dep, port, s.nowUTC(), false), nil
		}
		fails := s.recordProbeFailure(dep.ID)
		if fails < 3 {
			nextStatus = dep.Status
			hint = fmt.Sprintf("远端推理进程存活（可能处于高负载推流排队，HTTP %03d），保持在线状态（连续探针未就绪 %d/3 次）。", parsed.HTTPCode, fails)
		} else {
			nextStatus = "starting"
			hint = fmt.Sprintf("远端进程存活但已连续 %d 次探针未就绪（HTTP %03d），已临时切回启动观测态。", fails, parsed.HTTPCode)
		}
	}
	// 远端调用期间，重配、停服、重置或另一个探针都可能抢先完成。
	// 必须先完成状态跃迁与当前部署状态复核，再在代际与节点锁守卫下回写显卡显存，彻底杜绝迟到探针把已重置空卡污染为假满载。
	var evidenceLines []string
	if nextStatus == "failed" {
		if parsed.SemanticStatus == "fail" {
			hint = semanticFailureHint(parsed)
			evidenceLines = []string{failurePrefix + hint}
		} else {
			hint, evidenceLines = deploymentFailureEvidenceLines(parsed)
		}
		if parsed.HTTPCode == 200 {
			parsed.Logs = append([]string(nil), evidenceLines...)
		} else if len(evidenceLines) > 1 {
			parsed.Logs = append([]string(nil), evidenceLines...)
		}
	}
	hasGPU := parsed.VRAMUsedGB != nil || parsed.VRAMTotalGB != nil || parsed.GPUUtilPercent != nil || parsed.GPUTemperatureC != nil
	transitionedToFailed := false
	if nextStatus != dep.Status {
		if snapshotErr != nil || ticket.seq <= 0 {
			err = sql.ErrNoRows
		} else {
			// 状态跃迁与进程退出均须核验本探针票据未过期；若本次另有显卡读数，保留本票据供后续带条件回写使用。
			floor := ticket.seq
			if hasGPU {
				floor--
			}
			readyAt, err = s.persistProbeTransition(ctx, dep, nextStatus, now, evidenceLines, probeEpoch, ticket, floor)
			if err != nil && !errors.Is(err, sql.ErrNoRows) && !errors.Is(err, ErrConflict) {
				return DeploymentLiveStatusResponse{}, err
			}
			if err == nil && nextStatus == "failed" {
				transitionedToFailed = true
				slog.Warn("远端模型部署启动失败", "deployment_id", dep.ID, "node_id", dep.NodeID, "model", dep.ModelName, "reason", hint, "tail_lines", max(0, len(evidenceLines)-1))
			}
		}
	}
	if nextStatus == dep.Status || err != nil {
		var current string
		if qErr := s.store.Reader().QueryRowContext(ctx, `SELECT status, COALESCE(ready_at, '') FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&current, &readyAt); qErr != nil {
			return DeploymentLiveStatusResponse{}, qErr
		}
		if current != dep.Status || err != nil {
			dep.Status, dep.ReadyAt = current, readyAt
			dep.Logs = nil // 迟到的探针不能把旧日志与旧显存归给当前部署。
			return currentDeploymentStatus(dep, port, s.nowUTC(), errors.Is(err, ErrConflict)), nil
		}
	}
	// 仅在票据与当前状态均核验有效后才提交连续探针计数重置，防止迟到探针污染活跃部署计数。
	if shouldResetFails {
		s.resetProbeFailure(dep.ID)
	}
	if shouldResetSemanticFails {
		s.resetSemanticFailure(dep.ID)
	}
	expectedActiveAfter := activeBefore
	if transitionedToFailed {
		expectedActiveAfter = removeStringFromSlice(activeBefore, dep.ID)
	}
	// 进度属于部署，显存和温度属于整张卡。拒绝迟到采样时也要清空响应，
	// 否则浏览器仍会让这次旧读数覆盖已刷新的节点快照。
	if hasGPU {
		if snapshotErr != nil {
			slog.Warn("获取部署集合失败，已跳过本次显卡遥测", "deployment_id", dep.ID)
		}
		if snapshotErr != nil || !s.writeBackNodeGPUGuarded(ctx, dep, probeEpoch, expectedActiveAfter, ticket, parsed.VRAMUsedGB, parsed.VRAMTotalGB, parsed.GPUUtilPercent, parsed.GPUTemperatureC) {
			parsed.VRAMUsedGB, parsed.VRAMTotalGB, parsed.VRAMPercent = nil, nil, nil
			parsed.GPUUtilPercent, parsed.GPUTemperatureC = nil, nil
		}
	}
	// 只有当前端口已确认部署模型身份，才向用户报告该模型的速度。
	var speed *DeploymentInferenceSpeed
	if ready && parsed.ProcessAlive {
		if speedSourceMatchesEngine(parsed.InferenceSpeed, speedEngine) {
			speed = parsed.InferenceSpeed
		} else if speedEngine == string(catalog.EngineLlamaServer) {
			speed = s.latestLlamaResponseSpeed(ctx, dep.ID)
		} else if speedEngine == string(catalog.EngineStrata) || speedEngine == "strata-q4-lite" {
			speed = s.latestResponseSpeed(ctx, dep.ID, "strata_response")
		} else if speedEngine == string(catalog.EngineBasalt) {
			speed = s.latestResponseSpeed(ctx, dep.ID, "basalt_response")
		}
	}
	// 状态未跃迁（升级前已在线或已失败的历史记录）不补写 ready_at，否则首次探活会把耗时记成"升级至今"。
	return DeploymentLiveStatusResponse{
		DeploymentID: dep.ID, NodeID: dep.NodeID, ModelName: dep.ModelName, Mode: dep.Mode,
		Stage: stage, StageLabel: label, Ready: ready, ProcessAlive: parsed.ProcessAlive,
		Port: port, LatencyMS: latMS, RecentLogs: parsed.Logs, Hint: hint, InferenceSpeed: speed, StartupProgress: parsed.StartupProgress,
		VRAMUsedGB: parsed.VRAMUsedGB, VRAMTotalGB: parsed.VRAMTotalGB, VRAMPercent: parsed.VRAMPercent,
		GPUUtilPercent: parsed.GPUUtilPercent, GPUTemperatureC: parsed.GPUTemperatureC,
		ReadyAt: readyAt, ElapsedSeconds: computeDeploymentElapsedSeconds(dep.CreatedAt, readyAt, nextStatus, nowTime),
		CheckedAt: now,
	}, nil
}

// 只在应用状态跃迁时与节点部署操作互斥，远端探测全程不占用节点锁。
// 同端口重配或跨副本状态切换可能造成同名状态 ABA 复现，必须在持锁后校验本机节点代际与主库显卡采样版本号，过期探针直接丢弃。
func (s *Service) persistProbeTransition(ctx context.Context, dep RecipeDeploymentOut, nextStatus, now string, evidenceLines []string, expectedEpoch uint64, ticket gpuProbeTicket, floor int64) (string, error) {
	if s.nodeEpoch(dep.NodeID) != expectedEpoch {
		return "", sql.ErrNoRows
	}
	ctx, release, err := s.lockNodeOperation(ctx, dep.Mode, dep.NodeID)
	if err != nil {
		return "", err
	}
	defer release()
	if s.nodeEpoch(dep.NodeID) != expectedEpoch {
		return "", sql.ErrNoRows
	}
	var readyAt string
	err = db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if ticket.seq > 0 {
			// 新节点首次带显卡读数跃迁（ticket.seq=1, floor=0）允许保留 gpu_sample_revision=0，
			// 使随后的 writeBackNodeGPUGuarded（要求 < ticket.seq）不被自身拒收（A23-04）。
			nextSample := max(int64(0), floor)
			res, err := tx.ExecContext(ctx, `UPDATE pool_nodes
				SET gpu_sample_revision = CASE WHEN gpu_sample_revision < ? THEN ? ELSE gpu_sample_revision END
				WHERE id = ? AND mode = ? AND status IN ('running', 'warm') AND created_at = ? AND gpu_sample_revision < ? AND gpu_revision >= ?`,
				nextSample, nextSample, dep.NodeID, dep.Mode, ticket.created, ticket.seq, ticket.seq)
			if err != nil {
				return err
			}
			affected, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if affected != 1 {
				return sql.ErrNoRows
			}
		}
		stamp := nextStatus == "running" || nextStatus == "failed"
		var logsJSON string
		err = tx.QueryRowContext(ctx, `
UPDATE recipe_deployments
SET status = ?, ready_at = CASE WHEN ? AND COALESCE(ready_at, '') = '' THEN ? ELSE ready_at END
WHERE id = ? AND status = ?
RETURNING COALESCE(ready_at, ''), CASE WHEN status = 'failed' THEN logs_json ELSE '' END`,
			nextStatus, stamp, now, dep.ID, dep.Status).Scan(&readyAt, &logsJSON)
		if err != nil {
			return err
		}
		if nextStatus == "failed" {
			// 状态更新已锁定该行。两种数据库统一追加诊断（含脱敏尾行），旧日志损坏时保留原值。
			var logs []string
			if len(evidenceLines) > 0 && json.Unmarshal([]byte(logsJSON), &logs) == nil {
				raw, err := json.Marshal(append(logs, evidenceLines...))
				if err != nil {
					return err
				}
				if _, err = tx.ExecContext(ctx, "UPDATE recipe_deployments SET logs_json = ? WHERE id = ?", string(raw), dep.ID); err != nil {
					return err
				}
			}
			if err := deployments.DisableEndedKeysInTx(ctx, tx, dep.ID); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	return readyAt, err
}

// 当旧探测失效时只返回控制面已确认的状态，避免混入旧端口的日志或计时。
func currentDeploymentStatus(dep RecipeDeploymentOut, port int, now time.Time, busy bool) DeploymentLiveStatusResponse {
	out := DeploymentLiveStatusResponse{
		DeploymentID: dep.ID, NodeID: dep.NodeID, ModelName: dep.ModelName, Mode: dep.Mode,
		Port: port, RecentLogs: []string{}, ReadyAt: dep.ReadyAt,
		ElapsedSeconds: computeDeploymentElapsedSeconds(dep.CreatedAt, dep.ReadyAt, dep.Status, now),
		CheckedAt:      now.Format("2006-01-02T15:04:05Z"),
	}
	switch {
	case dep.Status == "stopped":
		out.Stage, out.StageLabel, out.Hint = "stopped", "已停服", "当前部署已停止运行。"
	case dep.Status == "failed":
		out.Stage, out.StageLabel, out.Hint = "failed", "部署已失败", "当前部署已失败，请检查启动日志。"
		for i := len(dep.Logs) - 1; i >= 0; i-- {
			if strings.HasPrefix(dep.Logs[i], failurePrefix) {
				out.RecentLogs = append([]string(nil), dep.Logs[i:]...)
				out.Hint = strings.TrimPrefix(dep.Logs[i], failurePrefix)
				break
			}
		}
	case busy:
		out.Stage, out.StageLabel, out.Hint = "unknown", "节点调整中", "节点正在处理部署操作，请稍后刷新。"
	case dep.Status == "running" || dep.Status == "deployed":
		out.Stage, out.StageLabel, out.Hint = "ready", "已就绪", "更新的探测已确认模型就绪。"
		out.Ready, out.ProcessAlive = true, true
	default:
		out.Stage, out.StageLabel, out.Hint = "starting", "启动中", "部署状态已更新，请稍后刷新。"
	}
	return out
}

// persistReadyAtIfEmpty 原子记录部署首次就绪或失败时间，已存在非空 ready_at 时绝不覆写。
func (s *Service) persistReadyAtIfEmpty(ctx context.Context, depID, nowISO string) (string, error) {
	if err := db.RunWithRetry(ctx, 3, func() error {
		_, execErr := s.store.SQL.ExecContext(ctx, `
UPDATE recipe_deployments
SET ready_at = CASE WHEN COALESCE(ready_at, '') = '' THEN ? ELSE ready_at END
WHERE id = ? AND COALESCE(ready_at, '') = ''`, nowISO, depID)
		return execErr
	}); err != nil {
		return "", err
	}
	var saved string
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(ready_at, '') FROM recipe_deployments WHERE id = ?`, depID).Scan(&saved); err != nil {
		return nowISO, nil
	}
	return saved, nil
}

// CheckDeploymentHealth 提供轻量的单部署存活健康状态接口，准确区分停服、失败、节点离线与不可达。
func (s *Service) CheckDeploymentHealth(ctx context.Context, depID string) (DeploymentHealthResponse, error) {
	live, err := s.GetDeploymentLiveStatus(ctx, depID)
	if err != nil {
		return DeploymentHealthResponse{}, err
	}
	status := "unreachable"
	var httpCode *int
	switch {
	case live.Ready:
		status = "healthy"
		c := 200
		httpCode = &c
	case live.Stage == "stopped":
		status = "stopped"
	case live.Stage == "failed":
		status = "failed"
	case live.Stage == "unknown":
		if live.NodeID != "" && s.store != nil && s.store.Reader() != nil {
			var nodeStatus string
			if qErr := s.store.Reader().QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id = ?`, live.NodeID).Scan(&nodeStatus); qErr != nil || (nodeStatus != "running" && nodeStatus != "warm") {
				status = "node_offline"
			}
		}
	}
	return DeploymentHealthResponse{
		DeploymentID: live.DeploymentID,
		NodeID:       live.NodeID,
		ModelName:    live.ModelName,
		Mode:         live.Mode,
		Healthy:      live.Ready,
		Status:       status,
		HTTPStatus:   httpCode,
		LatencyMS:    live.LatencyMS,
		Diagnostic:   live.Hint,
		CheckedAt:    live.CheckedAt,
	}, nil
}

// ParseLiveProbeOutput 解析 health_probe.sh 输出的 HTTP 状态、模型清单、脱敏日志与 nvidia-smi 显卡遥测。
func ParseLiveProbeOutput(stdout string) LiveProbeParsed {
	var out LiveProbeParsed
	out.Logs = []string{}
	normalized := strings.ReplaceAll(strings.ReplaceAll(stdout, "\r\n", "\n"), "\r", "\n")
	inLog := false
	// 远端日志内容不可信：日志里若出现 "__NEXUS_LOG_END__" 整行，后续伪造的状态行会被当成标记。
	// 探针总是先输出 HTTP/ALIVE/MODELS 再输出日志段，因此这三类标记只采信日志段开始之前、且只取第一次出现。
	logStarted := false

	lines := strings.Split(normalized, "\n")
	lastEnd := -1
	for i := len(lines) - 1; i >= 0; i-- {
		if strings.TrimSpace(lines[i]) == "__NEXUS_LOG_END__" {
			lastEnd = i
			break
		}
	}
	for idx, rawLine := range lines {
		line := strings.TrimSpace(rawLine)
		if logStarted && !inLog && (strings.HasPrefix(line, "__NEXUS_HTTP__:") || strings.HasPrefix(line, "__NEXUS_ALIVE__:") || strings.HasPrefix(line, "__NEXUS_SERVED_MODELS__:") || strings.HasPrefix(line, "__NEXUS_SEMANTIC__:") || line == "__NEXUS_LOG_START__") {
			continue
		}
		switch {
		case line == "__NEXUS_LOG_END__" && idx == lastEnd:
			inLog = false
		case inLog:
			if line != "" {
				out.Logs = append(out.Logs, redactSecrets(line))
			}
		case strings.HasPrefix(line, "__NEXUS_HTTP__:") && out.hasHTTPStatus:
		case strings.HasPrefix(line, "__NEXUS_ALIVE__:") && out.hasProcessState:
		case strings.HasPrefix(line, "__NEXUS_HTTP__:"):
			code, err := strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "__NEXUS_HTTP__:")))
			out.HTTPCode, out.hasHTTPStatus = code, err == nil && (code == 0 || (code >= 100 && code <= 599))
		case strings.HasPrefix(line, "__NEXUS_ALIVE__:"):
			value := strings.TrimSpace(strings.TrimPrefix(line, "__NEXUS_ALIVE__:"))
			out.ProcessAlive, out.hasProcessState = value == "1", value == "1" || value == "0"
		case strings.HasPrefix(line, "__NEXUS_SERVED_MODELS__:"):
			raw := strings.TrimSpace(strings.TrimPrefix(line, "__NEXUS_SERVED_MODELS__:"))
			for _, m := range strings.Split(raw, ",") {
				if cm := strings.TrimSpace(m); cm != "" {
					out.ServedModels = append(out.ServedModels, cm)
				}
			}
		case !logStarted && out.InferenceSpeed == nil && strings.HasPrefix(line, "__NEXUS_SPEED__:"):
			out.InferenceSpeed = parseInferenceSpeed(strings.TrimPrefix(line, "__NEXUS_SPEED__:"))
		case !logStarted && out.SemanticStatus == "" && strings.HasPrefix(line, "__NEXUS_SEMANTIC__:"):
			parseSemanticProbeLine(strings.TrimPrefix(line, "__NEXUS_SEMANTIC__:"), &out)
		case line == "__NEXUS_LOG_START__":
			inLog, logStarted = true, true
			clearGPU(&out)
		case strings.HasPrefix(line, "__NEXUS_GPU__:"):
			parseGPUMetricsLine(strings.TrimPrefix(line, "__NEXUS_GPU__:"), &out)
		}
	}
	// 在压缩日志窗口前保留完整脱敏日志副本，供故障归因与进度提取使用，避免先截 20 行丢根因（A23-03）。
	out.rawLogs = append([]string(nil), out.Logs...)
	if out.hasHTTPStatus && out.HTTPCode != 200 && out.hasProcessState && out.ProcessAlive {
		out.StartupProgress = latestStartupProgress(out.Logs)
	}
	out.Logs = limitProbeLogs(out.Logs)
	return out
}

func clearGPU(out *LiveProbeParsed) {
	out.VRAMTotalGB, out.VRAMUsedGB, out.VRAMPercent, out.GPUUtilPercent, out.GPUTemperatureC = nil, nil, nil, nil, nil
}

func parseGPUMetricsLine(csvLine string, out *LiveProbeParsed) {
	clearGPU(out)
	parts := strings.Split(csvLine, ",")
	if len(parts) < 2 {
		return
	}
	parseNum := func(s string) (float64, bool) {
		c := strings.TrimSpace(s)
		if c == "" || strings.EqualFold(c, "N/A") || c == "[N/A]" || c == "-" {
			return 0, false
		}
		v, err := strconv.ParseFloat(c, 64)
		return v, err == nil
	}
	totMiB, okTot := parseNum(parts[0])
	usedMiB, okUsed := parseNum(parts[1])
	if okTot && totMiB > 0 {
		v := roundTo(totMiB/1024.0, 2)
		out.VRAMTotalGB = &v
	}
	if okUsed && usedMiB >= 0 {
		v := roundTo(usedMiB/1024.0, 2)
		out.VRAMUsedGB = &v
	}
	if okTot && totMiB > 0 && okUsed && usedMiB >= 0 {
		pct := roundTo(minFloat(100.0, maxFloat(0.0, (usedMiB/totMiB)*100.0)), 1)
		out.VRAMPercent = &pct
	}
	if len(parts) >= 3 {
		if util, ok := parseNum(parts[2]); ok && util >= 0 {
			v := roundTo(minFloat(100.0, util), 1)
			out.GPUUtilPercent = &v
		}
	}
	if len(parts) >= 4 {
		if temp, ok := parseNum(parts[3]); ok && temp >= -20 && temp <= 150 {
			v := roundTo(temp, 1)
			out.GPUTemperatureC = &v
		}
	}
}

func classifyLiveStage(p LiveProbeParsed, expectedModel string, customEngine bool) (stage, label string, ready bool, hint string) {
	if !p.hasHTTPStatus || !p.hasProcessState {
		return "unknown", "探测数据不完整", false, "本次探针未报告完整的 HTTP 和进程状态，请重新探测。"
	}
	if p.HTTPCode == 200 {
		if len(p.ServedModels) != 0 {
			for _, model := range p.ServedModels {
				if strings.EqualFold(model, expectedModel) {
					if p.SemanticStatus == "fail" {
						return "failed", "推理语义异常", false, semanticFailureHint(p)
					}
					if p.SemanticStatus == "skip" && strings.EqualFold(p.SemanticReason, "reloading") {
						return "loading", "引擎重载中", false, "检测到推理引擎正在自动重载恢复中，暂不可用，请稍候完成就绪校验。"
					}
					return "ready", "已就绪", true, fmt.Sprintf("端口已报告目标模型「%s」。", expectedModel)
				}
			}
			return "failed", "模型不匹配", false, fmt.Sprintf("当前端口报告的模型与部署目标「%s」不一致。", expectedModel)
		}
		if !customEngine {
			return "starting", "等待模型确认", false, "端口已响应，尚未报告目标模型。"
		}
		return "ready", "已就绪", true, fmt.Sprintf("模型「%s」已就绪并通过端口探活，可立即调用。", expectedModel)
	}
	if !p.ProcessAlive {
		return "failed", "进程已退出", false, "推理进程已退出且端口未监听，请检查日志中的显存或依赖提示。"
	}
	if progress := p.StartupProgress; progress != nil {
		switch progress.Phase {
		case "downloading":
			return "downloading", "下载权重", false, "正在下载模型权重。"
		case "loading":
			return "loading", "加载分片", false, "引擎正在加载权重并初始化显存。"
		case "compiling":
			return "compiling", "编译引擎", false, "正在编译推理引擎，完成后还需确认服务就绪。"
		}
	}
	if p.HTTPCode == 503 {
		return "loading", "加载分片", false, "推理服务正在载入模型权重（HTTP 503 加载中），请稍候。"
	}
	return "starting", "启动中", false, "远端服务进程存活，正在完成初始化监听。"
}

func (s *Service) peekProbeFailure(depID string) int {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	return s.probeFails[depID]
}

func (s *Service) recordProbeFailure(depID string) int {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.probeFails == nil {
		s.probeFails = make(map[string]int)
	}
	s.probeFails[depID]++
	return s.probeFails[depID]
}

func (s *Service) resetProbeFailure(depID string) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	delete(s.probeFails, depID)
	delete(s.watcherLastProbed, depID)
}

const (
	semanticProbeCooldown          = 120 * time.Second
	semanticTransientFailThreshold = 2
)

// isDefinitiveSemanticCrash 判断语义探活失败原因是否属于确凿不可自愈的推理引擎或数值崩塌。
// 确凿崩溃（peg_native_500 / nan_logits / nan_collapse / degenerate_repeat / garbage_repeat / resident_bf16_error / prefill_400）立即拦截；
// 一般性瞬时错误（http_500 / empty_output / embedded_error / invalid_json）在运行态受连续失败耐受保护防误杀。
func isDefinitiveSemanticCrash(reason string) bool {
	switch strings.ToLower(strings.TrimSpace(reason)) {
	case "peg_native_500", "nan_logits", "nan_collapse", "degenerate_repeat", "garbage_repeat", "resident_bf16_error", "prefill_400":
		return true
	default:
		return false
	}
}

func (s *Service) peekSemanticFailure(depID string) int {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	return s.semanticFails[depID]
}

func (s *Service) recordSemanticFailure(depID string) int {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	if s.semanticFails == nil {
		s.semanticFails = make(map[string]int)
	}
	s.semanticFails[depID]++
	return s.semanticFails[depID]
}

func (s *Service) resetSemanticFailure(depID string) {
	s.probeMu.Lock()
	defer s.probeMu.Unlock()
	delete(s.semanticFails, depID)
}

func (s *Service) clearSemanticProbeCooldown(depID string) {
	key := semanticProbeKey{svc: s, depID: depID}
	semanticProbeMu.Lock()
	delete(semanticProbeLast, key)
	semanticProbeMu.Unlock()
}

type semanticProbeKey struct {
	svc   *Service
	depID string
}

var (
	semanticProbeMu   sync.Mutex
	semanticProbeLast = make(map[semanticProbeKey]time.Time)
)

// semanticProbeDue 控制 llama-server 与 Strata 语义探活触发频率：启动就绪门禁阶段或已有待复检瞬时失败时实时放行，在线健康态按 120 秒低频抽检以防干扰业务槽位。
func (s *Service) semanticProbeDue(depID, status string, now time.Time) bool {
	pendingRecheck := s.peekSemanticFailure(depID) > 0
	key := semanticProbeKey{svc: s, depID: depID}
	semanticProbeMu.Lock()
	defer semanticProbeMu.Unlock()
	if status != "running" && status != "deployed" {
		// 启动就绪门禁实时放行并记录时间戳，防止首检刚过且立即转入 running 态时紧接着重复触发第二条短推理。
		semanticProbeLast[key] = now
		return true
	}
	if !pendingRecheck {
		if last, ok := semanticProbeLast[key]; ok && now.Sub(last) < semanticProbeCooldown {
			return false
		}
	}
	if len(semanticProbeLast) >= 4096 {
		cutoff := now.Add(-semanticProbeCooldown * 2)
		for k, ts := range semanticProbeLast {
			if ts.Before(cutoff) {
				delete(semanticProbeLast, k)
			}
		}
	}
	semanticProbeLast[key] = now
	return true
}

func parseSemanticProbeLine(raw string, out *LiveProbeParsed) {
	parts := strings.SplitN(strings.TrimSpace(raw), ",", 3)
	if len(parts) == 0 {
		return
	}
	status := strings.ToLower(strings.TrimSpace(parts[0]))
	if status != "ok" && status != "fail" && status != "skip" {
		return
	}
	out.SemanticStatus = status
	if len(parts) >= 2 {
		out.SemanticReason = strings.TrimSpace(parts[1])
	}
	if len(parts) >= 3 {
		out.SemanticDetail = strings.TrimSpace(redactSecrets(parts[2]))
	}
}

func semanticFailureHint(p LiveProbeParsed) string {
	detail := strings.TrimSpace(p.SemanticDetail)
	switch p.SemanticReason {
	case "resident_bf16_error":
		if detail != "" {
			return fmt.Sprintf("推理语义探活失败（Strata 驻留 BF16 权重契约错误）：%s。节点虽响应 /health 但首条短推理预填充报 HTTP 400，请确认 STRATA_HC_Q8=0 与索引包完整性后重建部署。", detail)
		}
		return "推理语义探活失败（Strata 驻留 BF16 权重契约错误）：节点虽响应 /health 但首条短推理预填充报 HTTP 400，请确认 STRATA_HC_Q8=0 后重建部署。"
	case "prefill_400":
		if detail != "" {
			return fmt.Sprintf("推理语义探活失败（短推理预填充 HTTP 400）：%s。节点虽响应健康检查但无法完成真实对话推理，请检查引擎日志。", detail)
		}
		return "推理语义探活失败（短推理预填充 HTTP 400）：节点虽响应健康检查但无法完成真实对话推理，请检查引擎日志。"
	case "peg_native_500":
		if detail != "" {
			return fmt.Sprintf("推理语义探活失败（peg-native HTTP 500 崩塌）：%s。节点虽响应 /v1/models 但推理已异常，建议重建部署或调整推理格式。", detail)
		}
		return "推理语义探活失败（peg-native HTTP 500 崩塌）：节点虽响应 /v1/models 但推理输出无法解析，建议重建部署或切换 reasoning_format。"
	case "nan_logits", "nan_collapse":
		return "推理语义探活失败（全 NaN 对数概率崩塌）：进程与 /v1/models 仍返回 200，但前向推理已陷入不可自愈的 NaN 僵尸态，请立即重建部署。"
	case "empty_output":
		return "推理语义探活失败（空输出崩塌）：对话接口返回 HTTP 200 但未产出有效词元，请核查显存状态或重建部署。"
	case "degenerate_repeat", "garbage_repeat":
		return "推理语义探活失败（单字符垃圾重复崩塌）：推理已退化为无效重复字符循环，请立即重建部署。"
	default:
		if detail != "" {
			return fmt.Sprintf("推理语义探活失败（%s）：%s。", p.SemanticReason, detail)
		}
		return "推理语义探活失败：节点虽响应 /v1/models 但推理校验未通过，请检查日志或重建部署。"
	}
}

func (s *Service) nodeActiveDeploymentIDs(ctx context.Context, nodeID, mode string) ([]string, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id FROM recipe_deployments
WHERE node_id = ? AND mode = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, nodeID, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func removeStringFromSlice(src []string, target string) []string {
	out := make([]string, 0, len(src))
	for _, item := range src {
		if item != target {
			out = append(out, item)
		}
	}
	return out
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// writeBackNodeGPUGuarded 在节点操作锁、本机操作代际号及活跃部署集合指纹三重守卫下回写显卡遥测，
// 防止长达 20 秒的无锁探针在节点重置/停服/替换后迟到覆盖纯净卡的显存导致“假满载变砖”。
func (s *Service) writeBackNodeGPUGuarded(ctx context.Context, dep RecipeDeploymentOut, expectedEpoch uint64, expectedActiveIDs []string, ticket gpuProbeTicket, usedGB, totalGB, utilPct, temp *float64) bool {
	if s.nodeEpoch(dep.NodeID) != expectedEpoch {
		return false
	}
	if s.nodeLocks != nil {
		unlock, acquired, err := s.nodeLocks.TryLock(ctx, "recipes:node:"+dep.Mode+":"+dep.NodeID, 15*time.Second)
		if err != nil || !acquired {
			// 节点正在执行重置、停服、部署或重载操作，本次探针快照已过时，直接放弃回写。
			return false
		}
		defer unlock()
	}
	if s.nodeEpoch(dep.NodeID) != expectedEpoch {
		return false
	}
	// 把集合校验放进同一条写入语句，避免检查后、写入前同卡部署又发生变化。
	// id 是主键，活跃总数相等且没有集合外成员时，两个集合才相同。
	const active = ` FROM recipe_deployments d WHERE d.node_id=pool_nodes.id
		AND d.mode=pool_nodes.mode AND d.status IN (` + core.ActiveDeploymentStatusSQLIn + `)`
	where := nodeGPUWhere + " AND mode=? AND (SELECT COUNT(*)" + active + ")=?"
	args := []any{dep.NodeID, dep.Mode, len(expectedActiveIDs)}
	if len(expectedActiveIDs) > 0 {
		marks := strings.Repeat(",?", len(expectedActiveIDs))[1:]
		where += " AND NOT EXISTS (SELECT 1" + active + " AND d.id NOT IN (" + marks + "))"
		for _, id := range expectedActiveIDs {
			args = append(args, id)
		}
	}
	return s.updateNodeGPU(ctx, ticket, usedGB, totalGB, utilPct, temp, where, args...)
}

const nodeGPUWhere = "WHERE id = ? AND status IN ('running', 'warm')"

// 采样开始时从主库获取单调序号，避免依赖控制面时钟同步。复用节点编号时校验创建时间。
type gpuProbeTicket struct {
	seq     int64
	created string
}

func (s *Service) issueGPUProbe(ctx context.Context, nodeID string) (gpuProbeTicket, error) {
	var ticket gpuProbeTicket
	err := db.RunWithRetry(ctx, 3, func() error {
		return s.store.SQL.QueryRowContext(ctx, "UPDATE pool_nodes SET gpu_revision=gpu_revision+1 "+nodeGPUWhere+" RETURNING gpu_revision,created_at", nodeID).Scan(&ticket.seq, &ticket.created)
	})
	return ticket, err
}

func (s *Service) updateNodeGPU(ctx context.Context, ticket gpuProbeTicket, usedGB, totalGB, utilPct, temp *float64, where string, keys ...any) bool {
	where += " AND created_at=? AND gpu_sample_revision<? AND gpu_revision>=?"
	args := append([]any{ticket.seq, temp, usedGB, totalGB, utilPct, usedGB != nil, utilPct != nil, core.UTCNowISO()}, keys...)
	args = append(args, ticket.created, ticket.seq, ticket.seq)
	var updated int64
	err := db.RunWithRetry(ctx, 3, func() error {
		result, err := s.store.SQL.ExecContext(ctx, `
UPDATE pool_nodes SET
 gpu_sample_revision=?,gpu_temperature_c=COALESCE(?,gpu_temperature_c),
	vram_used_gb = COALESCE(?, vram_used_gb),
	vram_total_gb = COALESCE(?, vram_total_gb),
	gpu_util_percent = COALESCE(?, gpu_util_percent),
	vram_used_observed = vram_used_observed OR ?,
	gpu_util_observed = gpu_util_observed OR ?,
	updated_at = ?
`+where, args...)
		if err != nil {
			return err
		}
		updated, err = result.RowsAffected()
		return err
	})
	if err != nil {
		slog.Warn("回写显卡遥测失败，已丢弃本次采样", "错误类型", fmt.Sprintf("%T", err))
		return false
	}
	return updated == 1
}
