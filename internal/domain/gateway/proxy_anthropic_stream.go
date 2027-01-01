// 包 gateway 的 Anthropic /v1/messages 真流式 SSE 实时转译器与响应写出逻辑。
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
)

const (
	maxAnthropicQueuedToolArgBytes = 8 << 20
	maxZeroParamToolBufferBytes    = 16 << 10
	maxAnthropicPendingTextBytes   = 1 << 20
	maxAnthropicPendingTextChunks  = 1024
)

type anthropicPendingTextChunk struct {
	kind string
	body strings.Builder
}

// anthropicPendingTextQueue 暂存在未闭合工具块期间交错到达的思考/正文文本，防超 1 MiB 或 1024 段内存膨胀。
type anthropicPendingTextQueue struct {
	chunks      []*anthropicPendingTextChunk
	queuedBytes int
}

func (q *anthropicPendingTextQueue) queue(kind, text string) bool {
	if text == "" {
		return true
	}
	if q.queuedBytes+len(text) > maxAnthropicPendingTextBytes {
		return false
	}
	if len(q.chunks) == 0 || q.chunks[len(q.chunks)-1].kind != kind {
		if len(q.chunks) >= maxAnthropicPendingTextChunks {
			return false
		}
		q.chunks = append(q.chunks, &anthropicPendingTextChunk{kind: kind})
	}
	q.queuedBytes += len(text)
	q.chunks[len(q.chunks)-1].body.WriteString(text)
	return true
}

func (q *anthropicPendingTextQueue) flush(emitText func(kind, value string)) {
	for _, p := range q.chunks {
		emitText(p.kind, p.body.String())
	}
	q.chunks = nil
	q.queuedBytes = 0
}

// flushAnthropicStreamTail 负责克劳德流尾的标签扫描残余排空、工具块闭合与单活块收尾。
// 先闭合所有活跃及排队工具块并刷出暂存队列，再直接 emitText 输出扫描器残余并闭合末块：
// 既保持事件顺序不变、无工具时不拆碎已打开的文本块，又彻底绕开 1 MiB / 1024 段队列上限杜绝高水位静默丢字。
func flushAnthropicStreamTail(
	closeToolBlocks func(),
	closeSingleBlock func(),
	pending *anthropicPendingTextQueue,
	emitText func(kind, value string),
	remThink, remText string,
) {
	closeToolBlocks()
	pending.flush(emitText)
	emitText("thinking", remThink)
	emitText("text", remText)
	closeSingleBlock()
}

// anthropicStreamToolSlot 追踪流式阶段单个工具调用槽位的完整生命周期，支撑延迟开块、单活块串行闭合、白名单拦截与无参清洗。
type anthropicStreamToolSlot struct {
	slotKey                 int
	rawOAIIdx               int
	hasOAIIdx               bool
	rawID                   string
	cleanID                 string
	name                    string
	started                 bool
	closed                  bool
	dropped                 bool
	droppedForWhitelist     bool
	sealed                  bool
	seenDSML                bool
	strictZeroParamOverflow bool
	zeroParamEarlyClosed    bool
	blkIdx                  int
	emittedArg              bool
	pendingArg              strings.Builder
	progress                toolArgumentState
}

func extractAnthropicStreamToolIndex(tcm map[string]any) (int, bool) {
	return toIntIndex(tcm["index"])
}

func extractAnthropicStreamArgChunk(raw any) string {
	if raw == nil {
		return ""
	}
	if s, ok := raw.(string); ok {
		return s
	}
	b, err := marshalJSONNoEscape(raw)
	if err != nil {
		return ""
	}
	return string(b)
}

func cleanZeroParamStreamArgs(toolName, rawArgs string, schema map[string]any) string {
	trimmed := strings.TrimSpace(rawArgs)
	if trimmed == "" || hasDSMLTagText(trimmed) {
		return "{}"
	}
	parsed := normalizeAnthropicToolInputObject(trimmed)
	cleaned := sanitizeZeroParamToolInput(toolName, parsed, schema)
	if len(cleaned) == 0 {
		return "{}"
	}
	b, err := marshalJSONNoEscape(cleaned)
	if err != nil || len(b) == 0 || string(b) == "null" {
		return "{}"
	}
	return string(b)
}

// forwardAnthropicStream 保留既有 10 参数签名供历史调用方与单测复用，内部委派至带工具元数据的流式转译实现。
func (s *Service) forwardAnthropicStream(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy, modelName string,
	oaiPayload map[string]any,
	headerTimeout time.Duration,
	idleTimeout time.Duration,
	started time.Time,
) (bool, error) {
	return s.forwardAnthropicStreamWithHooks(w, r, key, target, strategy, modelName, oaiPayload, anthropicTranslationResult{}, headerTimeout, idleTimeout, started, nil)
}

// forwardAnthropicStreamWithMeta 保留既有 11 参数签名兼容调用方，内部委派至带钩子版本。
func (s *Service) forwardAnthropicStreamWithMeta(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy, modelName string,
	oaiPayload map[string]any,
	meta anthropicTranslationResult,
	headerTimeout time.Duration,
	idleTimeout time.Duration,
	started time.Time,
) (bool, error) {
	return s.forwardAnthropicStreamWithHooks(w, r, key, target, strategy, modelName, oaiPayload, meta, headerTimeout, idleTimeout, started, nil)
}

// forwardAnthropicStreamWithHooks 真流式读取上游 OpenAI SSE 并实时边收边转译刷出 Anthropic 事件流。
// 仅建连与响应头受 headerTimeout 约束，流式读阶段改由逐帧空闲超时 watchdog 护航，避免长思考被总超时误杀。
func (s *Service) forwardAnthropicStreamWithHooks(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy, modelName string,
	oaiPayload map[string]any,
	meta anthropicTranslationResult,
	headerTimeout time.Duration,
	idleTimeout time.Duration,
	started time.Time,
	onBeforeLog func(),
) (bool, error) {
	return s.forwardAnthropicStreamWithCallbacks(w, r, key, target, strategy, modelName, oaiPayload, meta, headerTimeout, idleTimeout, started, onBeforeLog, nil)
}

func (s *Service) forwardAnthropicStreamWithCallbacks(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy, modelName string,
	oaiPayload map[string]any,
	meta anthropicTranslationResult,
	headerTimeout time.Duration,
	idleTimeout time.Duration,
	started time.Time,
	onBeforeLog func(),
	onStreamHealthy func(),
) (bool, error) {
	resp, cancelStream, err := s.openUpstreamStream(r.Context(), headerTimeout, func(upCtx context.Context) (*http.Request, error) {
		return s.buildChatUpstreamRequest(upCtx, target, oaiPayload)
	})
	if err != nil {
		return false, err
	}
	defer cancelStream()
	defer resp.Body.Close()

	errReadTimeout := streamPreHeaderErrorReadTimeout(headerTimeout, idleTimeout)
	if resp.StatusCode >= 400 {
		return false, readStreamUpstreamError("Anthropic 流式转译上游", resp, cancelStream, errReadTimeout)
	}
	if err := validateStreamTypeWithTimeout(resp, cancelStream, errReadTimeout); err != nil {
		return false, err
	}

	mode := string(s.RuntimeMode(r.Context()))
	defer http.NewResponseController(w).SetWriteDeadline(time.Time{})

	// 进入逐帧空闲超时保护与 B05-F-07 僵尸流双防线：仅有效非空 data: 帧允许喂狗，且受单流绝对总时长硬顶约束；
	// 在读到首个有效内容/工具/结束帧之前延迟下发 HTTP 200 与 message_start，打通首帧前 500 错帧与断流无缝故障转移。
	watchdog := newStreamIdleWatchdog(cancelStream, idleTimeout)
	defer watchdog.Stop()
	noDataLimit := s.effectiveStreamNoDataTimeout(idleTimeout)
	maxStreamDur := s.effectiveStreamMaxDuration(idleTimeout)
	var totalTimedOut atomic.Bool
	var maxTimer *time.Timer
	if maxStreamDur > 0 {
		maxTimer = time.AfterFunc(maxStreamDur, func() {
			totalTimedOut.Store(true)
			cancelStream()
		})
		defer maxTimer.Stop()
	}
	lastDataAt := time.Now()
	onLineProgress := func() {
		if noDataLimit <= 0 || time.Since(lastDataAt) <= noDataLimit {
			watchdog.Reset()
		}
	}

	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	promptTok := estimateChatPromptTokens(oaiPayload)
	compTok := 0
	frameSeq := 0
	usageTracker := newStreamUsageTracker(promptTok)
	accRunes := 0

	headerSent := false
	writeFailed := false
	writeSSEEvent := func(eventName string, data map[string]any) bool {
		if writeFailed {
			return false
		}
		b, _ := marshalJSONNoEscape(data)
		var buf bytes.Buffer
		buf.WriteString("event: " + eventName + "\n")
		buf.WriteString("data: " + string(b) + "\n\n")
		refreshStreamDeadline(w)
		if _, wErr := w.Write(buf.Bytes()); wErr != nil {
			writeFailed = true
			cancelStream()
			return false
		}
		if flushStream(w) != nil {
			writeFailed = true
			cancelStream()
			return false
		}
		return true
	}
	ensureStarted := func() bool {
		if headerSent {
			return !writeFailed
		}
		setSSEHeaders(w)
		setGatewayAttemptHeaders(w, target.NodeID, mode)
		refreshStreamDeadline(w)
		w.WriteHeader(http.StatusOK)
		headerSent = true
		startPrompt, _, startCache := usageTracker.resolveWithCache(oaiPayload, 0)
		ok := writeSSEEvent("message_start", map[string]any{
			"type": "message_start",
			"message": map[string]any{
				"id": msgID, "type": "message", "role": "assistant", "model": modelName,
				"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
				"usage": buildAnthropicUsageMap(startPrompt, 0, startCache),
			},
		})
		if ok && onStreamHealthy != nil {
			onStreamHealthy()
		}
		return ok
	}
	emit := func(eventName string, data map[string]any) bool {
		if writeFailed {
			return false
		}
		if !ensureStarted() {
			return false
		}
		return writeSSEEvent(eventName, data)
	}

	nextBlockIdx := 0
	openKind := ""
	openSingleIdx := -1

	// 严格单活块工具状态机：任意时刻客户端最多仅有一个未闭合内容块，
	// 主工具实时零延迟透传，并发交错的次级工具暂存并在主块闭合后顺序刷出。
	toolSlots := make([]*anthropicStreamToolSlot, 0)
	oaiIdxToSlot := make(map[int]*anthropicStreamToolSlot)
	rawIDToSlot := make(map[string]*anthropicStreamToolSlot)
	closedToolIDs := make(map[string]*anthropicStreamToolSlot)
	closedOAIIdxSlots := make(map[int]*anthropicStreamToolSlot)
	usedCleanIDs := make(map[string]struct{})
	var activeToolSlot *anthropicStreamToolSlot
	var lastToolSlot *anthropicStreamToolSlot
	var droppedWhitelistSlots []*anthropicStreamToolSlot
	firstUnclosedIdx := 0
	nextSlotKey := 0
	queuedToolArgBytes := 0
	emittedToolUse := false
	completedToolUseCount := 0
	hasTruncatedToolUse := false
	hasMalformedToolUse := false

	effectiveAllowedToolNames := meta.allowedToolNames
	if meta.toolChoiceMode == "named" && strings.TrimSpace(meta.forcedToolName) != "" {
		effectiveAllowedToolNames = map[string]struct{}{strings.TrimSpace(meta.forcedToolName): {}}
	}

	isToolNameAllowed := func(name string) bool {
		if meta.forbidAllTools {
			return false
		}
		if meta.toolChoiceMode == "named" && strings.TrimSpace(meta.forcedToolName) != "" {
			return name == strings.TrimSpace(meta.forcedToolName)
		}
		if len(meta.allowedToolNames) == 0 {
			return true
		}
		_, allowed := meta.allowedToolNames[name]
		return allowed
	}

	isCompleteAllowedToolName := func(name string) bool {
		return name != "" && len(effectiveAllowedToolNames) > 0 && isToolNameAllowed(name)
	}

	hasAllowedToolNamePrefix := func(prefix string) bool {
		if prefix == "" || len(effectiveAllowedToolNames) == 0 {
			return false
		}
		for allowed := range effectiveAllowedToolNames {
			if strings.HasPrefix(allowed, prefix) {
				return true
			}
		}
		return false
	}

	isZeroParamTool := func(name string) bool {
		if len(meta.zeroParamTools) == 0 {
			return false
		}
		_, ok := meta.zeroParamTools[name]
		return ok
	}

	isStrictZeroParamTool := func(name string) bool {
		if !isZeroParamTool(name) || meta.toolSchemas == nil {
			return false
		}
		return schemaForbidsAdditionalProperties(meta.toolSchemas[name])
	}

	discardToolSlot := func(slot *anthropicStreamToolSlot) {
		if slot == nil || slot.closed {
			return
		}
		slot.closed = true
		slot.dropped = true
		if slot.pendingArg.Len() > 0 {
			queuedToolArgBytes = max(0, queuedToolArgBytes-slot.pendingArg.Len())
			slot.pendingArg.Reset()
		}
		if slot.rawID != "" {
			closedToolIDs[slot.rawID] = slot
		}
		if activeToolSlot == slot {
			activeToolSlot = nil
		}
	}

	// discardWhitelistToolSlot 在白名单过滤提前丢弃槽位时留存追踪句柄，
	// 以便继续观察其后续参数分片并在流尾遇 length 截断时准确决定是否置 hasTruncatedToolUse；同时周期压缩已完成项防切片膨胀。
	discardWhitelistToolSlot := func(slot *anthropicStreamToolSlot) {
		if slot == nil || slot.closed {
			return
		}
		if !meta.forbidAllTools && !(meta.disableParallel && emittedToolUse && !slot.started) {
			slot.droppedForWhitelist = true
			if !slot.progress.complete() {
				if len(droppedWhitelistSlots) >= 64 {
					kept := droppedWhitelistSlots[:0]
					for _, prev := range droppedWhitelistSlots {
						if !prev.progress.complete() {
							kept = append(kept, prev)
						}
					}
					droppedWhitelistSlots = kept
				}
				if len(droppedWhitelistSlots) < maxStreamToolSlots {
					droppedWhitelistSlots = append(droppedWhitelistSlots, slot)
				}
			}
		}
		discardToolSlot(slot)
	}

	closeSingleBlock := func() {
		if openKind != "" && openSingleIdx >= 0 {
			if openKind == "thinking" {
				// 闭合思考块前补发一帧 signature_delta，对齐官方 Anthropic 思考块事件契约。
				emit("content_block_delta", map[string]any{
					"type":  "content_block_delta",
					"index": openSingleIdx,
					"delta": map[string]any{"type": "signature_delta", "signature": ""},
				})
			}
			emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": openSingleIdx})
			openKind = ""
			openSingleIdx = -1
		}
	}

	emitToolArgDelta := func(slot *anthropicStreamToolSlot, chunk string) {
		if chunk == "" {
			return
		}
		slot.emittedArg = true
		if nRunes := utf8.RuneCountInString(chunk); nRunes > 0 {
			accRunes += nRunes
			usageTracker.markOutput(frameSeq)
		}
		emit("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": slot.blkIdx,
			"delta": map[string]any{"type": "input_json_delta", "partial_json": chunk},
		})
	}

	startToolSlot := func(slot *anthropicStreamToolSlot) {
		if slot.started || slot.closed || slot.name == "" {
			return
		}
		if !isToolNameAllowed(slot.name) || (meta.disableParallel && emittedToolUse) {
			if !isToolNameAllowed(slot.name) && !(meta.disableParallel && emittedToolUse) {
				discardWhitelistToolSlot(slot)
			} else {
				discardToolSlot(slot)
			}
			return
		}
		closeSingleBlock()
		slot.blkIdx = nextBlockIdx
		nextBlockIdx++
		slot.started = true
		slot.cleanID = sanitizeAnthropicToolID(slot.rawID, usedCleanIDs)
		emittedToolUse = true
		if meta.disableParallel {
			// 禁用并行工具下首个合法工具一经开块，立即清理其余未开块槽位并回收暂存缓冲，
			// 避免残留残缺次槽位阻断后续正文流式刷出。
			for _, other := range toolSlots {
				if other != slot && !other.closed {
					discardToolSlot(other)
				}
			}
		}
		if nRunes := utf8.RuneCountInString(slot.name); nRunes > 0 {
			accRunes += nRunes
			usageTracker.markOutput(frameSeq)
		}
		emit("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": slot.blkIdx,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    slot.cleanID,
				"name":  slot.name,
				"input": map[string]any{},
			},
		})
		activeToolSlot = slot
		if slot.pendingArg.Len() > 0 {
			queued := slot.pendingArg.String()
			queuedToolArgBytes = max(0, queuedToolArgBytes-len(queued))
			slot.pendingArg.Reset()
			emitToolArgDelta(slot, queued)
		}
	}

	finishToolSlot := func(slot *anthropicStreamToolSlot, truncatedByLength bool) {
		if slot == nil || slot.closed {
			return
		}
		if slot.name == "" || !isToolNameAllowed(slot.name) || (meta.disableParallel && emittedToolUse && !slot.started) {
			if truncatedByLength && !meta.forbidAllTools && !(meta.disableParallel && emittedToolUse && !slot.started) {
				// length 截断时，后续工具在函数名阶段（空名或未完整闭合/空参的半截名）被截断必须置截断标记保留 stop_reason="max_tokens"。
				if slot.name == "" || (!slot.progress.complete() && !isToolNameAllowed(slot.name)) {
					hasTruncatedToolUse = true
				}
			}
			if !meta.forbidAllTools && !(meta.disableParallel && emittedToolUse && !slot.started) && (slot.name == "" || !isToolNameAllowed(slot.name)) {
				discardWhitelistToolSlot(slot)
			} else {
				discardToolSlot(slot)
			}
			return
		}
		slotComplete := slot.progress.complete()
		var schema map[string]any
		if meta.toolSchemas != nil {
			schema = meta.toolSchemas[slot.name]
		}
		requiredFields := collectSchemaRequiredFields(schema, 0)
		missingRequired := len(requiredFields) > 0 && (!slotComplete || len(slot.progress.missingRequiredKeys(requiredFields)) > 0)
		zeroCompat := !truncatedByLength && isZeroParamTool(slot.name) && len(requiredFields) == 0

		// 若因 length 截断结束：未开块且参数为空/未闭合/缺必填字段的残缺工具直接丢弃并记录截断标记，严禁伪造 "{}" 或误判为完整 tool_use。
		if truncatedByLength && !slot.started && (!slotComplete || missingRequired) {
			hasTruncatedToolUse = true
			discardToolSlot(slot)
			return
		}
		// 普通结束（如 finish_reason=tool_calls / stop）时统一校验 JSON 完整性与必填参数：
		// 仅零参工具或无必填字段且上游未输出非空残串时允许空对象 {}；非法 JSON 或缺失 required 参数绝不伪造 {} 或标为可执行 tool_use。
		if !truncatedByLength && !zeroCompat {
			emptyNoRequired := !slot.progress.hasContent && !slot.emittedArg && len(requiredFields) == 0
			if !emptyNoRequired && (!slotComplete || missingRequired) {
				hasMalformedToolUse = true
				if !slot.started {
					discardToolSlot(slot)
					return
				}
				emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": slot.blkIdx})
				slot.closed = true
				if slot.rawID != "" {
					closedToolIDs[slot.rawID] = slot
				}
				if slot.hasOAIIdx {
					closedOAIIdxSlots[slot.rawOAIIdx] = slot
				}
				if activeToolSlot == slot {
					activeToolSlot = nil
				}
				return
			}
		}
		if !slot.started {
			if isZeroParamTool(slot.name) {
				rawArgs := slot.pendingArg.String()
				if len(rawArgs) > 0 {
					queuedToolArgBytes = max(0, queuedToolArgBytes-len(rawArgs))
					slot.pendingArg.Reset()
				}
				cleanJSON := "{}"
				if !slot.strictZeroParamOverflow {
					cleanJSON = cleanZeroParamStreamArgs(slot.name, rawArgs, schema)
				}
				startToolSlot(slot)
				if !slot.started {
					return
				}
				emitToolArgDelta(slot, cleanJSON)
			} else {
				startToolSlot(slot)
				if !slot.started {
					return
				}
			}
		}

		if truncatedByLength {
			// 已开块但遇 length 截断时绝不补发 "{}"，仅当已发出完整闭合 JSON 对象且必填字段齐全才计为可执行工具调用；
			// 任一已开块工具参数残缺时必须标记截断，保证响应保留 stop_reason="max_tokens"。
			if slot.emittedArg && slotComplete && !missingRequired {
				completedToolUseCount++
			} else {
				hasTruncatedToolUse = true
			}
		} else {
			if !slot.emittedArg {
				// 仅在无必填字段的零参/空参工具正常结束时补发合法空 JSON 对象分片，防止客户端拼接空串解析报错。
				emitToolArgDelta(slot, "{}")
			}
			completedToolUseCount++
		}

		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": slot.blkIdx})
		slot.closed = true
		if isZeroParamTool(slot.name) && !slot.progress.hasContent {
			slot.zeroParamEarlyClosed = true
		}
		if slot.rawID != "" {
			closedToolIDs[slot.rawID] = slot
		}
		if slot.hasOAIIdx {
			closedOAIIdxSlots[slot.rawOAIIdx] = slot
		}
		if activeToolSlot == slot {
			activeToolSlot = nil
		}
	}

	firstUnclosedToolSlot := func() *anthropicStreamToolSlot {
		for firstUnclosedIdx < len(toolSlots) && toolSlots[firstUnclosedIdx].closed {
			firstUnclosedIdx++
		}
		if firstUnclosedIdx < len(toolSlots) {
			return toolSlots[firstUnclosedIdx]
		}
		return nil
	}

	hasOpenTools := func() bool {
		return firstUnclosedToolSlot() != nil
	}

	allOpenToolsReadyForText := func() bool {
		seen := false
		for i := firstUnclosedIdx; i < len(toolSlots); i++ {
			sl := toolSlots[i]
			if sl.closed {
				continue
			}
			seen = true
			if sl.sealed {
				continue
			}
			if sl.name != "" && !sl.started && isZeroParamTool(sl.name) && !sl.progress.hasContent {
				continue
			}
			if sl.name == "" || !sl.progress.complete() {
				return false
			}
		}
		return seen
	}

	prunePendingInvalidToolSlots := func(exclude *anthropicStreamToolSlot) {
		for i := firstUnclosedIdx; i < len(toolSlots); i++ {
			sl := toolSlots[i]
			if sl == exclude || sl.closed || sl.started {
				continue
			}
			if sl.name != "" && !isToolNameAllowed(sl.name) {
				discardWhitelistToolSlot(sl)
			}
		}
	}

	closeToolBlocksWithLength := func(truncatedByLength bool) {
		if activeToolSlot != nil {
			finishToolSlot(activeToolSlot, truncatedByLength)
		}
		for i := firstUnclosedIdx; i < len(toolSlots); i++ {
			sl := toolSlots[i]
			if !sl.closed {
				finishToolSlot(sl, truncatedByLength)
			}
		}
		if truncatedByLength {
			for _, sl := range droppedWhitelistSlots {
				if !sl.progress.complete() {
					hasTruncatedToolUse = true
					break
				}
			}
		}
		toolSlots = toolSlots[:0]
		firstUnclosedIdx = 0
		clear(oaiIdxToSlot)
		clear(rawIDToSlot)
		activeToolSlot = nil
		lastToolSlot = nil
		queuedToolArgBytes = 0
	}

	closeToolBlocks := func() {
		closeToolBlocksWithLength(false)
	}

	closeOpenBlockWithLength := func(truncatedByLength bool) {
		closeSingleBlock()
		closeToolBlocksWithLength(truncatedByLength)
	}

	closeOpenBlock := func() {
		closeOpenBlockWithLength(false)
	}

	emitText := func(kind, value string) {
		if value == "" {
			return
		}
		if openKind != kind {
			closeOpenBlock()
			openKind = kind
			openSingleIdx = nextBlockIdx
			nextBlockIdx++
			blockObj := map[string]any{"type": kind, kind: ""}
			if kind == "thinking" {
				blockObj["signature"] = ""
			}
			emit("content_block_start", map[string]any{"type": "content_block_start", "index": openSingleIdx, "content_block": blockObj})
		}
		if nRunes := utf8.RuneCountInString(value); nRunes > 0 {
			accRunes += nRunes
			usageTracker.markOutput(frameSeq)
		}
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": openSingleIdx, "delta": map[string]any{"type": kind + "_delta", kind: value}})
	}

	var pendingQueue anthropicPendingTextQueue
	queueText := pendingQueue.queue
	flushPending := func() {
		pendingQueue.flush(emitText)
	}

	handleToolDelta := func(tcm map[string]any) bool {
		if meta.forbidAllTools {
			// 禁止全部工具时在入口即丢弃所有工具分片（含空参头帧），避免残留未闭合槽位阻塞正文真流式输出。
			return true
		}
		fn, _ := tcm["function"].(map[string]any)
		tcID := strings.TrimSpace(anthropicStringField(tcm, "id"))
		tcName := anthropicStringField(fn, "name")
		trimmedName := strings.TrimSpace(tcName)
		argChunk := extractAnthropicStreamArgChunk(fn["arguments"])
		if tcID == "" && trimmedName == "" && argChunk == "" {
			return true
		}
		// 已闭合的工具编号若被上游在尾帧重发同槽空/空白参数头信息，或提前闭合零参槽后补发延迟 "{}"，
		// 直接忽略，杜绝生成同编号幽灵重复块或空名僵尸槽。
		rawIdx, hasIdx := extractAnthropicStreamToolIndex(tcm)
		trimmedArg := strings.TrimSpace(argChunk)
		if tcID != "" {
			if closedSlot := closedToolIDs[tcID]; closedSlot != nil {
				sameIdx := !hasIdx || !closedSlot.hasOAIIdx || closedSlot.rawOAIIdx == rawIdx
				sameName := trimmedName == "" || closedSlot.name == "" || trimmedName == closedSlot.name
				if sameIdx && sameName {
					if closedSlot.dropped {
						if closedSlot.droppedForWhitelist && argChunk != "" {
							closedSlot.progress.add(argChunk)
						}
						return true
					}
					if trimmedArg == "" || (closedSlot.zeroParamEarlyClosed && trimmedArg == "{}") {
						if trimmedArg == "{}" {
							closedSlot.zeroParamEarlyClosed = false
						}
						return true
					}
					if !strings.HasPrefix(trimmedArg, "{") {
						return true
					}
				}
			}
		}
		if hasIdx && oaiIdxToSlot[rawIdx] == nil {
			if closedSlot := closedOAIIdxSlots[rawIdx]; closedSlot != nil {
				sameID := tcID == "" || closedSlot.rawID == "" || tcID == closedSlot.rawID
				sameName := trimmedName == "" || closedSlot.name == "" || trimmedName == closedSlot.name
				if sameID && sameName {
					if closedSlot.dropped {
						if closedSlot.droppedForWhitelist && argChunk != "" {
							closedSlot.progress.add(argChunk)
						}
						return true
					}
					if trimmedArg == "" || (closedSlot.zeroParamEarlyClosed && trimmedArg == "{}") {
						if trimmedArg == "{}" {
							closedSlot.zeroParamEarlyClosed = false
						}
						return true
					}
					if trimmedName == "" && !strings.HasPrefix(trimmedArg, "{") {
						return true
					}
				}
			}
		}

		conflictsWithExisting := func(existing *anthropicStreamToolSlot, checkIdx bool) bool {
			if existing == nil {
				return false
			}
			if checkIdx && hasIdx && existing.hasOAIIdx && existing.rawOAIIdx != rawIdx {
				return true
			}
			canConcat := !existing.started && !existing.closed && !existing.dropped &&
				existing.name != "" && trimmedName != "" &&
				!existing.progress.hasContent &&
				(tcID == "" || existing.rawID == "" || tcID == existing.rawID) &&
				len(meta.allowedToolNames) > 0 && !isCompleteAllowedToolName(existing.name) &&
				hasAllowedToolNamePrefix(strings.TrimSpace(existing.name+tcName))
			if trimmedName != "" && existing.name != "" && trimmedName != existing.name && !canConcat {
				return true
			}
			if existing.progress.complete() && strings.HasPrefix(trimmedArg, "{") {
				return true
			}
			return false
		}

		var slot *anthropicStreamToolSlot
		if tcID != "" {
			if existing := rawIDToSlot[tcID]; existing != nil {
				if !conflictsWithExisting(existing, true) {
					if existing.dropped {
						if existing.droppedForWhitelist && argChunk != "" {
							existing.progress.add(argChunk)
						}
						return true
					}
					if existing.closed {
						// 命中已闭合槽位的非冲突同槽尾帧（空参/空白/重复头/尾噪）直接忽略，严禁跌落建新幽灵块。
						return true
					}
					slot = existing
				} else if !hasIdx && !existing.closed && !existing.dropped {
					existing.sealed = true
				}
			}
		}
		if slot == nil && hasIdx {
			if existing := oaiIdxToSlot[rawIdx]; existing != nil {
				// 识别常见开源后端「新工具复用 index: 0 但换新 id、无 id/重复静态 id 换新 name 或旧参闭合后带新参」，自动拆新槽位。
				reusedByNewID := tcID != "" && existing.rawID != "" && existing.rawID != tcID
				if !reusedByNewID && !conflictsWithExisting(existing, false) {
					if existing.dropped {
						if existing.droppedForWhitelist && argChunk != "" {
							existing.progress.add(argChunk)
						}
						return true
					}
					if existing.closed {
						return true
					}
					slot = existing
				} else if !existing.closed && !existing.dropped && (existing.rawID == "" || existing.rawID == tcID) {
					// 同索引被新工具覆写，旧槽不再接收后续分片，标记封口以立即闭合补 "{}" 并释放单活块队列。
					existing.sealed = true
				}
			}
		}
		if slot == nil && !hasIdx && tcID == "" {
			if lastToolSlot != nil {
				canConcatFragment := !lastToolSlot.started && !lastToolSlot.closed && !lastToolSlot.dropped &&
					lastToolSlot.name != "" && trimmedName != "" &&
					!lastToolSlot.progress.hasContent &&
					len(meta.allowedToolNames) > 0 && !isCompleteAllowedToolName(lastToolSlot.name) &&
					hasAllowedToolNamePrefix(strings.TrimSpace(lastToolSlot.name+tcName))
				belongsToLast := trimmedName == "" ||
					lastToolSlot.name == "" ||
					(trimmedName == lastToolSlot.name && (!lastToolSlot.progress.complete() || !strings.HasPrefix(trimmedArg, "{"))) ||
					canConcatFragment
				if belongsToLast {
					if lastToolSlot.dropped {
						if lastToolSlot.droppedForWhitelist && argChunk != "" {
							lastToolSlot.progress.add(argChunk)
						}
						return true
					}
					if lastToolSlot.closed {
						return true
					}
					slot = lastToolSlot
				} else if !lastToolSlot.closed && !lastToolSlot.dropped && lastToolSlot.rawID == "" {
					lastToolSlot.sealed = true
				}
			} else if trimmedName == "" {
				// 缺少槽位归属且无函数名的孤立残片直接忽略，避免开出空名工具块。
				return true
			}
		}
		if slot == nil && trimmedName == "" && tcID == "" {
			// 无槽位归属且无编号、无函数名的迟到参数残片直接忽略，避免产生永久卡住正文流的空名僵尸槽。
			return true
		}
		if slot == nil {
			if nextSlotKey >= maxStreamToolSlots {
				return false
			}
			slot = &anthropicStreamToolSlot{
				slotKey:   nextSlotKey,
				rawOAIIdx: rawIdx,
				hasOAIIdx: hasIdx,
				blkIdx:    -1,
			}
			nextSlotKey++
			toolSlots = append(toolSlots, slot)
			if hasIdx {
				oaiIdxToSlot[rawIdx] = slot
			}
		}

		if tcID != "" && slot.rawID == "" {
			slot.rawID = tcID
			if prev := rawIDToSlot[tcID]; prev == nil || prev.closed || prev.dropped || prev.sealed || !hasIdx || (prev.hasOAIIdx && prev.rawOAIIdx == rawIdx) {
				rawIDToSlot[tcID] = slot
			}
		}
		if trimmedName != "" && !slot.started {
			if slot.name == "" {
				slot.name = trimmedName
			} else if !slot.progress.hasContent &&
				(tcID == "" || slot.rawID == "" || tcID == slot.rawID) &&
				len(meta.allowedToolNames) > 0 && !isCompleteAllowedToolName(slot.name) &&
				hasAllowedToolNamePrefix(strings.TrimSpace(slot.name+tcName)) {
				// 兼容流式解析器把函数名拆成多帧透出（含连续相同首分片），同时禁止向已完整命中白名单的旧名或非前缀异名误拼接。
				slot.name = strings.TrimSpace(slot.name + tcName)
			}
		}
		lastToolSlot = slot

		// 切换到其他槽位时，清理此前遗留的未开块白名单外头帧（含半截前缀）防后续卡队。
		prunePendingInvalidToolSlots(slot)

		// 切到非队首槽位前，若队首已封口或为已收齐参数的零参工具，立刻闭合队首释放单活块队列。
		for {
			head := firstUnclosedToolSlot()
			if head == nil || head == slot {
				break
			}
			canCloseHead := (head.sealed && (activeToolSlot == nil || activeToolSlot == head)) ||
				(head.name != "" && isZeroParamTool(head.name) && head.progress.complete() && (activeToolSlot == nil || activeToolSlot == head))
			if !canCloseHead {
				break
			}
			finishToolSlot(head, false)
			if slot.dropped {
				return true
			}
		}

		// 首个合法工具一旦开块，只接收它的后续分片。未开块就被过滤的工具不占名额。
		if meta.disableParallel && emittedToolUse && !slot.started {
			discardToolSlot(slot)
			return true
		}

		if argChunk != "" {
			if slot.progress.complete() && trimmedArg != "" && !strings.HasPrefix(trimmedArg, "{") {
				return true
			}
			slot.progress.add(argChunk)
		}

		// 函数名已定型（收到非空白参数分片，或非任何白名单工具的前缀）时立刻校验白名单；未声明的幽灵/截断工具静默丢弃不阻塞后续文本，
		// 但留存白名单丢弃句柄并持续追踪参数闭合度，以便流尾遇 length 截断时保留 max_tokens；纯空白分片不提前误杀前缀分片函数名。
		if slot.name != "" && !slot.started && !isToolNameAllowed(slot.name) {
			if slot.progress.hasContent || !hasAllowedToolNamePrefix(slot.name) {
				discardWhitelistToolSlot(slot)
				return true
			}
		}

		// 若当前活跃工具块已收齐完整 JSON 对象且此刻切换到其他槽位，立刻闭合旧活块以推进单活块队列。
		if activeToolSlot != nil && activeToolSlot != slot && activeToolSlot.progress.complete() {
			finishToolSlot(activeToolSlot, false)
		}

		// 增量检测零参槽是否出现 DSML 内部标记（仅扫新分片与 32+32 字节接缝，将复杂度由 O(N^2) 降至 O(N)）。
		if !slot.started && argChunk != "" && isZeroParamTool(slot.name) && !slot.seenDSML {
			if containsDSMLIncremental(slot.pendingArg.String(), argChunk) {
				slot.seenDSML = true
			}
		}

		// 判断未开块零参槽是否必须锁定清洗（显式禁止额外属性或已见含跨帧边界的 DSML 内部标记），超 16KiB 时严禁突破缓冲锁直推未清洗内容。
		shouldLockZeroParam := func(sl *anthropicStreamToolSlot, incoming string) bool {
			if sl == nil || sl.started || !isZeroParamTool(sl.name) {
				return false
			}
			return sl.strictZeroParamOverflow ||
				sl.seenDSML ||
				isStrictZeroParamTool(sl.name) ||
				containsDSMLIncremental(sl.pendingArg.String(), incoming)
		}

		// 仅当当前无其他活跃块、队首未闭合槽位已定名且收到非空白参数（且非锁定的零参工具、且超出 16KiB 延迟清洗缓冲或非零参工具）时立即开块直推。
		if activeToolSlot == nil {
			head := firstUnclosedToolSlot()
			if head != nil && head.name != "" && head.progress.hasContent {
				incomingForHead := ""
				headNextBytes := head.pendingArg.Len()
				if head == slot {
					incomingForHead = argChunk
					headNextBytes += len(argChunk)
				}
				headInDSMLGrace := headNextBytes <= maxZeroParamToolBufferBytes+maxZeroParamDSMLGraceBytes &&
					hasTrailingDSMLPrefix(head.pendingArg.String(), incomingForHead)
				headHoldZeroParam := !head.started && isZeroParamTool(head.name) && (headNextBytes <= maxZeroParamToolBufferBytes || headInDSMLGrace || shouldLockZeroParam(head, incomingForHead))
				if !headHoldZeroParam {
					startToolSlot(head)
				}
			}
		}

		// 未开块前忽略纯空白前导分片，避免跳过正常结束 "{}" 兜底或在 length 截断下误开空壳工具块。
		if argChunk != "" && (slot.started || slot.progress.hasContent) {
			if slot == activeToolSlot {
				emitToolArgDelta(slot, argChunk)
			} else if shouldLockZeroParam(slot, argChunk) && (slot.strictZeroParamOverflow || slot.pendingArg.Len()+len(argChunk) > maxZeroParamToolBufferBytes) {
				slot.strictZeroParamOverflow = true
				if slot.pendingArg.Len() > 0 {
					queuedToolArgBytes = max(0, queuedToolArgBytes-slot.pendingArg.Len())
					slot.pendingArg.Reset()
				}
			} else {
				queuedToolArgBytes += len(argChunk)
				if queuedToolArgBytes > maxAnthropicQueuedToolArgBytes {
					return false
				}
				slot.pendingArg.WriteString(argChunk)
			}
		}
		return true
	}

	localLimit := false
	rawFinishReason := ""
	var rawChoiceStopReason any
	streamStatus := http.StatusOK
	streamErrMsg := ""
	streamErrCode := ""
	var streamUpErr *UpstreamStatusError
	sawChoices := false
	sawSubstantive := false
	sawNativeToolCalls := false
	allowFallbackTagParse := !meta.forbidAllTools && len(meta.allowedToolNames) > 0
	thinkingFallbackDisabled := false
	var thinkingTagScanner streamToolCallTagScanner
	var contentTagScanner streamToolCallTagScanner
	var thinkingHeldRaw strings.Builder
	var thinkingDeferredBlankContent strings.Builder
	var timings nativeTimings
	reader := bufio.NewReaderSize(resp.Body, 32*1024)

	buildFallbackToolCalls := func(calls []parsedFallbackCall) []any {
		out := make([]any, 0, len(calls))
		for _, fc := range calls {
			// 与非流式对齐：先将兜底参数严格规范为非空 JSON 对象，再按模式解包字符串化字段并清洗零参工具，
			// 杜绝数组或标量参数破坏 Anthropic 协议契约或令 toolArgumentState.invalid 永久阻塞单活块队列。
			inputObj := normalizeAnthropicToolInputObject(fc.args)
			var schema map[string]any
			if meta.toolSchemas != nil {
				schema = meta.toolSchemas[fc.name]
			}
			if schema != nil {
				if unwrapped, mod := unwrapStringifiedSchemaFieldsChanged(inputObj, schema); mod && unwrapped != nil {
					inputObj = unwrapped
				}
			}
			if isZeroParamTool(fc.name) {
				inputObj = sanitizeZeroParamToolInput(fc.name, inputObj, schema)
			}
			argsStr := "{}"
			if encoded, encErr := marshalJSONNoEscape(inputObj); encErr == nil && len(encoded) > 0 && string(encoded) != "null" {
				argsStr = string(encoded)
			}
			out = append(out, map[string]any{
				"id": newToolCallID(),
				"function": map[string]any{
					"name":      fc.name,
					"arguments": argsStr,
				},
			})
		}
		return out
	}

	// discardThinkingFallback 在收到原生工具调用或非空白正文后立即作废思考阶段暂存的候选调用，
	// 并按原序将暂存思考原文与纯空白正文放回当前帧，杜绝思考草稿误触发或顶掉原生调用。
	discardThinkingFallback := func(rDelta, cDelta string) (string, string) {
		thinkingFallbackDisabled = true
		var thinkPrefix strings.Builder
		if thinkingHeldRaw.Len() > 0 {
			thinkPrefix.WriteString(thinkingHeldRaw.String())
			thinkingHeldRaw.Reset()
		}
		if remThink := thinkingTagScanner.drain(); remThink != "" {
			thinkPrefix.WriteString(remThink)
		}
		if thinkPrefix.Len() > 0 {
			rDelta = thinkPrefix.String() + rDelta
		}
		if thinkingDeferredBlankContent.Len() > 0 {
			cDelta = thinkingDeferredBlankContent.String() + cDelta
			thinkingDeferredBlankContent.Reset()
		}
		return rDelta, cDelta
	}

	var sseAcc sseEventAccumulator
	sawDone := false
	processSSEEvent := func(ev sseEvent) bool {
		raw := strings.TrimSpace(ev.payload)
		if raw == "[DONE]" {
			if !sawChoices || !sawSubstantive {
				streamStatus, streamErrMsg, streamErrCode = http.StatusBadGateway, "上游在返回有效内容前结束了推理流", "stream_interrupted"
			}
			sawDone = true
			return false
		}
		frameSeq++
		chunk, err := decodeChatChunk(raw)
		if err != nil {
			var upErr *UpstreamStatusError
			if errors.As(err, &upErr) && !upErr.ShouldTripCircuit && upErr.StatusCode >= 400 {
				streamStatus, streamErrMsg, streamErrCode = upErr.StatusCode, formatAnthropicUpstreamErrorMessage(upErr), upErr.ErrorCode
				streamUpErr = upErr
			} else {
				streamStatus, streamErrMsg, streamErrCode = http.StatusBadGateway, err.Error(), "stream_interrupted"
			}
			return false
		}
		timings.observeChunk(target.DeploymentID, chunk, sawChoices)
		if usage, ok := chunk["usage"].(map[string]any); ok {
			usageTracker.observe(usage, frameSeq)
		}
		if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
			sawChoices = true
			ch, _ := choices[0].(map[string]any)
			if fr, _ := ch["finish_reason"].(string); strings.TrimSpace(fr) != "" {
				rawFinishReason = strings.TrimSpace(fr)
				sawSubstantive = true
			}
			if sr, exists := ch["stop_reason"]; exists && sr != nil {
				rawChoiceStopReason = sr
			}
			delta, _ := ch["delta"].(map[string]any)
			if delta != nil {
				rDelta, _ := delta["reasoning_content"].(string)
				if strings.TrimSpace(rDelta) == "" {
					if rAlt, _ := delta["reasoning"].(string); strings.TrimSpace(rAlt) != "" || rDelta == "" {
						rDelta = rAlt
					}
				}
				cDelta := extractAnthropicTextFromOpenAI(delta["content"])
				if refDelta := extractAnthropicTextFromOpenAI(delta["refusal"]); refDelta != "" {
					cDelta = mergeAnthropicTextAndRefusal(cDelta, refDelta)
				}

				var tcList []any
				if rawTCs, ok := delta["tool_calls"].([]any); ok && len(rawTCs) > 0 {
					tcList = rawTCs
				} else if legacyFn, ok := delta["function_call"].(map[string]any); ok && len(legacyFn) > 0 {
					tcList = []any{map[string]any{"index": 0, "function": legacyFn}}
				}
				if rDelta != "" || cDelta != "" || len(tcList) > 0 {
					sawSubstantive = true
				}

				var fallbackCalls []parsedFallbackCall
				if len(tcList) > 0 {
					sawNativeToolCalls = true
					rDelta, cDelta = discardThinkingFallback(rDelta, cDelta)
					if remText := contentTagScanner.drain(); remText != "" {
						cDelta = remText + cDelta
					}
				} else if allowFallbackTagParse && !sawNativeToolCalls {
					if strings.TrimSpace(cDelta) != "" {
						// 一旦出现任何非空白正文增量，立即作废思考候选调用并原样输出思考，与非流式语义严格对齐。
						rDelta, cDelta = discardThinkingFallback(rDelta, cDelta)
					}
					if rDelta != "" && !thinkingFallbackDisabled {
						if thinkingHeldRaw.Len() > 0 {
							thinkingHeldRaw.WriteString(rDelta)
							rDelta = ""
							if thinkingHeldRaw.Len() > maxStreamToolTagBufferBytes {
								// 超出单标签安全缓冲上限时禁用本轮思考兜底并按原序刷出思考与暂存空白正文，防止超长草稿误触发 tool_use。
								rDelta, cDelta = discardThinkingFallback("", cDelta)
							}
						} else {
							emitThink, heldRaw, matched := thinkingTagScanner.feedCaptureFirstCall(rDelta, effectiveAllowedToolNames, meta.toolSchemas)
							rDelta = emitThink
							if matched {
								thinkingHeldRaw.WriteString(heldRaw)
							}
						}
					}
					thinkingHasBuffered := thinkingHeldRaw.Len() > 0 || thinkingTagScanner.inTag || thinkingTagScanner.tagBuf.Len() > 0
					if cDelta != "" {
						if strings.TrimSpace(cDelta) == "" && !thinkingFallbackDisabled && thinkingHasBuffered {
							if thinkingDeferredBlankContent.Len()+len(cDelta) <= 1<<20 {
								thinkingDeferredBlankContent.WriteString(cDelta)
								cDelta = ""
							} else {
								rDelta, cDelta = discardThinkingFallback(rDelta, cDelta)
							}
						}
					} else if !thinkingHasBuffered && thinkingDeferredBlankContent.Len() > 0 {
						cDelta = thinkingDeferredBlankContent.String()
						thinkingDeferredBlankContent.Reset()
					}
					if cDelta != "" {
						emitContent, cCalls, _ := contentTagScanner.feed(cDelta, effectiveAllowedToolNames, meta.toolSchemas)
						cDelta = emitContent
						if len(cCalls) > 0 {
							fallbackCalls = append(fallbackCalls, cCalls...)
						}
					}
				}

				hasSubstantiveText := strings.TrimSpace(rDelta) != "" || strings.TrimSpace(cDelta) != ""
				if hasOpenTools() && hasSubstantiveText {
					// 仅收到实质思考或正文增量（非单换行等纯空白）时，先丢弃白名单外的零参/半截头帧，再闭合已完成或未收参零参工具块释放实时流式刷出。
					prunePendingInvalidToolSlots(nil)
					if hasOpenTools() && allOpenToolsReadyForText() {
						closeToolBlocks()
						flushPending()
					}
				}
				if hasOpenTools() && (rDelta != "" || cDelta != "") {
					// 同一工具的参数 JSON 可能跨帧夹杂文本，先暂存待工具闭合后按序刷出；超限时返回 422 且不计入熔断。
					if !queueText("thinking", rDelta) || !queueText("text", cDelta) {
						localLimit = true
						streamStatus, streamErrMsg, streamErrCode = http.StatusUnprocessableEntity, "工具交错文本超出限制", "tool_arguments_too_large"
						cancelStream()
						return false
					}
				} else {
					emitText("thinking", rDelta)
					emitText("text", cDelta)
				}

				if len(tcList) == 0 && len(fallbackCalls) > 0 {
					tcList = buildFallbackToolCalls(fallbackCalls)
				}

				if len(tcList) > 0 {
					argLimitExceeded := false
					for _, tcItem := range tcList {
						tcm, ok := tcItem.(map[string]any)
						if !ok {
							continue
						}
						if !handleToolDelta(tcm) {
							argLimitExceeded = true
							break
						}
					}
					if argLimitExceeded {
						localLimit = true
						streamStatus, streamErrMsg, streamErrCode = http.StatusUnprocessableEntity, "并发工具调用暂存参数超出限制", "tool_arguments_too_large"
						cancelStream()
						return false
					}
				}
			}
		}
		return !writeFailed
	}

	for !writeFailed {
		line, readErr := readStreamLineWithProgress(reader, onLineProgress)
		if errors.Is(readErr, errStreamLineTooLong) {
			streamStatus, streamErrMsg, streamErrCode = http.StatusBadGateway, readErr.Error(), "stream_interrupted"
			break
		}
		if len(line) > 0 {
			trimmed := strings.TrimRight(line, "\r\n")
			events, _, meaningful, accErr := sseAcc.feedLine(trimmed)
			if accErr != nil {
				streamStatus, streamErrMsg, streamErrCode = http.StatusBadGateway, accErr.Error(), "stream_interrupted"
				break
			}
			if meaningful {
				lastDataAt = time.Now()
				watchdog.Reset()
			} else if noDataLimit > 0 && time.Since(lastDataAt) > noDataLimit {
				streamStatus, streamErrMsg, streamErrCode = http.StatusGatewayTimeout, fmt.Sprintf("上游流式输出连续超过 %s 未收到有效数据帧", noDataLimit), "stream_idle_timeout"
				cancelStream()
				break
			}
			stopLoop := false
			for _, ev := range events {
				if !processSSEEvent(ev) {
					stopLoop = true
					break
				}
			}
			if stopLoop || sawDone {
				break
			}
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				if ev, ok := sseAcc.flushEOF(); ok {
					_ = processSSEEvent(ev)
					if sawDone || streamStatus != http.StatusOK || writeFailed {
						break
					}
				}
			}
			if totalTimedOut.Load() {
				streamStatus, streamErrMsg, streamErrCode = http.StatusGatewayTimeout, fmt.Sprintf("上游流式输出超过单流最大时长上限（%s）", maxStreamDur), "stream_max_duration_exceeded"
			} else if watchdog.TimedOut() {
				streamStatus, streamErrMsg, streamErrCode = http.StatusGatewayTimeout, fmt.Sprintf("上游流式输出单帧空闲超时（超过 %s 未收到新数据）", idleTimeout), "stream_idle_timeout"
			} else {
				streamStatus, streamErrMsg, streamErrCode = http.StatusBadGateway, "上游流式响应在结束标记之前中断", "stream_interrupted"
			}
			break
		}
	}

	isLengthTruncated := strings.EqualFold(rawFinishReason, "length")
	if isLengthTruncated && (thinkingTagScanner.hasUnclosedPendingToolTag() || contentTagScanner.hasUnclosedPendingToolTag()) {
		hasTruncatedToolUse = true
	}

	if !writeFailed && r.Context().Err() == nil && streamStatus == http.StatusOK && (thinkingHeldRaw.Len() > 0 || thinkingDeferredBlankContent.Len() > 0) {
		rawHeld := thinkingHeldRaw.String() + thinkingTagScanner.drain()
		thinkingHeldRaw.Reset()
		blankContent := thinkingDeferredBlankContent.String()
		thinkingDeferredBlankContent.Reset()
		if rawHeld != "" && !thinkingFallbackDisabled && !sawNativeToolCalls && !emittedToolUse && !hasOpenTools() {
			remThink, rCalls := extractToolCallTagsFromText(rawHeld, effectiveAllowedToolNames, meta.toolSchemas)
			if isLengthTruncated && hasUnclosedToolCallTag(remThink) {
				hasTruncatedToolUse = true
			}
			if len(rCalls) > 0 {
				emitText("thinking", remThink)
				emitText("text", blankContent)
				for _, tcItem := range buildFallbackToolCalls(rCalls) {
					tcm, ok := tcItem.(map[string]any)
					if !ok {
						continue
					}
					if !handleToolDelta(tcm) {
						localLimit = true
						streamStatus, streamErrMsg, streamErrCode = http.StatusUnprocessableEntity, "并发工具调用暂存参数超出限制", "tool_arguments_too_large"
						cancelStream()
						break
					}
				}
			} else {
				emitText("thinking", rawHeld)
				emitText("text", blankContent)
			}
		} else {
			emitText("thinking", rawHeld)
			emitText("text", blankContent)
		}
	}

	// 尚未向客户端发出 HTTP 200 头与 message_start（首有效帧前遇 500 错帧/断流/客户端取消）：
	// 绝不伪装假 200 或输出半截事件流，立即交回外层执行无缝故障转移或输出真实 HTTP 错误状态码，同时携带已观测到的实报用量。
	wrapPreHeaderUsage := func(retErr error) error {
		if obsP, obsC, hasObs := usageTracker.observedReportedCounts(); hasObs {
			return wrapUpstreamObservedUsage(retErr, obsP, obsC)
		}
		return retErr
	}
	if !headerSent && (streamStatus != http.StatusOK || r.Context().Err() != nil) {
		if onBeforeLog != nil {
			onBeforeLog()
		}
		if r.Context().Err() != nil {
			return false, wrapPreHeaderUsage(r.Context().Err())
		}
		if streamUpErr != nil {
			return false, wrapPreHeaderUsage(streamUpErr)
		}
		shouldTrip := !localLimit && (streamStatus == http.StatusBadGateway || streamStatus == http.StatusGatewayTimeout)
		return false, wrapPreHeaderUsage(&UpstreamStatusError{
			StatusCode:        streamStatus,
			Message:           redactSecretTextWithLimit(streamErrMsg, 600),
			ErrorCode:         strings.TrimSpace(streamErrCode),
			ShouldTripCircuit: shouldTrip,
			ShouldFailover:    shouldTrip,
		})
	}

	if writeFailed || r.Context().Err() != nil {
		streamStatus = 499
		streamErrMsg = "客户端在 Anthropic 流式输出途中断开连接"
		streamErrCode = ""
		streamUpErr = nil
	} else if streamStatus != http.StatusOK {
		errObj := map[string]string{
			"type":    anthropicErrorType(streamStatus),
			"message": redactSecretTextWithLimit(streamErrMsg, 600),
		}
		if strings.TrimSpace(streamErrCode) != "" {
			errObj["code"] = strings.TrimSpace(streamErrCode)
		}
		emit("error", map[string]any{
			"type":  "error",
			"error": errObj,
		})
		if writeFailed {
			streamStatus = 499
			streamErrMsg = "客户端在 Anthropic 流式输出途中断开连接"
			streamErrCode = ""
			streamUpErr = nil
		}
	} else {
		// 流尾收口前递增帧号：若此前仅在中途上报过 usage，流尾刷出的暂存文本或工具增量将被识别为更新输出帧。
		frameSeq++
		// 流尾收口：闭合所有活跃及排队工具块，按序刷出暂存文本与未闭合标签扫描残余，最后闭合末块。
		flushAnthropicStreamTail(
			func() { closeToolBlocksWithLength(isLengthTruncated) },
			closeSingleBlock,
			&pendingQueue,
			emitText,
			thinkingTagScanner.drain(),
			contentTagScanner.drain(),
		)
		var cacheUsage chatCacheUsage
		promptTok, compTok, cacheUsage = usageTracker.resolveWithCache(oaiPayload, accRunes)
		if !isLengthTruncated && hasMalformedToolUse {
			// 普通结束遇非法工具参数或缺失必填字段：绝不以 stop_reason="tool_use" 欺骗客户端，改为显式错误终止语义。
			localLimit = true
			streamStatus = http.StatusBadGateway
			streamErrCode = "invalid_upstream_tool_call"
			streamErrMsg = "上游返回的工具调用参数不是完整合法的 JSON 对象或缺少必填参数"
			if !headerSent {
				if onBeforeLog != nil {
					onBeforeLog()
				}
				return false, wrapPreHeaderUsage(&UpstreamStatusError{
					StatusCode:        streamStatus,
					Message:           streamErrMsg,
					ErrorCode:         streamErrCode,
					ShouldTripCircuit: false,
				})
			}
			emit("error", map[string]any{
				"type": "error",
				"error": map[string]string{
					"type":    anthropicErrorType(streamStatus),
					"code":    streamErrCode,
					"message": streamErrMsg,
				},
			})
		} else {
			hasExecutableToolUse := completedToolUseCount > 0
			if isLengthTruncated {
				hasExecutableToolUse = completedToolUseCount > 0 && !hasTruncatedToolUse
			}
			stopReason, stopSeq := resolveAnthropicStopReason(rawFinishReason, rawChoiceStopReason, meta.stopSequences, hasExecutableToolUse)
			emit("message_delta", map[string]any{
				"type":  "message_delta",
				"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": stopSeq},
				"usage": buildAnthropicUsageMap(promptTok, compTok, cacheUsage),
			})
			emit("message_stop", map[string]any{"type": "message_stop"})
		}
		if writeFailed {
			streamStatus, streamErrMsg, streamErrCode = 499, "客户端在 Anthropic 流式输出途中断开连接", ""
			streamUpErr = nil
		}
	}

	if streamStatus != http.StatusOK {
		if streamErrCode == "invalid_upstream_tool_call" {
			if obsP, obsC, hasObs := usageTracker.observedReportedCounts(); hasObs {
				promptTok, compTok = obsP, obsC
			} else {
				promptTok, compTok = 0, 0
			}
		} else {
			promptTok, compTok = usageTracker.resolve(oaiPayload, accRunes)
		}
	}
	if onBeforeLog != nil {
		onBeforeLog()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "anthropic", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: streamStatus, Mode: mode,
		PromptTokens: promptTok, CompletionTokens: compTok,
		timings:   timings,
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: streamErrMsg,
	})
	if streamStatus != http.StatusOK {
		if streamUpErr != nil && streamStatus == streamUpErr.StatusCode {
			return true, streamUpErr
		}
		return true, &UpstreamStatusError{
			StatusCode:        streamStatus,
			Message:           redactSecretTextWithLimit(streamErrMsg, 600),
			ErrorCode:         strings.TrimSpace(streamErrCode),
			ShouldTripCircuit: !localLimit && (streamStatus == http.StatusBadGateway || streamStatus == http.StatusGatewayTimeout),
		}
	}
	return true, nil
}

func (s *Service) writeAnthropicUnary(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy, modelName, thinking, text string,
	toolUses []map[string]any,
	stopReason string,
	inTok, outTok int,
	isStream bool,
	started time.Time,
	timings nativeTimings,
) {
	s.writeAnthropicUnaryDetailed(w, r, key, target, strategy, modelName, thinking, text, toolUses, stopReason, nil, inTok, outTok, chatCacheUsage{}, isStream, started, timings)
}

func (s *Service) writeAnthropicUnaryDetailed(
	w http.ResponseWriter,
	r *http.Request,
	key GatewayKey,
	target RouteTarget,
	strategy, modelName, thinking, text string,
	toolUses []map[string]any,
	stopReason string,
	stopSequence any,
	inTok, outTok int,
	cacheUsage chatCacheUsage,
	isStream bool,
	started time.Time,
	timings nativeTimings,
) {
	mode := string(s.RuntimeMode(r.Context()))
	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]

	w.Header().Set("X-Nexus-Node-Id", target.NodeID)
	w.Header().Set("X-Nexus-Mode", mode)

	statusCode := http.StatusOK
	errMsg := ""
	if !isStream {
		blocks := make([]map[string]any, 0, 2+len(toolUses))
		if thinking != "" {
			blocks = append(blocks, map[string]any{"type": "thinking", "thinking": thinking, "signature": ""})
		}
		if text != "" || len(toolUses) == 0 {
			blocks = append(blocks, map[string]any{"type": "text", "text": text})
		}
		blocks = append(blocks, toolUses...)
		writeJSON(w, http.StatusOK, map[string]any{
			"id": msgID, "type": "message", "role": "assistant", "model": modelName,
			"content": blocks, "stop_reason": stopReason, "stop_sequence": stopSequence,
			"usage": buildAnthropicUsageMap(inTok, outTok, cacheUsage),
		})
		if f, ok := w.(http.Flusher); ok {
			f.Flush()
		}
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "anthropic", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: statusCode, Mode: mode,
			PromptTokens: inTok, CompletionTokens: outTok,
			timings:   timings,
			LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		return
	}

	// 仅 simulation 模式走简洁事件流回显
	setSSEHeaders(w)
	refreshStreamDeadline(w)
	defer http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.WriteHeader(http.StatusOK)
	writeFailed := false
	emit := func(eventName string, data map[string]any) {
		if writeFailed {
			return
		}
		b, _ := marshalJSONNoEscape(data)
		refreshStreamDeadline(w)
		if _, wErr := io.WriteString(w, "event: "+eventName+"\ndata: "+string(b)+"\n\n"); wErr != nil || flushStream(w) != nil {
			writeFailed = true
		}
	}
	emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": msgID, "type": "message", "role": "assistant", "model": modelName, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": buildAnthropicUsageMap(inTok, 0, cacheUsage)}})
	idx := 0
	if thinking != "" {
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "thinking_delta", "thinking": thinking}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "signature_delta", "signature": ""}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
	}
	if text != "" || len(toolUses) == 0 {
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "text", "text": ""}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "text_delta", "text": text}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
	}
	for _, tu := range toolUses {
		tuID := strings.TrimSpace(anthropicStringField(tu, "id"))
		tuName := strings.TrimSpace(anthropicStringField(tu, "name"))
		inputObj := normalizeAnthropicToolInputObject(tu["input"])
		rawInput, _ := marshalJSONNoEscape(inputObj)
		if len(rawInput) == 0 {
			rawInput = []byte("{}")
		}
		emit("content_block_start", map[string]any{
			"type":  "content_block_start",
			"index": idx,
			"content_block": map[string]any{
				"type":  "tool_use",
				"id":    tuID,
				"name":  tuName,
				"input": map[string]any{},
			},
		})
		emit("content_block_delta", map[string]any{
			"type":  "content_block_delta",
			"index": idx,
			"delta": map[string]any{
				"type":         "input_json_delta",
				"partial_json": string(rawInput),
			},
		})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
	}
	emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stopReason, "stop_sequence": stopSequence}, "usage": buildAnthropicUsageMap(inTok, outTok, cacheUsage)})
	emit("message_stop", map[string]any{"type": "message_stop"})
	if writeFailed {
		statusCode, errMsg = 499, "客户端在 Anthropic 演练流式输出途中断开连接"
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "anthropic", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: statusCode, Mode: mode,
		PromptTokens: inTok, CompletionTokens: outTok,
		timings:   timings,
		LatencyMS: max(int64(1), time.Since(started).Milliseconds()), ErrorMessage: errMsg,
	})
}
