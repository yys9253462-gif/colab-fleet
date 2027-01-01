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
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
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

// circuitAttemptToken 记录数据面单次请求发起时的熔断代际与半开探针租约信息，
// 防止晚到慢请求抹除新熔断、旧超时跨周期锁死节点或撤销管理员手动复位。
type circuitAttemptToken struct {
	nodeID           string
	globalResetEpoch uint64
	nodeResetEpoch   uint64
	openEpoch        uint64
	probeEpoch       uint64
	isHalfOpenProbe  bool
}

// IsCircuitOpen 判断目标节点当前是否处于熔断冷却期或半开单探针占满期（在读锁保护下读取，杜绝锁外竞态与结构体撕裂读）。
func (s *Service) IsCircuitOpen(nodeID string) bool {
	if nodeID == "" {
		return false
	}
	now := time.Now()
	s.circuitMu.RLock()
	defer s.circuitMu.RUnlock()
	st, ok := s.circuits[nodeID]
	if !ok || st == nil {
		return false
	}
	if !st.openUntil.IsZero() && now.Before(st.openUntil) {
		return true
	}
	if st.halfOpen && st.probeInFlight && now.Before(st.probeDeadline) {
		return true
	}
	return false
}

// tryAcquireCircuitAttempt 在数据面发起上游调用前校验熔断状态并原子认领半开态唯一探针租约：
// 1）处于 Open 冷却期直接拒绝；
// 2）冷却到期进入 Half-Open 时仅放行 1 个探针请求，其余并发直接拦截杜绝惊群；
// 3）健康节点直接返回当前代际快照令牌。
func (s *Service) tryAcquireCircuitAttempt(nodeID string, probeTTL time.Duration) (circuitAttemptToken, bool) {
	if nodeID == "" {
		return circuitAttemptToken{}, true
	}
	const maxHalfOpenProbeTTL = 5 * time.Minute
	if probeTTL <= 0 {
		probeTTL = 30 * time.Second
	} else if probeTTL > maxHalfOpenProbeTTL {
		// 防止长超时配置（如 1800s/3600s）将半开单探针租约锁死数十分钟导致全节点 503 no_healthy_nodes。
		probeTTL = maxHalfOpenProbeTTL
	}
	now := time.Now()
	s.circuitMu.Lock()
	defer s.circuitMu.Unlock()

	tok := circuitAttemptToken{
		nodeID:           nodeID,
		globalResetEpoch: s.circuitGlobalEpoch,
		nodeResetEpoch:   s.circuitNodeResetEpoch[nodeID],
		openEpoch:        s.circuitOpenEpoch[nodeID],
	}
	st, ok := s.circuits[nodeID]
	if !ok || st == nil {
		return tok, true
	}
	if !st.openUntil.IsZero() {
		if now.Before(st.openUntil) {
			return circuitAttemptToken{}, false
		}
		// 冷却期满进入半开态（Half-Open）：若已有未过期探针在途则拒绝其余并发，防惊群击穿故障节点。
		if st.halfOpen && st.probeInFlight && now.Before(st.probeDeadline) {
			return circuitAttemptToken{}, false
		}
		st.halfOpen = true
		st.probeInFlight = true
		st.probeDeadline = now.Add(probeTTL)
		st.probeEpoch++
		tok.openEpoch = st.openEpoch
		tok.probeEpoch = st.probeEpoch
		tok.isHalfOpenProbe = true
		return tok, true
	}
	if st.halfOpen {
		if st.probeInFlight && now.Before(st.probeDeadline) {
			return circuitAttemptToken{}, false
		}
		st.probeInFlight = true
		st.probeDeadline = now.Add(probeTTL)
		st.probeEpoch++
		tok.openEpoch = st.openEpoch
		tok.probeEpoch = st.probeEpoch
		tok.isHalfOpenProbe = true
		return tok, true
	}
	tok.openEpoch = st.openEpoch
	return tok, true
}

// releaseCircuitProbe 在半开探针因客户端取消（499）或非节点故障（4xx）提前退出时释放探针占位，允许后续请求继续探测。
func (s *Service) releaseCircuitProbe(tok circuitAttemptToken) {
	if !tok.isHalfOpenProbe || tok.nodeID == "" {
		return
	}
	s.circuitMu.Lock()
	if st := s.circuits[tok.nodeID]; st != nil && st.halfOpen && st.probeInFlight && st.probeEpoch == tok.probeEpoch {
		st.probeInFlight = false
		st.probeDeadline = time.Time{}
	}
	s.circuitMu.Unlock()
}

// OpenCircuitNodes 返回当前全部处于熔断冷却中或半开单探针占满期的节点编号清单，与 IsCircuitOpen 保持严格一致。
func (s *Service) OpenCircuitNodes() []string {
	now := time.Now()
	s.circuitMu.RLock()
	defer s.circuitMu.RUnlock()
	out := make([]string, 0)
	for nid, st := range s.circuits {
		if st == nil {
			continue
		}
		if (!st.openUntil.IsZero() && now.Before(st.openUntil)) ||
			(st.halfOpen && st.probeInFlight && now.Before(st.probeDeadline)) {
			out = append(out, nid)
		}
	}
	sort.Strings(out)
	return out
}

// touchCircuitEpochLocked 记录某节点熔断代际映射的最近更新时间，供下线节点超期回收防止内存泄漏。
func (s *Service) touchCircuitEpochLocked(nodeID string, now time.Time) {
	if nodeID == "" {
		return
	}
	if s.circuitEpochUpdatedAt == nil {
		s.circuitEpochUpdatedAt = make(map[string]time.Time)
	}
	s.circuitEpochUpdatedAt[nodeID] = now
}

// deploymentCircuitKey 为候选部署生成稳定的部署级隔离键（优先使用精确 deployment_id，缺失时回落 node_id+端口或模型名）。
func deploymentCircuitKey(t RouteTarget) string {
	if depID := strings.TrimSpace(t.DeploymentID); depID != "" {
		return depID
	}
	nid := strings.TrimSpace(t.NodeID)
	if nid == "" {
		return ""
	}
	if ep := strings.TrimSpace(t.EndpointURL); ep != "" {
		if u, err := url.Parse(ep); err == nil && u.Host != "" {
			return nid + "|" + strings.ToLower(u.Host)
		}
	}
	if m := strings.ToLower(strings.TrimSpace(t.ModelName)); m != "" {
		return nid + "|" + m
	}
	return nid
}

// IsDeploymentCircuitOpen 判断目标部署当前是否处于部署级熔断冷却期内（与节点级熔断严格解耦，绝不连坐同卡其他模型）。
func (s *Service) IsDeploymentCircuitOpen(depKey string) bool {
	cleanKey := strings.TrimSpace(depKey)
	if cleanKey == "" {
		return false
	}
	now := time.Now()
	s.circuitMu.RLock()
	defer s.circuitMu.RUnlock()
	st, ok := s.depCircuits[cleanKey]
	if !ok || st == nil {
		return false
	}
	return !st.openUntil.IsZero() && now.Before(st.openUntil)
}

// deploymentCircuitOpenUntil 返回目标部署熔断截止时间（用于在全池部署熔断时挑选最早到期的保底探测目标）。
func (s *Service) deploymentCircuitOpenUntil(depKey string) time.Time {
	cleanKey := strings.TrimSpace(depKey)
	if cleanKey == "" {
		return time.Time{}
	}
	s.circuitMu.RLock()
	defer s.circuitMu.RUnlock()
	if st, ok := s.depCircuits[cleanKey]; ok && st != nil {
		return st.openUntil
	}
	return time.Time{}
}

// IsDeploymentSoftPenalized 判断目标部署是否处于近期 500 错误软降权退避窗口内。
func (s *Service) IsDeploymentSoftPenalized(depKey string) bool {
	cleanKey := strings.TrimSpace(depKey)
	if cleanKey == "" {
		return false
	}
	now := time.Now()
	s.circuitMu.RLock()
	defer s.circuitMu.RUnlock()
	entry, ok := s.depSoftPenalty[cleanKey]
	if !ok || entry.until.IsZero() {
		return false
	}
	return now.Before(entry.until)
}

// recordDeploymentSoftPenalty 为刚发生上游 500 的部署施加短期软降权窗口，打破 cache_aware 同前缀重试死锁。
func (s *Service) recordDeploymentSoftPenalty(depKey, nodeID string, d time.Duration) {
	cleanKey := strings.TrimSpace(depKey)
	if cleanKey == "" {
		return
	}
	if d <= 0 {
		d = defaultDeploymentSoftPenaltyDuration
	}
	until := time.Now().Add(d)
	s.circuitMu.Lock()
	if s.depSoftPenalty == nil {
		s.depSoftPenalty = make(map[string]depSoftPenaltyEntry)
	}
	if prev, ok := s.depSoftPenalty[cleanKey]; !ok || until.After(prev.until) {
		s.depSoftPenalty[cleanKey] = depSoftPenaltyEntry{nodeID: strings.TrimSpace(nodeID), until: until}
	}
	s.circuitMu.Unlock()
}

// recordDeploymentEngineFailure 记录明确的引擎解析/运行时崩溃 500（如 peg-native/NaN/GGML_ASSERT/CUDA error）：
// 首次即施加短期软降权，连续达部署级阈值（min(2, cfg.CircuitBreakerThreshold)）后隔离熔断该部署，绝不连坐整张显卡节点。
func (s *Service) recordDeploymentEngineFailure(ctx context.Context, depKey, nodeID, reason string) bool {
	cleanKey := strings.TrimSpace(depKey)
	if cleanKey == "" {
		return false
	}
	cfgCtx := context.Background()
	if ctx != nil {
		cfgCtx = context.WithoutCancel(ctx)
	}
	cfg, _ := s.GetConfig(cfgCtx)
	depThreshold := min(2, max(1, cfg.CircuitBreakerThreshold))
	cooldown := time.Duration(max(5, cfg.CircuitBreakerCooldownSeconds)) * time.Second

	now := time.Now()
	s.circuitMu.Lock()
	defer s.circuitMu.Unlock()
	if s.depCircuits == nil {
		s.depCircuits = make(map[string]*depCircuitState)
	}
	if s.depSoftPenalty == nil {
		s.depSoftPenalty = make(map[string]depSoftPenaltyEntry)
	}
	s.depSoftPenalty[cleanKey] = depSoftPenaltyEntry{
		nodeID: strings.TrimSpace(nodeID),
		until:  now.Add(defaultDeploymentSoftPenaltyDuration),
	}
	st, ok := s.depCircuits[cleanKey]
	if !ok || st == nil {
		st = &depCircuitState{nodeID: strings.TrimSpace(nodeID)}
		s.depCircuits[cleanKey] = st
	}
	if st.nodeID == "" {
		st.nodeID = strings.TrimSpace(nodeID)
	}
	if !st.openUntil.IsZero() && now.Before(st.openUntil) {
		st.lastFailureAt = now
		st.lastErrText = RedactSecretText(reason)
		return true
	}
	if (!st.openUntil.IsZero() && !now.Before(st.openUntil)) ||
		(!st.lastFailureAt.IsZero() && now.Sub(st.lastFailureAt) >= cooldown) {
		st.failures = 0
		st.openUntil = time.Time{}
	}
	st.failures++
	st.lastFailureAt = now
	st.lastErrText = RedactSecretText(reason)
	if st.failures >= depThreshold {
		st.openUntil = now.Add(cooldown)
		return true
	}
	return false
}

// recordDeploymentGeneric500 记录通用未知 HTTP 500：
// 单节点场景严格遵循 BUG-87（不触发部署级与节点级熔断）；
// 多候选场景下累加连续通用 500 计数并施加软降权，连续达阈值后隔离熔断故障部署并允许立即故障转移至健康备节点。
func (s *Service) recordDeploymentGeneric500(ctx context.Context, depKey, nodeID, reason string, hasAlternatives bool) bool {
	cleanKey := strings.TrimSpace(depKey)
	if cleanKey == "" || !hasAlternatives {
		return false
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
	if s.dep500Streaks == nil {
		s.dep500Streaks = make(map[string]*dep500Streak)
	}
	if s.depSoftPenalty == nil {
		s.depSoftPenalty = make(map[string]depSoftPenaltyEntry)
	}
	s.depSoftPenalty[cleanKey] = depSoftPenaltyEntry{
		nodeID: strings.TrimSpace(nodeID),
		until:  now.Add(defaultDeploymentSoftPenaltyDuration),
	}
	streak, ok := s.dep500Streaks[cleanKey]
	if !ok || streak == nil {
		streak = &dep500Streak{nodeID: strings.TrimSpace(nodeID)}
		s.dep500Streaks[cleanKey] = streak
	}
	if !streak.lastAt.IsZero() && now.Sub(streak.lastAt) >= cooldown {
		streak.count = 0
	}
	streak.count++
	streak.lastAt = now
	if streak.count >= threshold {
		if s.depCircuits == nil {
			s.depCircuits = make(map[string]*depCircuitState)
		}
		st, exists := s.depCircuits[cleanKey]
		if !exists || st == nil {
			st = &depCircuitState{nodeID: strings.TrimSpace(nodeID)}
			s.depCircuits[cleanKey] = st
		}
		st.failures = streak.count
		st.lastFailureAt = now
		st.lastErrText = RedactSecretText(reason)
		st.openUntil = now.Add(cooldown)
		return true
	}
	return false
}

// recordDeploymentSuccess 在目标部署成功响应后立即清零其部署级熔断、软降权与连续 500 计数。
func (s *Service) recordDeploymentSuccess(depKey string) {
	cleanKey := strings.TrimSpace(depKey)
	if cleanKey == "" {
		return
	}
	s.circuitMu.Lock()
	delete(s.depCircuits, cleanKey)
	delete(s.depSoftPenalty, cleanKey)
	delete(s.dep500Streaks, cleanKey)
	s.circuitMu.Unlock()
}

// ResetCircuitBreakersLocal 仅复位当前进程内存中的指定节点或全池熔断状态（不触发集群广播，供远端广播接收侧使用）。
// 每次复位均递增代际号，彻底阻止飞行中旧失败撤销本次手动复位，并同步清理关联的部署级熔断与软降权状态。
func (s *Service) ResetCircuitBreakersLocal(nodeID string) (int, []string) {
	cleanID := strings.TrimSpace(nodeID)
	now := time.Now()
	s.circuitMu.Lock()
	cleared := 0
	if cleanID != "" {
		s.circuitNodeResetEpoch[cleanID]++
		s.circuitOpenEpoch[cleanID]++
		s.touchCircuitEpochLocked(cleanID, now)
		if _, ok := s.circuits[cleanID]; ok {
			delete(s.circuits, cleanID)
			cleared = 1
		}
		for dk, st := range s.depCircuits {
			if dk == cleanID || (st != nil && st.nodeID == cleanID) {
				delete(s.depCircuits, dk)
			}
		}
		for dk, entry := range s.depSoftPenalty {
			if dk == cleanID || entry.nodeID == cleanID {
				delete(s.depSoftPenalty, dk)
			}
		}
		for dk, streak := range s.dep500Streaks {
			if dk == cleanID || (streak != nil && streak.nodeID == cleanID) {
				delete(s.dep500Streaks, dk)
			}
		}
	} else {
		s.circuitGlobalEpoch++
		cleared = len(s.circuits)
		for nid := range s.circuits {
			s.circuitOpenEpoch[nid]++
			s.touchCircuitEpochLocked(nid, now)
		}
		clear(s.circuits)
		clear(s.depCircuits)
		clear(s.depSoftPenalty)
		clear(s.dep500Streaks)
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

// PruneStaleNodeStates 回收已销毁/下线节点的归零在途计数与超期熔断驻留记录，防长期换卡内存慢漏。
func (s *Service) PruneStaleNodeStates(activeNodeIDs map[string]struct{}, now time.Time) (prunedInFlight, prunedCircuits int) {
	prunedInFlight = s.pruneInactiveInFlight(activeNodeIDs, now, 10*time.Minute)
	circuitCutoff := now.Add(-time.Hour)
	s.circuitMu.Lock()
	for nid, st := range s.circuits {
		if _, active := activeNodeIDs[nid]; active {
			continue
		}
		if st == nil {
			delete(s.circuits, nid)
			prunedCircuits++
			continue
		}
		if (!st.openUntil.IsZero() && now.Before(st.openUntil)) || (st.halfOpen && st.probeInFlight && now.Before(st.probeDeadline)) {
			continue
		}
		if st.lastFailureAt.IsZero() || st.lastFailureAt.Before(circuitCutoff) {
			delete(s.circuits, nid)
			delete(s.circuitNodeResetEpoch, nid)
			delete(s.circuitOpenEpoch, nid)
			delete(s.circuitEpochUpdatedAt, nid)
			prunedCircuits++
		}
	}
	// 同步回收已恢复/复位后下线且超过宽限期的节点代际条目，彻底消除 circuitOpenEpoch / circuitNodeResetEpoch 慢漏。
	for nid := range s.circuitOpenEpoch {
		if _, active := activeNodeIDs[nid]; active {
			continue
		}
		if _, hasCircuit := s.circuits[nid]; hasCircuit {
			continue
		}
		if updatedAt, ok := s.circuitEpochUpdatedAt[nid]; !ok || updatedAt.Before(circuitCutoff) {
			delete(s.circuitOpenEpoch, nid)
			delete(s.circuitNodeResetEpoch, nid)
			delete(s.circuitEpochUpdatedAt, nid)
		}
	}
	for nid := range s.circuitNodeResetEpoch {
		if _, active := activeNodeIDs[nid]; active {
			continue
		}
		if _, hasCircuit := s.circuits[nid]; hasCircuit {
			continue
		}
		if updatedAt, ok := s.circuitEpochUpdatedAt[nid]; !ok || updatedAt.Before(circuitCutoff) {
			delete(s.circuitNodeResetEpoch, nid)
			delete(s.circuitEpochUpdatedAt, nid)
		}
	}
	// 同步回收已下线节点对应的过期部署级熔断、软降权与连续 500 状态，防止长期换卡内存慢漏。
	for dk, st := range s.depCircuits {
		if st == nil {
			delete(s.depCircuits, dk)
			continue
		}
		if _, active := activeNodeIDs[st.nodeID]; active {
			continue
		}
		if !st.openUntil.IsZero() && now.Before(st.openUntil) {
			continue
		}
		if st.lastFailureAt.IsZero() || st.lastFailureAt.Before(circuitCutoff) {
			delete(s.depCircuits, dk)
		}
	}
	for dk, entry := range s.depSoftPenalty {
		if now.After(entry.until) {
			delete(s.depSoftPenalty, dk)
			continue
		}
		if entry.nodeID != "" {
			if _, active := activeNodeIDs[entry.nodeID]; !active && entry.until.Before(now) {
				delete(s.depSoftPenalty, dk)
			}
		}
	}
	for dk, streak := range s.dep500Streaks {
		if streak == nil || streak.lastAt.Before(circuitCutoff) {
			delete(s.dep500Streaks, dk)
			continue
		}
		if _, active := activeNodeIDs[streak.nodeID]; !active && streak.lastAt.Before(circuitCutoff) {
			delete(s.dep500Streaks, dk)
		}
	}
	s.circuitMu.Unlock()
	if s.audioSched != nil {
		s.audioSched.pruneStale(activeNodeIDs, now)
	}
	return prunedInFlight, prunedCircuits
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
	// 在锁外读取配置前先拍摄复位代际快照，防止读取配置期间管理员执行 ResetCircuitBreakers 被本次旧失败撤销。
	s.circuitMu.RLock()
	snapGlobal := s.circuitGlobalEpoch
	snapNodeReset := s.circuitNodeResetEpoch[nodeID]
	s.circuitMu.RUnlock()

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
	if s.circuitGlobalEpoch != snapGlobal || s.circuitNodeResetEpoch[nodeID] != snapNodeReset {
		return
	}
	st, ok := s.circuits[nodeID]
	if !ok {
		st = &circuitState{openEpoch: s.circuitOpenEpoch[nodeID]}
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
		st.halfOpen = false
		st.probeInFlight = false
		st.probeDeadline = time.Time{}
	}
	st.failures++
	st.lastFailureAt = now
	st.lastErrText = RedactSecretText(reason)
	if st.failures >= threshold {
		st.openUntil = now.Add(cooldown)
		st.halfOpen = false
		st.probeInFlight = false
		st.probeDeadline = time.Time{}
		s.circuitOpenEpoch[nodeID]++
		s.touchCircuitEpochLocked(nodeID, now)
		st.openEpoch = s.circuitOpenEpoch[nodeID]
	}
}

// recordNodeFailureWithToken 按请求发起时的熔断代际与半开探针令牌记录节点故障：
// 1）若发起后经历过 ResetCircuitBreakers，直接丢弃旧失败；
// 2）若为半开态唯一探针失败，立即重新打开熔断冷却；
// 3）若为旧周期慢请求跨越熔断冷却期后才超时失败，直接丢弃避免污染/锁死新周期。
func (s *Service) recordNodeFailureWithToken(ctx context.Context, tok circuitAttemptToken, reason string) {
	nodeID := tok.nodeID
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
	if s.circuitGlobalEpoch != tok.globalResetEpoch || s.circuitNodeResetEpoch[nodeID] != tok.nodeResetEpoch {
		return
	}
	curOpenEpoch := s.circuitOpenEpoch[nodeID]
	st, ok := s.circuits[nodeID]
	if tok.isHalfOpenProbe {
		// 仅匹配当前半开探针代际的失败才立刻重新打开熔断。
		if !ok || st == nil || !st.halfOpen || st.probeEpoch != tok.probeEpoch {
			return
		}
		st.failures = threshold
		st.lastFailureAt = now
		st.lastErrText = RedactSecretText(reason)
		st.openUntil = now.Add(cooldown)
		st.halfOpen = false
		st.probeInFlight = false
		st.probeDeadline = time.Time{}
		s.circuitOpenEpoch[nodeID]++
		s.touchCircuitEpochLocked(nodeID, now)
		st.openEpoch = s.circuitOpenEpoch[nodeID]
		return
	}
	if curOpenEpoch != tok.openEpoch {
		// 请求发起于更早的熔断周期（例如熔断前发出的慢任务在熔断打开或冷却期满后才超时），忽略防锁死新周期。
		return
	}
	if !ok || st == nil {
		st = &circuitState{openEpoch: curOpenEpoch}
		s.circuits[nodeID] = st
	}
	if !st.openUntil.IsZero() && now.Before(st.openUntil) {
		st.lastFailureAt = now
		st.lastErrText = RedactSecretText(reason)
		return
	}
	if !st.lastFailureAt.IsZero() && now.Sub(st.lastFailureAt) >= cooldown {
		st.failures = 0
		st.openUntil = time.Time{}
	}
	st.failures++
	st.lastFailureAt = now
	st.lastErrText = RedactSecretText(reason)
	if st.failures >= threshold {
		st.openUntil = now.Add(cooldown)
		st.halfOpen = false
		st.probeInFlight = false
		st.probeDeadline = time.Time{}
		s.circuitOpenEpoch[nodeID]++
		s.touchCircuitEpochLocked(nodeID, now)
		st.openEpoch = s.circuitOpenEpoch[nodeID]
	}
}

// RecordNodeSuccess 上游成功响应后清空对应节点的连续失败计数与熔断态（保留旧签名供管理与兼容调用）。
func (s *Service) RecordNodeSuccess(nodeID string) {
	if nodeID == "" {
		return
	}
	now := time.Now()
	s.circuitMu.Lock()
	if st, existed := s.circuits[nodeID]; existed {
		delete(s.circuits, nodeID)
		// 仅在真正退出已打开/半开熔断周期时推高代际号，未熔断节点清零零星失败不得吞噬并发在途故障。
		if st != nil && (!st.openUntil.IsZero() || st.halfOpen) {
			s.circuitOpenEpoch[nodeID]++
			s.touchCircuitEpochLocked(nodeID, now)
		}
	}
	s.circuitMu.Unlock()
}

// recordNodeSuccessWithToken 按请求发起时的熔断代际与半开探针令牌记录成功：
// 1）熔断前发出的晚到慢请求绝不抹除已打开的新熔断冷却期；
// 2）未熔断节点单次成功仅清零连续失败计数，绝不推高 circuitOpenEpoch 吞噬同批并发故障；
// 3）同一熔断周期派出的半开探针成功返回（即使长流超 probeTTL 被新探针抢占 probeEpoch），立即解除半开恢复健康。
func (s *Service) recordNodeSuccessWithToken(tok circuitAttemptToken) {
	nodeID := tok.nodeID
	if nodeID == "" {
		return
	}
	now := time.Now()
	s.circuitMu.Lock()
	defer s.circuitMu.Unlock()
	if s.circuitGlobalEpoch != tok.globalResetEpoch || s.circuitNodeResetEpoch[nodeID] != tok.nodeResetEpoch {
		return
	}
	st, ok := s.circuits[nodeID]
	if !ok || st == nil {
		return
	}
	if tok.isHalfOpenProbe {
		if st.halfOpen && (st.probeEpoch == tok.probeEpoch || st.openEpoch == tok.openEpoch) {
			delete(s.circuits, nodeID)
			s.circuitOpenEpoch[nodeID]++
			s.touchCircuitEpochLocked(nodeID, now)
		}
		return
	}
	// 非探针请求：若节点当前已处于有效打开期、半开态或已进入更新的熔断周期，则忽略晚到成功。
	if (!st.openUntil.IsZero() && now.Before(st.openUntil)) || st.halfOpen || s.circuitOpenEpoch[nodeID] != tok.openEpoch {
		return
	}
	delete(s.circuits, nodeID)
	if !st.openUntil.IsZero() {
		s.circuitOpenEpoch[nodeID]++
		s.touchCircuitEpochLocked(nodeID, now)
	}
}

// strategyNeedsAvgLatency 判断指定路由策略是否依赖节点近 24 小时平均延迟。
func strategyNeedsAvgLatency(strategy string) bool {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "cache_aware", "least_inflight", "round_robin", "failover":
		return false
	default:
		return true
	}
}

// strategyNeedsDeploymentSpeed 判断指定路由策略是否需要参考部署级解码吞吐速率（timings_generation_tps）以感知异构快慢卡。
func strategyNeedsDeploymentSpeed(strategy string) bool {
	switch strings.ToLower(strings.TrimSpace(strategy)) {
	case "cache_aware", "least_inflight", "lowest_latency":
		return true
	default:
		return false
	}
}

// parseDeploymentRuntimeHints 从部署 params_json 与配方 workflow_json 推断上游引擎类型及并行槽位数。
func parseDeploymentRuntimeHints(modelName, paramsRaw, workflowRaw string, wf map[string]any) (engineType string, parallelSlots int) {
	if wf == nil {
		if trimmed := strings.TrimSpace(workflowRaw); trimmed != "" && trimmed != "{}" {
			_ = json.Unmarshal([]byte(trimmed), &wf)
		}
	}
	if wf != nil {
		engineType = normalizeEngineType(workflowString(wf, "engine"))
		if engineType == "" && strings.TrimSpace(workflowString(wf, "strata_family")) != "" {
			engineType = "strata"
		}
		if engineType == "" && (strings.TrimSpace(workflowString(wf, "basalt_variant")) != "" ||
			strings.TrimSpace(workflowString(wf, "basalt_drafter")) != "" ||
			strings.TrimSpace(workflowString(wf, "basalt_ple_io")) != "") {
			engineType = "basalt"
		}
	}
	readParallel := func(m map[string]any) (slots int, declared bool) {
		if m == nil {
			return 0, false
		}
		for _, k := range []string{"parallel_slots", "max_running", "parallel", "np"} {
			v, exists := m[k]
			if !exists || v == nil {
				continue
			}
			if s, ok := v.(string); ok {
				low := strings.ToLower(strings.TrimSpace(s))
				if low == "" {
					continue
				}
				if low == "auto" {
					return 0, true
				}
			}
			if n, ok := parseOptionalInt(v); ok && n > 0 {
				return n, true
			}
		}
		return 0, false
	}
	var params map[string]any
	paramsDeclaredSlots := false
	if trimmed := strings.TrimSpace(paramsRaw); trimmed != "" && trimmed != "{}" {
		if json.Unmarshal([]byte(trimmed), &params) == nil && params != nil {
			parallelSlots, paramsDeclaredSlots = readParallel(params)
			if engineType == "" {
				if qt, _ := params["quant_tag"].(string); strings.TrimSpace(qt) != "" {
					engineType = "llama-server"
				}
			}
		}
	}
	if !paramsDeclaredSlots && parallelSlots <= 0 && wf != nil {
		parallelSlots, _ = readParallel(wf)
	}
	if engineType == "" && strings.Contains(strings.ToLower(strings.TrimSpace(modelName)), "gguf") {
		engineType = "llama-server"
	}
	if engineType == "" && strings.Contains(strings.ToLower(strings.TrimSpace(modelName)), "-basalt") {
		engineType = "basalt"
	}
	// llama-server 启动器默认单槽串行（-np 1），Strata 固定单槽防多并发打穿热专家缓存与触发上游双队列竞态（#12038）；
	// Basalt v0.12.0 默认 4 路并发（max-running=4）。
	if parallelSlots <= 0 && (engineType == "llama-server" || engineType == "strata") {
		parallelSlots = 1
	} else if parallelSlots <= 0 && engineType == "basalt" {
		parallelSlots = 4
	}
	return engineType, parallelSlots
}

// parseDeploymentAudioRuntimeHints 从部署 params_json（优先）与配方 workflow_json 提取管线类型、音频后端与最大并发路数。
func parseDeploymentAudioRuntimeHints(paramsRaw string, wf map[string]any) (pipelineKind, audioBackend string, maxNumSeqs int) {
	var params map[string]any
	if trimmed := strings.TrimSpace(paramsRaw); trimmed != "" && trimmed != "{}" {
		_ = json.Unmarshal([]byte(trimmed), &params)
	}
	pickStr := func(key string) string {
		if s := strings.TrimSpace(workflowString(params, key)); s != "" {
			return s
		}
		return strings.TrimSpace(workflowString(wf, key))
	}
	pipelineKind = pickStr("pipeline_kind")
	audioBackend = pickStr("audio_backend")
	for _, m := range []map[string]any{params, wf} {
		if m == nil {
			continue
		}
		for _, k := range []string{"max_num_seqs", "max_running_requests"} {
			if v, ok := m[k]; ok && v != nil {
				if n, valid := parseOptionalInt(v); valid && n > 0 {
					return pipelineKind, audioBackend, n
				}
			}
		}
	}
	return pipelineKind, audioBackend, 0
}

// loadActiveDeployments 查询当前模式下全部在线运行中且绑定健康节点的部署记录（保持旧签名，加载平均延迟供外部调用方使用）。
func (s *Service) loadActiveDeployments(ctx context.Context) ([]RouteTarget, error) {
	return s.loadActiveDeploymentsWithMetrics(ctx, true, false)
}

func (s *Service) loadActiveDeploymentsWithLatency(ctx context.Context, needLatency bool) ([]RouteTarget, error) {
	return s.loadActiveDeploymentsWithMetrics(ctx, needLatency, false)
}

func (s *Service) loadActiveDeploymentsWithMetrics(ctx context.Context, needLatency, needSpeed bool) ([]RouteTarget, error) {
	mode := string(s.RuntimeMode(ctx))
	binding, fixed := ctx.Value(fixedBindingContextKey{}).(fixedBinding)
	// 先独立读取近 24 小时节点平均延迟与部署解码速度并关闭结果集，严禁在单连接池（SetMaxOpenConns=1）下嵌套查询造成死锁。
	var avgMap map[string]float64
	if needLatency {
		avgMap = s.loadNodeAvgLatencyMap(ctx, mode)
	}
	var speedMap map[string]float64
	if needSpeed {
		speedMap = s.loadDeploymentSpeedMap(ctx, mode)
	}
	// 先独立读取账号有效余额快照（扣已确认过期批次、排除未上报余额与禁用账号），供 highest_balance 路由准确排序。
	effectiveBalanceMap := make(map[string]float64)
	if balViews, balErr := ledger.ReadAccountBalances(ctx, s.store.Reader(), time.Now().UTC(), ""); balErr == nil {
		for _, bv := range balViews {
			if bv.CUBalanceReported && bv.Status != "frozen" && bv.Status != "paused" && bv.Status != "disabled" && bv.Status != "expired" {
				effectiveBalanceMap[bv.ID] = bv.CUBalance
			}
		}
	}

	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT d.id, d.node_id, COALESCE(n.name, d.node_name), COALESCE(n.gpu_type, ''),
		        d.model_name, d.gateway_protocol,
		        COALESCE(NULLIF(n.endpoint_url, ''), NULLIF(n.proxy_url, ''), NULLIF(d.access_url, ''), ''),
		        COALESCE(n.cu_per_hour, 0.0), COALESCE(n.account_id, ''), COALESCE(a.cu_balance, 0.0),
		        COALESCE(d.runtime_tuning_json, '{}'),
		        COALESCE(d.params_json, '{}'),
		        COALESCE(NULLIF(r.id, ''), NULLIF(d.recipe_id, ''), ''), COALESCE(r.builtin, 0), COALESCE(r.category, ''),
		        COALESCE(r.workflow_json, '{}'),
		        COALESCE(d.created_at, '')
		 FROM recipe_deployments d
		 INNER JOIN pool_nodes n ON n.id = d.node_id
		 LEFT JOIN accounts a ON a.id = n.account_id
		 LEFT JOIN recipes r ON r.id = d.recipe_id
		 WHERE `+core.RoutableDeploymentSQL+`
		 ORDER BY d.created_at DESC, d.id ASC`,
		mode,
	)
	if err != nil {
		return nil, fmt.Errorf("查询在线模型部署失败: %w", err)
	}
	defer rows.Close()

	targets := make([]RouteTarget, 0)
	var activeNodeIDs map[string]struct{}
	now := time.Now()
	lastPrune := s.lastStalePruneUnix.Load()
	shouldPrune := !fixed && now.Unix()-lastPrune >= 300
	if shouldPrune {
		activeNodeIDs = make(map[string]struct{})
	}
	for rows.Next() {
		var t RouteTarget
		var accountID, tuningRaw, paramsRaw, recipeID, recipeCategory, workflowRaw, createdAtRaw string
		var recipeBuiltin int
		if scanErr := rows.Scan(
			&t.DeploymentID, &t.NodeID, &t.NodeName, &t.GPUType,
			&t.ModelName, &t.GatewayProtocol, &t.EndpointURL,
			&t.CUPerHour, &accountID, &t.AccountBalance, &tuningRaw, &paramsRaw,
			&recipeID, &recipeBuiltin, &recipeCategory, &workflowRaw, &createdAtRaw,
		); scanErr != nil {
			return nil, scanErr
		}
		t.CreatedAtUnix = parseDeploymentCreatedUnix(createdAtRaw)
		if strings.TrimSpace(accountID) != "" {
			t.AccountBalance = effectiveBalanceMap[accountID]
		}
		if shouldPrune && t.NodeID != "" {
			activeNodeIDs[t.NodeID] = struct{}{}
		}
		// 在模型发现去重和推理候选匹配之前排除同短名或仅大小写不同的部署。
		if fixed && t.ModelName != binding.model {
			continue
		}
		t.Modality = protocolToModality(t.GatewayProtocol)
		t.RecipeID = strings.TrimSpace(recipeID)
		var wf map[string]any
		if trimmed := strings.TrimSpace(workflowRaw); trimmed != "" && trimmed != "{}" {
			_ = json.Unmarshal([]byte(trimmed), &wf)
		}
		t.EngineType, t.ParallelSlots = parseDeploymentRuntimeHints(t.ModelName, paramsRaw, workflowRaw, wf)
		t.PipelineKind, t.AudioBackend, t.MaxNumSeqs = parseDeploymentAudioRuntimeHints(paramsRaw, wf)
		if t.Modality == "audio" {
			t.builtinAudio = isManagedSpeechTargetWithWF(t, recipeID, recipeBuiltin, recipeCategory, wf)
			t.builtinSpeechOnly = isBuiltinLegacySpeechTargetWithWF(t, recipeID, recipeBuiltin, recipeCategory, wf)
		}
		if avgMap != nil {
			t.AvgLatencyMS = avgMap[t.NodeID]
		}
		if t.AvgLatencyMS <= 0 {
			t.AvgLatencyMS = 100.0
		}
		if speedMap != nil {
			t.GenerationTPS = speedMap[t.DeploymentID]
		}
		if trimmed := strings.TrimSpace(tuningRaw); trimmed != "" && trimmed != "{}" {
			var parsed RuntimeTuning
			if json.Unmarshal([]byte(trimmed), &parsed) == nil {
				t.Tuning = &parsed
			}
		}
		targets = append(targets, t)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if shouldPrune && s.lastStalePruneUnix.CompareAndSwap(lastPrune, now.Unix()) {
		s.PruneStaleNodeStates(s.mergeAllModeActiveNodeIDs(ctx, activeNodeIDs), now)
	}
	return targets, nil
}

// mergeAllModeActiveNodeIDs 合并全运行模式下仍在跑部署的节点集合，防止切入演练模式时误清生产活跃节点状态。
func (s *Service) mergeAllModeActiveNodeIDs(ctx context.Context, base map[string]struct{}) map[string]struct{} {
	if s == nil || s.store == nil || s.store.Reader() == nil {
		return base
	}
	merged := make(map[string]struct{}, len(base))
	for nid := range base {
		merged[nid] = struct{}{}
	}
	qCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	rows, err := s.store.Reader().QueryContext(qCtx, `SELECT DISTINCT node_id FROM recipe_deployments WHERE status IN ('running', 'deployed')`)
	if err != nil {
		return merged
	}
	defer rows.Close()
	for rows.Next() {
		var nid string
		if rows.Scan(&nid) == nil && nid != "" {
			merged[nid] = struct{}{}
		}
	}
	return merged
}

// isManagedSpeechTarget 判断在线部署是否由平台内置语音合成运行时托管且命中已知内置音频模型家族，
// 与控制面 recipes/lifecycle.go 的 isManagedBuiltinAudioTuning 保持完全同源：
// 先校验音频模态与已知内置音频控制项，再区分内置音频配方与无自定义启动命令的托管 tts-server 克隆/导入部署，
// 防止内置配方覆写未知 model_id 时误用空 AudioControls{} 清空热调或前置 422 拦截。
func isManagedSpeechTarget(t RouteTarget, recipeID string, recipeBuiltin int, recipeCategory, workflowRaw string) bool {
	var wf map[string]any
	if trimmed := strings.TrimSpace(workflowRaw); trimmed != "" && trimmed != "{}" {
		_ = json.Unmarshal([]byte(trimmed), &wf)
	}
	return isManagedSpeechTargetWithWF(t, recipeID, recipeBuiltin, recipeCategory, wf)
}

func isManagedSpeechTargetWithWF(t RouteTarget, recipeID string, recipeBuiltin int, recipeCategory string, wf map[string]any) bool {
	if protocolToModality(t.GatewayProtocol) != "audio" {
		return false
	}
	if requestedProtocolModality(t.GatewayProtocol) == "audio-transcriptions" {
		return false
	}
	if !catalog.BuiltinAudioControlsForBackend(t.ModelName, t.AudioBackend, t.PipelineKind).IsKnown() {
		return false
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
		string(catalog.EngineStrata), string(catalog.EngineBasalt),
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
	var wf map[string]any
	if trimmed := strings.TrimSpace(workflowRaw); trimmed != "" && trimmed != "{}" {
		_ = json.Unmarshal([]byte(trimmed), &wf)
	}
	return isBuiltinLegacySpeechTargetWithWF(t, recipeID, recipeBuiltin, recipeCategory, wf)
}

func isBuiltinLegacySpeechTargetWithWF(t RouteTarget, recipeID string, recipeBuiltin int, recipeCategory string, wf map[string]any) bool {
	if recipeBuiltin == 0 || protocolToModality(t.GatewayProtocol) != "audio" {
		return false
	}
	if requestedProtocolModality(t.GatewayProtocol) == "audio-transcriptions" {
		return false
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

// InvalidateLatencyCache 清除节点平均延迟与部署解码速度短时缓存并推进版本号，防止在途慢聚合回填覆盖新状态。
func (s *Service) InvalidateLatencyCache() {
	s.latencyMu.Lock()
	s.latencyVersion++
	clear(s.latencyCache)
	s.latencyMu.Unlock()

	s.speedMu.Lock()
	s.speedVersion++
	clear(s.speedCache)
	s.speedMu.Unlock()
}

// loadDeploymentSpeedMap 返回只读不可变的部署近 24 小时平均解码速率（词元/秒）映射，
// 带 20 秒内存微缓存与 singleflight 回源合并，供异构快慢卡路由感知使用。
func (s *Service) loadDeploymentSpeedMap(ctx context.Context, mode string) map[string]float64 {
	if s == nil || s.store == nil || s.store.Reader() == nil {
		return map[string]float64{}
	}
	now := time.Now()
	s.speedMu.RLock()
	if entry, ok := s.speedCache[mode]; ok && now.Sub(entry.fetchedAt) < defaultLatencyCacheTTL {
		vals := entry.values
		s.speedMu.RUnlock()
		return vals
	}
	ver := s.speedVersion
	s.speedMu.RUnlock()

	val, _, _ := s.speedFlights.Do(fmt.Sprintf("%s:%d", mode, ver), func() (any, error) {
		queryCtx := context.Background()
		if ctx != nil {
			queryCtx = context.WithoutCancel(ctx)
		}
		queryCtx, cancel := context.WithTimeout(queryCtx, 5*time.Second)
		defer cancel()

		res := make(map[string]float64)
		cutoff := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02T15:04:05Z")
		rows, err := s.store.Reader().QueryContext(
			queryCtx,
			`SELECT timings_deployment_id, AVG(timings_generation_tps)
			 FROM gateway_requests
			 WHERE mode = ? AND status_code >= 200 AND status_code < 400
			   AND timings_deployment_id IS NOT NULL
			   AND timings_generation_tps IS NOT NULL
			   AND timings_generation_tps > 0
			   AND created_at >= ?
			 GROUP BY timings_deployment_id`,
			mode, cutoff,
		)
		if err != nil {
			return res, err
		}
		defer rows.Close()
		for rows.Next() {
			var depID string
			var avgTPS float64
			if rows.Scan(&depID, &avgTPS) == nil && depID != "" && avgTPS > 0 {
				res[depID] = avgTPS
			}
		}
		s.speedMu.Lock()
		if s.speedVersion == ver {
			if s.speedCache == nil {
				s.speedCache = make(map[string]nodeLatencyCacheEntry)
			}
			s.speedCache[mode] = nodeLatencyCacheEntry{values: res, fetchedAt: time.Now()}
		}
		s.speedMu.Unlock()
		return res, nil
	})
	if m, ok := val.(map[string]float64); ok {
		return m
	}
	return map[string]float64{}
}

// loadNodeAvgLatencyMap 返回只读不可变的节点近 24 小时平均延迟映射（调用方严禁修改返回 map），
// 命中缓存零深拷贝、过期经 singleflight 合并回源且以版本号阻止慢查回填覆盖失效操作。
func (s *Service) loadNodeAvgLatencyMap(ctx context.Context, mode string) map[string]float64 {
	now := time.Now()
	s.latencyMu.RLock()
	if entry, ok := s.latencyCache[mode]; ok && now.Sub(entry.fetchedAt) < defaultLatencyCacheTTL {
		vals := entry.values
		s.latencyMu.RUnlock()
		return vals
	}
	ver := s.latencyVersion
	s.latencyMu.RUnlock()

	val, _, _ := s.latencyFlights.Do(fmt.Sprintf("%s:%d", mode, ver), func() (any, error) {
		queryCtx := context.Background()
		if ctx != nil {
			queryCtx = context.WithoutCancel(ctx)
		}
		queryCtx, cancel := context.WithTimeout(queryCtx, 5*time.Second)
		defer cancel()

		res := make(map[string]float64)
		cutoff := time.Now().UTC().Add(-24 * time.Hour).Format("2006-01-02T15:04:05Z")
		rows, err := s.store.Reader().QueryContext(
			queryCtx,
			`SELECT node_id, AVG(latency_ms)
			 FROM gateway_requests
			 WHERE mode = ? AND status_code >= 200 AND status_code < 400 AND node_id IS NOT NULL AND created_at >= ?
			 GROUP BY node_id`,
			mode, cutoff,
		)
		if err != nil {
			return res, err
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
		if s.latencyVersion == ver {
			s.latencyCache[mode] = nodeLatencyCacheEntry{values: res, fetchedAt: time.Now()}
		}
		s.latencyMu.Unlock()
		return res, nil
	})
	if m, ok := val.(map[string]float64); ok {
		return m
	}
	return map[string]float64{}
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
	return s.resolveModelTargetsWithAffinity(ctx, cfg, modelName, requestedModality, allowed, "")
}

func (s *Service) resolveModelTargetsWithAffinity(ctx context.Context, cfg GatewayConfig, modelName, requestedModality string, allowed []string, affinityKey string) ([]RouteTarget, string, error) {
	all, err := s.loadActiveDeploymentsWithMetrics(
		ctx,
		strategyNeedsAvgLatency(cfg.RoutingStrategy),
		strategyNeedsDeploymentSpeed(cfg.RoutingStrategy),
	)
	if err != nil {
		return nil, cfg.RoutingStrategy, err
	}

	reqMod := strings.ToLower(strings.TrimSpace(requestedModality))
	cleanModel := strings.TrimSpace(modelName)

	// 精确部署锁定路由（X-Nexus-Deployment-ID）：在完成密钥鉴权与模型白名单核验后，
	// 严格仅筛选目标 deployment_id；不存在/不匹配/无权/不在线时直接返回明确错误，绝不静默回退或负载均衡到同名池其他实例。
	if reqDepID := requestedDeploymentIDFromContext(ctx); reqDepID != "" {
		for _, t := range all {
			if t.DeploymentID != reqDepID {
				continue
			}
			if !keyAllowsModelName(allowed, t.ModelName) {
				return nil, cfg.RoutingStrategy, ErrModelNotAllowed
			}
			lvl := modelNameMatchLevel(t.ModelName, cleanModel)
			if lvl == 0 || (lvl < 3 && strings.Contains(cleanModel, "/")) {
				return nil, cfg.RoutingStrategy, fmt.Errorf("%w：部署 %s 承载的是「%s」，与请求模型「%s」不符", ErrDeploymentModelMismatch, reqDepID, t.ModelName, cleanModel)
			}
			actual := effectiveTargetModality(t, reqMod)
			if actual != reqMod {
				return nil, cfg.RoutingStrategy, &ModalityMismatchError{
					Model:             cleanModel,
					RequestedModality: reqMod,
					ActualModality:    actual,
				}
			}
			if s.IsCircuitOpen(t.NodeID) || s.IsDeploymentCircuitOpen(deploymentCircuitKey(t)) {
				return nil, cfg.RoutingStrategy, fmt.Errorf("%w（部署 %s）", ErrDeploymentUnavailable, reqDepID)
			}
			return []RouteTarget{t}, cfg.RoutingStrategy, nil
		}
		return nil, cfg.RoutingStrategy, fmt.Errorf("%w（部署 %s）", ErrDeploymentNotFound, reqDepID)
	}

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

	nodeHealthy := make([]RouteTarget, 0, len(sameModMatched))
	for _, t := range sameModMatched {
		if !s.IsCircuitOpen(t.NodeID) {
			nodeHealthy = append(nodeHealthy, t)
		}
	}
	if len(nodeHealthy) == 0 {
		return nil, cfg.RoutingStrategy, ErrNoHealthyNodes
	}

	// 部署级熔断隔离：优先排除处于部署级熔断冷却期的故障副本；
	// 若同模型所有副本均仅触发部署级熔断（节点本身健康），放行冷却最早到期的 1 个副本作保底探测，避免单副本永久黑洞成 503。
	healthy := make([]RouteTarget, 0, len(nodeHealthy))
	depBlocked := make([]RouteTarget, 0)
	for _, t := range nodeHealthy {
		if s.IsDeploymentCircuitOpen(deploymentCircuitKey(t)) {
			depBlocked = append(depBlocked, t)
			continue
		}
		healthy = append(healthy, t)
	}
	if len(healthy) == 0 && len(depBlocked) > 0 {
		bestIdx := 0
		bestUntil := s.deploymentCircuitOpenUntil(deploymentCircuitKey(depBlocked[0]))
		for i := 1; i < len(depBlocked); i++ {
			until := s.deploymentCircuitOpenUntil(deploymentCircuitKey(depBlocked[i]))
			if until.Before(bestUntil) {
				bestIdx = i
				bestUntil = until
			}
		}
		healthy = append(healthy, depBlocked[bestIdx])
	}

	ordered := s.orderTargetsWithAffinity(healthy, cfg.RoutingStrategy, affinityKey)
	return ordered, cfg.RoutingStrategy, nil
}

// orderTargets 按给定策略对健康候选节点列表进行排序（无亲和键时 cache_aware 自动退化为最少实时并发）。
func (s *Service) orderTargets(targets []RouteTarget, strategy string) []RouteTarget {
	return s.orderTargetsWithAffinity(targets, strategy, "")
}

// parseDeploymentCreatedUnix 将部署落库的创建时间文本解析为稳定的 Unix 秒时间戳；
// 空值、不可解析或非正时间戳统一回退为 0，绝不使用当前请求时间伪造模型创建日。
func parseDeploymentCreatedUnix(raw string) int64 {
	ts, ok := core.ParseUTCTimestamp(raw)
	if !ok {
		return 0
	}
	unix := ts.Unix()
	if unix < 0 {
		return 0
	}
	return unix
}

// buildAvailableModelsFromTargets 从已加载的部署清单构建去重模型列表，避免重复查库。
// 同名同模态多副本去重时采用确定性的最早有效部署落库时间（Unix 秒），确保同一未变化模型跨查询与扩容保持稳定；
// 若所有部署均缺少有效创建时间，则稳定回退为 0，绝不使用 time.Now().Unix()。
func buildAvailableModelsFromTargets(all []RouteTarget) []OpenAIModelObject {
	type modelModalityKey struct {
		model    string
		modality string
	}
	idxByKey := make(map[modelModalityKey]int, len(all))
	out := make([]OpenAIModelObject, 0, len(all))
	for _, t := range all {
		// 按 (模型名小写, 模态) 组合去重，避免同名异模态部署被静默吞掉导致对应作用域密钥不可见。
		key := modelModalityKey{
			model:    strings.ToLower(strings.TrimSpace(t.ModelName)),
			modality: strings.ToLower(strings.TrimSpace(t.Modality)),
		}
		if idx, exists := idxByKey[key]; exists {
			if t.CreatedAtUnix > 0 && (out[idx].Created == 0 || t.CreatedAtUnix < out[idx].Created) {
				out[idx].Created = t.CreatedAtUnix
			}
			continue
		}
		created := t.CreatedAtUnix
		if created < 0 {
			created = 0
		}
		idxByKey[key] = len(out)
		out = append(out, OpenAIModelObject{
			ID:       t.ModelName,
			Object:   "model",
			Created:  created,
			OwnedBy:  "colab-nexus",
			Modality: t.Modality,
			NodeID:   t.NodeID,
		})
	}
	return out
}

// ListAvailableModels 返回当前运行模式下全池可用模型的去重清单（绝不编造离线假模型）。
func (s *Service) ListAvailableModels(ctx context.Context) ([]OpenAIModelObject, error) {
	all, err := s.loadActiveDeploymentsWithLatency(ctx, false)
	if err != nil {
		return nil, err
	}
	return buildAvailableModelsFromTargets(all), nil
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

	all, err := s.loadActiveDeploymentsWithLatency(ctx, false)
	if err != nil {
		return GatewayPingResult{}, err
	}
	models := buildAvailableModelsFromTargets(all)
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

	if len(all) == 0 {
		res.Status = "no_online_nodes"
		res.LatencyMS = time.Since(started).Milliseconds()
		res.Diagnostic = "当前暂无在线运行中的模型部署，请先前往模型广场一键部署"
		return res, nil
	}

	// BUG-88 核心铁律：若指定了模型且已匹配到部署，只定向探测这 1 个节点，绝不扫描全池其他无关节点；
	// 在同最高匹配等级中优先挑选未熔断健康节点，全部熔断时再回退首个候选如实暴露故障。
	var probeTargets []RouteTarget
	if cleanModel != "" {
		wantMod := ""
		if !strings.EqualFold(cleanProto, "auto") {
			wantMod = requestedProtocolModality(cleanProto)
		}
		best := 0
		var matched []RouteTarget
		for _, t := range all {
			if wantMod != "" && effectiveTargetModality(t, wantMod) != wantMod {
				continue
			}
			lvl := modelNameMatchLevel(t.ModelName, cleanModel)
			if lvl == 0 || (lvl < 3 && strings.Contains(cleanModel, "/")) {
				continue
			}
			if lvl > best {
				best = lvl
				matched = matched[:0]
			}
			if lvl == best {
				matched = append(matched, t)
			}
		}
		if len(matched) > 0 {
			chosen := matched[0]
			for _, cand := range matched {
				if !s.IsCircuitOpen(cand.NodeID) && !s.IsDeploymentCircuitOpen(deploymentCircuitKey(cand)) {
					chosen = cand
					break
				}
			}
			probeTargets = []RouteTarget{chosen}
			res.MatchedModel = chosen.ModelName
			res.Protocol = chosen.GatewayProtocol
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
