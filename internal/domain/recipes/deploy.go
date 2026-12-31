// 包 recipes 的优先空闲卡选卡、一键部署、部署列表与历史清理逻辑。
package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/deployments"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

var (
	prequantAWQRepoRe     = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])AWQ(?:$|[^A-Z0-9])`)
	prequantGPTQRepoRe    = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])GPTQ(?:$|[^A-Z0-9])`)
	prequantBNB4BitRepoRe = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])(?:BNB[-_.]?(?:4BIT|INT4)|(?:4BIT|INT4)[-_.]?BNB)(?:$|[^A-Z0-9])`)
	prequantINT4RepoRe    = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])(?:INT4|(?:BNB[-_.]?)?4BIT)(?:$|[^A-Z0-9])`)
	prequantINT8RepoRe    = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])INT8(?:$|[^A-Z0-9])`)
)

func isNativeBNB4BitRepo(modelID string) bool {
	return prequantBNB4BitRepoRe.MatchString(strings.TrimSpace(modelID))
}

// isNativeNonBNBINT4Repo 识别非 bitsandbytes 的原生 INT4 / 4bit 预量化仓库（如 AutoRound、compressed-tensors），
// 此类仓库显存仍按 int4（0.58 字节/参数）估算，但启动 vLLM 时不得强注 bitsandbytes 加载参数。
func isNativeNonBNBINT4Repo(modelID string) bool {
	return detectNativePrequantQuant(modelID) == "int4" && !isNativeBNB4BitRepo(modelID)
}

func isNativeFP8Repo(modelID string) bool {
	return runtimes.IsNativeFP8ModelRepo(modelID)
}

// detectNativePrequantQuant 按词边界识别仓库名中自带的原生预量化格式，返回标准量化名（未命中返回空串）。
func detectNativePrequantQuant(modelID string) string {
	clean := strings.TrimSpace(modelID)
	switch {
	case clean == "":
		return ""
	case isNativeNVFP4Repo(clean):
		return "nvfp4"
	case isNativeFP8Repo(clean):
		return "fp8"
	case prequantAWQRepoRe.MatchString(clean):
		return "awq"
	case prequantGPTQRepoRe.MatchString(clean):
		return "gptq"
	case prequantINT4RepoRe.MatchString(clean):
		return "int4"
	case prequantINT8RepoRe.MatchString(clean):
		return "int8"
	default:
		return ""
	}
}

// isPrequantizedRepo 判断给定模型仓库标识是否为自带量化权重的原生预量化仓库；
// 判定严格取决于仓库标识本身，不受配方表列 defaultQuant 干扰。
func isPrequantizedRepo(modelID, _ string) bool {
	return detectNativePrequantQuant(modelID) != ""
}

// adaptGPUArchitecture 统一执行初次部署、原地重配与选卡预检的显卡硬件架构硬门禁：
// 1）拦截全部算力 < sm_80 显卡（T4/V100/P100/RTX 20xx 等）的原生 FP8、动态 FP8（废弃 bitsandbytes 降级分支）与 Drama-3；
// 2）拦截非 Blackwell 显卡运行原生 -NVFP4 vLLM 仓库与 Qwen4 bf16_nvfp4_kv 缓存档；
// 3）硬件架构不兼容绝不允许被 force_override 绕过，前后端与远端启动器规则完全收口为一。
func adaptGPUArchitecture(gpuType string, rec RecipeOut, params map[string]any, _ bool) (string, error) {
	isVLLM := ResolveAdapter(rec).EngineKind() == string(catalog.EngineVLLM)
	targetModel := resolveModelName(rec, params)
	_, quantKey := memoryParamKeys(rec)
	quant := extractStringParam(params, rec.WorkflowJSON, quantKey, rec.DefaultQuant)
	if reason := checkGPUArchitectureBlock(gpuType, &rec, params, targetModel, isVLLM, quant); reason != "" {
		return "", fmt.Errorf("%w: %s", ErrBadRequest, reason)
	}
	return "", nil
}

type activeNodeDeployment struct {
	ID   string
	Port int
}

func (s *Service) listNodeActiveDeployments(ctx context.Context, nodeID, mode string) ([]activeNodeDeployment, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `
SELECT id, params_json, gateway_protocol, access_url
FROM recipe_deployments
WHERE node_id = ? AND mode = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, nodeID, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]activeNodeDeployment, 0)
	for rows.Next() {
		var item activeNodeDeployment
		var rawParams, protocol string
		var access sql.NullString
		if scanErr := rows.Scan(&item.ID, &rawParams, &protocol, &access); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		var params map[string]any
		_ = json.Unmarshal([]byte(rawParams), &params)
		item.Port = resolveDeploymentPort(params, nil, access.String, protocol)
		out = append(out, item)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	return out, rowsErr
}

func stopReplacedInTx(ctx context.Context, tx *sql.Tx, deps []activeNodeDeployment) error {
	targets := make([]deployments.StopTarget, len(deps))
	for i, d := range deps {
		targets[i].ID = d.ID
	}
	_, err := deployments.StopActiveInTx(ctx, tx, targets)
	return err
}

// 多个页面同时首次启用时复用已固定的密钥。若确认后被取消，旧请求不能重新开启。
func checkDeployBinding(expected string, want, fixed bool) error {
	if expected == "independent" && want && fixed {
		return nil
	}
	return checkExpectedBinding(expected, fixed)
}

// DeployRecipe 按「空闲卡绝对优先」自动或按指定节点一键部署模型，签发专属网关密钥并返回接入三件套。
func (s *Service) DeployRecipe(ctx context.Context, req RecipeDeployRequest, publicOrigin, actor string) (RecipeDeploymentOut, error) {
	rec, err := s.GetRecipe(ctx, req.RecipeID)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	mode := s.currentMode(ctx)
	reqParams := mergeBasaltTopLevelParams(req.Params, req.BasaltVariant, req.BasaltDrafter, req.BasaltPLEIO)
	if err := validateNoSensitiveParams(reqParams); err != nil {
		return RecipeDeploymentOut{}, err
	}
	if err := validatePorts(reqParams); err != nil {
		return RecipeDeploymentOut{}, err
	}
	if err := validateMediaNumericParams(reqParams); err != nil {
		return RecipeDeploymentOut{}, err
	}
	mergedParams := mergeRecipeParams(rec, reqParams)
	normalizeBasaltDeployParams(rec, mergedParams)
	if err := validateStrataNativeSpecMode(rec, mergedParams); err != nil {
		return RecipeDeploymentOut{}, err
	}
	syncExplicitServicePort(reqParams, mergedParams)
	if rawFrames, ok := mergedParams["frames"]; ok && rawFrames != nil {
		if f, okF := toFloat(rawFrames); okF && f == float64(int(f)) {
			if err := catalog.ValidateInferenceFrames(resolveModelName(rec, mergedParams), int(f)); err != nil {
				return RecipeDeploymentOut{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
			}
		}
	}
	protocol, scopes := resolveProtocolAndScopes(rec)
	if err := validatePorts(mergedParams); err != nil {
		return RecipeDeploymentOut{}, err
	}
	port := extractPort(mergedParams, rec.WorkflowJSON, defaultPortForProtocol(protocol))
	mergedParams["port"] = port

	ctx, release, plan, err := s.reserveDeploymentNode(ctx, req, rec, mergedParams, mode, port)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	defer release()
	node := plan.node
	mergedParams = plan.params
	requiredVRAMGB := plan.requiredVRAMGB
	if !rec.Builtin {
		releaseRecipe, err := s.lockCustomRecipe(ctx, rec.ID)
		if err != nil {
			return RecipeDeploymentOut{}, err
		}
		defer releaseRecipe()
		freshRec, rErr := s.GetRecipe(ctx, rec.ID)
		if rErr != nil {
			return RecipeDeploymentOut{}, rErr
		}
		rec = freshRec
		// 持节点锁与自定义配方锁后，基于最新配方重算协议、端口、合并参数并复核显存/架构/磁盘/端口守卫，杜绝并发篡改 TOCTOU 越权（P1-055）。
		mergedParams = mergeRecipeParams(rec, reqParams)
		normalizeBasaltDeployParams(rec, mergedParams)
		syncExplicitServicePort(reqParams, mergedParams)
		protocol, scopes = resolveProtocolAndScopes(rec)
		if err := validatePorts(mergedParams); err != nil {
			return RecipeDeploymentOut{}, err
		}
		port = extractPort(mergedParams, rec.WorkflowJSON, defaultPortForProtocol(protocol))
		mergedParams["port"] = port
		rePlan, reErr := s.selectTargetNodePlan(ctx, rec, mergedParams, &node.ID, mode, req.ForceOverride, req.ReplaceExisting, 0, port, nil)
		if reErr != nil {
			return RecipeDeploymentOut{}, reErr
		}
		plan = rePlan
		node = plan.node
		mergedParams = plan.params
		requiredVRAMGB = plan.requiredVRAMGB
	}

	modelName := resolveModelName(rec, mergedParams)
	now := s.nowISO()
	logs := []string{
		fmt.Sprintf("[%s] 选定目标显卡：%s（%s，总显存 %.1f GB，动态预估显存 %.2f GB，当前活跃部署 %d 个）", now, node.Name, node.GPUType, node.VRAMTotalGB, requiredVRAMGB, node.ActiveDepCount),
		fmt.Sprintf("[%s] 引擎适配器：%s，端口：%d，协议：%s", now, ResolveAdapter(rec).EngineKind(), port, protocol),
	}
	if plan.precisionNote != "" {
		logs = append(logs, plan.precisionNote)
	}

	var replacedDeps []activeNodeDeployment
	if req.ReplaceExisting {
		replacedDeps, err = s.listNodeActiveDeployments(ctx, node.ID, mode)
		if err != nil {
			return RecipeDeploymentOut{}, fmt.Errorf("查询待替换活跃部署失败: %w", err)
		}
	}

	reqHFToken := strings.TrimSpace(req.HFToken)
	if reqHFToken != "" {
		safeTok, tokErr := runtimes.SanitizeShellValue(reqHFToken, "hf_token")
		if tokErr != nil {
			return RecipeDeploymentOut{}, fmt.Errorf("%w: %v", ErrBadRequest, tokErr)
		}
		reqHFToken = safeTok
	}
	hfEndpoint, hfToken := s.resolveHFEnv(ctx, reqHFToken)
	if rec.RequiresHFToken && mode == string(core.ModeLive) {
		if hfToken == "" {
			return RecipeDeploymentOut{}, fmt.Errorf("%w: 该模型属于 HuggingFace 门禁旗舰，请先在部署向导或系统设置中填写 HuggingFace 访问令牌，并确认已在模型主页同意使用协议", ErrBadRequest)
		}
		if runtimes.TokenForEndpoint(hfEndpoint, hfToken) == "" {
			return RecipeDeploymentOut{}, fmt.Errorf("%w: 当前配置了非官方 HuggingFace 镜像站（HF_ENDPOINT），为防止凭据泄漏启动器会自动剥离访问令牌；部署门禁模型请改用官方 https://huggingface.co 或清空镜像地址后重试", ErrBadRequest)
		}
	}
	started, err := s.cloudStartForDeployment(ctx, node.ID, mode)
	if err != nil {
		return RecipeDeploymentOut{}, fmt.Errorf("核对开卡时间失败: %w", err)
	}
	deployUsable := EffectiveNodeUsableVRAMGB(node.GPUType, node.SourceType, node.VRAMTotalGB)
	deployOccupied := maxFloat(0, node.OccupiedVRAMGB)
	if req.ReplaceExisting {
		deployOccupied = maxFloat(0, node.ReplaceOccupiedVRAMGB)
	}
	if strataParams, autoLowRAM, ramNote := withAutoStrataLowRAM(node, rec, mergedParams); autoLowRAM {
		mergedParams = strataParams
		logs = append(logs, fmt.Sprintf("[%s] %s", core.UTCNowISO(), ramNote))
	}
	renderParams, autoBoosted := withAutoTightVLLMMemUtil(deployUsable, deployOccupied, requiredVRAMGB, rec, mergedParams, req.ForceOverride)
	if coParams, coActive := withAutoCoresidentFlag(node, req.ReplaceExisting, renderParams); coActive {
		renderParams = coParams
		logs = append(logs, fmt.Sprintf("[%s] [同卡共驻护栏] 检测到节点 %s 已有其他活跃 ASR/TTS 部署，已自动导出 NEXUS_MM_CO_RESIDENT=1 触发安全降池", core.UTCNowISO(), node.Name))
	}
	if autoBoosted {
		// 严禁把平台空卡自动提池写死进 mergedParams["gpu_memory_utilization"]，保持落库参数纯净以防污染二次重配或在动态可扩展缓存引擎上人为封顶。
		if requiredVRAMGB > deployUsable*vllmTightAutoMemUtil {
			logs = append(logs, fmt.Sprintf("[%s] [显存提示] 强制覆盖部署预计显存 %.2f GB 超出空卡 95%%（%.2f GB），动态可扩展缓存引擎将自动满额利用空闲显存，旧版静态池引擎将自动提池至 0.95", core.UTCNowISO(), requiredVRAMGB, deployUsable*vllmTightAutoMemUtil))
		} else {
			logs = append(logs, fmt.Sprintf("[%s] [显存调优] 空卡 vLLM 显存需求处于紧凑区，动态可扩展缓存引擎将自动满额利用空闲显存，旧版静态池引擎将自动提池至 0.95", core.UTCNowISO()))
		}
	}
	script, err := RenderDeployScriptWithEnv(rec, renderParams, hfEndpoint, hfToken, started)
	if err != nil {
		return RecipeDeploymentOut{}, fmt.Errorf("%w: 渲染部署脚本失败: %v", ErrBadRequest, err)
	}

	baseURL, endpointURL := s.buildGatewayURLs(publicOrigin, protocol)

	// 密钥生成和加密必须早于旧服务的清理。
	replacedIDs := make([]string, len(replacedDeps))
	for i, d := range replacedDeps {
		replacedIDs[i] = d.ID
	}
	initialFixedVersion, err := s.checkModelKey(ctx, mode, modelName, protocol, req.FixedModelKey, req.ExpectedBinding, replacedIDs)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	candidate, rawKey, err := s.newModelCredential()
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	var issued *string
	depID := "dep-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	accessURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	intent := deployIntentRecord{
		DepID:          depID,
		Kind:           "deploy",
		Mode:           mode,
		NodeID:         node.ID,
		NodeName:       node.Name,
		RecipeID:       rec.ID,
		RecipeName:     rec.Name,
		ModelName:      modelName,
		Port:           port,
		ReplacedDepIDs: replacedIDs,
		Params:         mergedParams,
		Protocol:       protocol,
		EngineType:     ResolveAdapter(rec).EngineKind(),
		AccessURL:      accessURL,
		PublicOrigin:   publicOrigin,
		FixedModelKey:  req.FixedModelKey,
		CreatedAt:      now,
	}

	status := "running"
	if mode == string(core.ModeLive) {
		if s.executor == nil {
			return RecipeDeploymentOut{}, fmt.Errorf("实时云端模式未挂载远端执行器，无法下发部署脚本")
		}
	}
	// 所有本地预检（门禁、脚本渲染、固定密钥、执行器）均通过后再落盘全局令牌，避免失败请求覆盖旧有效令牌。
	if req.SaveHFToken && reqHFToken != "" {
		if saveErr := s.saveEncryptedHFToken(ctx, reqHFToken); saveErr != nil {
			return RecipeDeploymentOut{}, saveErr
		}
	}
	if mode == string(core.ModeLive) {
		if len(replacedDeps) > 0 {
			cleanedPorts := map[int]bool{}
			for _, oldDep := range replacedDeps {
				if oldDep.Port > 0 && !cleanedPorts[oldDep.Port] {
					if cleanErr := s.cleanDeploymentPort(ctx, node.ID, oldDep.Port); cleanErr != nil {
						if len(cleanedPorts) > 0 {
							// 同一端口可能有多条历史部署，按已确认清理的端口回写。
							stopped := slices.DeleteFunc(replacedDeps, func(dep activeNodeDeployment) bool {
								return !cleanedPorts[dep.Port]
							})
							if _, writeErr := s.settleGPUChange(ctx, node.ID, mode, stopped); writeErr != nil {
								return RecipeDeploymentOut{}, errors.Join(cleanErr, writeErr)
							}
						}
						return RecipeDeploymentOut{}, fmt.Errorf("替换部署前清理旧端口 %d 进程失败: %w", oldDep.Port, cleanErr)
					}
					cleanedPorts[oldDep.Port] = true
				}
			}
			logs = append(logs, fmt.Sprintf("[%s] 替换模式已先清理目标节点 %d 个旧活跃部署进程释放显存", core.UTCNowISO(), len(replacedDeps)))
		}
		// 远端下发前预登记意图（不含任何令牌），防止下发窗口内控制面崩溃重启导致远端成为无主孤儿进程。
		// 若此前替换模式已清理旧部署进程但意图预登记失败（如上下文取消），须先用 WithoutCancel 将旧部署回写为 stopped，防止残留僵尸路由（P1-057）。
		if intentErr := s.recordDeployIntent(ctx, intent); intentErr != nil {
			if len(replacedDeps) > 0 {
				if _, writeErr := s.settleGPUChange(ctx, node.ID, mode, replacedDeps); writeErr != nil {
					return RecipeDeploymentOut{}, errors.Join(fmt.Errorf("预登记部署意图失败: %w", intentErr), writeErr)
				}
			}
			return RecipeDeploymentOut{}, fmt.Errorf("预登记部署意图失败: %w", intentErr)
		}
		stdout, stderr, exitCode, execErr := s.executor.ExecNodeCommand(ctx, node.ID, script, 180*time.Second)
		if execErr != nil || exitCode != 0 {
			// 旧部署进程已在上面被清理，须先回写停服避免网关继续路由到已死端口，也避免同端口 checkNodePort 误拦自身旧部署。
			var writeErr error
			if len(replacedDeps) > 0 {
				_, writeErr = s.settleGPUChange(ctx, node.ID, mode, replacedDeps)
			}
			// 脚本可能在启动进程后才报错或失联。持有节点锁，独立核实端口仍无活跃部署再回收。
			cleanCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
			defer cancel()
			var cleanupErr error
			orphanCleaned := false
			if checkErr := s.checkNodePort(cleanCtx, node.ID, mode, "", port); checkErr != nil {
				cleanupErr = fmt.Errorf("未回收端口 %d，请核对占用情况: %w", port, checkErr)
			} else if cleanErr := s.cleanDeploymentPort(cleanCtx, node.ID, port); cleanErr != nil {
				cleanupErr = fmt.Errorf("下发失败后未能回收进程: %w", cleanErr)
			} else {
				orphanCleaned = true
			}
			if orphanCleaned {
				s.deleteDeployIntent(cleanCtx, depID)
			} else {
				s.markDeployIntentCleanupFailed(cleanCtx, intent)
			}
			// 必须在端口清理完成后再原子推进显卡版本，作废清理窗口内在途保活心跳采集到的待杀孤儿显存样本。
			if orphanCleaned || (len(replacedDeps) == 0 && strings.Contains(stdout, runtimes.PortGuardDoneMarker)) {
				if _, postErr := s.settleGPUChange(cleanCtx, node.ID, mode, nil); postErr != nil {
					writeErr = errors.Join(writeErr, postErr)
				}
			}
			launchErr := describeLaunchFailure(port, exitCode, stdout, stderr, execErr, writeErr != nil || cleanupErr != nil)
			return RecipeDeploymentOut{}, errors.Join(launchErr, writeErr, cleanupErr)
		}
		// 节点已明确受理启动；即使页面断开，也要在释放节点锁之前登记此次部署及被替换的路由。
		var finish context.CancelFunc
		ctx, finish = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer finish()
		status = "starting"
		logs = append(logs, fmt.Sprintf("[%s] 远端启动脚本下发成功，后台正拉取权重并加载显存", core.UTCNowISO()))
	} else {
		if len(replacedDeps) > 0 {
			logs = append(logs, fmt.Sprintf("[%s] 离线演练替换模式已模拟下线目标节点 %d 个旧活跃部署", core.UTCNowISO(), len(replacedDeps)))
		}
		logs = append(logs, fmt.Sprintf("[%s] 离线演练模式已验证完整启动脚本（%d 字节），节点就绪", core.UTCNowISO(), len(script)))
	}

	paramsBytes, _ := json.Marshal(mergedParams)
	logsBytes, _ := json.Marshal(logs)
	scopesBytes, _ := json.Marshal(scopes)
	// 一键部署签发的专属密钥默认绑定当前部署模型白名单，用户可在密钥页手动放开为空 []
	allowedModels := make([]string, 0, 1)
	if cleanModel := strings.TrimSpace(modelName); cleanModel != "" {
		allowedModels = append(allowedModels, cleanModel)
	}
	allowedModelsBytes, _ := json.Marshal(allowedModels)
	// 仅对话协议默认初始化 thinking_mode="auto"；图像/视频/音频非对话模态保持洁净空对象
	initTuning := RuntimeTuningConfig{}
	if protocol == string(catalog.ProtocolChat) {
		initTuning.ThinkingMode = "auto"
	}
	tuningBytes, _ := json.Marshal(initTuning)

	var adoptedFixedKey bool
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		if !rec.Builtin {
			if err := s.checkDeploymentRecipe(ctx, tx, rec.ID); err != nil {
				return err
			}
		}
		if _, err := advanceGPURevision(ctx, tx, node.ID, mode); err != nil {
			return err
		}
		// 先下线被替换的旧部署并回收其孤立密钥，再按剩余活跃成员决定固定密钥，
		// 避免把即将销毁的卡当作首成员，或停用仍在服务的其它卡的密钥。
		if err := stopReplacedInTx(ctx, tx, replacedDeps); err != nil {
			return err
		}
		k, err := s.readModelKeyForUpdate(ctx, tx, mode, modelName, "")
		if err != nil {
			return err
		}
		// 下发期间另一张卡可能已开启、更换或重签固定密钥。仅接受当前可用且权限匹配的绑定。
		adoptedFixedKey = k.id != "" && core.GatewayKeyVersion(k.id, k.hash) != initialFixedVersion
		if k.id != "" {
			if err = s.validateModelKey(k, modelName, protocol); err != nil {
				return err
			}
		} else if err := checkDeployBinding(req.ExpectedBinding, req.FixedModelKey, false); err != nil {
			return err
		} else if req.FixedModelKey {
			members, err := s.modelMembersForUpdate(ctx, tx, mode, modelName)
			if err != nil {
				return err
			}
			if len(members) > 0 {
				k, err = s.pinModelKey(ctx, tx, mode, modelName, members, members[0], protocol)
				if err != nil {
					return err
				}
			}
		}
		issued = nil
		if k.id == "" {
			fixedMode, fixedModel := "", ""
			if req.FixedModelKey {
				fixedMode, fixedModel = mode, modelName
			}
			k = candidate
			if _, execErr := tx.ExecContext(ctx, `
INSERT INTO gateway_keys (id,name,key_hash,key_prefix,key_encrypted,scopes_json,allowed_models_json,rate_limit_rpm,enabled,created_at,fixed_mode,fixed_model)
VALUES (?, ?, ?, ?, ?, ?, ?, 120, 1, ?, ?, ?)`,
				k.id, fmt.Sprintf("模型专属 · %s (%s)", rec.Name, depID), k.hash, k.prefix, k.encrypted, string(scopesBytes), string(allowedModelsBytes), now, fixedMode, fixedModel); execErr != nil {
				return fmt.Errorf("保存专属网关密钥失败: %w", execErr)
			}
			issued = &rawKey
		}
		if _, execErr := tx.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			depID, rec.ID, rec.Name, node.ID, node.Name, status,
			string(paramsBytes), accessURL, string(logsBytes), modelName,
			baseURL, endpointURL, protocol,
			k.id, k.prefix, string(tuningBytes), mode, now,
		); execErr != nil {
			return fmt.Errorf("保存部署记录失败: %w", execErr)
		}
		if mode == string(core.ModeLive) {
			if delErr := deleteDeployIntentInTx(ctx, tx, depID); delErr != nil {
				return fmt.Errorf("清除部署预登记意图失败: %w", delErr)
			}
		}
		return tx.Commit()
	})
	if err != nil {
		if mode == string(core.ModeLive) {
			s.bumpNodeEpoch(node.ID)
			var extraErrs []error
			if len(replacedDeps) > 0 {
				if _, writeErr := s.settleGPUChange(ctx, node.ID, mode, replacedDeps); writeErr != nil {
					extraErrs = append(extraErrs, writeErr)
				}
			}
			// 远端已受理新进程但后续本地写库事务失败：尽力清理目标端口回收远端孤儿进程（仅当该端口无其他活跃部署占用时执行）。
			cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
			defer cleanCancel()
			orphanCleaned := false
			if checkErr := s.checkNodePort(cleanCtx, node.ID, mode, "", port); checkErr != nil {
				extraErrs = append(extraErrs, fmt.Errorf("写库失败后未回收端口 %d，请核对占用情况: %w", port, checkErr))
				s.writeAudit(cleanCtx, actor, "recipe.deploy_orphan_cleanup", node.ID, "failed", fmt.Sprintf("写库失败后未回收端口 %d（核对失败）：%v", port, checkErr))
			} else if cleanErr := s.cleanDeploymentPort(cleanCtx, node.ID, port); cleanErr != nil {
				extraErrs = append(extraErrs, fmt.Errorf("写库失败后回收远端孤儿进程（端口 %d）失败: %w", port, cleanErr))
				s.writeAudit(cleanCtx, actor, "recipe.deploy_orphan_cleanup", node.ID, "failed", fmt.Sprintf("写库失败后清理端口 %d 失败：%v", port, cleanErr))
			} else {
				orphanCleaned = true
				s.writeAudit(cleanCtx, actor, "recipe.deploy_orphan_cleanup", node.ID, "ok", fmt.Sprintf("写库失败后已自动清理节点 %s 端口 %d 孤儿进程", node.ID, port))
			}
			if orphanCleaned {
				s.deleteDeployIntent(cleanCtx, depID)
			} else {
				s.markDeployIntentCleanupFailed(cleanCtx, intent)
			}
			// 仅在确认已清理孤儿端口后再原子推进显卡版本，防止孤儿进程仍存活却作废真实显存占用心跳样本。
			if orphanCleaned {
				if _, writeErr := s.settleGPUChange(cleanCtx, node.ID, mode, nil); writeErr != nil {
					extraErrs = append(extraErrs, writeErr)
				}
			}
			if errors.Is(err, ErrNotFound) {
				msg := fmt.Sprintf("节点已受理启动，但配方已被删除，未登记新部署。请到工作台核对节点 %s 的端口 %d", node.ID, port)
				if orphanCleaned {
					msg = fmt.Sprintf("节点已受理启动，但配方已被删除，未登记新部署（已自动清理节点 %s 端口 %d 远端孤儿进程）", node.ID, port)
				}
				return RecipeDeploymentOut{}, errors.Join(append([]error{fmt.Errorf("%w: %s", ErrConflict, msg)}, extraErrs...)...)
			}
			if len(extraErrs) > 0 {
				return RecipeDeploymentOut{}, errors.Join(append([]error{err}, extraErrs...)...)
			}
		}
		return RecipeDeploymentOut{}, err
	}

	s.bumpNodeEpoch(node.ID)
	s.writeAudit(ctx, actor, "recipe.deploy", depID, "ok", fmt.Sprintf("部署模型 %s 至节点 %s（模式 %s，替换旧部署 %d 个）", modelName, node.ID, mode, len(replacedDeps)))
	out, err := s.getDeploymentOut(ctx, depID, publicOrigin, issued)
	if err == nil && adoptedFixedKey && out.FixedModelKey && out.GatewayAccess.APIKey != nil {
		out.GatewayAccess.KeyNotice = "已改用该模型的固定密钥。" + out.GatewayAccess.KeyNotice
	}
	return out, err
}

// markDeploymentAfterFailedReload 在原地重配下发失败后回写部署状态：旧进程确定已被清理时落为 failed，停止网关路由到已死端口，
// 并停用其专属密钥；不确定时落为 starting 交由巡检探活裁决，密钥保留。
func (s *Service) markDeploymentAfterFailedReload(ctx context.Context, depID string, oldKilled bool, reason string) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	next := "starting"
	if oldKilled {
		next = "failed"
	}
	err := db.RunWithRetry(wctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(wctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		var oldLogs, nodeID, mode, status string
		readErr := tx.QueryRowContext(wctx, `SELECT COALESCE(logs_json,'[]'),node_id,mode,status FROM recipe_deployments WHERE id = ?`, depID).Scan(&oldLogs, &nodeID, &mode, &status)
		if errors.Is(readErr, sql.ErrNoRows) || (readErr == nil && !core.IsActiveDeploymentStatus(status)) {
			return errDeploymentNoLongerActive
		}
		if readErr != nil {
			return readErr
		}
		var revErr error
		if _, err := advanceGPURevision(wctx, tx, nodeID, mode); err != nil {
			if !errors.Is(err, ErrConflict) {
				return err
			}
			revErr = err
		}
		if revErr != nil {
			// 并发节点停机可能在我们读取与锁节点之间完成了级联停服：重读部署状态，已失活则走温和冲突分支避免误报 500 写库失败。
			var latestStatus string
			qErr := tx.QueryRowContext(wctx, `SELECT status FROM recipe_deployments WHERE id = ?`, depID).Scan(&latestStatus)
			if errors.Is(qErr, sql.ErrNoRows) || (qErr == nil && !core.IsActiveDeploymentStatus(latestStatus)) {
				return errDeploymentNoLongerActive
			}
			if qErr != nil {
				return qErr
			}
			// 节点已离线或移除但部署仍残留活跃态时允许跳过显卡版本推进，继续写回部署终态并回收密钥。
			var nodeStatus, nodeMode string
			nErr := tx.QueryRowContext(wctx, `SELECT status, mode FROM pool_nodes WHERE id = ?`, nodeID).Scan(&nodeStatus, &nodeMode)
			if nErr != nil && !errors.Is(nErr, sql.ErrNoRows) {
				return nErr
			}
			if nErr == nil && (nodeMode != mode || nodeStatus == "running" || nodeStatus == "warm") {
				return revErr
			}
		}
		var lines []string
		_ = json.Unmarshal([]byte(oldLogs), &lines)
		lines = append(lines, fmt.Sprintf("[%s] %s", core.UTCNowISO(), reason))
		raw, _ := json.Marshal(lines)
		result, err := tx.ExecContext(wctx, `UPDATE recipe_deployments SET status = ?, logs_json = ? WHERE id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, next, string(raw), depID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errDeploymentNoLongerActive
		}
		// 失败的部署不能再重配（只接受活跃部署），专属密钥已无用处，同事务停用。
		if next == "failed" {
			if err := deployments.DisableEndedKeysInTx(wctx, tx, depID); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	switch {
	case errors.Is(err, errDeploymentNoLongerActive):
		reason += "，原部署已不再运行，保留已生效的状态"
	case err != nil:
		reason += "，" + errReloadWriteFailed.Error()
		err = fmt.Errorf("%w: %w", errReloadWriteFailed, err)
	default:
		s.resetProbeFailure(depID)
		reason += "，部署已标记为 " + next
	}
	s.writeAudit(wctx, "system", "deployment.reconfigure_failed", depID, "failed", reason)
	return err
}

func (s *Service) lockNodeOperation(ctx context.Context, mode, nodeID string) (context.Context, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	unlock, acquired, err := bus.TryLockRenewing(ctx, s.nodeLocks, "recipes:node:"+mode+":"+nodeID, 5*time.Minute, 10*time.Minute)
	if err != nil || !acquired {
		cancel()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("%w: 节点正在处理另一项部署操作，请稍后重试", ErrConflict)
	}
	return ctx, func() { cancel(); unlock() }, nil
}

func (s *Service) currentMode(ctx context.Context) string {
	return string(core.ResolveRuntimeMode(ctx, s.store.Reader(), s.settings.Mode))
}

func mergeRecipeParams(rec RecipeOut, overrides map[string]any) map[string]any {
	merged := map[string]any{}
	for _, p := range rec.ExtractedParams {
		if k := strings.TrimSpace(toString(p["key"])); k != "" {
			merged[k] = p["default"]
		}
	}
	for k, v := range overrides {
		if strings.TrimSpace(k) != "" && v != nil {
			merged[k] = v
		}
	}
	return merged
}

func defaultPortForProtocol(protocol string) int {
	switch protocol {
	case string(catalog.ProtocolImage):
		return 8188
	case string(catalog.ProtocolVideo):
		return 8200
	case string(catalog.ProtocolAudio), string(catalog.ProtocolAudioSpeech), string(catalog.ProtocolAudioTranscriptions):
		return 8090
	default:
		return 8000
	}
}

// trimSnippet 先执行凭据脱敏再按 Unicode 字符（rune）截断，避免截断中文多字节字符或截断后漏出半截凭据。
func trimSnippet(s string, maxLen int) string {
	clean := strings.TrimSpace(strings.ReplaceAll(redactSecrets(s), "\r", " "))
	if maxLen <= 0 {
		return ""
	}
	runes := []rune(clean)
	if len(runes) <= maxLen {
		return clean
	}
	return string(runes[:maxLen]) + "..."
}

// autoSelectErrPriority 为自动选卡循环中的可顺延/残余错误定义覆盖优先级：
// ErrConflict(4) > ErrVRAMBlocked(3) > ErrBadRequest(2) > ErrNoAvailableNode(1) > 其他/已删卡瞬时错(0)。
// ErrNotFound 与 sql.ErrNoRows 优先级为 0，绝不写入 lastErr 覆盖其余在线卡的真实架构、显存或冲突错误。
func autoSelectErrPriority(err error) int {
	switch {
	case errors.Is(err, ErrConflict):
		return 4
	case errors.Is(err, ErrVRAMBlocked):
		return 3
	case errors.Is(err, ErrBadRequest):
		return 2
	case errors.Is(err, ErrNoAvailableNode):
		return 1
	default:
		return 0
	}
}

// 自动选卡在锁竞争时跳过忙卡。仅在未下发任何命令前重选，显式指定节点不顺延。
func (s *Service) reserveDeploymentNode(ctx context.Context, req RecipeDeployRequest, rec RecipeOut, params map[string]any, mode string, port int) (context.Context, func(), nodeSelectionPlan, error) {
	explicit := req.NodeID != nil && strings.TrimSpace(*req.NodeID) != ""
	skipped := map[string]bool{}
	var lastErr error
	for {
		plan, err := s.selectTargetNodePlan(ctx, rec, params, req.NodeID, mode, req.ForceOverride, req.ReplaceExisting, 0, port, skipped)
		if err != nil {
			if curPrio := autoSelectErrPriority(err); curPrio > 0 && autoSelectErrPriority(lastErr) > curPrio {
				err = lastErr
			}
			return nil, nil, nodeSelectionPlan{}, err
		}
		nodeID := plan.node.ID
		locked, release, err := s.lockNodeOperation(ctx, mode, nodeID)
		if err == nil {
			var guarded context.Context
			var unguard func()
			guarded, unguard, err = s.guardTrainingReservation(locked, nodeID)
			if err == nil {
				plan, err = s.selectTargetNodePlan(guarded, rec, params, &nodeID, mode, req.ForceOverride, req.ReplaceExisting, 0, port, nil)
				if err == nil && plan.node.LockHolder != "" {
					if !explicit {
						// 锁内复核：自动选中后若节点已被独占认领，换下一张卡。
						err = fmt.Errorf("%w: 节点 %s 已被独占认领", ErrConflict, plan.node.Name)
					} else if !req.ConfirmLockedNode {
						// 显式指定节点命中独占锁且未显式确认时拒绝覆盖，返回持有人名称供前端二次确认。
						err = fmt.Errorf("%w: 节点 %s 已被「%s」独占认领，请确认覆盖独占锁后再部署", ErrConflict, plan.node.Name, plan.node.LockHolder)
					}
				}
				if err == nil {
					return guarded, func() { unguard(); release() }, plan, nil
				}
				unguard()
			}
			release()
		}
		if explicit || !(errors.Is(err, ErrConflict) || errors.Is(err, ErrVRAMBlocked) || errors.Is(err, sql.ErrNoRows) || errors.Is(err, ErrNotFound)) {
			return nil, nil, nodeSelectionPlan{}, err
		}
		skipped[nodeID] = true
		if autoSelectErrPriority(err) > autoSelectErrPriority(lastErr) {
			lastErr = err
		}
	}
}

// 缺卡时部署、重配与重置对 Go 调用方都返回领域错误，自动选卡可换下一节点。
func (s *Service) guardTrainingReservation(ctx context.Context, id string) (context.Context, func(), error) {
	guarded, release, err := s.store.GuardTrainingReservation(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, ErrNotFound
	}
	return guarded, release, err
}
