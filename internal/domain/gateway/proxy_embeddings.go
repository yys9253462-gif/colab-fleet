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
	if err := validateEmbeddingInput(payload["input"]); err != nil {
		writeOpenAIError(w, http.StatusBadRequest, err.Error(), "invalid_request_error", "invalid_input")
		return
	}
	if !s.enforceKeyModelAccess(w, r, key, modelName, "openai-embeddings", started) {
		return
	}

	cfg, _ := s.GetConfig(r.Context())
	// B05-F-10：单次数据面请求在路由前固定运行模式快照，杜绝并发切换 live/simulation 导致路由、执行与审计分裂。
	mode := s.RuntimeMode(r.Context())
	r = r.WithContext(withSampledMode(r.Context(), mode))
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "chat", key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "openai-embeddings", started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-embeddings", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(mode),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	if mode == core.ModeSimulation {
		target := targets[0]
		inputs, tokenCounts := extractEmbeddingInputEntries(payload["input"])
		if len(inputs) == 0 {
			writeOpenAIError(w, http.StatusBadRequest, "字段 input 必须为字符串、非空字符串数组或非空非负整数词元数组", "invalid_request_error", "invalid_input")
			return
		}
		promptTok := 0
		dataItems := make([]map[string]any, 0, len(inputs))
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
			Protocol: "openai-embeddings", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeSimulation),
			PromptTokens: promptTok, LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		w.Header().Set("X-Content-Type-Options", "nosniff")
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
	failoverDeadline := started.Add(computeFailoverBudget(timeout, maxAttempts))

	var lastErr error
	var lastUpErr *UpstreamStatusError
	var lastNodeID string
	lastModelName := canonicalLoggedModelName(targets[0].ModelName, modelName)
	attempted := 0
	skippedByCircuit := 0
	for i := 0; i < len(targets) && attempted < maxAttempts; i++ {
		if attempted > 0 && time.Until(failoverDeadline) <= 0 {
			break
		}
		target := targets[i]
		attemptTimeout := timeout
		if maxAttempts > 1 {
			if rem := time.Until(failoverDeadline); rem > 0 && rem < attemptTimeout {
				attemptTimeout = rem
			}
		}
		cbTok, cbOK := s.tryAcquireCircuitAttempt(target.NodeID, attemptTimeout)
		if !cbOK {
			skippedByCircuit++
			continue
		}
		attempted++
		lastNodeID = target.NodeID
		loggedModel := canonicalLoggedModelName(target.ModelName, modelName)
		lastModelName = loggedModel
		forward := cloneShallowMap(payload)
		if strings.TrimSpace(target.ModelName) != "" {
			forward["model"] = target.ModelName
		}
		body, respHdr, callErr := func() ([]byte, http.Header, error) {
			release := s.beginNodeInFlight(target.NodeID)
			defer release()
			return s.postJSONToTarget(r.Context(), target, "/v1/embeddings", "向量嵌入引擎", forward, attemptTimeout)
		}()
		if callErr == nil {
			s.recordNodeSuccessWithToken(cbTok)
			s.recordDeploymentSuccess(deploymentCircuitKey(target))
			// 仅反序列化顶层 usage 字段，跳过可能高达 64 MiB 的 data 向量数组，消除全包 map[string]any 内存放大。
			var usageEnv struct {
				Usage map[string]any `json:"usage"`
			}
			promptTok := 0
			if json.Unmarshal(body, &usageEnv) == nil && usageEnv.Usage != nil {
				promptTok, _ = reportedChatCounts(usageEnv.Usage)
				promptTok = max(0, promptTok)
			}
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-embeddings", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeLive),
				PromptTokens: promptTok, LatencyMS: time.Since(started).Milliseconds(),
			})
			copyPassthroughHeaders(w.Header(), respHdr)
			w.Header().Set("X-Content-Type-Options", "nosniff")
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
			Protocol: "openai-embeddings", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			s.releaseCircuitProbe(cbTok)
			return
		}
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.releaseCircuitProbe(cbTok)
			lastUpErr = upErr
			hasMoreTargets := i+1 < len(targets) && attempted < maxAttempts
			if upErr.ShouldTripDeployment {
				s.recordDeploymentEngineFailure(r.Context(), deploymentCircuitKey(target), target.NodeID, upErr.Message)
				if upErr.ShouldFailover && hasMoreTargets {
					continue
				}
			}
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-embeddings", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			setGatewayAttemptHeaders(w, target.NodeID, string(core.ModeLive))
			writeUpstreamStatusError(w, upErr)
			return
		}
		lastUpErr = nil
		s.recordNodeFailureWithToken(r.Context(), cbTok, lastErr.Error())
	}

	if attempted == 0 && skippedByCircuit > 0 {
		code := writeRouteError(w, ErrNoHealthyNodes)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-embeddings", Model: lastModelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: ErrNoHealthyNodes.Error(),
		})
		return
	}

	if lastUpErr != nil && !lastUpErr.ShouldTripCircuit {
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-embeddings", Model: lastModelName, NodeID: lastNodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: lastUpErr.StatusCode, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: lastUpErr.Message,
		})
		setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
		writeUpstreamStatusError(w, lastUpErr)
		return
	}

	errMsg := "向量嵌入上游全部候选节点不可用"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-embeddings", Model: lastModelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
}

// canonicalLoggedModelName 返回已解析目标部署的规范模型名，仅在目标模型名为空时回退客户端传入名，
// 确保同一规范模型经由全名与无歧义短名调用时在计量指标中归并统计。
func canonicalLoggedModelName(targetModelName, fallbackModelName string) string {
	if canonical := strings.TrimSpace(targetModelName); canonical != "" {
		return canonical
	}
	return fallbackModelName
}

// expectedEmbeddingCount 从已通过 validateEmbeddingInput 校验的输入形态推导期望返回的嵌入向量条数：
// 单字符串与一维词元数组期望 1 条；字符串数组与二维词元数组期望元素个数；无法判定时返回 0。
func expectedEmbeddingCount(raw any) int {
	switch v := raw.(type) {
	case string:
		return 1
	case []string:
		return len(v)
	case []int:
		if len(v) == 0 {
			return 0
		}
		return 1
	case [][]int:
		return len(v)
	case []any:
		if len(v) == 0 {
			return 0
		}
		if _, ok := parseIntTokenSlice(v); ok {
			return 1
		}
		return len(v)
	default:
		return 0
	}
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

const maxSafeEmbeddingTokenID = 9007199254740991 // IEEE-754 双精度浮点数最大精确整数（2^53 - 1）

// validateEmbeddingInput 严格校验 OpenAI /v1/embeddings 合法 input 形态：
// 仅允许单段字符串、非空字符串数组、非空非负安全整数一维或二维词元数组，其余一律拒绝为 400 invalid_input。
func validateEmbeddingInput(raw any) error {
	const errMsg = "字段 input 必须为字符串、非空字符串数组或非空非负安全整数词元数组"
	switch v := raw.(type) {
	case string:
		return nil
	case []string:
		if len(v) == 0 {
			return errors.New("字段 input 数组不能为空")
		}
		return nil
	case []int:
		if len(v) == 0 {
			return errors.New("字段 input 词元数组不能为空")
		}
		for _, n := range v {
			if n < 0 || int64(n) > maxSafeEmbeddingTokenID {
				return errors.New(errMsg)
			}
		}
		return nil
	case [][]int:
		if len(v) == 0 {
			return errors.New("字段 input 词元二维数组不能为空")
		}
		for _, row := range v {
			if len(row) == 0 {
				return errors.New("字段 input 词元二维数组不能包含空子数组")
			}
			for _, n := range row {
				if n < 0 || int64(n) > maxSafeEmbeddingTokenID {
					return errors.New(errMsg)
				}
			}
		}
		return nil
	case []any:
		if len(v) == 0 {
			return errors.New("字段 input 数组不能为空")
		}
		// 1) 一维非负安全整数词元数组
		if _, ok := parseIntTokenSlice(v); ok {
			return nil
		}
		// 2) 非空字符串数组（全部元素必须为 string）
		allStrings := true
		for _, item := range v {
			if _, ok := item.(string); !ok {
				allStrings = false
				break
			}
		}
		if allStrings {
			return nil
		}
		// 3) 二维非负安全整数词元数组（全部元素必须为非空合法词元子数组）
		for _, item := range v {
			sub, ok := item.([]any)
			if !ok {
				return errors.New(errMsg)
			}
			if _, ok := parseIntTokenSlice(sub); !ok {
				return errors.New(errMsg)
			}
		}
		return nil
	default:
		return errors.New(errMsg)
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
			if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < 0 || n > maxSafeEmbeddingTokenID {
				return nil, false
			}
			parts = append(parts, strconv.FormatInt(int64(n), 10))
		case int:
			if n < 0 || int64(n) > maxSafeEmbeddingTokenID {
				return nil, false
			}
			parts = append(parts, strconv.Itoa(n))
		case int64:
			if n < 0 || n > maxSafeEmbeddingTokenID {
				return nil, false
			}
			parts = append(parts, strconv.FormatInt(n, 10))
		default:
			return nil, false
		}
	}
	return parts, true
}
