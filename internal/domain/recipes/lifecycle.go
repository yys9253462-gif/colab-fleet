// 包 recipes 的全模态免重启热调优、保密钥原地重建、停服、重签密钥与实时单卡遥测探针逻辑。
package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/deployments"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

var errReloadWriteFailed = errors.New("重载未成功，部署状态回写失败，请刷新在线模型并核对远端进程")
var errDeploymentNoLongerActive = fmt.Errorf("%w: 部署已不再运行，请刷新在线模型后重试", ErrConflict)

// 先定位目标节点以取得与停服、替换操作相同的锁，再读取本次可以修改的部署。
func (s *Service) lockTuningDeployment(ctx context.Context, depID, publicOrigin string) (context.Context, func(), RecipeDeploymentOut, error) {
	var nodeID, mode string
	err := s.store.Reader().QueryRowContext(ctx, "SELECT node_id, mode FROM recipe_deployments WHERE id=?", strings.TrimSpace(depID)).Scan(&nodeID, &mode)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil, RecipeDeploymentOut{}, ErrNotFound
	}
	if err != nil {
		return nil, nil, RecipeDeploymentOut{}, err
	}
	if mode != s.currentMode(ctx) {
		return nil, nil, RecipeDeploymentOut{}, ErrNotFound
	}
	ctx, release, err := s.lockNodeOperation(ctx, mode, nodeID)
	if err != nil {
		return nil, nil, RecipeDeploymentOut{}, err
	}
	dep, err := s.getDeploymentOut(ctx, depID, publicOrigin, nil)
	if err == nil && !core.IsActiveDeploymentStatus(dep.Status) {
		err = errDeploymentNoLongerActive
	}
	if err != nil {
		release()
		return nil, nil, RecipeDeploymentOut{}, err
	}
	return ctx, release, dep, nil
}

func (s *Service) writeActiveDeploymentTuning(ctx context.Context, depID string, tuning []byte) error {
	return db.RunWithRetry(ctx, 5, func() error {
		result, err := s.store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET runtime_tuning_json=?
			WHERE id=? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, string(tuning), depID)
		if err != nil {
			return err
		}
		count, err := result.RowsAffected()
		if err == nil && count == 0 {
			return errDeploymentNoLongerActive
		}
		return err
	})
}

func (s *Service) checkReloadTarget(ctx context.Context, id string) error {
	var status string
	err := s.store.Reader().QueryRowContext(ctx, "SELECT status FROM recipe_deployments WHERE id=?", id).Scan(&status)
	if errors.Is(err, sql.ErrNoRows) || err == nil && !core.IsActiveDeploymentStatus(status) {
		return errDeploymentNoLongerActive
	}
	return err
}

// UpdateDeploymentTuning 在运行期免重启更新全四大模态在线模型的调优参数，保存即生效。
func (s *Service) UpdateDeploymentTuning(ctx context.Context, depID string, cfg RuntimeTuningConfig, publicOrigin, actor string) (RecipeDeploymentOut, error) {
	ctx, release, dep, err := s.lockTuningDeployment(ctx, depID, publicOrigin)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	defer release()
	if !dep.SupportsTuning {
		return RecipeDeploymentOut{}, fmt.Errorf("%w: 当前部署协议不支持运行期参数热调", ErrBadRequest)
	}
	if err := validateRuntimeTuning(&cfg, dep.TuningProtocol); err != nil {
		return RecipeDeploymentOut{}, err
	}
	if err := s.validateDeploymentAudioTuning(ctx, dep, dep.ModelName, cfg); err != nil {
		return RecipeDeploymentOut{}, err
	}
	if cfg.Steps != nil {
		if err := catalog.ValidateInferenceSteps(dep.ModelName, *cfg.Steps); err != nil {
			return RecipeDeploymentOut{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
		}
	}
	if cfg.Frames != nil {
		if err := catalog.ValidateInferenceFrames(dep.ModelName, *cfg.Frames); err != nil {
			return RecipeDeploymentOut{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
		}
	}
	if err := s.validateDeploymentMediaTuningVRAM(ctx, dep, cfg); err != nil {
		return RecipeDeploymentOut{}, err
	}

	raw, err := json.Marshal(cfg)
	if err != nil {
		return RecipeDeploymentOut{}, fmt.Errorf("序列化调优参数失败: %w", err)
	}
	err = s.writeActiveDeploymentTuning(ctx, dep.ID, raw)
	if err != nil {
		return RecipeDeploymentOut{}, fmt.Errorf("写入运行期调优参数失败: %w", err)
	}
	s.writeAudit(ctx, actor, "deployment.tuning", dep.ID, "ok", fmt.Sprintf("免重启热调模型 %s（协议 %s）", dep.ModelName, dep.TuningProtocol))
	return s.getDeploymentOut(ctx, dep.ID, publicOrigin, nil)
}

type customVoiceProfile struct {
	Name       string
	Kind       string
	TrainModel string
	HasAudio   bool
}

// lookupCustomVoiceProfile 按不区分大小写的规范键查询「我的音色」自定义音色表（voice_profiles）。
// 未登记或参考录音为空的克隆音色返回 nil，交由模型内置音色表判定。
func (s *Service) lookupCustomVoiceProfile(ctx context.Context, voice string) (*customVoiceProfile, error) {
	key := strings.ToLower(strings.TrimSpace(voice))
	if key == "" {
		return nil, nil
	}
	var vp customVoiceProfile
	var hasAudio int
	err := s.store.Reader().QueryRowContext(ctx, `
SELECT name, kind, train_model,
       CASE WHEN ref_audio IS NOT NULL AND LENGTH(ref_audio) > 0 THEN 1 ELSE 0 END
FROM voice_profiles WHERE name_key = ?`, key).Scan(&vp.Name, &vp.Kind, &vp.TrainModel, &hasAudio)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("查询自定义音色库失败: %w", err)
	}
	vp.Kind = strings.ToLower(strings.TrimSpace(vp.Kind))
	vp.HasAudio = hasAudio == 1
	if vp.Kind != "lora" && !vp.HasAudio {
		return nil, nil
	}
	return &vp, nil
}

// isManagedBuiltinAudioTuning 判断部署是否由平台托管的内置语音合成适配器运行且命中已知内置音频模型家族，
// 与网关侧 routing.go / proxy_media.go 的「我的音色」查表及音频参数护栏判定保持完全一致。
func isManagedBuiltinAudioTuning(recipe RecipeOut, controls catalog.AudioControls) bool {
	if !controls.IsKnown() {
		return false
	}
	return recipe.Builtin || ResolveAdapter(recipe).EngineKind() == string(catalog.EngineTTSServer)
}

// validateDeploymentMediaTuningVRAM 在运行期免重启热调分辨率、视频帧数或图像批量时复核峰值显存，
// 防止生图热调至 2048x2048 / n=4 或视频热调超长帧数（如 >124 帧）击穿目标卡 92% 显存安全红线。
func (s *Service) validateDeploymentMediaTuningVRAM(ctx context.Context, dep RecipeDeploymentOut, cfg RuntimeTuningConfig) error {
	proto := strings.ToLower(strings.TrimSpace(dep.TuningProtocol))
	isImage := strings.Contains(proto, "image")
	isVideo := strings.Contains(proto, "video")
	if !isImage && !isVideo {
		return nil
	}
	hasRes := cfg.Resolution != nil && strings.TrimSpace(*cfg.Resolution) != ""
	hasFrames := cfg.Frames != nil && *cfg.Frames > 0
	hasBatchN := cfg.N != nil && *cfg.N > 1
	if !hasRes && !hasFrames && !hasBatchN {
		return nil
	}
	rec, err := s.GetRecipe(ctx, dep.RecipeID)
	if err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil
		}
		return err
	}
	guardNode, err := s.loadNodeForReconfigureGuard(ctx, dep.NodeID, dep.Mode, dep.ID)
	if err != nil {
		if errors.Is(err, ErrNotFound) || errors.Is(err, ErrConflict) {
			return nil
		}
		return err
	}
	trialParams := cloneParamsMap(dep.Params)
	if hasRes {
		trialParams["resolution"] = strings.TrimSpace(*cfg.Resolution)
	}
	if hasFrames {
		trialParams["frames"] = *cfg.Frames
	}
	if hasBatchN {
		trialParams["n"] = *cfg.N
	}
	usableVRAM := EffectiveNodeUsableVRAMGB(guardNode.GPUType, guardNode.SourceType, guardNode.VRAMTotalGB)
	needVRAM := EstimateDynamicVRAMGBForTarget(rec, trialParams, usableVRAM)
	safeLimit := usableVRAM * VRAMHardLimitRatio
	occupied := maxFloat(0, guardNode.OccupiedVRAMGB)
	available := maxFloat(0, safeLimit-occupied)
	if needVRAM > available {
		return fmt.Errorf("%w: 热调参数（分辨率/帧数/批量）预计峰值显存 %.2f GB 超出节点 %s 剩余安全显存 %.2f GB（真机 %.2f GB × 92%%），请降低分辨率、帧数或单次生成数量",
			ErrVRAMBlocked, needVRAM, guardNode.Name, available, usableVRAM)
	}
	return nil
}

func (s *Service) validateDeploymentAudioTuning(ctx context.Context, dep RecipeDeploymentOut, modelName string, cfg RuntimeTuningConfig) error {
	if dep.TuningProtocol == string(catalog.ProtocolAudioTranscriptions) {
		// 语音转写协议不使用语音合成（TTS）音色与仅输出 WAV 约束。
		return nil
	}
	if !strings.Contains(dep.TuningProtocol, "audio") {
		return nil
	}
	recipe, err := s.GetRecipe(ctx, dep.RecipeID)
	if err != nil {
		return err
	}
	targetModel := strings.TrimSpace(modelName)
	if targetModel == "" {
		targetModel = dep.ModelName
	}
	audioBackend := extractStringParam(dep.Params, recipe.WorkflowJSON, "audio_backend", "")
	pipeKind := extractStringParam(dep.Params, recipe.WorkflowJSON, "pipeline_kind", "")
	controls := catalog.BuiltinAudioControlsForBackend(targetModel, audioBackend, pipeKind)
	if !isManagedBuiltinAudioTuning(recipe, controls) {
		return nil
	}
	voice, format, speed, instructions := "", "", 1.0, ""
	if cfg.Voice != nil {
		voice = *cfg.Voice
	}
	if cfg.ResponseFormat != nil {
		format = *cfg.ResponseFormat
	}
	if cfg.Speed != nil {
		speed = *cfg.Speed
	}
	if cfg.Instructions != nil {
		instructions = *cfg.Instructions
	}
	var lookupErr error
	err = controls.ValidateRequest(voice, format, speed, cfg.Steps != nil, cfg.Seed != nil, instructions, func(v string) (catalog.CustomVoiceSpec, bool, error) {
		vp, qErr := s.lookupCustomVoiceProfile(ctx, v)
		if qErr != nil {
			lookupErr = qErr
			return catalog.CustomVoiceSpec{}, false, qErr
		}
		if vp == nil {
			return catalog.CustomVoiceSpec{}, false, nil
		}
		return catalog.CustomVoiceSpec{
			Name:       vp.Name,
			Kind:       vp.Kind,
			TrainModel: vp.TrainModel,
		}, true, nil
	})
	if err != nil {
		if lookupErr != nil {
			return lookupErr
		}
		return fmt.Errorf("%w: %w", ErrBadRequest, err)
	}
	return nil
}

// ReconfigureDeployment 仅热调变更时免重启，引擎变更时按模型和授权策略选择重载后的密钥。
func (s *Service) ReconfigureDeployment(ctx context.Context, depID string, req DeploymentReconfigureRequest, publicOrigin, actor string) (DeploymentReconfigureResponse, error) {
	ctx, release, dep, err := s.lockTuningDeployment(ctx, depID, publicOrigin)
	if err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	defer release()
	// 检测引擎启动级参数是否实际发生变化
	reqParams := mergeBasaltTopLevelParams(req.Params, req.BasaltVariant, req.BasaltDrafter, req.BasaltPLEIO)
	if err := validateNoSensitiveParams(reqParams); err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	if err := validatePorts(reqParams); err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	if err := validateMediaNumericParams(reqParams); err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	if dep.EngineType == string(catalog.EngineBasalt) && len(reqParams) > 0 {
		reqParams = cloneParamsMap(reqParams)
		if raw, ok := reqParams["vision_mode"]; ok && raw != nil {
			if s := strings.TrimSpace(toString(raw)); s != "" {
				reqParams["vision_mode"] = normalizeBasaltVisionMode(s)
			}
		}
		if raw, ok := reqParams["basalt_variant"]; ok && raw != nil {
			if s := strings.TrimSpace(toString(raw)); s != "" {
				reqParams["basalt_variant"] = normalizeBasaltVariant(s)
			}
		}
		if raw, ok := reqParams["basalt_drafter"]; ok && raw != nil {
			if s := strings.TrimSpace(toString(raw)); s != "" {
				reqParams["basalt_drafter"] = normalizeBasaltDrafter(s)
			}
		}
		if raw, ok := reqParams["basalt_ple_io"]; ok && raw != nil {
			if s := strings.TrimSpace(toString(raw)); s != "" {
				reqParams["basalt_ple_io"] = normalizeBasaltPLEIO(s)
			}
		}
	}
	mergedParams := make(map[string]any, len(dep.Params)+len(reqParams))
	for k, v := range dep.Params {
		mergedParams[k] = v
	}
	engineChanged := false
	for k, v := range reqParams {
		if v == nil {
			continue
		}
		if strings.TrimSpace(toString(mergedParams[k])) != strings.TrimSpace(toString(v)) {
			engineChanged = true
		}
		mergedParams[k] = v
	}
	syncExplicitServicePort(reqParams, mergedParams)
	if err := validatePorts(mergedParams); err != nil {
		return DeploymentReconfigureResponse{}, err
	}

	targetModel := dep.ModelName
	if engineChanged {
		if recCheck, rErr := s.GetRecipe(ctx, dep.RecipeID); rErr == nil {
			if err := validateStrataNativeSpecMode(recCheck, mergedParams); err != nil {
				return DeploymentReconfigureResponse{}, err
			}
			targetModel = resolveModelName(recCheck, mergedParams)
		}
	}
	if req.RuntimeTuning != nil {
		if err := validateRuntimeTuning(req.RuntimeTuning, dep.TuningProtocol); err != nil {
			return DeploymentReconfigureResponse{}, err
		}
		if err := s.validateDeploymentAudioTuning(ctx, dep, targetModel, *req.RuntimeTuning); err != nil {
			return DeploymentReconfigureResponse{}, err
		}
	}

	nextTuning := dep.RuntimeTuning
	if req.RuntimeTuning != nil {
		nextTuning = *req.RuntimeTuning
	}
	if req.RuntimeTuning == nil && engineChanged && !strings.EqualFold(strings.TrimSpace(targetModel), strings.TrimSpace(dep.ModelName)) {
		// 原地重配切换目标模型但未传新热调时，仍需按新模型重检沿用的旧音频调优，防残留不兼容音色/参数。
		if err := s.validateDeploymentAudioTuning(ctx, dep, targetModel, nextTuning); err != nil {
			return DeploymentReconfigureResponse{}, err
		}
	}
	tuningBytes, _ := json.Marshal(nextTuning)

	// 场景 A：仅改热调参数 → 零重启原地秒生效
	if !engineChanged {
		if !dep.SupportsTuning {
			return DeploymentReconfigureResponse{}, fmt.Errorf("%w: 当前部署协议不支持运行期参数热调", ErrBadRequest)
		}
		if nextTuning.Steps != nil {
			if err := catalog.ValidateInferenceSteps(dep.ModelName, *nextTuning.Steps); err != nil {
				return DeploymentReconfigureResponse{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
			}
		}
		if nextTuning.Frames != nil {
			if err := catalog.ValidateInferenceFrames(dep.ModelName, *nextTuning.Frames); err != nil {
				return DeploymentReconfigureResponse{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
			}
		}
		if err := s.validateDeploymentMediaTuningVRAM(ctx, dep, nextTuning); err != nil {
			return DeploymentReconfigureResponse{}, err
		}
		if err := s.writeActiveDeploymentTuning(ctx, dep.ID, tuningBytes); err != nil {
			return DeploymentReconfigureResponse{}, fmt.Errorf("原地更新热调参数失败: %w", err)
		}
		s.writeAudit(ctx, actor, "deployment.tuning", dep.ID, "ok", fmt.Sprintf("免重启热调模型 %s（协议 %s）", dep.ModelName, dep.TuningProtocol))
		updated, err := s.getDeploymentOut(ctx, dep.ID, publicOrigin, nil)
		if err != nil {
			return DeploymentReconfigureResponse{}, err
		}
		preserved := sameDeploymentKey(dep, updated)
		message := "仅变更运行期调优参数，已免重启秒级生效并完整保留原密钥与网关地址"
		if !preserved {
			message = "运行期调优参数已免重启生效，网关密钥已变化，请更新客户端配置"
		}
		return DeploymentReconfigureResponse{
			Deployment:      updated,
			Restarted:       false,
			PreservedAPIKey: preserved,
			Message:         message,
		}, nil
	}

	ctx, unguard, err := s.guardTrainingReservation(ctx, dep.NodeID)
	if err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	defer unguard()
	if s.hasActiveTraining != nil {
		busy, err := s.hasActiveTraining(ctx, dep.NodeID)
		if err != nil {
			return DeploymentReconfigureResponse{}, fmt.Errorf("检查目标节点活跃训练状态失败: %w", err)
		}
		if busy {
			return DeploymentReconfigureResponse{}, fmt.Errorf("%w: 目标节点正在训练，请等待训练结束后再重载模型", ErrConflict)
		}
	}

	// 场景 B：变更精度/上下文/帧数/端口等引擎参数，先核对同卡资源与密钥策略，再停旧进程重载。
	rec, err := s.GetRecipe(ctx, dep.RecipeID)
	if err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	normalizeBasaltDeployParams(rec, mergedParams)
	guardNode, err := s.loadNodeForReconfigureGuard(ctx, dep.NodeID, dep.Mode, dep.ID)
	if err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	reconfigModel := resolveModelName(rec, mergedParams)
	if nextTuning.Steps != nil {
		if err := catalog.ValidateInferenceSteps(reconfigModel, *nextTuning.Steps); err != nil {
			return DeploymentReconfigureResponse{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
		}
	}
	if nextTuning.Frames != nil {
		if err := catalog.ValidateInferenceFrames(reconfigModel, *nextTuning.Frames); err != nil {
			return DeploymentReconfigureResponse{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
		}
	}
	if rawFrames, ok := mergedParams["frames"]; ok && rawFrames != nil {
		if f, okF := toFloat(rawFrames); okF && f == float64(int(f)) {
			if err := catalog.ValidateInferenceFrames(reconfigModel, int(f)); err != nil {
				return DeploymentReconfigureResponse{}, fmt.Errorf("%w: %w", ErrBadRequest, err)
			}
		}
	}
	precisionNote, err := adaptGPUArchitecture(guardNode.GPUType, rec, mergedParams, req.ForceOverride)
	if err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	guardUsable := EffectiveNodeUsableVRAMGB(guardNode.GPUType, guardNode.SourceType, guardNode.VRAMTotalGB)
	requiredVRAMGB := EstimateDynamicVRAMGBForTarget(rec, mergedParams, guardUsable)
	if err := checkNodeResourceGuard(guardNode, rec, mergedParams, requiredVRAMGB, req.ForceOverride); err != nil {
		return DeploymentReconfigureResponse{}, err
	}

	modelName := resolveModelName(rec, mergedParams)
	initialKeyID := derefString(dep.GatewayAccess.APIKeyID)
	preflight, err := s.planReloadKey(ctx, s.store.Reader(), dep, initialKeyID, modelName, false)
	if err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	// 实机重载下发期间密钥可能被停用、过期或被他卡切换为固定密钥后失效：提前备好候选独立密钥，写库事务中按实况决定是否回退。
	allowPostLaunchFallback := dep.Mode == string(core.ModeLive)
	var candidate modelCredential
	if (modelName != dep.ModelName || allowPostLaunchFallback) && s.vault != nil {
		candidate, _, err = s.newModelCredential()
		if err != nil {
			return DeploymentReconfigureResponse{}, err
		}
	}
	requireCandidate := preflight.issueIndependent || (allowPostLaunchFallback && (preflight.fixed || preflight.key.mode != ""))
	if requireCandidate && candidate.encrypted == "" {
		return DeploymentReconfigureResponse{}, fmt.Errorf("%w: 无法加密保存新模型密钥", ErrConflict)
	}
	oldPort := resolveDeploymentPort(dep.Params, rec.WorkflowJSON, derefString(dep.AccessURL), dep.TuningProtocol)
	port := extractPort(mergedParams, rec.WorkflowJSON, oldPort)
	mergedParams["port"] = port
	if err := s.checkNodePort(ctx, dep.NodeID, dep.Mode, dep.ID, port); err != nil {
		return DeploymentReconfigureResponse{}, err
	}

	reqHFToken := strings.TrimSpace(req.HFToken)
	if reqHFToken != "" {
		safeTok, tokErr := runtimes.SanitizeShellValue(reqHFToken, "hf_token")
		if tokErr != nil {
			return DeploymentReconfigureResponse{}, fmt.Errorf("%w: %v", ErrBadRequest, tokErr)
		}
		reqHFToken = safeTok
	}
	hfEndpoint, hfToken := s.resolveHFEnv(ctx, reqHFToken)
	if dep.Mode == string(core.ModeLive) && rec.RequiresHFToken {
		if hfToken == "" {
			return DeploymentReconfigureResponse{}, fmt.Errorf("%w: 该模型属于 HuggingFace 门禁旗舰，请先在重配请求或系统设置中填写 HuggingFace 访问令牌，并确认已在模型主页同意使用协议", ErrBadRequest)
		}
		if runtimes.TokenForEndpoint(hfEndpoint, hfToken) == "" {
			return DeploymentReconfigureResponse{}, fmt.Errorf("%w: 当前配置了非官方 HuggingFace 镜像站（HF_ENDPOINT），为防止凭据泄漏启动器会自动剥离访问令牌；重配门禁模型请改用官方 https://huggingface.co 或清空镜像地址后重试", ErrBadRequest)
		}
	}
	started, err := s.cloudStartForDeployment(ctx, dep.NodeID, dep.Mode)
	if err != nil {
		return DeploymentReconfigureResponse{}, fmt.Errorf("核对开卡时间失败: %w", err)
	}
	strataAutoLowRAM := false
	strataAutoLowRAMNote := ""
	if strataParams, autoLow, ramNote := withAutoStrataLowRAM(guardNode, rec, mergedParams); autoLow {
		mergedParams = strataParams
		strataAutoLowRAM = true
		strataAutoLowRAMNote = ramNote
	}
	reconfigRenderParams, autoBoosted := withAutoTightVLLMMemUtil(guardUsable, maxFloat(0, guardNode.OccupiedVRAMGB), requiredVRAMGB, rec, mergedParams, req.ForceOverride)
	if coParams, coActive := withAutoCoresidentFlag(guardNode, false, reconfigRenderParams); coActive {
		reconfigRenderParams = coParams
	}
	script, err := RenderDeployScriptWithEnv(rec, reconfigRenderParams, hfEndpoint, hfToken, started)
	if err != nil {
		return DeploymentReconfigureResponse{}, fmt.Errorf("%w: 重新渲染启动脚本失败: %v", ErrBadRequest, err)
	}
	newStatus := "running"
	logs := append([]string(nil), dep.Logs...)
	if precisionNote != "" {
		logs = append(logs, precisionNote)
	}
	if autoBoosted {
		if requiredVRAMGB > guardUsable*vllmTightAutoMemUtil {
			logs = append(logs, fmt.Sprintf("[%s] [显存提示] 强制覆盖重配预计显存 %.2f GB 超出空卡 95%%（%.2f GB），动态可扩展缓存引擎将自动满额利用空闲显存，旧版静态池引擎将自动提池至 0.95", core.UTCNowISO(), requiredVRAMGB, guardUsable*vllmTightAutoMemUtil))
		} else {
			logs = append(logs, fmt.Sprintf("[%s] [显存调优] 空卡 vLLM 重配处于紧凑区，动态可扩展缓存引擎将自动满额利用空闲显存，旧版静态池引擎将自动提池至 0.95", core.UTCNowISO()))
		}
	}
	if strataAutoLowRAM {
		logs = append(logs, fmt.Sprintf("[%s] %s", core.UTCNowISO(), strataAutoLowRAMNote))
	}

	newDepID := "dep-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	now := core.UTCNowISO()
	accessURL := fmt.Sprintf("http://127.0.0.1:%d", port)
	intent := deployIntentRecord{
		DepID:        newDepID,
		Kind:         "reconfigure",
		Mode:         dep.Mode,
		NodeID:       dep.NodeID,
		NodeName:     dep.NodeName,
		RecipeID:     dep.RecipeID,
		RecipeName:   dep.RecipeName,
		ModelName:    modelName,
		Port:         port,
		OldPort:      oldPort,
		OldDepID:     dep.ID,
		Params:       mergedParams,
		Protocol:     dep.TuningProtocol,
		EngineType:   ResolveAdapter(rec).EngineKind(),
		AccessURL:    accessURL,
		PublicOrigin: publicOrigin,
		CreatedAt:    now,
	}

	if dep.Mode == string(core.ModeLive) {
		if s.executor == nil {
			return DeploymentReconfigureResponse{}, fmt.Errorf("实时模式未挂载远端执行器，无法原地重建")
		}
		// 端口变更时必须先精准清理旧端口推理进程，防止双进程占卡引发 OOM 或孤儿进程常驻
		if port != oldPort {
			if err := s.checkNodePort(ctx, dep.NodeID, dep.Mode, dep.ID, oldPort); err != nil {
				return DeploymentReconfigureResponse{}, err
			}
			if err := s.checkReloadTarget(ctx, dep.ID); err != nil {
				return DeploymentReconfigureResponse{}, err
			}
			if err := s.cleanDeploymentPort(ctx, dep.NodeID, oldPort); err != nil {
				return DeploymentReconfigureResponse{}, err
			}
			s.bumpNodeEpoch(dep.NodeID)
			logs = append(logs, fmt.Sprintf("[%s] 检测到端口变更（%d -> %d），已先行清理旧端口推理进程", core.UTCNowISO(), oldPort, port))
		}
		if err := s.checkReloadTarget(ctx, dep.ID); err != nil {
			if port != oldPort && !errors.Is(err, errDeploymentNoLongerActive) {
				err = errors.Join(err, s.markDeploymentAfterFailedReload(ctx, dep.ID, true, "原端口已清理，但启动前状态核对失败"))
			}
			return DeploymentReconfigureResponse{}, err
		}
		if intentErr := s.recordDeployIntent(ctx, intent); intentErr != nil {
			if port != oldPort {
				if markErr := s.markDeploymentAfterFailedReload(ctx, dep.ID, true, "原端口已清理，但预登记重配意图失败"); markErr != nil {
					return DeploymentReconfigureResponse{}, errors.Join(fmt.Errorf("预登记重配意图失败: %w", intentErr), markErr)
				}
			}
			return DeploymentReconfigureResponse{}, fmt.Errorf("预登记重配意图失败: %w", intentErr)
		}
		if reloadOut, reloadErr, code, execErr := s.executor.ExecNodeCommand(ctx, dep.NodeID, script, 180*time.Second); execErr != nil || code != 0 {
			// 旧进程确定已不在时落为 failed；否则退回 starting，交给巡检按真实探活结果恢复或判失败，避免误杀健康部署。
			// 只有端口变更时已主动清理旧端口，或脚本里的端口守卫确实执行完毕（输出完成标记）时，才能断定旧进程已不在；
			// 同端口换模且通道断流未收到完成标记时，追加一次轻量只读定向探活以识别“已悄然切为新模型”的孤儿进程。
			oldKilled := port != oldPort || strings.Contains(reloadOut, runtimes.PortGuardDoneMarker)
			retainIntentForRecovery := false
			failLogReason := fmt.Sprintf("原地重载下发失败（退出码 %d）", code)
			if !oldKilled && port == oldPort && !strings.EqualFold(strings.TrimSpace(modelName), strings.TrimSpace(dep.ModelName)) {
				probeCtx, probeCancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
				hp := "/v1/models"
				if eng := ResolveAdapter(rec).EngineKind(); eng == string(catalog.EngineStrata) || eng == string(catalog.EngineBasalt) || (dep.TuningProtocol != string(catalog.ProtocolChat) && !isSGLangOmniPipelineOrModel(modelName, mergedParams, rec.WorkflowJSON)) {
					hp = "/health"
				}
				if pScript, pErr := runtimes.RenderHealthProbe(runtimes.HealthProbeParams{Port: port, HealthPath: hp}); pErr == nil {
					pOut, _, pCode, pExecErr := s.executor.ExecNodeCommand(probeCtx, dep.NodeID, pScript, 15*time.Second)
					if pExecErr == nil && pCode == 0 {
						parsed := ParseLiveProbeOutput(pOut)
						switchedToNew := false
						confirmedOld := false
						if parsed.HTTPCode == 200 {
							for _, served := range parsed.ServedModels {
								if strings.EqualFold(served, modelName) {
									switchedToNew = true
									break
								}
								if strings.EqualFold(served, dep.ModelName) {
									confirmedOld = true
								}
							}
						}
						if switchedToNew {
							oldKilled = true
							failLogReason = fmt.Sprintf("同端口换模重配回执断流（退出码 %d），定向探活核实远端已切为新模型，已清理孤儿进程", code)
						} else if parsed.hasProcessState && !parsed.ProcessAlive {
							oldKilled = true
							failLogReason = fmt.Sprintf("同端口换模重配回执断流（退出码 %d），定向探活核实旧进程已退出", code)
						} else if !confirmedOld {
							// 进程仍存活但尚未返回 200 或未确认旧模型身份（新模型可能正在下载/加载），绝不立即删意图，留待巡检二次核对模型身份后再收编或清理。
							retainIntentForRecovery = true
							failLogReason = fmt.Sprintf("同端口换模重配回执断流（退出码 %d），远端进程存活但模型身份待确认，已保留恢复意图待巡检核实", code)
						}
					} else {
						retainIntentForRecovery = true
						failLogReason = fmt.Sprintf("同端口换模重配回执断流（退出码 %d）且定向探活失联，远端执行结果未知，已保留恢复意图待巡检核实", code)
					}
				} else {
					retainIntentForRecovery = true
				}
				probeCancel()
			}
			s.bumpNodeEpoch(dep.NodeID)
			var cleanupErr error
			if oldKilled {
				cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
				defer cleanCancel()
				if checkErr := s.checkNodePort(cleanCtx, dep.NodeID, dep.Mode, dep.ID, port); checkErr != nil {
					cleanupErr = fmt.Errorf("原地重载失败后未回收端口 %d，请核对占用情况: %w", port, checkErr)
				} else if cleanErr := s.cleanDeploymentPort(cleanCtx, dep.NodeID, port); cleanErr != nil {
					cleanupErr = fmt.Errorf("原地重载失败后未能回收端口 %d 进程: %w", port, cleanErr)
				}
				if cleanupErr == nil {
					s.deleteDeployIntent(cleanCtx, newDepID)
				} else {
					s.markDeployIntentCleanupFailed(cleanCtx, intent)
				}
			} else if !retainIntentForRecovery {
				s.deleteDeployIntent(ctx, newDepID)
			}
			markErr := s.markDeploymentAfterFailedReload(ctx, dep.ID, oldKilled, failLogReason)
			if oldKilled && cleanupErr == nil && errors.Is(markErr, errDeploymentNoLongerActive) {
				// 原部署虽已并发失活，但节点可能仍在线；清理完孤儿端口后仍需推进显卡版本作废窗口内在途心跳。
				if _, sErr := s.settleGPUChange(ctx, dep.NodeID, dep.Mode, nil); sErr != nil && !errors.Is(sErr, ErrConflict) {
					cleanupErr = errors.Join(cleanupErr, sErr)
				}
			}
			if markErr != nil {
				return DeploymentReconfigureResponse{}, errors.Join(markErr, cleanupErr)
			}
			launchErr := describeLaunchFailure(port, code, reloadOut, reloadErr, execErr, cleanupErr != nil)
			return DeploymentReconfigureResponse{}, errors.Join(launchErr, cleanupErr)
		}
		// 已收到节点重载回执，页面关闭不应撤销部署与密钥继承的本地事务。
		var finish context.CancelFunc
		ctx, finish = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer finish()
		newStatus = "starting"
		logs = append(logs, fmt.Sprintf("[%s] 已下发原地重载，正在按新参数重新拉起", core.UTCNowISO()))
	} else {
		logs = append(logs, fmt.Sprintf("[%s] 离线演练原地重建成功", core.UTCNowISO()))
	}

	paramsBytes, _ := json.Marshal(mergedParams)
	logsBytes, _ := json.Marshal(logs)
	baseURL, endpointURL := s.buildGatewayURLs(publicOrigin, dep.TuningProtocol)

	var fallbackReason string
	var fallbackFromFixed bool
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		if _, err := advanceGPURevision(ctx, tx, dep.NodeID, dep.Mode); err != nil {
			if errors.Is(err, ErrConflict) {
				var curStatus string
				if qErr := tx.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&curStatus); errors.Is(qErr, sql.ErrNoRows) || (qErr == nil && !core.IsActiveDeploymentStatus(curStatus)) {
					return errDeploymentNoLongerActive
				}
			}
			return err
		}
		// 与继承密钥、新部署记录在同一事务内确认旧部署仍然活跃。
		var oldKeyID sql.NullString
		err := tx.QueryRowContext(ctx, `UPDATE recipe_deployments SET status='stopped'
			WHERE id=? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)
			RETURNING api_key_id`, dep.ID).Scan(&oldKeyID)
		if errors.Is(err, sql.ErrNoRows) {
			return errDeploymentNoLongerActive
		}
		if err != nil {
			return err
		}
		plan, err := s.planReloadKeyInTx(ctx, tx, dep, oldKeyID.String, modelName, allowPostLaunchFallback)
		if err != nil {
			return err
		}
		fallbackReason = plan.fallbackReason
		fallbackFromFixed = plan.fixed
		key, err := plan.apply(ctx, tx, dep.ID, newDepID, oldKeyID.String, modelName, now, candidate)
		if err != nil {
			return err
		}
		if _, execErr := tx.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			newDepID, dep.RecipeID, dep.RecipeName, dep.NodeID, dep.NodeName, newStatus,
			string(paramsBytes), accessURL, string(logsBytes), modelName,
			baseURL, endpointURL, dep.TuningProtocol,
			sql.NullString{String: key.id, Valid: key.id != ""}, key.prefix, string(tuningBytes), dep.Mode, now,
		); execErr != nil {
			return execErr
		}
		if dep.Mode == string(core.ModeLive) {
			if delErr := deleteDeployIntentInTx(ctx, tx, newDepID); delErr != nil {
				return delErr
			}
		}
		return tx.Commit()
	})
	if err != nil {
		if dep.Mode == string(core.ModeLive) {
			s.bumpNodeEpoch(dep.NodeID)
			cleanCtx, cleanCancel := context.WithTimeout(context.WithoutCancel(ctx), 35*time.Second)
			defer cleanCancel()
			var cleanErr error
			orphanCleaned := false
			if checkErr := s.checkNodePort(cleanCtx, dep.NodeID, dep.Mode, dep.ID, port); checkErr != nil {
				cleanErr = fmt.Errorf("写库失败后未回收端口 %d，请核对占用情况: %w", port, checkErr)
				s.writeAudit(cleanCtx, actor, "deployment.reconfigure_orphan_cleanup", dep.ID, "failed", fmt.Sprintf("重载写库失败后未回收节点 %s 端口 %d（核对失败）：%v", dep.NodeID, port, checkErr))
			} else {
				cleanErr = s.cleanDeploymentPort(cleanCtx, dep.NodeID, port)
				if cleanErr == nil {
					orphanCleaned = true
					s.deleteDeployIntent(cleanCtx, newDepID)
					s.writeAudit(cleanCtx, actor, "deployment.reconfigure_orphan_cleanup", dep.ID, "ok", fmt.Sprintf("重载写库失败后已自动清理节点 %s 端口 %d 孤儿进程", dep.NodeID, port))
				} else {
					s.writeAudit(cleanCtx, actor, "deployment.reconfigure_orphan_cleanup", dep.ID, "failed", fmt.Sprintf("重载写库失败后清理节点 %s 端口 %d 失败：%v", dep.NodeID, port, cleanErr))
				}
			}
			if !orphanCleaned && cleanErr != nil {
				s.markDeployIntentCleanupFailed(cleanCtx, intent)
			}
			if errors.Is(err, errDeploymentNoLongerActive) {
				var settleErr error
				if orphanCleaned {
					// 清理完孤儿端口后原子推进显卡版本，作废清理窗口内在途保活心跳采集到的待杀孤儿显存。
					if _, sErr := s.settleGPUChange(cleanCtx, dep.NodeID, dep.Mode, nil); sErr != nil && !errors.Is(sErr, ErrConflict) {
						settleErr = sErr
					}
				}
				msg := fmt.Sprintf("节点已接收重载，原部署的状态已改变，本次没有发布新部署。请到远端工作台核对节点 %s 的端口 %d", dep.NodeID, port)
				if orphanCleaned {
					msg = fmt.Sprintf("节点已接收重载，原部署的状态已改变，本次没有发布新部署（已自动清理节点 %s 端口 %d 孤儿进程）", dep.NodeID, port)
				}
				return DeploymentReconfigureResponse{}, errors.Join(fmt.Errorf("%w: %s", ErrConflict, msg), cleanErr, settleErr)
			}
			markErr := s.markDeploymentAfterFailedReload(ctx, dep.ID, port != oldPort || orphanCleaned, fmt.Sprintf("远端已收到重载，部署记录写入失败，请核对端口 %d", port))
			if orphanCleaned && errors.Is(markErr, errDeploymentNoLongerActive) {
				if _, sErr := s.settleGPUChange(cleanCtx, dep.NodeID, dep.Mode, nil); sErr != nil && !errors.Is(sErr, ErrConflict) {
					cleanErr = errors.Join(cleanErr, sErr)
				}
			}
			err = errors.Join(err, cleanErr, markErr)
		}
		return DeploymentReconfigureResponse{}, fmt.Errorf("保存原地重建部署记录失败: %w", err)
	}

	s.bumpNodeEpoch(dep.NodeID)
	rebuilt, err := s.getDeploymentOut(ctx, newDepID, publicOrigin, nil)
	if err != nil {
		return DeploymentReconfigureResponse{}, err
	}
	preserved := sameDeploymentKey(dep, rebuilt)
	message := "已完成原地重载并完整保留原专属网关密钥与调用地址"
	if !preserved {
		message = "已完成原地重载，网关密钥已变化，请更新客户端配置"
	}
	if fallbackReason != "" && !rebuilt.FixedModelKey && derefString(rebuilt.GatewayAccess.APIKeyID) == candidate.id && rebuilt.GatewayAccess.APIKey != nil {
		keyKind := "原密钥"
		if fallbackFromFixed {
			keyKind = "固定密钥"
		}
		notice := "重载期间" + keyKind + "已" + fallbackReason + "，已改用独立密钥，请更新客户端密钥。"
		rebuilt.GatewayAccess.KeyNotice = notice
		message = "已完成原地重载。" + notice
	}
	s.writeAudit(ctx, actor, "deployment.reconfigure", newDepID, "ok", fmt.Sprintf("原地重建 %s -> %s（保留原密钥=%v）", dep.ID, newDepID, preserved))
	return DeploymentReconfigureResponse{
		Deployment:      rebuilt,
		Restarted:       true,
		PreservedAPIKey: preserved,
		Message:         message,
	}, nil
}

// StopDeployment 幂等安全下线指定部署并在实时模式下清理目标端口推理进程（跨模式 404 隔离）。
func (s *Service) StopDeployment(ctx context.Context, depID, actor string) (DeploymentStopResponse, error) {
	dep, err := s.getDeploymentOut(ctx, depID, "", nil)
	if err != nil {
		return DeploymentStopResponse{}, err
	}
	if dep.Mode != s.currentMode(ctx) {
		return DeploymentStopResponse{}, ErrNotFound
	}
	ctx, release, err := s.lockNodeOperation(ctx, dep.Mode, dep.NodeID)
	if err != nil {
		return DeploymentStopResponse{}, err
	}
	defer release()
	dep, err = s.getDeploymentOut(ctx, depID, "", nil)
	if err != nil {
		return DeploymentStopResponse{}, err
	}
	alreadyStopped := DeploymentStopResponse{
		OK: true, DeploymentID: dep.ID, RecipeName: dep.RecipeName, ModelName: dep.ModelName,
		PreviousStatus: "stopped", CurrentStatus: "stopped", AlreadyStopped: true,
		Message: "该模型部署已处于停服状态（幂等返回）",
	}
	alreadyFailed := DeploymentStopResponse{
		OK: true, DeploymentID: dep.ID, RecipeName: dep.RecipeName, ModelName: dep.ModelName,
		PreviousStatus: "failed", CurrentStatus: "failed", AlreadyStopped: true,
		Message: "该模型部署已处于失败终态，无需再次下线（幂等返回）",
	}
	if dep.Status == "stopped" {
		return alreadyStopped, nil
	}
	if dep.Status == "failed" {
		return alreadyFailed, nil
	}

	port := resolveDeploymentPort(dep.Params, nil, derefString(dep.AccessURL), dep.TuningProtocol)
	if dep.Mode == string(core.ModeLive) {
		// 节点已删除或已处于非在线终态时，跳过无法建联的远端端口清理，直接进入下方数据库事务离线容错分支收尾停服（P1-060）。
		var nodeStatus, nodeMode string
		nErr := s.store.Reader().QueryRowContext(ctx, `SELECT status, mode FROM pool_nodes WHERE id = ?`, dep.NodeID).Scan(&nodeStatus, &nodeMode)
		if nErr != nil && !errors.Is(nErr, sql.ErrNoRows) {
			return DeploymentStopResponse{}, nErr
		}
		nodeOfflineOrMissing := errors.Is(nErr, sql.ErrNoRows) || (nErr == nil && nodeMode == dep.Mode && nodeStatus != "running" && nodeStatus != "warm")
		if !nodeOfflineOrMissing {
			if err := s.checkNodePort(ctx, dep.NodeID, dep.Mode, dep.ID, port); err != nil {
				return DeploymentStopResponse{}, err
			}
			if err := s.cleanDeploymentPort(ctx, dep.NodeID, port); err != nil {
				return DeploymentStopResponse{}, err
			}
			s.bumpNodeEpoch(dep.NodeID)
			// 显卡已确认清理。调用方断线后仍需在持有节点锁期间回写路由、孤立密钥和审计。
			var done context.CancelFunc
			ctx, done = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
			defer done()
		}
	}

	var stoppedVRAMGB float64
	var stoppedPoolReserving bool
	if rec, rErr := s.GetRecipe(ctx, dep.RecipeID); rErr == nil {
		stoppedVRAMGB = EstimateDynamicVRAMGB(rec, dep.Params)
		stoppedPoolReserving = isPoolReservingEngine(rec, dep.Params)
	}

	changed := false
	terminalStatus := "stopped"
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		// 保持“先锁节点、再更新部署与密钥”的事务锁序，与算力池停机级联结算一致防死锁；
		// 节点已离线或移除时暂存冲突，先核验部署当前状态以保证并发节点停机时的幂等返回与已清理 404 可达。
		var revErr error
		if _, err := advanceGPURevision(ctx, tx, dep.NodeID, dep.Mode); err != nil {
			if !errors.Is(err, ErrConflict) {
				return err
			}
			revErr = err
		}

		// 节点结算或探针可能已同步终结部署；已处于停服或失败终态时直接幂等结束且不改写终态。
		var current string
		if qErr := tx.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&current); qErr != nil {
			if errors.Is(qErr, sql.ErrNoRows) {
				return ErrNotFound
			}
			return qErr
		}
		if current == "stopped" || current == "failed" {
			terminalStatus = current
			return nil
		}
		if revErr != nil {
			// 仅当目标节点确已不存在或已处于非在线终态时，跳过显卡版本推进并继续停服残留活跃部署；
			// 若节点仍在运行或模式不匹配，则保留原冲突错误。
			var nodeStatus, nodeMode string
			nErr := tx.QueryRowContext(ctx, `SELECT status, mode FROM pool_nodes WHERE id = ?`, dep.NodeID).Scan(&nodeStatus, &nodeMode)
			if nErr != nil && !errors.Is(nErr, sql.ErrNoRows) {
				return nErr
			}
			if nErr == nil && (nodeMode != dep.Mode || nodeStatus == "running" || nodeStatus == "warm") {
				return revErr
			}
		}

		var depKeyID sql.NullString
		updateErr := tx.QueryRowContext(ctx, `UPDATE recipe_deployments SET status = 'stopped'
			WHERE id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`) RETURNING api_key_id`, dep.ID).Scan(&depKeyID)
		if errors.Is(updateErr, sql.ErrNoRows) {
			if qErr := tx.QueryRowContext(ctx, `SELECT status FROM recipe_deployments WHERE id = ?`, dep.ID).Scan(&current); qErr != nil {
				if errors.Is(qErr, sql.ErrNoRows) {
					return ErrNotFound
				}
				return qErr
			}
			if current == "stopped" || current == "failed" {
				terminalStatus = current
				return nil
			}
			return ErrConflict
		}
		if updateErr != nil {
			return updateErr
		}
		if depKeyID.Valid && strings.TrimSpace(depKeyID.String) != "" {
			if err := deployments.DisableEndedKeysInTx(ctx, tx, dep.ID); err != nil {
				return err
			}
		}
		if revErr == nil {
			// 清空节点上最后一个活跃部署后立即清除陈旧高显存遥测，防止空卡被旧读数硬锁长达 5 分钟（P1-054）。
			if err := clearStaleVRAMIfNodeEmptyInTx(ctx, tx, dep.NodeID, dep.Mode, stoppedVRAMGB, stoppedPoolReserving); err != nil {
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		changed = true
		return nil
	})
	if err != nil {
		return DeploymentStopResponse{}, fmt.Errorf("更新部署停服状态失败: %w", err)
	}
	if !changed {
		if terminalStatus == "failed" {
			return alreadyFailed, nil
		}
		return alreadyStopped, nil
	}
	s.bumpNodeEpoch(dep.NodeID)
	s.resetProbeFailure(dep.ID)
	s.writeAudit(ctx, actor, "deployment.stop", dep.ID, "ok", fmt.Sprintf("下线模型 %s（节点 %s 端口 %d），固定密钥保留，仅回收未引用的独立密钥", dep.ModelName, dep.NodeID, port))
	return DeploymentStopResponse{
		OK:                  true,
		DeploymentID:        dep.ID,
		RecipeName:          dep.RecipeName,
		ModelName:           dep.ModelName,
		PreviousStatus:      dep.Status,
		CurrentStatus:       "stopped",
		DisabledRoutesCount: 1,
		AlreadyStopped:      false,
		Message:             fmt.Sprintf("已安全下线模型「%s」、清理端口 %d 进程，固定密钥保留", dep.ModelName, port),
	}, nil
}

func (s *Service) cleanDeploymentPort(ctx context.Context, nodeID string, port int) error {
	if s.executor == nil {
		return fmt.Errorf("实时模式未挂载远端执行器，无法确认模型停服")
	}
	cleanup, err := runtimes.RenderPortCleanup(port)
	if err != nil {
		return err
	}
	_, stderr, code, err := s.executor.ExecNodeCommand(ctx, nodeID, cleanup, 30*time.Second)
	if err != nil || code != 0 {
		detail := ""
		if err != nil {
			detail = redactSecrets(err.Error())
		}
		if sErr := trimSnippet(stderr, 240); sErr != "" {
			if detail != "" {
				detail += "；" + sErr
			} else {
				detail = sErr
			}
		}
		if detail == "" {
			detail = "远端未返回详细错误输出"
		}
		return fmt.Errorf("远端端口 %d 清理失败（退出码 %d）：%s", port, code, detail)
	}
	return nil
}

// RotateDeploymentKey 为已部署模型重签专属网关密钥，可选吊销旧密钥，当次一次性返回新明文。
func (s *Service) RotateDeploymentKey(ctx context.Context, depID string, revokePrevious bool, publicOrigin, actor string) (RecipeDeploymentOut, error) {
	return s.rotateDeploymentKey(ctx, depID, revokePrevious, publicOrigin, actor, "", "")
}

func (s *Service) rotateDeploymentKey(ctx context.Context, depID string, revokePrevious bool, publicOrigin, actor, expected, expectedVersion string) (RecipeDeploymentOut, error) {
	dep, err := s.getDeploymentOut(ctx, depID, publicOrigin, nil)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	if dep.Mode != s.currentMode(ctx) {
		return RecipeDeploymentOut{}, ErrNotFound
	}
	// 与停服、重配、替换部署互斥：否则可能为刚停服的部署签出无人回收的启用密钥，或与重配交叉继承已吊销密钥。
	ctx, release, err := s.lockNodeOperation(ctx, dep.Mode, dep.NodeID)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	defer release()

	// 重签专属密钥优先原封继承旧密钥的模型白名单与过期时间（含用户手工清空 [] 放开的策略）；若无旧密钥则默认绑定当前模型。
	defaultAllowed := make([]string, 0, 1)
	if cleanModel := strings.TrimSpace(dep.ModelName); cleanModel != "" {
		defaultAllowed = append(defaultAllowed, cleanModel)
	}
	allowedBytes, _ := json.Marshal(defaultAllowed)
	candidate, rawKey, err := s.newModelCredential()
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	// 始终按部署已固化的网关协议推导作用域，避免自定义配方后续修改分类或协议后破坏重签密钥与线上路由的一致性。
	scopes := scopesForProtocol(dep.TuningProtocol)
	scopesBytes, _ := json.Marshal(scopes)
	now := core.UTCNowISO()

	rotatedShared := false
	err = db.RunWithRetry(ctx, 5, func() error {
		rotatedShared = false
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		// 同模型其它显卡可能同时切换固定状态。只按当前事务里的绑定决定重签范围。
		var prevKeyID sql.NullString
		query := `SELECT api_key_id FROM recipe_deployments WHERE id=? AND mode=? AND status IN (` + core.ActiveDeploymentStatusSQLIn + `)`
		if s.store.Dialect == db.DialectPostgres {
			query += " FOR UPDATE"
		}
		err := tx.QueryRowContext(ctx, query, dep.ID, dep.Mode).Scan(&prevKeyID)
		if errors.Is(err, sql.ErrNoRows) {
			return errDeploymentNoLongerActive
		}
		if err != nil {
			return err
		}
		fixed, err := s.readModelKeyForUpdate(ctx, tx, dep.Mode, dep.ModelName, "")
		if err != nil {
			return err
		}
		// 重载回退卡与原固定密钥可以同时存在，以本卡实际引用决定重签范围。
		shared := fixed.id != "" && fixed.id == prevKeyID.String
		if err = checkExpectedBinding(expected, shared); err != nil {
			return err
		}
		if err = checkKeyVersion(ctx, tx, prevKeyID.String, expectedVersion); err != nil {
			return err
		}
		if shared {
			// 旧值无法解密时允许管理员修复，必须先验证新密文可用。
			next := fixed
			next.hash, next.encrypted = candidate.hash, candidate.encrypted
			if err = s.validateModelKey(next, dep.ModelName); err != nil {
				return err
			}
			// 原地更新唯一密钥，旧值立即失效，保留有效期、限流与权限。
			if _, err = tx.ExecContext(ctx, `UPDATE gateway_keys SET key_hash=?,key_prefix=?,key_encrypted=? WHERE id=?`, candidate.hash, candidate.prefix, candidate.encrypted, fixed.id); err != nil {
				return err
			}
			if _, err = tx.ExecContext(ctx, `UPDATE recipe_deployments SET api_key_prefix=? WHERE api_key_id=? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, candidate.prefix, fixed.id); err != nil {
				return err
			}
			rotatedShared = true
			return tx.Commit()
		}
		inheritedAllowedJSON := string(allowedBytes)
		var expArg any
		inheritedRPM := 120
		var previousMode string
		inheritedScopes := string(scopesBytes)
		if prevKeyID.Valid && prevKeyID.String != "" {
			q := `SELECT COALESCE(allowed_models_json,'[]'), expires_at, rate_limit_rpm, fixed_mode,enabled,scopes_json FROM gateway_keys WHERE id = ?`
			if s.store.Dialect == db.DialectPostgres {
				q += " FOR UPDATE"
			}
			var allowed, previousScopes string
			var enabled int
			var expires sql.NullString
			err := tx.QueryRowContext(ctx, q, prevKeyID.String).Scan(&allowed, &expires, &inheritedRPM, &previousMode, &enabled, &previousScopes)
			if err != nil && !errors.Is(err, sql.ErrNoRows) {
				return fmt.Errorf("读取旧密钥策略失败: %w", err)
			}
			if previousMode != "" {
				if previousMode != dep.Mode {
					return fmt.Errorf("%w: 当前密钥属于其他运行模式，请核对", ErrConflict)
				}
				if reason := modelKeyBlockReason(enabled, expires.String, s.nowUTC()); reason != "" {
					return fmt.Errorf("%w: %s", ErrConflict, reason)
				}
				if s.decryptGatewayKey(candidate.encrypted, candidate.hash) == "" {
					return fmt.Errorf("%w: 无法加密保存新密钥", ErrConflict)
				}
				inheritedScopes = previousScopes
			} else if err == nil {
				// 普通独立密钥停用后重签是泄露止损的常规做法，允许签出新密钥；
				// 但有效期会原样继承，旧密钥已过期时新密钥也会立即失效，需先续期。
				if reason := modelKeyBlockReason(1, expires.String, s.nowUTC()); reason != "" {
					return fmt.Errorf("%w: %s请先在网关密钥管理中续期后再重签", ErrConflict, reason)
				}
			}
			// 管理员收窄过的权限范围随重签保留，不能静默扩回默认全集。
			var parsedScopes []string
			if err == nil && json.Unmarshal([]byte(previousScopes), &parsedScopes) == nil && len(parsedScopes) > 0 {
				inheritedScopes = previousScopes
			}
			if strings.TrimSpace(allowed) != "" {
				inheritedAllowedJSON = allowed
			}
			if expires.Valid && strings.TrimSpace(expires.String) != "" {
				expArg = expires.String
			}
		}
		if _, execErr := tx.ExecContext(ctx, `
INSERT INTO gateway_keys (id, name, key_hash, key_prefix, key_encrypted, scopes_json, allowed_models_json, expires_at, rate_limit_rpm, enabled, created_at, fixed_mode)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 1, ?, ?)`,
			candidate.id, fmt.Sprintf("重签专属 · %s (%s)", dep.RecipeName, dep.ID), candidate.hash, candidate.prefix, candidate.encrypted, inheritedScopes, inheritedAllowedJSON, expArg, inheritedRPM, now, previousMode,
		); execErr != nil {
			return execErr
		}
		res, execErr := tx.ExecContext(ctx, `
UPDATE recipe_deployments SET api_key_id = ?, api_key_prefix = ? WHERE id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, candidate.id, candidate.prefix, dep.ID)
		if execErr != nil {
			return execErr
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return fmt.Errorf("%w: 部署已下线，放弃重签", ErrConflict)
		}
		// 先切换本部署的引用。旧密钥只在全部模式下均无活跃部署引用且未被升级为全模型/多模型/MCP 密钥时才停用。
		if revokePrevious && prevKeyID.Valid && prevKeyID.String != "" {
			expectedAllowed := deployments.SingleModelAllowedNormalized(dep.ModelName)
			if _, err := tx.ExecContext(ctx, `UPDATE gateway_keys SET enabled = 0 WHERE id = ? AND fixed_model='' AND NOT EXISTS (
       SELECT 1 FROM recipe_deployments d WHERE d.api_key_id=gateway_keys.id AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`))
       AND NOT `+deployments.UpgradedOrReboundKeyConditionSQL, prevKeyID.String, expectedAllowed); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	if err != nil {
		if errors.Is(err, ErrConflict) || errors.Is(err, ErrBadRequest) || errors.Is(err, ErrNotFound) {
			return RecipeDeploymentOut{}, err
		}
		return RecipeDeploymentOut{}, fmt.Errorf("重签专属密钥落库失败: %w", err)
	}
	auditSummary := "手动更换当前部署独立专属密钥（已升级为多模型或全局权限的旧密钥自动受保护）"
	if rotatedShared {
		auditSummary = "手动更换固定模型密钥，已同步更新全部同模型活跃部署"
	}
	s.writeAudit(ctx, actor, "deployment.rotate_key", dep.ID, "ok", auditSummary)
	return s.getDeploymentOut(ctx, dep.ID, publicOrigin, &rawKey)
}
