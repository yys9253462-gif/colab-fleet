// 包 gateway 的 Anthropic /v1/messages 真流式 SSE 实时转译器与响应写出逻辑。
package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	maxAnthropicQueuedToolArgBytes = 8 << 20
	maxZeroParamToolBufferBytes    = 16 << 10
)

// anthropicStreamToolSlot 追踪流式阶段单个工具调用槽位的完整生命周期，支撑延迟开块、单活块串行闭合、白名单拦截与无参清洗。
type anthropicStreamToolSlot struct {
	slotKey    int
	rawOAIIdx  int
	hasOAIIdx  bool
	rawID      string
	cleanID    string
	name       string
	started    bool
	closed     bool
	dropped    bool
	blkIdx     int
	emittedArg bool
	pendingArg strings.Builder
	progress   toolArgumentState
}

func extractAnthropicStreamToolIndex(tcm map[string]any) (int, bool) {
	rawIdx, exists := tcm["index"]
	if !exists || rawIdx == nil {
		return 0, false
	}
	switch v := rawIdx.(type) {
	case float64:
		return int(v), true
	case int:
		return v, true
	case int64:
		return int(v), true
	default:
		return 0, false
	}
}

func extractAnthropicStreamArgChunk(raw any) string {
	if raw == nil {
		return ""
	}
	if s, ok := raw.(string); ok {
		return s
	}
	b, err := json.Marshal(raw)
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
	b, err := json.Marshal(cleaned)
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
	return s.forwardAnthropicStreamWithMeta(w, r, key, target, strategy, modelName, oaiPayload, anthropicTranslationResult{}, headerTimeout, idleTimeout, started)
}

// forwardAnthropicStreamWithMeta 真流式读取上游 OpenAI SSE 并实时边收边转译刷出 Anthropic 事件流。
// 仅建连与响应头受 headerTimeout 约束，流式读阶段改由逐帧空闲超时 watchdog 护航，避免长思考被总超时误杀。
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
	resp, cancelStream, err := s.openUpstreamStream(r.Context(), headerTimeout, func(upCtx context.Context) (*http.Request, error) {
		return s.buildChatUpstreamRequest(upCtx, target, oaiPayload)
	})
	if err != nil {
		return false, err
	}
	defer cancelStream()
	defer resp.Body.Close()

	if resp.StatusCode >= 400 {
		return false, readStreamUpstreamError("Anthropic 流式转译上游", resp, cancelStream, idleTimeout)
	}
	if err := validateStreamType(resp); err != nil {
		return false, err
	}

	setSSEHeaders(w)
	refreshStreamDeadline(w)
	defer http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.Header().Set("X-Nexus-Node-Id", target.NodeID)
	w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
	w.WriteHeader(http.StatusOK)

	watchdog := newStreamIdleWatchdog(cancelStream, idleTimeout)
	defer watchdog.Stop()

	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	promptTok := estimateChatPromptTokens(oaiPayload)
	compTok := 0
	hasDirectPrompt := false
	hasDirectComp := false
	hasResolvedPrompt := false
	hasResolvedComp := false
	accRunes := 0

	writeFailed := false
	emit := func(eventName string, data map[string]any) bool {
		if writeFailed {
			return false
		}
		b, _ := json.Marshal(data)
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

	emit("message_start", map[string]any{
		"type": "message_start",
		"message": map[string]any{
			"id": msgID, "type": "message", "role": "assistant", "model": modelName,
			"content": []any{}, "stop_reason": nil, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": promptTok, "output_tokens": 0},
		},
	})

	nextBlockIdx := 0
	openKind := ""
	openSingleIdx := -1

	// 严格单活块工具状态机：任意时刻客户端最多仅有一个未闭合内容块，
	// 主工具实时零延迟透传，并发交错的次级工具暂存并在主块闭合后顺序刷出。
	toolSlots := make([]*anthropicStreamToolSlot, 0)
	oaiIdxToSlot := make(map[int]*anthropicStreamToolSlot)
	rawIDToSlot := make(map[string]*anthropicStreamToolSlot)
	closedToolIDs := make(map[string]struct{})
	usedCleanIDs := make(map[string]struct{})
	var activeToolSlot *anthropicStreamToolSlot
	var lastToolSlot *anthropicStreamToolSlot
	nextSlotKey := 0
	queuedToolArgBytes := 0
	emittedToolUse := false
	completedToolUseCount := 0
	hasTruncatedToolUse := false

	isToolNameAllowed := func(name string) bool {
		if meta.forbidAllTools {
			return false
		}
		if len(meta.allowedToolNames) == 0 {
			return true
		}
		_, allowed := meta.allowedToolNames[name]
		return allowed
	}

	isZeroParamTool := func(name string) bool {
		if len(meta.zeroParamTools) == 0 {
			return false
		}
		_, ok := meta.zeroParamTools[name]
		return ok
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
			closedToolIDs[slot.rawID] = struct{}{}
		}
		if activeToolSlot == slot {
			activeToolSlot = nil
		}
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
		accRunes += utf8.RuneCountInString(chunk)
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
			discardToolSlot(slot)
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
		accRunes += utf8.RuneCountInString(slot.name)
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
			discardToolSlot(slot)
			return
		}
		slotComplete := slot.progress.complete()
		// 若因 length 截断结束：未开块且参数为空/未闭合的残缺工具直接丢弃并记录截断标记，严禁伪造 "{}" 或误判为完整 tool_use。
		if truncatedByLength && !slot.started && !slotComplete {
			hasTruncatedToolUse = true
			discardToolSlot(slot)
			return
		}
		if !slot.started {
			if isZeroParamTool(slot.name) {
				rawArgs := slot.pendingArg.String()
				if len(rawArgs) > 0 {
					queuedToolArgBytes = max(0, queuedToolArgBytes-len(rawArgs))
					slot.pendingArg.Reset()
				}
				var schema map[string]any
				if meta.toolSchemas != nil {
					schema = meta.toolSchemas[slot.name]
				}
				cleanJSON := cleanZeroParamStreamArgs(slot.name, rawArgs, schema)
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
			// 已开块但遇 length 截断时绝不补发 "{}"，仅当已发出完整闭合 JSON 对象才计为可执行工具调用；
			// 任一已开块工具参数残缺时必须标记截断，保证响应保留 stop_reason="max_tokens"。
			if slot.emittedArg && slotComplete {
				completedToolUseCount++
			} else {
				hasTruncatedToolUse = true
			}
		} else {
			if !slot.emittedArg {
				// 无参工具在正常结束时补发合法空 JSON 对象分片，防止客户端拼接空串解析报错。
				emitToolArgDelta(slot, "{}")
			}
			completedToolUseCount++
		}

		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": slot.blkIdx})
		slot.closed = true
		if slot.rawID != "" {
			closedToolIDs[slot.rawID] = struct{}{}
		}
		if activeToolSlot == slot {
			activeToolSlot = nil
		}
	}

	firstUnclosedToolSlot := func() *anthropicStreamToolSlot {
		for _, sl := range toolSlots {
			if !sl.closed {
				return sl
			}
		}
		return nil
	}

	hasOpenTools := func() bool {
		return firstUnclosedToolSlot() != nil
	}

	allOpenToolsComplete := func() bool {
		seen := false
		for _, sl := range toolSlots {
			if sl.closed {
				continue
			}
			seen = true
			if sl.name == "" || !sl.progress.complete() {
				return false
			}
		}
		return seen
	}

	closeToolBlocksWithLength := func(truncatedByLength bool) {
		if activeToolSlot != nil {
			finishToolSlot(activeToolSlot, truncatedByLength)
		}
		for _, sl := range toolSlots {
			if !sl.closed {
				finishToolSlot(sl, truncatedByLength)
			}
		}
		toolSlots = toolSlots[:0]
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
		accRunes += utf8.RuneCountInString(value)
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": openSingleIdx, "delta": map[string]any{"type": kind + "_delta", kind: value}})
	}

	type pendingText struct {
		kind string
		body strings.Builder
	}
	var pending []*pendingText
	queuedBytes := 0
	queueText := func(kind, text string) bool {
		if text == "" {
			return true
		}
		queuedBytes += len(text)
		if queuedBytes > 1<<20 {
			return false
		}
		if len(pending) == 0 || pending[len(pending)-1].kind != kind {
			if len(pending) >= 1024 {
				return false
			}
			pending = append(pending, &pendingText{kind: kind})
		}
		pending[len(pending)-1].body.WriteString(text)
		return true
	}
	flushPending := func() {
		for _, p := range pending {
			emitText(p.kind, p.body.String())
		}
		pending = nil
		queuedBytes = 0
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
		// 已闭合的工具编号若被上游在尾帧重发空参数头信息，直接忽略，杜绝生成同编号幽灵重复块。
		if tcID != "" {
			if _, alreadyClosed := closedToolIDs[tcID]; alreadyClosed && argChunk == "" {
				return true
			}
		}

		rawIdx, hasIdx := extractAnthropicStreamToolIndex(tcm)
		var slot *anthropicStreamToolSlot
		if tcID != "" {
			if existing := rawIDToSlot[tcID]; existing != nil {
				if existing.dropped {
					return true
				}
				if !existing.closed {
					slot = existing
				}
			}
		}
		if slot == nil && hasIdx {
			if existing := oaiIdxToSlot[rawIdx]; existing != nil {
				// 识别常见开源后端「新工具复用 index: 0 但换新 id、无 id 换新 name 或无 id 同名续调带新参数」，自动拆新槽位。
				reusedByNewID := tcID != "" && existing.rawID != "" && existing.rawID != tcID
				reusedByNewName := tcID == "" && trimmedName != "" && existing.name != "" && trimmedName != existing.name && (existing.progress.complete() || existing.dropped)
				reusedBySameName := tcID == "" && trimmedName != "" && existing.name != "" && trimmedName == existing.name && existing.progress.complete() && strings.TrimSpace(argChunk) != ""
				if !reusedByNewID && !reusedByNewName && !reusedBySameName {
					if existing.dropped {
						return true
					}
					if !existing.closed {
						slot = existing
					}
				}
			}
		}
		if slot == nil && !hasIdx && tcID == "" {
			if lastToolSlot != nil {
				if lastToolSlot.dropped {
					return true
				}
				if !lastToolSlot.closed {
					slot = lastToolSlot
				}
			} else if trimmedName == "" {
				// 缺少槽位归属且无函数名的孤立残片直接忽略，避免开出空名工具块。
				return true
			}
		}
		if slot == nil {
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
			rawIDToSlot[tcID] = slot
		}
		if trimmedName != "" && !slot.started {
			if slot.name == "" {
				slot.name = trimmedName
			} else if trimmedName != slot.name && tcID == "" && argChunk == "" {
				// 兼容极少数流式解析器把函数名拆成多帧透出，同时忽略重复重发的完整函数名。
				slot.name += tcName
			}
		}
		lastToolSlot = slot

		// 切到非队首槽位前，若队首为已收齐参数的零参工具，立刻清洗并闭合队首，
		// 既在禁用并行时及时置真 emittedToolUse 拦截后续槽位，又在允许并行时释放单活块推进后续大工具直推。
		if head := firstUnclosedToolSlot(); head != nil && head != slot && head.name != "" && isZeroParamTool(head.name) && head.progress.complete() {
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

		// 函数名已稳定且收到参数分片时，立刻校验工具白名单；未声明的幽灵/截断工具静默丢弃且不阻塞后续内容。
		if slot.name != "" && !slot.started && argChunk != "" && !isToolNameAllowed(slot.name) {
			discardToolSlot(slot)
			return true
		}

		if argChunk != "" {
			slot.progress.add(argChunk)
		}

		// 若当前活跃工具块已收齐完整 JSON 对象且此刻切换到其他槽位，立刻闭合旧活块以推进单活块队列。
		if activeToolSlot != nil && activeToolSlot != slot && activeToolSlot.progress.complete() {
			finishToolSlot(activeToolSlot, false)
		}

		// 仅当当前无其他活跃块、队首未闭合槽位已定名且收到非空白参数（且超出零参 16KiB 延迟清洗缓冲或非零参工具）时立即开块直推。
		if activeToolSlot == nil {
			head := firstUnclosedToolSlot()
			if head != nil && head.name != "" && head.progress.hasContent {
				headNextBytes := head.pendingArg.Len()
				if head == slot {
					headNextBytes += len(argChunk)
				}
				headHoldZeroParam := !head.started && isZeroParamTool(head.name) && headNextBytes <= maxZeroParamToolBufferBytes
				if !headHoldZeroParam {
					startToolSlot(head)
				}
			}
		}

		// 未开块前忽略纯空白前导分片，避免跳过正常结束 "{}" 兜底或在 length 截断下误开空壳工具块。
		if argChunk != "" && (slot.started || slot.progress.hasContent) {
			if slot == activeToolSlot {
				emitToolArgDelta(slot, argChunk)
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
	streamStatus := http.StatusOK
	streamErrMsg := ""
	streamErrCode := ""
	sawChoices := false
	var timings nativeTimings
	reader := bufio.NewReaderSize(resp.Body, 32*1024)

	for !writeFailed {
		line, readErr := readStreamLine(reader)
		if errors.Is(readErr, errStreamLineTooLong) {
			streamStatus, streamErrMsg = http.StatusBadGateway, readErr.Error()
			break
		}
		if len(line) > 0 {
			watchdog.Reset()
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "data:") {
				raw := strings.TrimSpace(strings.TrimPrefix(trimmed, "data:"))
				if raw == "[DONE]" {
					if !sawChoices {
						streamStatus, streamErrMsg = http.StatusBadGateway, "上游在返回对话前结束了推理流"
					}
					break
				}
				chunk, err := decodeChatChunk(raw)
				if err != nil {
					var upErr *UpstreamStatusError
					if errors.As(err, &upErr) && !upErr.ShouldTripCircuit && upErr.StatusCode >= 400 {
						streamStatus, streamErrMsg, streamErrCode = upErr.StatusCode, upErr.Message, upErr.ErrorCode
					} else {
						streamStatus, streamErrMsg = http.StatusBadGateway, err.Error()
					}
					break
				}
				timings.observeChunk(target.DeploymentID, chunk, sawChoices)
				if usage, ok := chunk["usage"].(map[string]any); ok {
					pt, ct := reportedChatCounts(usage)
					total := reportedTokenCount(usage, "total_tokens")
					if pt >= 0 {
						promptTok = pt
						hasDirectPrompt = true
						hasResolvedPrompt = true
					}
					if ct >= 0 {
						compTok = ct
						hasDirectComp = true
						hasResolvedComp = true
					}
					if !hasDirectComp && hasResolvedPrompt && total >= promptTok {
						compTok = total - promptTok
						hasResolvedComp = true
					} else if !hasDirectPrompt && hasResolvedComp && total >= compTok {
						promptTok = total - compTok
						hasResolvedPrompt = true
					}
				}
				if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
					sawChoices = true
					ch, _ := choices[0].(map[string]any)
					if fr, _ := ch["finish_reason"].(string); strings.TrimSpace(fr) != "" {
						rawFinishReason = strings.TrimSpace(fr)
					}
					delta, _ := ch["delta"].(map[string]any)
					if delta != nil {
						rDelta, _ := delta["reasoning_content"].(string)
						if rDelta == "" {
							rDelta, _ = delta["reasoning"].(string)
						}
						cDelta := extractAnthropicTextFromOpenAI(delta["content"])
						if hasOpenTools() && (rDelta != "" || cDelta != "") && allOpenToolsComplete() {
							closeToolBlocks()
							flushPending()
						}
						if hasOpenTools() && (rDelta != "" || cDelta != "") {
							// 同一工具的参数 JSON 可能跨帧夹杂文本，先暂存待工具闭合后按序刷出。
							if !queueText("thinking", rDelta) || !queueText("text", cDelta) {
								localLimit = true
								streamStatus, streamErrMsg = http.StatusBadGateway, "工具交错文本超出限制"
								break
							}
						} else {
							emitText("thinking", rDelta)
							emitText("text", cDelta)
						}

						var tcList []any
						if rawTCs, ok := delta["tool_calls"].([]any); ok && len(rawTCs) > 0 {
							tcList = rawTCs
						} else if legacyFn, ok := delta["function_call"].(map[string]any); ok && len(legacyFn) > 0 {
							tcList = []any{map[string]any{"index": 0, "function": legacyFn}}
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
								streamStatus, streamErrMsg = http.StatusBadGateway, "并发工具调用暂存参数超出限制"
								break
							}
						}
					}
				}
			}
		}
		if readErr != nil {
			if watchdog.TimedOut() {
				streamStatus, streamErrMsg = http.StatusGatewayTimeout, fmt.Sprintf("上游流式输出单帧空闲超时（超过 %s 未收到新数据）", idleTimeout)
			} else {
				streamStatus, streamErrMsg = http.StatusBadGateway, "上游流式响应在结束标记之前中断"
			}
			break
		}
	}

	if writeFailed || r.Context().Err() != nil {
		streamStatus = 499
		streamErrMsg = "客户端在 Anthropic 流式输出途中断开连接"
	} else if streamStatus != http.StatusOK {
		errObj := map[string]string{
			"type":    anthropicErrorType(streamStatus),
			"message": RedactSecretText(streamErrMsg),
		}
		if strings.TrimSpace(streamErrCode) != "" {
			errObj["code"] = strings.TrimSpace(streamErrCode)
		}
		emit("error", map[string]any{
			"type":  "error",
			"error": errObj,
		})
	} else {
		isLengthTruncated := strings.EqualFold(rawFinishReason, "length")
		// 先闭合所有活跃及排队中的工具块，再刷出暂存文本并闭合末块，确保严格单活块生命周期。
		closeOpenBlockWithLength(isLengthTruncated)
		flushPending()
		closeSingleBlock()
		if !hasResolvedComp {
			compTok = (accRunes + 2) / 3
		}
		hasExecutableToolUse := emittedToolUse
		if isLengthTruncated {
			hasExecutableToolUse = completedToolUseCount > 0 && !hasTruncatedToolUse
		}
		stopReason := mapAnthropicStopReason(rawFinishReason, hasExecutableToolUse)
		emit("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
			"usage": map[string]any{"input_tokens": promptTok, "output_tokens": compTok},
		})
		emit("message_stop", map[string]any{"type": "message_stop"})
		if writeFailed || r.Context().Err() != nil {
			streamStatus, streamErrMsg = 499, "客户端在 Anthropic 流式输出途中断开连接"
		}
	}

	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "anthropic", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: streamStatus, Mode: string(core.ModeLive),
		PromptTokens: promptTok, CompletionTokens: compTok,
		timings:   timings,
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: streamErrMsg,
	})
	if streamStatus != http.StatusOK {
		return true, &UpstreamStatusError{
			StatusCode:        streamStatus,
			Message:           RedactSecretText(streamErrMsg),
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
	mode := string(s.RuntimeMode(r.Context()))
	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "anthropic", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: mode,
		PromptTokens: inTok, CompletionTokens: outTok,
		timings:   timings,
		LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
	})

	w.Header().Set("X-Nexus-Node-Id", target.NodeID)
	w.Header().Set("X-Nexus-Mode", mode)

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
			"content": blocks, "stop_reason": stopReason, "stop_sequence": nil,
			"usage": map[string]any{"input_tokens": inTok, "output_tokens": outTok},
		})
		return
	}

	// 仅 simulation 模式走简洁事件流回显
	setSSEHeaders(w)
	refreshStreamDeadline(w)
	defer http.NewResponseController(w).SetWriteDeadline(time.Time{})
	w.WriteHeader(http.StatusOK)
	flusher, canFlush := w.(http.Flusher)
	emit := func(eventName string, data map[string]any) {
		b, _ := json.Marshal(data)
		_, _ = io.WriteString(w, "event: "+eventName+"\ndata: "+string(b)+"\n\n")
		if canFlush {
			flusher.Flush()
		}
	}
	emit("message_start", map[string]any{"type": "message_start", "message": map[string]any{"id": msgID, "type": "message", "role": "assistant", "model": modelName, "content": []any{}, "stop_reason": nil, "stop_sequence": nil, "usage": map[string]any{"input_tokens": inTok, "output_tokens": 0}}})
	idx := 0
	if thinking != "" {
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "thinking", "thinking": "", "signature": ""}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "thinking_delta", "thinking": thinking}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "signature_delta", "signature": ""}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
	}
	emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "text", "text": ""}})
	emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "text_delta", "text": text}})
	emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil}, "usage": map[string]any{"input_tokens": inTok, "output_tokens": outTok}})
	emit("message_stop", map[string]any{"type": "message_stop"})
}
