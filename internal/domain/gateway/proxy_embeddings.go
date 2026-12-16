// 包 gateway 的 OpenAI 兼容文本向量嵌入（POST /v1/embeddings）转发与演练数据面实现。
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// handleEmbeddings 承载 OpenAI 标准 /v1/embeddings 向量化接口（校验 embeddings 作用域并路由至健康推理节点）。
func (s *Service) handleEmbeddings(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	key, r := s.authenticateV1(w, r, "embeddings", "openai-embeddings")
	if r == nil {
		return
	}
	payload, err := readJSONMap(w, r)
	if err != nil {
		writeJSONBodyReadError(w, "openai", err)
		return
	}
	modelName, modelErrCode, modelErrMsg := validateRequestModelName(payload["model"])
	if modelErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, modelErrMsg, "invalid_request_error", modelErrCode)
		return
	}
	if payload["input"] == nil {
		writeOpenAIError(w, http.StatusBadRequest, "缺少必填字段 input", "invalid_request_error", "missing_input")
		return
	}
	if !s.enforceKeyModelAccess(w, r, key, modelName, "openai-embeddings", started) {
		return
	}

	cfg, _ := s.GetConfig(r.Context())
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "chat", key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "openai-embeddings", started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-embeddings", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	if s.RuntimeMode(r.Context()) == core.ModeSimulation {
		target := targets[0]
		inputs, tokenCounts := extractEmbeddingInputEntries(payload["input"])
		promptTok := 0
		dataItems := make([]map[string]any, 0, max(1, len(inputs)))
		if len(inputs) == 0 {
			inputs = []string{""}
			tokenCounts = []int{1}
		}
		for idx, txt := range inputs {
			tok := 0
			if idx < len(tokenCounts) && tokenCounts[idx] > 0 {
				tok = tokenCounts[idx]
			} else {
				tok = max(1, estimateTokens(txt))
			}
			promptTok += tok
			dataItems = append(dataItems, map[string]any{
				"object":    "embedding",
				"index":     idx,
				"embedding": []float64{0.125, -0.25, 0.5, 0.0625},
			})
		}
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-embeddings", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeSimulation),
			PromptTokens: promptTok, LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		w.Header().Set("X-Nexus-Node-Id", target.NodeID)
		w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
		writeJSON(w, http.StatusOK, map[string]any{
			"object": "list",
			"model":  target.ModelName,
			"data":   dataItems,
			"usage":  map[string]any{"prompt_tokens": promptTok, "total_tokens": promptTok},
		})
		return
	}

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "chat")

	var lastErr error
	var lastNodeID string
	for i := 0; i < maxAttempts; i++ {
		target := targets[i]
		lastNodeID = target.NodeID
		forward := cloneShallowMap(payload)
		if strings.TrimSpace(target.ModelName) != "" {
			forward["model"] = target.ModelName
		}
		body, respHdr, callErr := s.postJSONToTarget(r.Context(), target, "/v1/embeddings", "向量嵌入引擎", forward, timeout)
		if callErr == nil {
			s.RecordNodeSuccess(target.NodeID)
			var parsed map[string]any
			promptTok := 0
			if json.Unmarshal(body, &parsed) == nil {
				promptTok, _ = extractUsageInts(parsed)
			}
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-embeddings", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeLive),
				PromptTokens: promptTok, LatencyMS: time.Since(started).Milliseconds(),
			})
			copyPassthroughHeaders(w.Header(), respHdr)
			ct := respHdr.Get("Content-Type")
			if ct == "" {
				ct = "application/json; charset=utf-8"
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("X-Nexus-Node-Id", target.NodeID)
			w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		lastErr = callErr
		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: "openai-embeddings", Model: modelName, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			return
		}
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-embeddings", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			writeUpstreamStatusError(w, upErr)
			return
		}
		s.RecordNodeFailure(r.Context(), target.NodeID, lastErr.Error())
	}

	errMsg := "向量嵌入上游全部候选节点不可用"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-embeddings", Model: modelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
}

// extractEmbeddingInputTexts 兼容 OpenAI /v1/embeddings 全部四种合法 input 形态：
// 单段文本、字符串数组、单条整数令牌数组（[]int）以及多条整数令牌二维数组（[][]int）。
func extractEmbeddingInputTexts(raw any) []string {
	texts, _ := extractEmbeddingInputEntries(raw)
	return texts
}

func extractEmbeddingInputEntries(raw any) (texts []string, tokenCounts []int) {
	switch v := raw.(type) {
	case string:
		return []string{v}, []int{max(1, estimateTokens(v))}
	case []string:
		texts = make([]string, 0, len(v))
		tokenCounts = make([]int, 0, len(v))
		for _, s := range v {
			texts = append(texts, s)
			tokenCounts = append(tokenCounts, max(1, estimateTokens(s)))
		}
		return texts, tokenCounts
	case []int:
		if len(v) == 0 {
			return nil, nil
		}
		parts := make([]string, len(v))
		for i, n := range v {
			parts[i] = strconv.Itoa(n)
		}
		return []string{strings.Join(parts, " ")}, []int{len(v)}
	case [][]int:
		for _, row := range v {
			if len(row) == 0 {
				continue
			}
			parts := make([]string, len(row))
			for i, n := range row {
				parts[i] = strconv.Itoa(n)
			}
			texts = append(texts, strings.Join(parts, " "))
			tokenCounts = append(tokenCounts, len(row))
		}
		return texts, tokenCounts
	case []any:
		if len(v) == 0 {
			return nil, nil
		}
		// 判断是否为单条整数令牌数组（如 JSON 反序列化后的 []float64）
		if tokParts, ok := parseIntTokenSlice(v); ok {
			return []string{strings.Join(tokParts, " ")}, []int{len(tokParts)}
		}
		texts = make([]string, 0, len(v))
		tokenCounts = make([]int, 0, len(v))
		for _, item := range v {
			switch elem := item.(type) {
			case string:
				texts = append(texts, elem)
				tokenCounts = append(tokenCounts, max(1, estimateTokens(elem)))
			case []any:
				if tokParts, ok := parseIntTokenSlice(elem); ok {
					texts = append(texts, strings.Join(tokParts, " "))
					tokenCounts = append(tokenCounts, len(tokParts))
				}
			}
		}
		return texts, tokenCounts
	default:
		return nil, nil
	}
}

func parseIntTokenSlice(items []any) ([]string, bool) {
	if len(items) == 0 {
		return nil, false
	}
	parts := make([]string, 0, len(items))
	for _, item := range items {
		switch n := item.(type) {
		case float64:
			if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < 0 {
				return nil, false
			}
			parts = append(parts, strconv.FormatInt(int64(n), 10))
		case int:
			if n < 0 {
				return nil, false
			}
			parts = append(parts, strconv.Itoa(n))
		case int64:
			if n < 0 {
				return nil, false
			}
			parts = append(parts, strconv.FormatInt(n, 10))
		default:
			return nil, false
		}
	}
	return parts, true
}
