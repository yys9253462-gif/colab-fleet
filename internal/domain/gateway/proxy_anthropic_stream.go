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

// forwardAnthropicStream 真流式读取上游 OpenAI SSE 并实时边收边转译刷出 Anthropic 事件流。
// 仅建连与响应头受 headerTimeout 约束，流式读阶段改由逐帧空闲超时 watchdog 护航，避免长思考被总超时误杀。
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
	flusher, canFlush := w.(http.Flusher)

	watchdog := newStreamIdleWatchdog(cancelStream, idleTimeout)
	defer watchdog.Stop()

	msgID := "msg_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
	promptTok := estimateChatPromptTokens(oaiPayload)
	compTok := 0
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
			return false
		}
		if canFlush {
			flusher.Flush()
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
	// 按 OpenAI delta.tool_calls[].index 独立追踪已打开的 Anthropic tool_use 块序号，杜绝多工具调用 JSON 串写或重复字段拆碎块。
	toolBlockByOAI := make(map[int]int)
	toolIDToOAI := make(map[string]int)
	openToolOrder := make([]int, 0)
	lastToolOAIIdx := 0

	closeSingleBlock := func() {
		if openKind != "" && openSingleIdx >= 0 {
			emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": openSingleIdx})
			openKind = ""
			openSingleIdx = -1
		}
	}
	closeToolBlocks := func() {
		if len(openToolOrder) == 0 {
			return
		}
		for _, blkIdx := range openToolOrder {
			emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": blkIdx})
		}
		openToolOrder = openToolOrder[:0]
		clear(toolBlockByOAI)
		clear(toolIDToOAI)
	}
	closeOpenBlock := func() {
		closeSingleBlock()
		closeToolBlocks()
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
			emit("content_block_start", map[string]any{"type": "content_block_start", "index": openSingleIdx, "content_block": map[string]any{"type": kind, kind: ""}})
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
	stopReason := "end_turn"
	streamStatus := http.StatusOK
	streamErrMsg := ""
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
						streamStatus, streamErrMsg = upErr.StatusCode, upErr.Message
					} else {
						streamStatus, streamErrMsg = http.StatusBadGateway, err.Error()
					}
					break
				}
				timings.observeChunk(target.DeploymentID, chunk, sawChoices)
				if pt, ct := extractUsageInts(chunk); pt > 0 || ct > 0 {
					if pt > 0 {
						promptTok = pt
					}
					if ct > 0 {
						compTok = ct
					}
				}
				if choices, ok := chunk["choices"].([]any); ok && len(choices) > 0 {
					sawChoices = true
					ch, _ := choices[0].(map[string]any)
					if fr, _ := ch["finish_reason"].(string); fr == "tool_calls" {
						stopReason = "tool_use"
					} else if fr == "length" {
						stopReason = "max_tokens"
					}
					delta, _ := ch["delta"].(map[string]any)
					if delta != nil {
						rDelta, _ := delta["reasoning_content"].(string)
						if rDelta == "" {
							rDelta, _ = delta["reasoning"].(string)
						}
						cDelta, _ := delta["content"].(string)
						if len(openToolOrder) > 0 && (rDelta != "" || cDelta != "") {
							// 同一个工具的 JSON 参数可能跨越中间的文字片段。仅暂存交错文本，
							// 不能提前关闭后又新建第二个相同工具调用。
							if !queueText("thinking", rDelta) || !queueText("text", cDelta) {
								streamStatus, streamErrMsg = http.StatusBadGateway, "工具交错文本超出限制"
								break
							}
						} else {
							emitText("thinking", rDelta)
							emitText("text", cDelta)
						}
						if tcList, ok := delta["tool_calls"].([]any); ok && len(tcList) > 0 {
							stopReason = "tool_use"
							for _, tcItem := range tcList {
								tcm, ok := tcItem.(map[string]any)
								if !ok {
									continue
								}
								fn, _ := tcm["function"].(map[string]any)
								tcID, _ := tcm["id"].(string)
								tcName, _ := fn["name"].(string)
								argChunk, _ := fn["arguments"].(string)
								if tcID == "" && tcName == "" && argChunk == "" {
									continue
								}
								oaiIdx := resolveStreamToolCallIndex(tcm, tcID, toolBlockByOAI, toolIDToOAI, lastToolOAIIdx)
								lastToolOAIIdx = oaiIdx
								blkIdx, opened := toolBlockByOAI[oaiIdx]
								if !opened {
									closeSingleBlock()
									blkIdx = nextBlockIdx
									nextBlockIdx++
									toolBlockByOAI[oaiIdx] = blkIdx
									openToolOrder = append(openToolOrder, blkIdx)
									if tcID == "" {
										tcID = "toolu_" + strings.ReplaceAll(uuid.NewString(), "-", "")[:16]
									}
									toolIDToOAI[tcID] = oaiIdx
									emit("content_block_start", map[string]any{
										"type": "content_block_start", "index": blkIdx,
										"content_block": map[string]any{"type": "tool_use", "id": tcID, "name": tcName, "input": map[string]any{}},
									})
								} else if tcID != "" {
									toolIDToOAI[tcID] = oaiIdx
								}
								if argChunk != "" {
									accRunes += utf8.RuneCountInString(argChunk)
									emit("content_block_delta", map[string]any{
										"type": "content_block_delta", "index": blkIdx,
										"delta": map[string]any{"type": "input_json_delta", "partial_json": argChunk},
									})
								}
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
		emit("error", map[string]any{
			"type": "error",
			"error": map[string]string{
				"type":    anthropicErrorType(streamStatus),
				"message": RedactSecretText(streamErrMsg),
			},
		})
	} else {
		for _, p := range pending {
			emitText(p.kind, p.body.String())
		}
		closeOpenBlock()
		if compTok == 0 {
			compTok = (accRunes + 2) / 3
		}
		emit("message_delta", map[string]any{
			"type":  "message_delta",
			"delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil},
			"usage": map[string]any{"output_tokens": compTok},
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
			ShouldTripCircuit: streamStatus == http.StatusBadGateway || streamStatus == http.StatusGatewayTimeout,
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
			blocks = append(blocks, map[string]any{"type": "thinking", "thinking": thinking})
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
		emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "thinking", "thinking": ""}})
		emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "thinking_delta", "thinking": thinking}})
		emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
		idx++
	}
	emit("content_block_start", map[string]any{"type": "content_block_start", "index": idx, "content_block": map[string]any{"type": "text", "text": ""}})
	emit("content_block_delta", map[string]any{"type": "content_block_delta", "index": idx, "delta": map[string]any{"type": "text_delta", "text": text}})
	emit("content_block_stop", map[string]any{"type": "content_block_stop", "index": idx})
	emit("message_delta", map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": stopReason, "stop_sequence": nil}, "usage": map[string]any{"output_tokens": outTok}})
	emit("message_stop", map[string]any{"type": "message_stop"})
}

// resolveStreamToolCallIndex 从 OpenAI 流式 delta.tool_calls 条目提取稳定工具调用序号；缺失 index 时按工具 ID 或活跃槽位兜底。
func resolveStreamToolCallIndex(tcm map[string]any, tcID string, active map[int]int, idToIdx map[string]int, lastIdx int) int {
	if rawIdx, exists := tcm["index"]; exists && rawIdx != nil {
		switch v := rawIdx.(type) {
		case float64:
			return int(v)
		case int:
			return v
		case int64:
			return int(v)
		}
	}
	if tcID != "" {
		if existing, ok := idToIdx[tcID]; ok {
			return existing
		}
		return len(active)
	}
	return lastIdx
}
