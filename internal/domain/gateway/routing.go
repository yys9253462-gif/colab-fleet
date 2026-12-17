// 包 gateway 的智能路由、跨模态严格隔离、节点熔断器与定向快检探活实现（含 BUG-87 / BUG-88 保障）。
package gateway

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// protocolToModality 将部署表中的 gateway_protocol 归一化为四大标准模态之一。
func protocolToModality(protocol string) string {
	p := strings.ToLower(strings.TrimSpace(protocol))
	switch {
	case p == "" || p == "openai-chat" || p == "anthropic" || p == "openai-completions":
		return "chat"
	case p == "openai-image" || p == "image" || p == "images":
		return "image"
	case p == "openai-video" || p == "video" || p == "videos":
		return "video"
	case p == "openai-audio" || p == "audio" || p == "audio-speech" || p == "audio-transcriptions" || p == "openai-transcription" || p == "openai-audio-transcriptions":
		return "audio"
	default:
		return "chat"
	}
}

// requestedProtocolModality 将请求协议或操作名归一化为细粒度模态，严格保留音频合成与语音转写子模态隔离。
func requestedProtocolModality(protocol string) string {
	p := strings.ToLower(strings.TrimSpace(protocol))
	switch p {
	case "audio-speech", "openai-audio":
		return "audio-speech"
	case "audio-transcriptions", "openai-transcription", "openai-audio-transcriptions":
		return "audio-transcriptions"
	default:
		return protocolToModality(p)
	}
}

// effectiveTargetModality 结合请求模态返回部署实际提供的能力模态（音频子模态下区分合成与转写）。
func effectiveTargetModality(t RouteTarget, reqMod string) string {
	actual := t.Modality
	if (reqMod == "audio-speech" || reqMod == "audio-transcriptions") && actual == "audio" {
		switch protocol := strings.ToLower(strings.TrimSpace(t.GatewayProtocol)); protocol {
		case "audio-speech", "audio-transcriptions":
			return protocol
		case "openai-transcription", "openai-audio-transcriptions":
			return "audio-transcriptions"
		default:
			// 历史内置音频部署通过 openai-audio 提供语音合成；自定义通用音频上游可同时承接合成与转写。
			if t.builtinAudio || t.builtinSpeechOnly {
				return "audio-speech"
			}
			return reqMod
		}
	}
	return actual
}

// modelNameMatchLevel 判断已部署模型名与请求模型名的匹配等级（3=完全一致，2=去组织前缀一致，1=忽略大小写子串，0=不匹配）。
func modelNameMatchLevel(deployed, requested string) int {
	d := strings.TrimSpace(deployed)
	r := strings.TrimSpace(requested)
	if d == "" || r == "" {
		return 0
	}
	if strings.EqualFold(d, r) {
		return 3
	}
	dShort := d
	if idx := strings.LastIndex(d, "/"); idx >= 0 && idx+1 < len(d) {
		dShort = d[idx+1:]
	}
	rShort := r
	if idx := strings.LastIndex(r, "/"); idx >= 0 && idx+1 < len(r) {
		rShort = r[idx+1:]
	}
	if strings.EqualFold(dShort, rShort) {
		return 2
	}
	return 0
}

// IsCircuitOpen 判断目标节点当前是否处于熔断冷却期（在读锁保护下栈拷贝 openUntil，彻底杜绝锁外竞态与结构体撕裂读）。
func (s *Service) IsCircuitOpen(nodeID string) bool {
	if nodeID == "" {
		return false
	}
	s.circuitMu.RLock()
	st, ok := s.circuits[nodeID]
	if !ok || st == nil {
		s.circuitMu.RUnlock()
		return false
	}
	openUntil := st.openUntil
	s.circuitMu.RUnlock()
	return time.Now().Before(openUntil)
}

// OpenCircuitNodes 返回当前全部处于熔断冷却中的节点编号清单。
func (s *Service) OpenCircuitNodes() []string {
	now := time.Now()
	s.circuitMu.RLock()
	defer s.circuitMu.RUnlock()
	out := make([]string, 0)
	for nid, st := range s.circuits {
		if st != nil && now.Before(st.openUntil) {
			out = append(out, nid)
		}
	}
	sort.Strings(out)
	return out
}

// ResetCircuitBreakersLocal 仅复位当前进程内存中的指定节点或全池熔断状态（不触发集群广播，供远端广播接收侧使用）。
func (s *Service) ResetCircuitBreakersLocal(nodeID string) (int, []string) {
	cleanID := strings.TrimSpace(nodeID)
	s.circuitMu.Lock()
	cleared := 0
	if cleanID != "" {
		if _, ok := s.circuits[cleanID]; ok {
			delete(s.circuits, cleanID)
			cleared = 1
		}
	} else {
		cleared = len(s.circuits)
		clear(s.circuits)
	}
	s.circuitMu.Unlock()
	return cleared, s.OpenCircuitNodes()
}

// ResetCircuitBreakers 手动复位指定节点或全池节点的熔断状态，并通过可选集群回调广播至其余副本。
func (s *Service) ResetCircuitBreakers(nodeID string) (int, []string) {
	cleanID := strings.TrimSpace(nodeID)
	cleared, remaining := s.ResetCircuitBreakersLocal(cleanID)
	s.callbackMu.RLock()
	onReset := s.onCircuitReset
	s.callbackMu.RUnlock()
	if onReset != nil {
		onReset(cleanID)
	}
	return cleared, remaining
}

// escapeSQLLikePattern 对 SQL LIKE 模式中的反斜杠、百分号与下划线进行安全转义，防止通配符滥用。
func escapeSQLLikePattern(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(raw)
}

// RecordNodeFailure 仅在网关级/断连/超时故障时累加节点失败次数，达阈值触发自动熔断冷却（BUG-87 严禁单模型 4xx/500 调用）。
func (s *Service) RecordNodeFailure(ctx context.Context, nodeID, reason string) {
	if nodeID == "" {
		return
	}
	cfgCtx := context.Background()
	if ctx != nil {
		cfgCtx = context.WithoutCancel(ctx)
	}
	cfg, _ := s.GetConfig(cfgCtx)
	threshold := max(1, cfg.CircuitBreakerThreshold)
	cooldown := time.Duration(max(5, cfg.CircuitBreakerCooldownSeconds)) * time.Second

	now := time.Now()
	s.circuitMu.Lock()
	defer s.circuitMu.Unlock()
	st, ok := s.circuits[nodeID]
	if !ok {
		st = &circuitState{}
		s.circuits[nodeID] = st
	}
	// 节点已处于有效熔断打开期时，仅刷新最新故障记录与时间，绝不顺延既有 openUntil，防止在途旧长任务超时连环锁死节点。
	if !st.openUntil.IsZero() && now.Before(st.openUntil) {
		st.lastFailureAt = now
		st.lastErrText = RedactSecretText(reason)
		return
	}
	// 熔断冷却期满自动恢复或连续失败间隔超出冷却窗口时复位失败计数，杜绝恢复后单次抖动秒熔断与慢累积误伤。
	if (!st.openUntil.IsZero() && !now.Before(st.openUntil)) ||
		(!st.lastFailureAt.IsZero() && now.Sub(st.lastFailureAt) >= cooldown) {
		st.failures = 0
		st.openUntil = time.Time{}
	}
	st.failures++
	st.lastFailureAt = now
	st.lastErrText = RedactSecretText(reason)
	if st.failures >= threshold {
		st.openUntil = now.Add(cooldown)
	}
}

// RecordNodeSuccess 上游成功响应后清空对应节点的连续失败计数与熔断态。
func (s *Service) RecordNodeSuccess(nodeID string) {
	if nodeID == "" {
		return
	}
	s.circuitMu.Lock()
	delete(s.circuits, nodeID)
	s.circuitMu.Unlock()
}

// loadActiveDeployments 查询当前模式下全部在线运行中且绑定健康节点的部署记录。
func (s *Service) loadActiveDeployments(ctx context.Context) ([]RouteTarget, error) {
	mode := string(s.RuntimeMode(ctx))
	binding, fixed := ctx.Value(fixedBindingContextKey{}).(fixedBinding)
	// 先独立读取近 24 小时节点平均延迟并关闭结果集，严禁在单连接池（SetMaxOpenConns=1）下嵌套查询造成死锁。
	avgMap := s.loadNodeAvgLatencyMap(ctx, mode)

	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT d.id, d.node_id, COALESCE(n.name, d.node_name), COALESCE(n.gpu_type, ''),
		        d.model_name, d.gateway_protocol,
		        COALESCE(NULLIF(n.endpoint_url, ''), NULLIF(n.proxy_url, ''), NULLIF(d.access_url, ''), ''),
		        COALESCE(n.cu_per_hour, 0.0), COALESCE(a.cu_balance, 0.0),
		        COALESCE(d.runtime_tuning_json, '{}'),
		        COALESCE(r.id, ''), COALESCE(r.builtin, 0), COALESCE(r.category, ''), COALESCE(r.workflow_json, '{}')
		 FROM recipe_deployments d
		 INNER JOIN pool_nodes n ON n.id = d.node_id
		 LEFT JOIN accounts a ON a.id = n.account_id
		 LEFT JOIN recipes r ON r.id = d.recipe_id
		 WHERE `+core.RoutableDeploymentSQL+`
		 ORDER BY d.created_at DESC`,
		mode,
	)
	if err != nil {
		return nil, fmt.Errorf("查询在线模型部署失败: %w", err)
	}
	defer rows.Close()

	targets := make([]RouteTarget, 0)
	for rows.Next() {
		var t RouteTarget
		var tuningRaw, recipeID, recipeCategory, workflowRaw string
		var recipeBuiltin int
		if scanErr := rows.Scan(
			&t.DeploymentID, &t.NodeID, &t.NodeName, &t.GPUType,
			&t.ModelName, &t.GatewayProtocol, &t.EndpointURL,
			&t.CUPerHour, &t.AccountBalance, &tuningRaw,
			&recipeID, &recipeBuiltin, &recipeCategory, &workflowRaw,
		); scanErr != nil {
			return nil, scanErr
		}
		// 在模型发现去重和推理候选匹配之前排除同短名或仅大小写不同的部署。
		if fixed && t.ModelName != binding.model {
			continue
		}
		t.Modality = protocolToModality(t.GatewayProtocol)
		t.builtinAudio = isManagedSpeechTarget(t, recipeID, recipeBuiltin, recipeCategory, workflowRaw)
		t.builtinSpeechOnly = isBuiltinLegacySpeechTarget(t, recipeID, recipeBuiltin, recipeCategory, workflowRaw)
		t.AvgLatencyMS = avgMap[t.NodeID]
		if t.AvgLatencyMS <= 0 {
			t.AvgLatencyMS = 100.0
		}
		if trimmed := strings.TrimSpace(tuningRaw); trimmed != "" && trimmed != "{}" {
			var parsed RuntimeTuning
			if json.Unmarshal([]byte(trimmed), &parsed) == nil {
				t.Tuning = &parsed
			}
		}
		targets = append(targets, t)
	}
	return targets, rows.Err()
}

// isManagedSpeechTarget 判断在线部署是否由平台内置语音合成运行时托管且命中已知内置音频模型家族，
// 与控制面 recipes/lifecycle.go 的 isManagedBuiltinAudioTuning 保持完全同源：
// 先校验音频模态与已知内置音频控制项，再区分内置音频配方与无自定义启动命令的托管 tts-server 克隆/导入部署，
// 防止内置配方覆写未知 model_id 时误用空 AudioControls{} 清空热调或前置 422 拦截。
func isManagedSpeechTarget(t RouteTarget, recipeID string, recipeBuiltin int, recipeCategory, workflowRaw string) bool {
	if protocolToModality(t.GatewayProtocol) != "audio" {
		return false
	}
	if requestedProtocolModality(t.GatewayProtocol) == "audio-transcriptions" {
		return false
	}
	if !catalog.BuiltinAudioControls(t.ModelName).IsKnown() {
		return false
	}
	var wf map[string]any
	if trimmed := strings.TrimSpace(workflowRaw); trimmed != "" && trimmed != "{}" {
		_ = json.Unmarshal([]byte(trimmed), &wf)
	}
	declaredProto := catalog.NormalizeDeclaredProtocol(workflowString(wf, "gateway_protocol"))
	if declaredProto == catalog.ProtocolAudioTranscriptions {
		return false
	}
	isBuiltin := recipeBuiltin != 0
	if isManagedASRWorkflow(recipeID, isBuiltin, wf) {
		return false
	}
	if isBuiltin {
		return strings.EqualFold(strings.TrimSpace(recipeCategory), "audio")
	}
	eng := strings.ToLower(strings.TrimSpace(workflowString(wf, "engine")))
	if startCmd := strings.TrimSpace(workflowString(wf, "start_command")); startCmd != "" {
		if workflowBool(wf, "use_custom_start_command") {
			return false
		}
		switch eng {
		case string(catalog.EngineTTSServer), "audio":
		case string(catalog.EngineAudioServer):
			if declaredProto == catalog.ProtocolAudio {
				return false
			}
		default:
			return false
		}
	}
	switch eng {
	case string(catalog.EngineTTSServer), string(catalog.EngineAudioServer), "audio":
		return true
	case string(catalog.EngineVLLM), string(catalog.EngineLlamaServer), "gguf", "llama.cpp",
		string(catalog.EngineDiffusersImage), "image",
		string(catalog.EngineDiffusersVideo), "video-diffusers", "video":
		return false
	default:
		return strings.EqualFold(strings.TrimSpace(recipeCategory), "audio")
	}
}

// isBuiltinLegacySpeechTarget 识别内置语音合成配方（含覆写未知模型名并以旧协议 openai-audio 登记的场景），
// 仅用于 effectiveTargetModality 保持语音合成与语音转写子模态隔离，不影响已知内置音频参数护栏判定。
func isBuiltinLegacySpeechTarget(t RouteTarget, recipeID string, recipeBuiltin int, recipeCategory, workflowRaw string) bool {
	if recipeBuiltin == 0 || protocolToModality(t.GatewayProtocol) != "audio" {
		return false
	}
	if requestedProtocolModality(t.GatewayProtocol) == "audio-transcriptions" {
		return false
	}
	var wf map[string]any
	if trimmed := strings.TrimSpace(workflowRaw); trimmed != "" && trimmed != "{}" {
		_ = json.Unmarshal([]byte(trimmed), &wf)
	}
	if catalog.NormalizeDeclaredProtocol(workflowString(wf, "gateway_protocol")) == catalog.ProtocolAudioTranscriptions {
		return false
	}
	if isManagedASRWorkflow(recipeID, true, wf) {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(recipeCategory), "audio")
}

// isManagedASRWorkflow 识别由平台托管语音转写服务端承载的配方，避免被误判为语音合成。
func isManagedASRWorkflow(recipeID string, builtin bool, wf map[string]any) bool {
	if !builtin && workflowBool(wf, "use_custom_start_command") {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(workflowString(wf, "pipeline_kind"))) {
	case "whisper_asr", "sensevoice_asr":
		return true
	}
	sourceID := strings.TrimSpace(workflowString(wf, "source_recipe_id"))
	for _, id := range []string{strings.TrimSpace(recipeID), sourceID} {
		switch id {
		case "model-whisper-large-v3-turbo", "model-funasr-sensevoice-small":
			return true
		}
	}
	if !builtin && strings.TrimSpace(workflowString(wf, "start_command")) != "" {
		return false
	}
	declaredProto := catalog.NormalizeDeclaredProtocol(workflowString(wf, "gateway_protocol"))
	eng := strings.ToLower(strings.TrimSpace(workflowString(wf, "engine")))
	return (declaredProto == catalog.ProtocolAudioTranscriptions || declaredProto == catalog.ProtocolAudio) && eng == "transformers-audio"
}

func workflowString(wf map[string]any, key string) string {
	if wf == nil {
		return ""
	}
	v, ok := wf[key]
	if !ok || v == nil {
		return ""
	}
	switch x := v.(type) {
	case string:
		return x
	case bool:
		if x {
			return "true"
		}
		return "false"
	default:
		return fmt.Sprint(x)
	}
}

func workflowBool(wf map[string]any, key string) bool {
	if wf == nil {
		return false
	}
	switch v := wf[key].(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	default:
		return false
	}
}

// InvalidateLatencyCache 清除节点平均延迟短时缓存。
func (s *Service) InvalidateLatencyCache() {
	s.latencyMu.Lock()
	clear(s.latencyCache)
	s.latencyMu.Unlock()
}

func (s *Service) loadNodeAvgLatencyMap(ctx context.Context, mode string) map[string]float64 {
	now := time.Now()
	s.latencyMu.RLock()
	if entry, ok := s.latencyCache[mode]; ok && now.Sub(entry.fetchedAt) < defaultLatencyCacheTTL {
		cp := make(map[string]float64, len(entry.values))
		for k, v := range entry.values {
			cp[k] = v
		}
		s.latencyMu.RUnlock()
		return cp
	}
	s.latencyMu.RUnlock()

	res := make(map[string]float64)
	cutoff := now.UTC().Add(-24 * time.Hour).Format("2006-01-02T15:04:05Z")
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT node_id, AVG(latency_ms)
		 FROM gateway_requests
		 WHERE mode = ? AND status_code >= 200 AND status_code < 400 AND node_id IS NOT NULL AND created_at >= ?
		 GROUP BY node_id`,
		mode, cutoff,
	)
	if err != nil {
		return res
	}
	defer rows.Close()
	for rows.Next() {
		var nid string
		var avg float64
		if rows.Scan(&nid, &avg) == nil {
			res[nid] = avg
		}
	}
	s.latencyMu.Lock()
	cp := make(map[string]float64, len(res))
	for k, v := range res {
		cp[k] = v
	}
	s.latencyCache[mode] = nodeLatencyCacheEntry{values: cp, fetchedAt: now}
	s.latencyMu.Unlock()
	return res
}

// ResolveModelTargets 严格按模型名与模态筛选健康上游候选节点，并按当前路由策略排序。
// 严格继承一代红线：跨模态调用或不存在模型一律返回 404 错误，绝不胡乱路由至异模态显卡！
func (s *Service) ResolveModelTargets(ctx context.Context, modelName, requestedModality string) ([]RouteTarget, string, error) {
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return nil, DefaultRoutingStrategy, err
	}
	return s.resolveModelTargetsWithConfig(ctx, cfg, modelName, requestedModality, nil)
}

func (s *Service) resolveModelTargetsWithConfig(ctx context.Context, cfg GatewayConfig, modelName, requestedModality string, allowed []string) ([]RouteTarget, string, error) {
	all, err := s.loadActiveDeployments(ctx)
	if err != nil {
		return nil, cfg.RoutingStrategy, err
	}

	reqMod := strings.ToLower(strings.TrimSpace(requestedModality))
	cleanModel := strings.TrimSpace(modelName)

	sameModMatched := make([]RouteTarget, 0)
	otherModMatch := ""
	otherBestLevel := 0

	denied := false
	bestLevel := 0
	for _, t := range all {
		lvl := modelNameMatchLevel(t.ModelName, cleanModel)
		if lvl == 0 {
			continue
		}
		// 带组织前缀的完整模型名严禁退化匹配跨组织或无组织短名部署，确保全名隔离契约。
		if lvl < 3 && strings.Contains(cleanModel, "/") {
			continue
		}
		actual := effectiveTargetModality(t, reqMod)
		if !keyAllowsModelName(allowed, t.ModelName) {
			// 未授权的异模态节点和无组织短名不能证明所请求的完整模型存在。
			if actual == reqMod && (!strings.Contains(cleanModel, "/") || strings.Contains(t.ModelName, "/")) {
				denied = true
			}
			continue
		}
		if actual == reqMod {
			if lvl < bestLevel {
				continue
			}
			if lvl > bestLevel {
				bestLevel = lvl
				sameModMatched = sameModMatched[:0]
			}
			sameModMatched = append(sameModMatched, t)
		} else if lvl > otherBestLevel {
			// 为异模态候选维护最高匹配等级，确保精确匹配优先于短名匹配。
			otherBestLevel = lvl
			otherModMatch = actual
		}
	}

	if len(sameModMatched) == 0 {
		// 受限密钥以短名命中已授权异模态时，优先报告跨模态错误，防止被未授权他组织节点抢答 403 形成存在性侧信道。
		if otherModMatch != "" && !strings.Contains(cleanModel, "/") {
			return nil, cfg.RoutingStrategy, &ModalityMismatchError{
				Model:             cleanModel,
				RequestedModality: reqMod,
				ActualModality:    otherModMatch,
			}
		}
		if denied {
			return nil, cfg.RoutingStrategy, ErrModelNotAllowed
		}
		if otherModMatch != "" {
			return nil, cfg.RoutingStrategy, &ModalityMismatchError{
				Model:             cleanModel,
				RequestedModality: reqMod,
				ActualModality:    otherModMatch,
			}
		}
		return nil, cfg.RoutingStrategy, fmt.Errorf("%w：%s", ErrModelNotFound, cleanModel)
	}

	// 短名匹配筛选后若仍包含多个不同组织的规范全名，拒绝静默混池并提示客户端指定完整名称。
	if bestLevel < 3 && len(sameModMatched) > 1 {
		distinct := make(map[string]string, len(sameModMatched))
		for _, t := range sameModMatched {
			canon := strings.ToLower(strings.TrimSpace(t.ModelName))
			if _, exists := distinct[canon]; !exists {
				distinct[canon] = strings.TrimSpace(t.ModelName)
			}
		}
		if len(distinct) > 1 {
			candidates := make([]string, 0, len(distinct))
			for _, name := range distinct {
				candidates = append(candidates, name)
			}
			sort.Strings(candidates)
			return nil, cfg.RoutingStrategy, &AmbiguousModelError{
				Model:      cleanModel,
				Candidates: candidates,
			}
		}
	}

	healthy := make([]RouteTarget, 0, len(sameModMatched))
	for _, t := range sameModMatched {
		if !s.IsCircuitOpen(t.NodeID) {
			healthy = append(healthy, t)
		}
	}
	if len(healthy) == 0 {
		return nil, cfg.RoutingStrategy, ErrNoHealthyNodes
	}

	ordered := s.orderTargets(healthy, cfg.RoutingStrategy)
	return ordered, cfg.RoutingStrategy, nil
}

// orderTargets 按五种智能路由策略对健康候选节点列表进行排序。
func (s *Service) orderTargets(targets []RouteTarget, strategy string) []RouteTarget {
	out := append([]RouteTarget(nil), targets...)
	if len(out) <= 1 {
		return out
	}
	switch strategy {
	case "round_robin":
		sort.SliceStable(out, func(i, j int) bool { return out[i].NodeID < out[j].NodeID })
		offset := int((s.rrCursor.Add(1) - 1) % uint64(len(out)))
		rotated := append(out[offset:], out[:offset]...)
		return rotated
	case "lowest_cost":
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].CUPerHour != out[j].CUPerHour {
				return out[i].CUPerHour < out[j].CUPerHour
			}
			return out[i].AvgLatencyMS < out[j].AvgLatencyMS
		})
	case "highest_balance":
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].AccountBalance != out[j].AccountBalance {
				return out[i].AccountBalance > out[j].AccountBalance
			}
			return out[i].AvgLatencyMS < out[j].AvgLatencyMS
		})
	case "failover":
		// 保持按最新部署先后顺序作为主备队列。
		return out
	default: // lowest_latency
		sort.SliceStable(out, func(i, j int) bool {
			if out[i].AvgLatencyMS != out[j].AvgLatencyMS {
				return out[i].AvgLatencyMS < out[j].AvgLatencyMS
			}
			return out[i].CUPerHour < out[j].CUPerHour
		})
	}
	return out
}

// ListAvailableModels 返回当前运行模式下全池可用模型的去重清单（绝不编造离线假模型）。
func (s *Service) ListAvailableModels(ctx context.Context) ([]OpenAIModelObject, error) {
	all, err := s.loadActiveDeployments(ctx)
	if err != nil {
		return nil, err
	}
	nowUnix := time.Now().Unix()
	type modelModalityKey struct {
		model    string
		modality string
	}
	seen := make(map[modelModalityKey]bool)
	out := make([]OpenAIModelObject, 0, len(all))
	for _, t := range all {
		// 按 (模型名小写, 模态) 组合去重，避免同名异模态部署被静默吞掉导致对应作用域密钥不可见。
		key := modelModalityKey{
			model:    strings.ToLower(strings.TrimSpace(t.ModelName)),
			modality: strings.ToLower(strings.TrimSpace(t.Modality)),
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		out = append(out, OpenAIModelObject{
			ID:       t.ModelName,
			Object:   "model",
			Created:  nowUnix,
			OwnedBy:  "colab-nexus",
			Modality: t.Modality,
			NodeID:   t.NodeID,
		})
	}
	return out, nil
}

// resolveEndpoint 构造发往目标节点的最终上游根地址（优先按精确部署编号解析，防同卡多部署撞端口）。
func (s *Service) resolveEndpoint(ctx context.Context, target RouteTarget) (string, error) {
	base := strings.TrimRight(strings.TrimSpace(target.EndpointURL), "/")
	if s.deploymentResolver != nil {
		resolved, err := s.deploymentResolver(ctx, target.DeploymentID, target.NodeID, base, target.GatewayProtocol)
		if err != nil {
			return "", err
		}
		base = strings.TrimRight(strings.TrimSpace(resolved), "/")
	} else if s.resolver != nil {
		resolved, err := s.resolver(ctx, target.NodeID, base, target.GatewayProtocol)
		if err != nil {
			return "", err
		}
		base = strings.TrimRight(strings.TrimSpace(resolved), "/")
	}
	if base == "" {
		return "", fmt.Errorf("节点「%s」尚未就绪可用推理访问端点", target.NodeID)
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil ||
		u.RawQuery != "" || u.Fragment != "" || u.ForceQuery || u.Opaque != "" || strings.ContainsAny(base, "?#") {
		return "", fmt.Errorf("推理端点格式无效")
	}
	host := strings.ToLower(strings.TrimRight(u.Hostname(), "."))
	if colab.ValidateServiceHost(host) != nil {
		return "", fmt.Errorf("推理端点不允许使用保留地址")
	}
	return base, nil
}

// PingGateway 执行网关定向快检（BUG-88：指定已部署模型时仅探测目标单节点，绝不拖慢扫描全池）。
func (s *Service) PingGateway(ctx context.Context, model, protocol string) (GatewayPingResult, error) {
	started := time.Now()
	mode := s.RuntimeMode(ctx)
	cleanModel := strings.TrimSpace(model)
	cleanProto := strings.TrimSpace(protocol)
	if cleanProto == "" {
		cleanProto = "auto"
	}

	models, err := s.ListAvailableModels(ctx)
	if err != nil {
		return GatewayPingResult{}, err
	}
	modelIDs := make([]string, 0, len(models))
	for _, m := range models {
		modelIDs = append(modelIDs, m.ID)
	}

	res := GatewayPingResult{
		Mode:                 string(mode),
		Protocol:             cleanProto,
		AvailableModelsCount: len(modelIDs),
		AvailableModels:      modelIDs,
		CheckedAt:            core.UTCNowISO(),
	}

	all, err := s.loadActiveDeployments(ctx)
	if err != nil {
		return res, err
	}
	if len(all) == 0 {
		res.Status = "no_online_nodes"
		res.LatencyMS = time.Since(started).Milliseconds()
		res.Diagnostic = "当前暂无在线运行中的模型部署，请先前往模型广场一键部署"
		return res, nil
	}

	// BUG-88 核心铁律：若指定了模型且已匹配到部署，只定向探测这 1 个节点，绝不扫描全池其他无关节点。
	var probeTargets []RouteTarget
	if cleanModel != "" {
		wantMod := ""
		if !strings.EqualFold(cleanProto, "auto") {
			wantMod = requestedProtocolModality(cleanProto)
		}
		best := 0
		for _, t := range all {
			if wantMod != "" && effectiveTargetModality(t, wantMod) != wantMod {
				continue
			}
			if lvl := modelNameMatchLevel(t.ModelName, cleanModel); lvl > best && (lvl == 3 || !strings.Contains(cleanModel, "/")) {
				best = lvl
				probeTargets = []RouteTarget{t}
				res.MatchedModel = t.ModelName
				res.Protocol = t.GatewayProtocol
			}
		}
		if len(probeTargets) == 0 {
			res.Status = "model_not_found"
			res.LatencyMS = time.Since(started).Milliseconds()
			res.Diagnostic = fmt.Sprintf("未找到已在线部署的模型「%s」", cleanModel)
			return res, nil
		}
	} else if !strings.EqualFold(cleanProto, "auto") {
		wantMod := requestedProtocolModality(cleanProto)
		for _, t := range all {
			if effectiveTargetModality(t, wantMod) == wantMod {
				probeTargets = append(probeTargets, t)
			}
		}
		if len(probeTargets) == 0 {
			res.Status = "no_matching_protocol"
			res.LatencyMS = time.Since(started).Milliseconds()
			res.Diagnostic = fmt.Sprintf("当前无匹配协议「%s」的在线模型部署", cleanProto)
			return res, nil
		}
	} else {
		probeTargets = all
	}

	if mode == core.ModeSimulation {
		target := probeTargets[0]
		res.OK = true
		res.Status = "ok"
		res.MatchedNodeID = target.NodeID
		res.MatchedModel = target.ModelName
		res.ProbedNodesCount = 1
		res.LatencyMS = max(int64(1), time.Since(started).Milliseconds())
		res.Diagnostic = fmt.Sprintf("离线演练模式定向探测成功，命中节点「%s」", target.NodeID)
		return res, nil
	}

	// 单节点定向探测允许 20 秒（适配跨洋首次冷建隧道）；多节点全池探测采用独立短超时并行探活，单个慢节点绝不拖垮整个网关探测。
	perNodeTimeout := 20 * time.Second
	if len(probeTargets) > 1 {
		perNodeTimeout = 8 * time.Second
	}
	probeCtx, cancelAll := context.WithTimeout(ctx, perNodeTimeout)
	defer cancelAll()

	type probeOutcome struct {
		ok         bool
		statusCode int
		target     RouteTarget
		diag       string
	}
	winCh := make(chan probeOutcome, len(probeTargets))
	errCh := make(chan string, len(probeTargets))
	var probed atomic.Int32
	var wg sync.WaitGroup

	for _, t := range probeTargets {
		target := t
		wg.Add(1)
		go func() {
			defer wg.Done()
			probed.Add(1)
			nodeCtx, nodeCancel := context.WithTimeout(probeCtx, perNodeTimeout)
			defer nodeCancel()

			baseURL, rErr := s.resolveEndpoint(nodeCtx, target)
			if rErr != nil {
				errCh <- rErr.Error()
				return
			}
			probePath := "/health"
			if target.Modality == "chat" {
				probePath = "/v1/models"
			}
			req, reqErr := http.NewRequestWithContext(nodeCtx, http.MethodGet, baseURL+probePath, nil)
			if reqErr != nil {
				errCh <- reqErr.Error()
				return
			}
			resp, doErr := s.httpClient.Do(req)
			if doErr != nil {
				errCh <- fmt.Sprintf("节点 %s 探活连接失败：%s", target.NodeID, RedactSecretText(doErr.Error()))
				return
			}
			_ = resp.Body.Close()
			if resp.StatusCode >= 200 && resp.StatusCode <= 299 {
				winCh <- probeOutcome{ok: true, statusCode: resp.StatusCode, target: target}
				cancelAll()
				return
			}
			errCh <- fmt.Sprintf("节点 %s 探活返回非健康状态 HTTP %d", target.NodeID, resp.StatusCode)
		}()
	}

	doneCh := make(chan struct{})
	go func() {
		wg.Wait()
		close(doneCh)
	}()

	select {
	case win := <-winCh:
		res.OK = true
		res.Status = "ok"
		res.MatchedNodeID = win.target.NodeID
		res.MatchedModel = win.target.ModelName
		res.Protocol = win.target.GatewayProtocol
		res.ProbedNodesCount = max(1, int(probed.Load()))
		res.LatencyMS = max(int64(1), time.Since(started).Milliseconds())
		res.Diagnostic = fmt.Sprintf("定向探活通过（HTTP %d），命中节点「%s」", win.statusCode, win.target.NodeID)
		return res, nil
	case <-doneCh:
		select {
		case win := <-winCh:
			res.OK = true
			res.Status = "ok"
			res.MatchedNodeID = win.target.NodeID
			res.MatchedModel = win.target.ModelName
			res.Protocol = win.target.GatewayProtocol
			res.ProbedNodesCount = max(1, int(probed.Load()))
			res.LatencyMS = max(int64(1), time.Since(started).Milliseconds())
			res.Diagnostic = fmt.Sprintf("定向探活通过（HTTP %d），命中节点「%s」", win.statusCode, win.target.NodeID)
			return res, nil
		default:
		}
	}

	close(errCh)
	var lastDiag string
	for d := range errCh {
		if d != "" {
			lastDiag = d
		}
	}
	res.ProbedNodesCount = int(probed.Load())
	res.Status = "upstream_unreachable"
	res.LatencyMS = max(int64(1), time.Since(started).Milliseconds())
	if lastDiag == "" {
		lastDiag = "目标节点探活无响应"
	}
	res.Diagnostic = lastDiag
	return res, nil
}
