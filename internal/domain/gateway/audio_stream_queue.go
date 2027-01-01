// 包 gateway 的语音流式边生成边播（首包优先）、长文本智能分句无损拼接、并发限流有界排队与 ASR/TTS 共卡调度护栏。
package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	defaultAudioNodeMaxConcurrent = 4  // 单张 L4 默认总音频并发上限（缺省回退，防并发 OOM）
	maxAudioNodeMaxConcurrent     = 16 // 单卡音频动态并发硬上限保护（覆盖 SGLang L4 并发档 8~16）
	defaultAudioCoresidentMax     = 2  // 默认档同卡同时跑 ASR+TTS 时的半折减并发上限（防共卡激活显存翻倍）
	defaultAudioQueueLimit        = 16
	defaultTTSSplitThresholdRunes = 180
	defaultTTSFirstChunkMaxRunes  = 64
	defaultTTSChunkMaxRunes       = 160
	maxAudioStreamResponseBytes   = 256 << 20 // 单条原生流式音频响应安全上限（256 MiB）
)

var (
	musicOrProsodyTagRe = regexp.MustCompile(`(?i)\[(verse|chorus|bridge|intro|outro|pre-chorus|inst|instrumental|solo|pause\b[^\]]*)\]`)
	ErrAudioQueueFull   = errors.New("语音调度队列已满，请稍后重试")
)

type audioLaneWaiter struct {
	deploymentKey string // 所属部署标识（缺省按 kind 隔离，杜绝同节点不同部署上限串扰）
	kind          string // "tts" | "asr"
	priority      int    // 数值越大优先级越高（短 TTS 首包优先于长 ASR）
	maxConcurrent int    // 入队时目标部署的有效单路并发上限
	coresidentMax int    // 入队时目标部署的共卡折减并发上限
	ready         chan struct{}
}

func (w *audioLaneWaiter) effectiveLimit(coresident bool) int {
	if coresident {
		return min(w.maxConcurrent, w.coresidentMax)
	}
	return w.maxConcurrent
}

type audioDeploymentState struct {
	kind          string
	active        int
	waiters       int
	maxConcurrent int
	coresidentMax int
	queueLimit    int
}

func (d *audioDeploymentState) effectiveLimit(coresident bool) int {
	if coresident {
		return min(d.maxConcurrent, d.coresidentMax)
	}
	return d.maxConcurrent
}

type audioNodeSlot struct {
	active        int
	seenTTSAt     time.Time
	seenASRAt     time.Time
	activeTTS     int
	activeASR     int
	waiters       []*audioLaneWaiter
	deployments   map[string]*audioDeploymentState
	maxConcurrent int
	coresidentMax int
	queueLimit    int
}

// audioScheduler 维护单卡/共卡音频调度护栏：
// 1) 有界并发与有界排队（队列满返回 ErrAudioQueueFull -> 429 + Retry-After）；
// 2) 自动感知同一物理节点近期同时承接 ASR 与 TTS 流量，收紧共卡并发上限防瞬时 OOM；
// 3) 按部署维度隔离有效并发上限，清除参数立即回落默认值，禁止高上限部署覆写放宽同节点低上限部署；
// 4) 共卡争用时优先放行 TTS 首包请求，防止长音频转写把实时语音播报饿死。
type audioScheduler struct {
	mu            sync.Mutex
	nodes         map[string]*audioNodeSlot
	maxConcurrent int
	coresidentMax int
	queueLimit    int
}

func newAudioScheduler(maxConcurrent, coresidentMax, queueLimit int) *audioScheduler {
	if maxConcurrent <= 0 {
		maxConcurrent = defaultAudioNodeMaxConcurrent
	}
	if coresidentMax <= 0 {
		coresidentMax = defaultAudioCoresidentMax
	}
	if queueLimit <= 0 {
		queueLimit = defaultAudioQueueLimit
	}
	return &audioScheduler{
		nodes:         make(map[string]*audioNodeSlot),
		maxConcurrent: maxConcurrent,
		coresidentMax: coresidentMax,
		queueLimit:    queueLimit,
	}
}

func (a *audioScheduler) getOrCreateLocked(nodeID string) *audioNodeSlot {
	key := strings.TrimSpace(nodeID)
	if key == "" {
		key = "_default"
	}
	slot, ok := a.nodes[key]
	if !ok {
		slot = &audioNodeSlot{
			deployments:   make(map[string]*audioDeploymentState),
			maxConcurrent: a.maxConcurrent,
			coresidentMax: a.coresidentMax,
			queueLimit:    a.queueLimit,
		}
		a.nodes[key] = slot
	} else if slot.deployments == nil {
		slot.deployments = make(map[string]*audioDeploymentState)
	}
	return slot
}

func (a *audioScheduler) resolveEffectiveBounds(configuredMaxConcurrent int) (maxConc, coMax, qLimit int) {
	if configuredMaxConcurrent <= 0 {
		return a.maxConcurrent, a.coresidentMax, a.queueLimit
	}
	if configuredMaxConcurrent > maxAudioNodeMaxConcurrent {
		configuredMaxConcurrent = maxAudioNodeMaxConcurrent
	}
	maxConc = configuredMaxConcurrent
	coMax = max(1, configuredMaxConcurrent/2)
	qLimit = max(a.queueLimit, configuredMaxConcurrent*2)
	return maxConc, coMax, qLimit
}

func normalizeAudioDeploymentKey(deploymentKey, kind string) string {
	depKey := strings.TrimSpace(deploymentKey)
	if depKey != "" {
		return depKey
	}
	if strings.EqualFold(strings.TrimSpace(kind), "tts") {
		return "kind:tts"
	}
	return "kind:asr"
}

func (a *audioScheduler) getOrUpdateDeploymentLocked(slot *audioNodeSlot, depKey, kind string, configuredMaxConcurrent int) *audioDeploymentState {
	maxConc, coMax, qLimit := a.resolveEffectiveBounds(configuredMaxConcurrent)
	dep, ok := slot.deployments[depKey]
	if !ok {
		dep = &audioDeploymentState{kind: kind}
		slot.deployments[depKey] = dep
	}
	dep.kind = kind
	dep.maxConcurrent = maxConc
	dep.coresidentMax = coMax
	dep.queueLimit = qLimit
	return dep
}

func (a *audioScheduler) cleanupDeploymentLocked(slot *audioNodeSlot, depKey string) {
	dep, ok := slot.deployments[depKey]
	if ok && dep != nil && dep.active == 0 && dep.waiters == 0 {
		delete(slot.deployments, depKey)
	}
}

// canAdmitLocked 同时校验两层保守容量护栏：
// 1）部署级上限：该部署自身在途数必须低于其有效上限（共驻时取折减上限）；
// 2）节点总并发/共驻预算：节点总在途数必须低于该目标所允许的有效上限，防止同卡混部或配置缩容时超额放行。
func (a *audioScheduler) canAdmitLocked(slot *audioNodeSlot, dep *audioDeploymentState, waiter *audioLaneWaiter, coresident bool) bool {
	if dep == nil {
		return false
	}
	effLimit := dep.effectiveLimit(coresident)
	if waiter != nil {
		// 若该部署后续已缩容，已排队项立即服从缩小后的新上限；同时绝不突破入队时自身有效上限。
		effLimit = min(effLimit, waiter.effectiveLimit(coresident))
	}
	if effLimit <= 0 {
		effLimit = 1
	}
	return dep.active < effLimit && slot.active < effLimit
}

// wakeEligibleLocked 按优先级顺序扫描等待队列，仅放行同时通过部署级上限与节点总并发预算的等待项，
// 避免单个低上限部署阻塞同卡高上限部署，亦严禁高上限部署放宽低上限部署的串行约束。
func (a *audioScheduler) wakeEligibleLocked(slot *audioNodeSlot, now time.Time) {
	coresident := slot.isCoresidentLocked(now)
	for i := 0; i < len(slot.waiters); {
		w := slot.waiters[i]
		dep := slot.deployments[w.deploymentKey]
		if dep == nil {
			dep = &audioDeploymentState{
				kind:          w.kind,
				maxConcurrent: w.maxConcurrent,
				coresidentMax: w.coresidentMax,
				queueLimit:    a.queueLimit,
			}
			slot.deployments[w.deploymentKey] = dep
		}
		if !a.canAdmitLocked(slot, dep, w, coresident) {
			i++
			continue
		}
		slot.waiters = append(slot.waiters[:i], slot.waiters[i+1:]...)
		if dep.waiters > 0 {
			dep.waiters--
		}
		slot.active++
		dep.active++
		if w.kind == "tts" {
			slot.activeTTS++
		} else {
			slot.activeASR++
		}
		close(w.ready)
		// 放行后共驻状态可能已变化，刷新后再检查后续等待项。
		coresident = slot.isCoresidentLocked(now)
	}
}

// pruneStale 回收已下线、无在途与排队请求且超出 10 分钟共卡记忆窗口的音频节点槽位，防止长期换卡内存慢漏。
func (a *audioScheduler) pruneStale(activeNodeIDs map[string]struct{}, now time.Time) int {
	if a == nil {
		return 0
	}
	const coresidentWindow = 10 * time.Minute
	pruned := 0
	a.mu.Lock()
	defer a.mu.Unlock()
	for nid, slot := range a.nodes {
		if _, active := activeNodeIDs[nid]; active {
			continue
		}
		if slot == nil {
			delete(a.nodes, nid)
			pruned++
			continue
		}
		if slot.active > 0 || slot.activeTTS > 0 || slot.activeASR > 0 || len(slot.waiters) > 0 {
			continue
		}
		if (!slot.seenTTSAt.IsZero() && now.Sub(slot.seenTTSAt) <= coresidentWindow) ||
			(!slot.seenASRAt.IsZero() && now.Sub(slot.seenASRAt) <= coresidentWindow) {
			continue
		}
		delete(a.nodes, nid)
		pruned++
	}
	return pruned
}

func (slot *audioNodeSlot) isCoresidentLocked(now time.Time) bool {
	const window = 10 * time.Minute
	hasTTS := slot.activeTTS > 0 || (!slot.seenTTSAt.IsZero() && now.Sub(slot.seenTTSAt) <= window)
	hasASR := slot.activeASR > 0 || (!slot.seenASRAt.IsZero() && now.Sub(slot.seenASRAt) <= window)
	return hasTTS && hasASR
}

func (slot *audioNodeSlot) effectiveLimitLocked(now time.Time) int {
	if slot.isCoresidentLocked(now) {
		return min(slot.maxConcurrent, slot.coresidentMax)
	}
	return slot.maxConcurrent
}

// resolveAudioTargetMaxConcurrent 按部署实际配置的 max_num_seqs（优先）或 parallel_slots 计算单卡并发上限，
// 未配置时返回 0 交由调度器回退默认上限（4），配置过高时受 16 路安全上限保护。
func resolveAudioTargetMaxConcurrent(t RouteTarget) int {
	n := t.MaxNumSeqs
	if n <= 0 {
		n = t.ParallelSlots
	}
	if n <= 0 {
		return 0
	}
	if n > maxAudioNodeMaxConcurrent {
		return maxAudioNodeMaxConcurrent
	}
	return n
}

func (a *audioScheduler) acquire(ctx context.Context, nodeID, kind string, priority int) (release func(), coresident bool, err error) {
	return a.acquireForDeployment(ctx, nodeID, "", kind, priority, 0)
}

// acquireWithLimit 按目标部署实际 max_num_seqs 动态扩展单卡并发上限（缺省回退默认 4，最高 16）；
// 同卡与 ASR 共存时按半折减并继续保持 TTS 首包高优先级防饿死。
func (a *audioScheduler) acquireWithLimit(ctx context.Context, nodeID, kind string, priority, configuredMaxConcurrent int) (release func(), coresident bool, err error) {
	return a.acquireForDeployment(ctx, nodeID, "", kind, priority, configuredMaxConcurrent)
}

// acquireForDeployment 按物理节点与目标部署两层容量护栏申请并发槽位：
// 清除部署并发参数（configuredMaxConcurrent<=0）时立即恢复调度器默认值与队列上限，
// 且不同部署各自维护独立上限与等待者约束，严禁高上限部署覆写放宽同节点低上限部署。
func (a *audioScheduler) acquireForDeployment(ctx context.Context, nodeID, deploymentKey, kind string, priority, configuredMaxConcurrent int) (release func(), coresident bool, err error) {
	if a == nil {
		return func() {}, false, nil
	}
	depKey := normalizeAudioDeploymentKey(deploymentKey, kind)
	now := time.Now()
	a.mu.Lock()
	slot := a.getOrCreateLocked(nodeID)
	dep := a.getOrUpdateDeploymentLocked(slot, depKey, kind, configuredMaxConcurrent)
	if kind == "tts" {
		slot.seenTTSAt = now
	} else {
		slot.seenASRAt = now
	}
	coresident = slot.isCoresidentLocked(now)
	// #56：同节点低并发部署（如 ASR max=1）已有排队项时，只要当前部署自身无排队且满足双层容量护栏、
	// 且队列中不存在优先级更高或相等且当前同样可放行的等待者，就允许直接放行，消除跨部署队头阻塞。
	canBypass := dep.waiters == 0 && a.canAdmitLocked(slot, dep, nil, coresident)
	if canBypass && len(slot.waiters) > 0 {
		for _, existing := range slot.waiters {
			if existing.priority < priority {
				break
			}
			exDep := slot.deployments[existing.deploymentKey]
			if exDep != nil && a.canAdmitLocked(slot, exDep, existing, coresident) {
				canBypass = false
				break
			}
		}
	}
	if canBypass {
		slot.active++
		dep.active++
		if kind == "tts" {
			slot.activeTTS++
		} else {
			slot.activeASR++
		}
		a.mu.Unlock()
		return a.makeRelease(nodeID, depKey, kind), coresident, nil
	}
	// 队列上限严格服从当前目标部署的有效队列上限，清除配置缩容后立即生效，杜绝只扩不缩。
	if len(slot.waiters) >= dep.queueLimit || dep.waiters >= dep.queueLimit {
		a.cleanupDeploymentLocked(slot, depKey)
		a.mu.Unlock()
		return nil, coresident, ErrAudioQueueFull
	}
	waiter := &audioLaneWaiter{
		deploymentKey: depKey,
		kind:          kind,
		priority:      priority,
		maxConcurrent: dep.maxConcurrent,
		coresidentMax: dep.coresidentMax,
		ready:         make(chan struct{}),
	}
	dep.waiters++
	// 按优先级插入（同优先级 FIFO），确保共卡场景下短 TTS 优先抢占首个空闲槽位
	inserted := false
	for idx, existing := range slot.waiters {
		if waiter.priority > existing.priority {
			slot.waiters = append(slot.waiters[:idx], append([]*audioLaneWaiter{waiter}, slot.waiters[idx:]...)...)
			inserted = true
			break
		}
	}
	if !inserted {
		slot.waiters = append(slot.waiters, waiter)
	}
	// 入队或部署配置刷新后立即扫描一次可放行候选，避免可用容量在等待释放事件期间空闲饥饿。
	a.wakeEligibleLocked(slot, now)
	select {
	case <-waiter.ready:
		coresident = slot.isCoresidentLocked(now)
		a.mu.Unlock()
		return a.makeRelease(nodeID, depKey, kind), coresident, nil
	default:
	}
	a.mu.Unlock()

	select {
	case <-waiter.ready:
		a.mu.Lock()
		coresident = slot.isCoresidentLocked(time.Now())
		a.mu.Unlock()
		return a.makeRelease(nodeID, depKey, kind), coresident, nil
	case <-ctx.Done():
		a.mu.Lock()
		removed := false
		for idx, w := range slot.waiters {
			if w == waiter {
				slot.waiters = append(slot.waiters[:idx], slot.waiters[idx+1:]...)
				if d := slot.deployments[depKey]; d != nil && d.waiters > 0 {
					d.waiters--
				}
				removed = true
				break
			}
		}
		if removed {
			a.cleanupDeploymentLocked(slot, depKey)
			a.wakeEligibleLocked(slot, time.Now())
		}
		a.mu.Unlock()
		if !removed {
			// 在取消竞态窗口内已被唤醒并计入 active，立刻归还槽位杜绝泄漏
			select {
			case <-waiter.ready:
				a.makeRelease(nodeID, depKey, kind)()
			default:
			}
		}
		return nil, coresident, ctx.Err()
	}
}

func (a *audioScheduler) makeRelease(nodeID, depKey, kind string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			slot := a.getOrCreateLocked(nodeID)
			if slot.active > 0 {
				slot.active--
			}
			if dep := slot.deployments[depKey]; dep != nil && dep.active > 0 {
				dep.active--
			}
			if kind == "tts" && slot.activeTTS > 0 {
				slot.activeTTS--
			} else if kind != "tts" && slot.activeASR > 0 {
				slot.activeASR--
			}
			now := time.Now()
			a.wakeEligibleLocked(slot, now)
			a.cleanupDeploymentLocked(slot, depKey)
		})
	}
}

func isMusicGenerationModel(modelName string) bool {
	low := strings.ToLower(strings.TrimSpace(modelName))
	return strings.Contains(low, "ace-step") ||
		strings.Contains(low, "acestep") ||
		strings.Contains(low, "yue2") ||
		strings.Contains(low, "minimax-music")
}

// splitTTSSentences 按自然句界切分长文本并优先保持首句短小以压缩首包延迟（TTFA）。
// 对音乐生成模型、歌词结构标签（[verse]/[chorus]）及显式韵律停顿（[pause ...]）自动跳过切分保护原意。
func splitTTSSentences(text, modelName string, streamMode bool) []string {
	clean := strings.TrimSpace(text)
	if clean == "" {
		return nil
	}
	if isMusicGenerationModel(modelName) || musicOrProsodyTagRe.MatchString(clean) {
		return []string{clean}
	}
	totalRunes := utf8.RuneCountInString(clean)
	if !streamMode && totalRunes <= defaultTTSSplitThresholdRunes {
		return []string{clean}
	}
	if streamMode && totalRunes <= defaultTTSFirstChunkMaxRunes {
		return []string{clean}
	}

	var atomicSents []string
	var buf strings.Builder
	flushBuf := func() {
		s := strings.TrimSpace(buf.String())
		if s != "" {
			atomicSents = append(atomicSents, s)
		}
		buf.Reset()
	}
	runes := []rune(clean)
	for i, r := range runes {
		if r == '\r' {
			continue
		}
		if r == '\n' {
			flushBuf()
			continue
		}
		buf.WriteRune(r)
		isBreak := false
		switch r {
		case '。', '！', '？', '；', '!', '?', ';':
			isBreak = true
		case '.':
			// 保护小数点与缩写（如 3.14 / v2.2），仅在行尾或后接空白时断句
			if i+1 >= len(runes) || runes[i+1] == ' ' || runes[i+1] == '\t' || runes[i+1] == '\n' {
				isBreak = true
			}
		}
		if isBreak {
			flushBuf()
		}
	}
	flushBuf()

	if len(atomicSents) == 0 {
		return []string{clean}
	}

	// 将过长单句（无标点）再按逗号或硬字符界平滑折分
	var bounded []string
	for idx, sent := range atomicSents {
		maxLen := defaultTTSChunkMaxRunes
		if idx == 0 && streamMode {
			maxLen = defaultTTSFirstChunkMaxRunes
		}
		if utf8.RuneCountInString(sent) <= maxLen {
			bounded = append(bounded, sent)
			continue
		}
		bounded = append(bounded, splitLongClause(sent, maxLen)...)
	}

	// 合并过短的后续句子，保留首句短小（TTFA 优先）
	var chunks []string
	for _, seg := range bounded {
		if len(chunks) == 0 {
			chunks = append(chunks, seg)
			continue
		}
		if len(chunks) == 1 && streamMode {
			// 流式模式下首句独立尽快首包吐出，不再把第二句并入首句拖慢 TTFA
			chunks = append(chunks, seg)
			continue
		}
		last := chunks[len(chunks)-1]
		if utf8.RuneCountInString(last)+utf8.RuneCountInString(seg)+1 <= defaultTTSChunkMaxRunes {
			chunks[len(chunks)-1] = last + " " + seg
		} else {
			chunks = append(chunks, seg)
		}
	}
	return chunks
}

func splitLongClause(sent string, maxLen int) []string {
	if maxLen < 16 {
		maxLen = 16
	}
	runes := []rune(sent)
	var out []string
	for len(runes) > maxLen {
		cut := maxLen
		// 优先回退到最近的逗号/顿号/空格处断句，避免截断单词
		for j := maxLen; j >= maxLen/2; j-- {
			switch runes[j-1] {
			case '，', '、', ',', ' ', '：', ':':
				cut = j
				j = 0
			}
		}
		part := strings.TrimSpace(string(runes[:cut]))
		if part != "" {
			out = append(out, part)
		}
		runes = runes[cut:]
	}
	if rest := strings.TrimSpace(string(runes)); rest != "" {
		out = append(out, rest)
	}
	return out
}

type parsedWAVPCM struct {
	audioFormat   uint16
	numChannels   uint16
	sampleRate    uint32
	byteRate      uint32
	blockAlign    uint16
	bitsPerSample uint16
	pcm           []byte
}

func extractLinearWAVPCM(raw []byte) (parsedWAVPCM, bool) {
	if !validWAV(raw) || !bytes.Equal(raw[:4], []byte("RIFF")) || !bytes.Equal(raw[8:12], []byte("WAVE")) {
		return parsedWAVPCM{}, false
	}
	end := len(raw)
	if riffSize := binary.LittleEndian.Uint32(raw[4:8]); riffSize != 0 && riffSize != 0xffffffff {
		if riffSize < 4 || uint64(riffSize) > uint64(end-8) {
			return parsedWAVPCM{}, false
		}
		end = int(riffSize) + 8
	}
	var out parsedWAVPCM
	var gotFmt bool
	var dataChunks [][]byte
	var totalData int
	for pos := 12; pos < end; {
		if end-pos < 8 {
			return parsedWAVPCM{}, false
		}
		chunkID := string(raw[pos : pos+4])
		size := uint64(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		remaining := uint64(end - pos)
		if chunkID == "data" {
			switch {
			case size == 0xffffffff:
				size = remaining
			case size == 0 && !followsWAVChunk(raw[pos:end], binary.LittleEndian):
				size = remaining
			}
		}
		if size > remaining {
			return parsedWAVPCM{}, false
		}
		chunk := raw[pos : pos+int(size)]
		switch chunkID {
		case "fmt ":
			if gotFmt || len(chunk) < 16 {
				return parsedWAVPCM{}, false
			}
			out.audioFormat = binary.LittleEndian.Uint16(chunk[0:2])
			out.numChannels = binary.LittleEndian.Uint16(chunk[2:4])
			out.sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
			out.byteRate = binary.LittleEndian.Uint32(chunk[8:12])
			out.blockAlign = binary.LittleEndian.Uint16(chunk[12:14])
			out.bitsPerSample = binary.LittleEndian.Uint16(chunk[14:16])
			if out.audioFormat != 1 || out.numChannels == 0 || out.sampleRate == 0 || out.blockAlign == 0 {
				return parsedWAVPCM{}, false
			}
			gotFmt = true
		case "data":
			// #69：按容器原始顺序保留全部合法 data 块采样，绝不只保留最后一块。
			if len(chunk) > 0 {
				dataChunks = append(dataChunks, chunk)
				totalData += len(chunk)
			}
		}
		pos += int(size)
		if size%2 == 1 && pos < end {
			pos++
		}
	}
	if !gotFmt || totalData == 0 || uint64(totalData)%uint64(out.blockAlign) != 0 {
		return parsedWAVPCM{}, false
	}
	if len(dataChunks) == 1 {
		out.pcm = dataChunks[0]
	} else {
		merged := make([]byte, 0, totalData)
		for _, c := range dataChunks {
			if uint64(len(c))%uint64(out.blockAlign) != 0 {
				return parsedWAVPCM{}, false
			}
			merged = append(merged, c...)
		}
		out.pcm = merged
	}
	return out, true
}

func buildWAVHeader(meta parsedWAVPCM, dataSize uint32) []byte {
	hdr := make([]byte, 44)
	copy(hdr[0:4], "RIFF")
	riffSize := uint32(0xffffffff)
	if dataSize != 0xffffffff {
		riffSize = 36 + dataSize
	}
	binary.LittleEndian.PutUint32(hdr[4:8], riffSize)
	copy(hdr[8:12], "WAVE")
	copy(hdr[12:16], "fmt ")
	binary.LittleEndian.PutUint32(hdr[16:20], 16)
	binary.LittleEndian.PutUint16(hdr[20:22], meta.audioFormat)
	binary.LittleEndian.PutUint16(hdr[22:24], meta.numChannels)
	binary.LittleEndian.PutUint32(hdr[24:28], meta.sampleRate)
	binary.LittleEndian.PutUint32(hdr[28:32], meta.byteRate)
	binary.LittleEndian.PutUint16(hdr[32:34], meta.blockAlign)
	binary.LittleEndian.PutUint16(hdr[34:36], meta.bitsPerSample)
	copy(hdr[36:40], "data")
	binary.LittleEndian.PutUint32(hdr[40:44], dataSize)
	return hdr
}

// stitchWAVSegments 将多段同规格线性 PCM WAV 无损拼接为单个合法 RIFF WAV 文件。
func stitchWAVSegments(segments [][]byte) ([]byte, bool) {
	if len(segments) == 0 {
		return nil, false
	}
	if len(segments) == 1 {
		return segments[0], true
	}
	first, ok := extractLinearWAVPCM(segments[0])
	if !ok {
		return nil, false
	}
	totalPCM := len(first.pcm)
	parsed := make([]parsedWAVPCM, 0, len(segments))
	parsed = append(parsed, first)
	for _, seg := range segments[1:] {
		p, ok := extractLinearWAVPCM(seg)
		if !ok || p.sampleRate != first.sampleRate || p.numChannels != first.numChannels || p.bitsPerSample != first.bitsPerSample {
			return nil, false
		}
		parsed = append(parsed, p)
		totalPCM += len(p.pcm)
	}
	var out bytes.Buffer
	out.Grow(44 + totalPCM)
	out.Write(buildWAVHeader(first, uint32(totalPCM)))
	for _, p := range parsed {
		out.Write(p.pcm)
	}
	return out.Bytes(), true
}

func toStringOrEmpty(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	return ""
}

func isAudioStreamRequested(payload map[string]any, r *http.Request) bool {
	if v, ok := payload["stream"].(bool); ok && v {
		return true
	}
	if s, ok := payload["stream"].(string); ok && strings.EqualFold(strings.TrimSpace(s), "true") {
		return true
	}
	if r != nil && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "audio/pcm") {
		return true
	}
	return false
}

// isSGLangOmniSpeechTarget 判断目标语音部署是否走 SGLang Omni 后端：
// 覆盖全部 *_sglang_omni / sglang-omni 引擎与 drama-3 / zonos3 / ming-3.0-tts / fish s2-pro /
// voxcpm2 / qwen3-tts / cosyvoice3 / dots.tts 的 SGLang 路由；
// 同时严防将未声明 SGLang 引擎的原生单路档（如原生 VoxCPM2 / Qwen3-TTS / CosyVoice3）误判为 SGLang Omni。
func isSGLangOmniSpeechTarget(t RouteTarget) bool {
	if strings.EqualFold(strings.TrimSpace(t.AudioBackend), "sglang-omni") ||
		strings.EqualFold(strings.TrimSpace(t.EngineType), "sglang-omni") {
		return true
	}
	pk := strings.ToLower(strings.TrimSpace(t.PipelineKind))
	if strings.HasSuffix(pk, "_sglang_omni") || pk == "sglang_omni" || pk == "sglang-omni" {
		return true
	}
	switch pk {
	case "zonos3_mini", "ming3_tts", "fish_s2_pro":
		return true
	}
	low := strings.ToLower(strings.TrimSpace(t.ModelName))
	return strings.Contains(low, "drama-3") ||
		strings.Contains(low, "zonos3") ||
		strings.Contains(low, "ming-3.0-tts") ||
		strings.Contains(low, "fishaudio/s2-pro") ||
		strings.Contains(low, "fish-s2-pro") ||
		strings.Contains(low, "fish_s2_pro") ||
		strings.HasSuffix(low, "/s2-pro") ||
		low == "s2-pro" ||
		strings.Contains(low, "dots.tts")
}

// isSGLangOmniCloneCapable 判断 SGLang Omni 语音部署是否支持参考录音克隆（排除 Qwen3-TTS CustomVoice / VoiceDesign 等非克隆检查点）。
func isSGLangOmniCloneCapable(t RouteTarget) bool {
	if !isSGLangOmniSpeechTarget(t) {
		return false
	}
	low := strings.ToLower(strings.TrimSpace(t.ModelName))
	if strings.Contains(low, "customvoice") || strings.Contains(low, "voicedesign") {
		return false
	}
	return true
}

// supportsNativeAudioStreaming 判断目标语音部署是否支持原生字节级增量真流式：
// 覆盖 SGLang Omni 流式 TTS（voxcpm2 / qwen3-tts / zonos3 / ming-3.0-tts / fish-s2-pro / dots.tts-mf）
// 以及内置原生流式生成器 kokoro；
// 明确排除整句声码的 cosyvoice3、非流式后端（indextts / chatterbox / omnivoice / moss-tts / drama-3）与音乐模型。
func supportsNativeAudioStreaming(t RouteTarget) bool {
	if isMusicGenerationModel(t.ModelName) {
		return false
	}
	pk := strings.ToLower(strings.TrimSpace(t.PipelineKind))
	low := strings.ToLower(strings.TrimSpace(t.ModelName))
	// 明确排除整句声码或非增量流式模型
	if strings.Contains(pk, "cosyvoice3") || strings.Contains(low, "cosyvoice3") ||
		strings.Contains(pk, "indextts") || strings.Contains(low, "indextts") ||
		strings.Contains(pk, "chatterbox") || strings.Contains(low, "chatterbox") ||
		strings.Contains(pk, "omnivoice") || strings.Contains(low, "omnivoice") ||
		strings.Contains(pk, "moss_tts") || strings.Contains(low, "moss-tts") ||
		strings.Contains(pk, "drama3") || strings.Contains(low, "drama-3") {
		return false
	}
	// 内置原生生成器流式 Kokoro
	if pk == "kokoro" || strings.Contains(low, "kokoro") {
		return true
	}
	// SGLang Omni 流式 TTS（voxcpm2 / qwen3-tts / zonos3 / ming-3.0-tts / fish-s2-pro / dots.tts-mf）
	if isSGLangOmniSpeechTarget(t) {
		return true
	}
	return false
}

// resolveNativeAudioStreamFormat 将原生真流式请求的 response_format 规范化为 SGLang Omni 与内置流式支持的安全取值（"wav" 或 "pcm"）。
func resolveNativeAudioStreamFormat(payload map[string]any, r *http.Request) string {
	if r != nil && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "audio/pcm") {
		return "pcm"
	}
	if f, ok := payload["response_format"].(string); ok && strings.EqualFold(strings.TrimSpace(f), "pcm") {
		return "pcm"
	}
	return "wav"
}

// streamNativeAudioSpeech 实现真正的字节级增量语音流式透传（亚秒级首包）：
// 向原生支持增量流式的上游透传 "stream": true 与 "stream_format": "audio"（response_format 规范为 wav 或 pcm），
// 绝不整包缓冲响应体，边读上游音频分块边通过 http.Flusher 实时刷给客户端。
func (s *Service) streamNativeAudioSpeech(
	w http.ResponseWriter, r *http.Request, target RouteTarget, baseForward map[string]any,
	attemptTimeout time.Duration, coresident bool, started time.Time,
) (sent bool, streamErr error) {
	upCtx, cancel := context.WithTimeout(r.Context(), attemptTimeout)
	defer cancel()

	baseURL, err := s.resolveEndpoint(upCtx, target)
	if err != nil {
		return false, err
	}

	streamFmt := resolveNativeAudioStreamFormat(baseForward, r)
	reqPayload := cloneShallowMap(baseForward)
	reqPayload["stream"] = true
	reqPayload["stream_format"] = "audio"
	reqPayload["response_format"] = streamFmt

	bodyBytes, err := json.Marshal(reqPayload)
	if err != nil {
		return false, err
	}
	req, err := http.NewRequestWithContext(upCtx, http.MethodPost, baseURL+"/v1/audio/speech", bytes.NewReader(bodyBytes))
	if err != nil {
		return false, err
	}
	req.Header.Set("Content-Type", "application/json")
	if streamFmt == "pcm" {
		req.Header.Set("Accept", "audio/pcm")
	} else {
		req.Header.Set("Accept", "audio/wav")
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		return false, errors.New(formatUpstreamConnError("语音与音乐合成引擎", err))
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		rawErr, readErr := readBodyWithLimit(resp.Body, 4*1024*1024)
		if readErr != nil {
			return false, errors.New(formatUpstreamConnError("语音与音乐合成引擎", readErr))
		}
		return false, ClassifyUpstreamHTTPStatus("语音与音乐合成引擎", resp.StatusCode, rawErr)
	}

	rawCT := strings.TrimSpace(resp.Header.Get("Content-Type"))
	mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(rawCT, ";", 2)[0]))
	if isForbiddenMarkupMIME(mediaType) || strings.Contains(mediaType, "json") || mediaType == "text/event-stream" ||
		(mediaType != "" && !strings.HasPrefix(mediaType, "audio/") && mediaType != "application/octet-stream") {
		return false, &UpstreamStatusError{
			StatusCode:        http.StatusBadGateway,
			Message:           "上游流式语音响应类型异常，已中止透传",
			ErrorType:         "upstream_error",
			ErrorCode:         "invalid_upstream_response",
			ShouldTripCircuit: true,
		}
	}

	defer func() {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		if sent {
			status := "completed"
			if streamErr != nil {
				status = "interrupted"
			}
			w.Header().Set("X-Nexus-Audio-Stream-Status", status)
		}
	}()

	buf := make([]byte, 8192)
	var totalBytes int64
	for {
		n, readErr := resp.Body.Read(buf)
		if n > 0 {
			chunk := buf[:n]
			if !sent {
				trimmedHead := bytes.TrimSpace(chunk)
				if looksLikeExecutableMarkup(trimmedHead) || (len(trimmedHead) > 0 && trimmedHead[0] == '{' && json.Valid(trimmedHead)) {
					return false, &UpstreamStatusError{
						StatusCode:        http.StatusBadGateway,
						Message:           "上游流式语音返回了非音频数据，已中止透传",
						ErrorType:         "upstream_error",
						ErrorCode:         "invalid_upstream_response",
						ShouldTripCircuit: true,
					}
				}
				copyPassthroughHeaders(w.Header(), resp.Header)
				w.Header().Set("X-Content-Type-Options", "nosniff")
				w.Header().Set("X-Nexus-Node-Id", target.NodeID)
				w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
				w.Header().Set("X-Nexus-Audio-Stream", "1")
				w.Header().Set("X-Nexus-Audio-Stream-Mode", "native")
				w.Header().Set("X-Nexus-TTFA-Ms", strconv.FormatInt(max(int64(1), time.Since(started).Milliseconds()), 10))
				w.Header().Set("Trailer", "X-Nexus-Audio-Stream-Status")
				if coresident {
					w.Header().Set("X-Nexus-Audio-Coresident", "1")
				}
				outCT := rawCT
				if outCT == "" || mediaType == "application/octet-stream" {
					if streamFmt == "pcm" {
						outCT = "audio/pcm"
					} else {
						outCT = "audio/wav"
					}
				}
				w.Header().Set("Content-Type", outCT)
				w.WriteHeader(http.StatusOK)
				sent = true
			}
			totalBytes += int64(n)
			if totalBytes > maxAudioStreamResponseBytes {
				return sent, ErrResponseTooLarge
			}
			refreshStreamDeadline(w)
			written, writeErr := w.Write(chunk)
			if writeErr != nil {
				return sent, writeErr
			}
			if written != n {
				return sent, errors.New("流式语音分块写入不完整")
			}
			if flErr := flushStream(w); flErr != nil {
				return sent, flErr
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if !sent {
					return false, &UpstreamStatusError{
						StatusCode:        http.StatusBadGateway,
						Message:           "上游流式语音返回空音频流",
						ErrorType:         "upstream_error",
						ErrorCode:         "invalid_upstream_response",
						ShouldTripCircuit: true,
					}
				}
				return true, nil
			}
			return sent, errors.New(formatUpstreamConnError("语音与音乐合成引擎", readErr))
		}
	}
}

// streamSegmentedAudioSpeech 实现首包优先的语音流式边生成边播：首句合成完毕立刻刷出流式 WAV/PCM 首帧。
func (s *Service) streamSegmentedAudioSpeech(
	w http.ResponseWriter, r *http.Request, target RouteTarget, baseForward map[string]any, chunks []string,
	cloneVoice *resolvedVoice, attemptTimeout time.Duration, coresident bool, started time.Time,
) (sent bool, streamErr error) {
	rawPCMOnly := strings.Contains(strings.ToLower(r.Header.Get("Accept")), "audio/pcm")
	var firstMeta parsedWAVPCM
	delivered := 0
	// Trailers explicitly distinguish normal EOF and partial output without
	// corrupting the audio stream with a JSON error or replaying on a backup.
	defer func() {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		if sent {
			status := "completed"
			if streamErr != nil || delivered != len(chunks) {
				status = "interrupted"
			}
			w.Header().Set("X-Nexus-Audio-Stream-Status", status)
			w.Header().Set("X-Nexus-Audio-Delivered-Chunks", strconv.Itoa(delivered))
		}
	}()
	write := func(b []byte) error {
		refreshStreamDeadline(w)
		n, err := w.Write(b)
		if err == nil && n != len(b) {
			return errors.New("short audio stream write")
		}
		return err
	}
	for _, chunk := range chunks {
		if err := r.Context().Err(); err != nil {
			return sent, err
		}
		part := cloneShallowMap(baseForward)
		part["input"] = chunk
		delete(part, "stream")
		body, h, err := s.postJSONToTarget(r.Context(), target, "/v1/audio/speech", "Audio synthesis engine", part, attemptTimeout)
		if pushErr, retried := s.retryAfterLoraPush(r.Context(), err, cloneVoice, target); retried {
			if pushErr != nil {
				err = pushErr
			} else {
				body, h, err = s.postJSONToTarget(r.Context(), target, "/v1/audio/speech", "Audio synthesis engine", part, attemptTimeout)
			}
		}
		if err != nil {
			return sent, err
		}
		pcm, isWAV := extractLinearWAVPCM(body)
		if !sent {
			// If the runtime did not return an interoperable PCM WAV, never
			// stream only its first segment as a successful complete result.
			if !isWAV && (len(chunks) > 1 || rawPCMOnly) {
				return false, &UpstreamStatusError{StatusCode: http.StatusUnprocessableEntity, Message: "Segmented audio requires a compatible PCM WAV response", ErrorCode: "unsupported_audio_stream_format", ErrorType: "invalid_request_error"}
			}
			copyPassthroughHeaders(w.Header(), h)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Nexus-Node-Id", target.NodeID)
			w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
			w.Header().Set("X-Nexus-Audio-Stream", "1")
			w.Header().Set("X-Nexus-Audio-Stream-Mode", "segmented")
			w.Header().Set("X-Nexus-Audio-Chunks", strconv.Itoa(len(chunks)))
			w.Header().Set("X-Nexus-TTFA-Ms", strconv.FormatInt(max(int64(1), time.Since(started).Milliseconds()), 10))
			w.Header().Set("Trailer", "X-Nexus-Audio-Stream-Status, X-Nexus-Audio-Delivered-Chunks")
			if coresident {
				w.Header().Set("X-Nexus-Audio-Coresident", "1")
			}
			if isWAV {
				firstMeta = pcm
				if rawPCMOnly {
					w.Header().Set("Content-Type", fmt.Sprintf("audio/pcm;rate=%d;channels=%d", pcm.sampleRate, pcm.numChannels))
				} else {
					w.Header().Set("Content-Type", "audio/wav")
				}
			} else {
				ct := h.Get("Content-Type")
				if ct == "" {
					ct = "application/octet-stream"
				}
				w.Header().Set("Content-Type", ct)
			}
			w.WriteHeader(http.StatusOK)
			sent = true
			if isWAV && !rawPCMOnly {
				if err = write(buildWAVHeader(firstMeta, 0xffffffff)); err != nil {
					return sent, err
				}
			}
		} else if !isWAV || pcm.sampleRate != firstMeta.sampleRate || pcm.numChannels != firstMeta.numChannels ||
			pcm.bitsPerSample != firstMeta.bitsPerSample || pcm.audioFormat != firstMeta.audioFormat || pcm.blockAlign != firstMeta.blockAlign {
			return true, errors.New("Audio stream segment format changed; response interrupted")
		}
		if isWAV {
			err = write(pcm.pcm)
		} else {
			err = write(body)
		}
		if err != nil {
			return sent, err
		}
		delivered++
		if err = flushStream(w); err != nil {
			return sent, err
		}
	}
	if delivered != len(chunks) {
		return sent, errors.New("Audio stream incomplete")
	}
	return sent, nil
}
