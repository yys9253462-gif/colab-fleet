// 包 gateway 的语音流式边生成边播（首包优先）、长文本智能分句无损拼接、并发限流有界排队与 ASR/TTS 共卡调度护栏。
package gateway

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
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
	defaultAudioNodeMaxConcurrent = 4 // 单张 L4 默认总音频并发上限（估算护栏，防并发 OOM）
	defaultAudioCoresidentMax     = 2 // 检测到同卡同时跑 ASR+TTS 时的保守并发上限（防共卡激活显存翻倍）
	defaultAudioQueueLimit        = 16
	defaultTTSSplitThresholdRunes = 180
	defaultTTSFirstChunkMaxRunes  = 64
	defaultTTSChunkMaxRunes       = 160
)

var (
	musicOrProsodyTagRe = regexp.MustCompile(`(?i)\[(verse|chorus|bridge|intro|outro|pre-chorus|inst|instrumental|solo|pause\b[^\]]*)\]`)
	ErrAudioQueueFull   = errors.New("语音调度队列已满，请稍后重试")
)

type audioLaneWaiter struct {
	kind     string // "tts" | "asr"
	priority int    // 数值越大优先级越高（短 TTS 首包优先于长 ASR）
	ready    chan struct{}
}

type audioNodeSlot struct {
	active        int
	seenTTSAt     time.Time
	seenASRAt     time.Time
	activeTTS     int
	activeASR     int
	waiters       []*audioLaneWaiter
	maxConcurrent int
	coresidentMax int
	queueLimit    int
}

// audioScheduler 维护单卡/共卡音频调度护栏：
// 1) 有界并发与有界排队（队列满返回 ErrAudioQueueFull -> 429 + Retry-After）；
// 2) 自动感知同一物理节点近期同时承接 ASR 与 TTS 流量，收紧共卡并发上限防瞬时 OOM；
// 3) 共卡争用时优先放行 TTS 首包请求，防止长音频转写把实时语音播报饿死。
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
			maxConcurrent: a.maxConcurrent,
			coresidentMax: a.coresidentMax,
			queueLimit:    a.queueLimit,
		}
		a.nodes[key] = slot
	}
	return slot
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

func (a *audioScheduler) acquire(ctx context.Context, nodeID, kind string, priority int) (release func(), coresident bool, err error) {
	if a == nil {
		return func() {}, false, nil
	}
	now := time.Now()
	a.mu.Lock()
	slot := a.getOrCreateLocked(nodeID)
	if kind == "tts" {
		slot.seenTTSAt = now
	} else {
		slot.seenASRAt = now
	}
	coresident = slot.isCoresidentLocked(now)
	limit := slot.effectiveLimitLocked(now)
	if slot.active < limit && len(slot.waiters) == 0 {
		slot.active++
		if kind == "tts" {
			slot.activeTTS++
		} else {
			slot.activeASR++
		}
		a.mu.Unlock()
		return a.makeRelease(nodeID, kind), coresident, nil
	}
	if len(slot.waiters) >= slot.queueLimit {
		a.mu.Unlock()
		return nil, coresident, ErrAudioQueueFull
	}
	waiter := &audioLaneWaiter{kind: kind, priority: priority, ready: make(chan struct{})}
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
	a.mu.Unlock()

	select {
	case <-waiter.ready:
		a.mu.Lock()
		coresident = slot.isCoresidentLocked(time.Now())
		a.mu.Unlock()
		return a.makeRelease(nodeID, kind), coresident, nil
	case <-ctx.Done():
		a.mu.Lock()
		removed := false
		for idx, w := range slot.waiters {
			if w == waiter {
				slot.waiters = append(slot.waiters[:idx], slot.waiters[idx+1:]...)
				removed = true
				break
			}
		}
		a.mu.Unlock()
		if !removed {
			// 在取消竞态窗口内已被唤醒并计入 active，立刻归还槽位杜绝泄漏
			select {
			case <-waiter.ready:
				a.makeRelease(nodeID, kind)()
			default:
			}
		}
		return nil, coresident, ctx.Err()
	}
}

func (a *audioScheduler) makeRelease(nodeID, kind string) func() {
	var once sync.Once
	return func() {
		once.Do(func() {
			a.mu.Lock()
			defer a.mu.Unlock()
			slot := a.getOrCreateLocked(nodeID)
			if slot.active > 0 {
				slot.active--
			}
			if kind == "tts" && slot.activeTTS > 0 {
				slot.activeTTS--
			} else if kind != "tts" && slot.activeASR > 0 {
				slot.activeASR--
			}
			now := time.Now()
			limit := slot.effectiveLimitLocked(now)
			for slot.active < limit && len(slot.waiters) > 0 {
				next := slot.waiters[0]
				slot.waiters = slot.waiters[1:]
				slot.active++
				if next.kind == "tts" {
					slot.activeTTS++
				} else {
					slot.activeASR++
				}
				close(next.ready)
			}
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
	if len(raw) < 44 || !bytes.Equal(raw[:4], []byte("RIFF")) || !bytes.Equal(raw[8:12], []byte("WAVE")) {
		return parsedWAVPCM{}, false
	}
	var out parsedWAVPCM
	var gotFmt, gotData bool
	pos := 12
	for pos+8 <= len(raw) {
		chunkID := string(raw[pos : pos+4])
		chunkSize := int(binary.LittleEndian.Uint32(raw[pos+4 : pos+8]))
		pos += 8
		if chunkSize < 0 || pos+chunkSize > len(raw) {
			break
		}
		chunk := raw[pos : pos+chunkSize]
		switch chunkID {
		case "fmt ":
			if len(chunk) >= 16 {
				out.audioFormat = binary.LittleEndian.Uint16(chunk[0:2])
				out.numChannels = binary.LittleEndian.Uint16(chunk[2:4])
				out.sampleRate = binary.LittleEndian.Uint32(chunk[4:8])
				out.byteRate = binary.LittleEndian.Uint32(chunk[8:12])
				out.blockAlign = binary.LittleEndian.Uint16(chunk[12:14])
				out.bitsPerSample = binary.LittleEndian.Uint16(chunk[14:16])
				gotFmt = out.audioFormat == 1 && out.numChannels > 0 && out.sampleRate > 0
			}
		case "data":
			out.pcm = chunk
			gotData = true
		}
		pos += chunkSize
		if chunkSize%2 == 1 {
			pos++
		}
	}
	return out, gotFmt && gotData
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
