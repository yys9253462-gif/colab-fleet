package recipes

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// NodeResetRequest 一键重置显卡节点请求。
type NodeResetRequest struct {
	ClearCache bool `json:"clear_cache,omitempty" doc:"同时删除已下载的模型权重缓存（下次部署需重新下载）"`
	Force      bool `json:"force,omitempty" doc:"存在进行中的模型训练任务时是否强制重置（默认 false 拒绝误重置）"`
}

// NodeResetResponse 一键重置结果。
type NodeResetResponse struct {
	OK                  bool     `json:"ok"`
	NodeID              string   `json:"node_id"`
	StoppedDeployments  int      `json:"stopped_deployments" doc:"已下线的模型部署数"`
	KilledProcesses     int      `json:"killed_processes" doc:"已结束的推理相关进程数"`
	RemainingGPUProcess int      `json:"remaining_gpu_processes" doc:"重置后仍占用显卡的进程数（自有主机上可能有用户自己的任务）"`
	VRAMUsedGB          *float64 `json:"vram_used_gb,omitempty"`
	VRAMTotalGB         *float64 `json:"vram_total_gb,omitempty"`
	ClearedCache        bool     `json:"cleared_cache"`
	Message             string   `json:"message"`
	Logs                []string `json:"logs"`
}

// ResetNode 把显卡节点重置到纯净状态：下线节点上全部模型部署并停用其专属密钥、结束推理进程释放显存、
// 清理部署脚本与日志，可选删除模型权重缓存。不释放云端运行时，不影响保活与计费。
func (s *Service) ResetNode(ctx context.Context, nodeID string, req NodeResetRequest, actor string) (NodeResetResponse, error) {
	cleanID := strings.TrimSpace(nodeID)
	mode := s.currentMode(ctx)
	var sourceType, status string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(source_type, 'colab'), status FROM pool_nodes WHERE id = ? AND mode = ?`, cleanID, mode).Scan(&sourceType, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeResetResponse{}, ErrNotFound
	}
	if err != nil {
		return NodeResetResponse{}, err
	}
	if status != "running" && status != "warm" {
		return NodeResetResponse{}, fmt.Errorf("%w: 节点当前为 %s 状态，只有在线节点才能重置", ErrConflict, status)
	}

	ctx, release, err := s.lockNodeOperation(ctx, mode, cleanID)
	if err != nil {
		return NodeResetResponse{}, err
	}
	defer release()

	ctx, unguard, err := s.guardTrainingReservation(ctx, cleanID)
	if err != nil {
		return NodeResetResponse{}, err
	}
	defer unguard()
	// 加锁后复核节点在线态，防止等待锁期间节点已被停机或删除。
	err = s.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(source_type, 'colab'), status FROM pool_nodes WHERE id = ? AND mode = ?`, cleanID, mode).Scan(&sourceType, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeResetResponse{}, ErrNotFound
	}
	if err != nil {
		return NodeResetResponse{}, err
	}
	if status != "running" && status != "warm" {
		return NodeResetResponse{}, fmt.Errorf("%w: 节点当前为 %s 状态，只有在线节点才能重置", ErrConflict, status)
	}

	// 活跃训练互斥护栏：节点正在训练时默认拒绝误重置，除非调用方显式传入 force=true。
	if !req.Force && s.hasActiveTraining != nil {
		active, tErr := s.hasActiveTraining(ctx, cleanID)
		if tErr != nil {
			return NodeResetResponse{}, fmt.Errorf("检查节点活跃训练状态失败: %w", tErr)
		}
		if active {
			return NodeResetResponse{}, fmt.Errorf("%w: 节点 %s 当前存在进行中的模型训练任务，已拒绝重置以防中断训练（请先停止训练或显式传入 force=true 确认强制重置）", ErrConflict, cleanID)
		}
	}

	deps, err := s.listNodeActiveDeployments(ctx, cleanID, mode)
	if err != nil {
		return NodeResetResponse{}, err
	}
	out := NodeResetResponse{NodeID: cleanID, ClearedCache: req.ClearCache, Logs: []string{}}
	remainingUnknown := false

	if mode == string(core.ModeLive) {
		if s.executor == nil {
			return NodeResetResponse{}, fmt.Errorf("实时模式未挂载远端执行器，无法重置节点")
		}
		script := runtimes.RenderNodeReset(sourceType != "ssh", req.ClearCache, req.Force)
		resetTimeout := 90 * time.Second
		if req.ClearCache {
			resetTimeout = 180 * time.Second
		}
		stdout, stderr, code, execErr := s.executor.ExecNodeCommand(ctx, cleanID, script, resetTimeout)
		parsed := parseNodeResetOutput(stdout)
		parsed.Logs = append(parsed.Logs, nonEmptyLines(stderr)...)
		if execErr != nil || code != 0 || !strings.Contains(stdout, runtimes.NodeResetDoneMarker) {
			reason := strings.TrimSpace(fmt.Sprintf("%s %s", redactSecrets(fmt.Sprint(execErr)), trimSnippet(stderr, 200)))
			// 进程可能已被部分结束：部署记录按"已下线"回写并同步清除陈旧显存遥测，避免空卡被残留高显存锁死，
			// 同时立即清除节点观测与隧道缓存并落盘失败审计，确保真实清杀与下线有迹可循。
			if parsed.KilledProcesses > 0 || parsed.KillingStarted {
				auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
				defer auditCancel()
				if _, writeErr := s.settleResetTelemetryOnFailure(auditCtx, cleanID, mode, deps, parsed); writeErr != nil {
					s.writeAudit(auditCtx, actor, "pool.node_reset", cleanID, "failed",
						fmt.Sprintf("重置中途失败（退出码 %d）：已杀 %d 个推理进程，但回写停服 %d 个部署失败（%v）；原因：%s", code, parsed.KilledProcesses, len(deps), writeErr, reason))
					return NodeResetResponse{}, errors.Join(fmt.Errorf("远端重置未完成（退出码 %d）", code), writeErr)
				}
				if s.onNodeReset != nil {
					s.onNodeReset(cleanID)
				}
				s.writeAudit(auditCtx, actor, "pool.node_reset", cleanID, "failed",
					fmt.Sprintf("重置中途失败（退出码 %d）：已杀 %d 个推理进程并下线 %d 个部署，已清节点缓存并重置旧显存遥测；原因：%s", code, parsed.KilledProcesses, len(deps), reason))
			}
			return NodeResetResponse{}, fmt.Errorf("远端重置未完成（退出码 %d）：%s", code, reason)
		}
		out.KilledProcesses = parsed.KilledProcesses
		out.RemainingGPUProcess = parsed.RemainingGPUProcess
		remainingUnknown = parsed.RemainingGPUUnknown
		out.VRAMUsedGB, out.VRAMTotalGB = parsed.VRAMUsedGB, parsed.VRAMTotalGB
		out.Logs = parsed.Logs
	} else {
		out.Logs = append(out.Logs, "离线演练模式：已模拟结束推理进程并清理临时文件")
	}

	// 远端已确认重置。递增节点代际作废所有在途旧探针，并将版本号推进、显存回写、停服部署与密钥回收合并进同一笔原子事务，
	// 消除两笔事务间隙内并发保活心跳更新 gpu_sample_revision 导致的 409 误冲突与漏清缓存/漏记审计。
	s.bumpNodeEpoch(cleanID)
	ctx, finish := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer finish()
	// 没有读数且确认非采集失败（unknown）且 0 残留进程时清除重置前的残留占用；采集失败时绝不误清零外部显存。
	var resetUsed any = out.VRAMUsedGB
	if out.VRAMUsedGB == nil && !remainingUnknown && out.RemainingGPUProcess == 0 {
		resetUsed = 0
	}
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		res, e := tx.ExecContext(ctx, `UPDATE pool_nodes
SET gpu_revision = gpu_revision + 1,
    gpu_sample_revision = gpu_revision + 1,
    vram_used_gb = COALESCE(?, vram_used_gb),
    vram_total_gb = COALESCE(?, vram_total_gb),
    vram_used_observed = ?,
    gpu_util_percent = 0,
    gpu_util_observed = FALSE,
    gpu_temperature_c = NULL,
    updated_at = ?
WHERE id = ? AND mode = ? AND status IN ('running', 'warm')`,
			resetUsed, out.VRAMTotalGB, out.VRAMUsedGB != nil, core.UTCNowISO(), cleanID, mode)
		if e != nil {
			return e
		}
		n, e := res.RowsAffected()
		if e != nil {
			return e
		}
		if n != 1 {
			return fmt.Errorf("%w: 显卡已下线或运行模式已变化", ErrConflict)
		}
		if e = stopReplacedInTx(ctx, tx, deps); e != nil {
			return e
		}
		return tx.Commit()
	})
	if err != nil {
		// 派生独立超时上下文执行兜底结算与失败审计，避免前面重试耗尽原 ctx 导致兜底与审计连带超时。
		fallbackCtx, fallbackCancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer fallbackCancel()
		// 若单笔合并事务因遥测列写库失败而回滚，但节点仍在线（非 ErrConflict），
		// 仍须兜底独立提交停服与密钥回收，严禁让远端已杀死的模型恢复为活跃路由。
		if !errors.Is(err, ErrConflict) {
			if _, settleErr := s.settleGPUChange(fallbackCtx, cleanID, mode, deps); settleErr == nil {
				// 兜底停服成功后尽力将陈旧显存标记为未观测（无残留进程时清零），防止空卡被旧高显存锁死。
				vramCleared := false
				if !remainingUnknown && out.RemainingGPUProcess == 0 {
					if _, clrErr := s.store.SQL.ExecContext(fallbackCtx, `UPDATE pool_nodes
SET vram_used_gb = 0, vram_used_observed = FALSE, gpu_util_percent = 0, gpu_util_observed = FALSE, gpu_temperature_c = NULL, updated_at = ?
WHERE id = ? AND mode = ? AND status IN ('running', 'warm')`, core.UTCNowISO(), cleanID, mode); clrErr == nil {
						vramCleared = true
					}
				}
				if s.onNodeReset != nil {
					s.onNodeReset(cleanID)
				}
				vramNote := "库内显存待下次心跳刷新"
				if vramCleared {
					vramNote = "已清除陈旧显存占用待刷新"
				}
				s.writeAudit(fallbackCtx, actor, "pool.node_reset", cleanID, "failed",
					fmt.Sprintf("节点已重置（已杀 %d 个推理进程并下线 %d 个部署，已清服务端观测缓存，%s），但原显存回写失败：%v", out.KilledProcesses, len(deps), vramNote, err))
				return NodeResetResponse{}, fmt.Errorf("节点已重置并下线旧部署，但显存回写失败，请刷新显卡信息：%w", err)
			} else {
				s.writeAudit(fallbackCtx, actor, "pool.node_reset", cleanID, "failed",
					fmt.Sprintf("旧模型进程已清理（已杀 %d 个推理进程），但单笔回写与兜底停服 %d 个部署均失败：%v；兜底错误：%v", out.KilledProcesses, len(deps), err, settleErr))
				return NodeResetResponse{}, errors.Join(fmt.Errorf("旧模型进程已清理，但节点或部署状态回写失败，请核对在线模型：%w", err), settleErr)
			}
		}
		s.writeAudit(fallbackCtx, actor, "pool.node_reset", cleanID, "failed",
			fmt.Sprintf("旧模型进程已清理（已杀 %d 个推理进程，原活跃部署 %d 个），但节点或部署状态回写冲突：%v", out.KilledProcesses, len(deps), err))
		return NodeResetResponse{}, fmt.Errorf("旧模型进程已清理，但节点或部署状态回写失败，请核对在线模型：%w", err)
	}
	for _, d := range deps {
		s.resetProbeFailure(d.ID)
	}
	if s.onNodeReset != nil {
		s.onNodeReset(cleanID)
	}
	out.OK = true
	out.StoppedDeployments = len(deps)
	out.Message = fmt.Sprintf("已重置节点：下线 %d 个模型部署、结束 %d 个推理进程", out.StoppedDeployments, out.KilledProcesses)
	if req.ClearCache {
		out.Message += "，并删除模型权重缓存"
	}
	if out.RemainingGPUProcess > 0 {
		out.Message += fmt.Sprintf("；仍有 %d 个非本站进程占用显卡", out.RemainingGPUProcess)
	}
	s.writeAudit(ctx, actor, "pool.node_reset", cleanID, "ok", out.Message)
	return out, nil
}

type nodeResetParsed struct {
	KillingStarted      bool
	KilledProcesses     int
	RemainingGPUProcess int
	RemainingGPUUnknown bool
	VRAMUsedGB          *float64
	VRAMTotalGB         *float64
	Logs                []string
}

// settleResetTelemetryOnFailure 在远端重置中途失败但已触发进程清理时，同事务推进显卡版本号、下线活跃部署并清除陈旧显存占用。
func (s *Service) settleResetTelemetryOnFailure(ctx context.Context, nodeID, mode string, deps []activeNodeDeployment, parsed nodeResetParsed) (int64, error) {
	s.bumpNodeEpoch(nodeID)
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	var resetUsed any = parsed.VRAMUsedGB
	if parsed.VRAMUsedGB == nil && !parsed.RemainingGPUUnknown && parsed.RemainingGPUProcess == 0 {
		resetUsed = 0
	}
	var revision int64
	err := db.RunWithRetry(wctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(wctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		err = tx.QueryRowContext(wctx, `UPDATE pool_nodes
SET gpu_revision = gpu_revision + 1,
    gpu_sample_revision = gpu_revision + 1,
    vram_used_gb = COALESCE(?, vram_used_gb),
    vram_total_gb = COALESCE(?, vram_total_gb),
    vram_used_observed = ?,
    gpu_util_percent = 0,
    gpu_util_observed = FALSE,
    gpu_temperature_c = NULL,
    updated_at = ?
WHERE id = ? AND mode = ? AND status IN ('running', 'warm') RETURNING gpu_revision`,
			resetUsed, parsed.VRAMTotalGB, parsed.VRAMUsedGB != nil, core.UTCNowISO(), nodeID, mode).Scan(&revision)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: 显卡已下线或运行模式已变化", ErrConflict)
		}
		if err != nil {
			return err
		}
		if err = stopReplacedInTx(wctx, tx, deps); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return 0, fmt.Errorf("旧模型进程已清理，但节点或部署状态回写失败，请核对在线模型：%w", err)
	}
	for _, d := range deps {
		s.resetProbeFailure(d.ID)
	}
	return revision, nil
}

func parseNodeResetOutput(stdout string) nodeResetParsed {
	var p nodeResetParsed
	for _, raw := range strings.Split(strings.ReplaceAll(stdout, "\r\n", "\n"), "\n") {
		line := strings.TrimSpace(raw)
		switch {
		case line == "" || line == runtimes.NodeResetDoneMarker:
		case line == "__NEXUS_RESET_KILLING__" || strings.HasPrefix(line, "__NEXUS_RESET_KILLING__:"):
			p.KillingStarted = true
		case strings.HasPrefix(line, "__NEXUS_RESET_KILLED__:"):
			p.KilledProcesses, _ = strconv.Atoi(strings.TrimSpace(strings.TrimPrefix(line, "__NEXUS_RESET_KILLED__:")))
		case strings.HasPrefix(line, "__NEXUS_RESET_REMAINING__:"):
			rawRem := strings.TrimSpace(strings.TrimPrefix(line, "__NEXUS_RESET_REMAINING__:"))
			if v, err := strconv.Atoi(rawRem); err == nil && v >= 0 {
				p.RemainingGPUProcess = v
				p.RemainingGPUUnknown = false
			} else {
				p.RemainingGPUUnknown = true
			}
		case strings.HasPrefix(line, "__NEXUS_RESET_GPU__:"):
			parts := strings.Split(strings.TrimPrefix(line, "__NEXUS_RESET_GPU__:"), ",")
			if len(parts) >= 2 {
				if used, err := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64); err == nil && used >= 0 && used < 1<<40 {
					v := roundTo(used/1024.0, 2)
					p.VRAMUsedGB = &v
				}
				if tot, err := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64); err == nil && tot > 0 && tot < 1<<40 {
					v := roundTo(tot/1024.0, 2)
					p.VRAMTotalGB = &v
				}
			}
		case strings.HasPrefix(line, "__NEXUS_"):
		default:
			if len(p.Logs) < 30 {
				p.Logs = append(p.Logs, redactSecrets(line))
			}
		}
	}
	return p
}

func nonEmptyLines(s string) []string {
	out := []string{}
	for _, l := range strings.Split(s, "\n") {
		if t := strings.TrimSpace(redactSecrets(l)); t != "" && len(out) < 10 {
			out = append(out, t)
		}
	}
	return out
}
