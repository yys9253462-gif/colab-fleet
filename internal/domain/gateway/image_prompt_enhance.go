// 包 gateway 的图像生成提示词智能扩写器（复用站内在线对话大模型，免额外观测显存、失败自动优雅回退原文）。
package gateway

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

const imagePromptEnhanceTimeout = 25 * time.Second

const imagePromptEnhanceSystemPrompt = `你是一名顶级商业摄影指导与开源生图提示词大师。请把用户的简短绘图需求扩写成一段连贯、极具画面感的高质量生图提示词。
要求：
1. 严格保留用户提到的全部主体、数量、方位、风格线索与双引号/书名号内的文字内容（中文海报汉字须原样保留在引号内，绝不篡改或翻译错别字）。
2. 补充具体且自然的画面要素：构图与景别、主体外观与材质纹理、自然光影与色温、环境层次与氛围、真实相机镜头质感（杜绝空洞堆砌“高清/8K/大师级”等无效词）。
3. 严禁出现寒暄、解释、标题、Markdown 列表或额外引号包裹，直接输出最终一段可用提示词正文（120~320 字左右）。`

var thinkTagStripRe = regexp.MustCompile(`(?is)<think>.*?</think>`)

// hasNativeImagePromptEnhancer 判断目标生图模型是否自带内置高质量提示词增强器（避免未指定外部对话模型时重复扩写）。
func hasNativeImagePromptEnhancer(modelName string) bool {
	low := strings.ToLower(strings.TrimSpace(modelName))
	return strings.Contains(low, "ernie-image") || strings.Contains(low, "flux-3-image")
}

// keyHasScope 判断网关密钥是否具备目标协议作用域权限。
func keyHasScope(key GatewayKey, scope string) bool {
	if len(key.Scopes) == 0 {
		return true
	}
	for _, s := range key.Scopes {
		if strings.EqualFold(strings.TrimSpace(s), scope) {
			return true
		}
	}
	return false
}

// resolvePromptEnhancerTarget 选择用于扩写生图提示词的站内健康在线对话部署（遵循密钥作用域与白名单边界）。
func (s *Service) resolvePromptEnhancerTarget(
	ctx context.Context,
	cfg GatewayConfig,
	key GatewayKey,
	explicitModel string,
) (RouteTarget, bool) {
	if !keyHasScope(key, "chat") {
		return RouteTarget{}, false
	}
	cleanModel := strings.TrimSpace(explicitModel)
	if cleanModel != "" {
		cands, _, err := s.resolveModelTargetsWithConfig(ctx, cfg, cleanModel, "chat", key.AllowedModels)
		if err != nil || len(cands) == 0 {
			return RouteTarget{}, false
		}
		return cands[0], true
	}
	all, err := s.loadActiveDeployments(ctx)
	if err != nil {
		return RouteTarget{}, false
	}
	var healthy []RouteTarget
	for _, t := range all {
		if t.Modality != "chat" || s.IsCircuitOpen(t.NodeID) {
			continue
		}
		if len(key.AllowedModels) > 0 && !slices.ContainsFunc(key.AllowedModels, func(a string) bool {
			return modelNameMatchLevel(t.ModelName, a) > 0
		}) {
			continue
		}
		healthy = append(healthy, t)
	}
	if len(healthy) == 0 {
		return RouteTarget{}, false
	}
	// 优先低延迟健康对话节点（loadActiveDeployments 已按创建时间倒序）
	best := healthy[0]
	for _, c := range healthy[1:] {
		if c.AvgLatencyMS < best.AvgLatencyMS {
			best = c
		}
	}
	return best, true
}

// cleanExpandedImagePrompt 清洗对话模型偶尔残留的思考标签与外层引号，并限定安全长度上限。
func cleanExpandedImagePrompt(raw string) string {
	s := thinkTagStripRe.ReplaceAllString(raw, "")
	s = strings.TrimSpace(s)
	s = strings.Trim(s, "\"'“”`")
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	if utf8.RuneCountInString(s) > 2500 {
		rs := []rune(s)
		s = strings.TrimSpace(string(rs[:2500]))
	}
	return s
}

// maybeEnhanceImagePrompt 在请求或热调显式开启 enhance_prompt 时，调用站内健康对话模型将简短描述扩写为精细生图提示词；
// 任何异常、超时或无可用对话节点均优雅回退原文，绝不阻断出图主流程。
func (s *Service) maybeEnhanceImagePrompt(
	ctx context.Context,
	cfg GatewayConfig,
	key GatewayKey,
	imgTarget RouteTarget,
	forward map[string]any,
) (origPrompt, expandedPrompt, enhancerModel string) {
	explicitModel := strings.TrimSpace(asString(forward["prompt_enhancer_model"]))
	delete(forward, "prompt_enhancer_model")

	enhanceOn, _ := forward["enhance_prompt"].(bool)
	if !enhanceOn && explicitModel == "" {
		return "", "", ""
	}
	orig := strings.TrimSpace(asString(forward["prompt"]))
	if orig == "" {
		return "", "", ""
	}
	// 模型自带专用提示词增强器且未显式指定外部对话模型时，优先交给模型原厂扩写器，避免双重改写。
	if explicitModel == "" && hasNativeImagePromptEnhancer(imgTarget.ModelName) {
		return orig, "", ""
	}
	chatTarget, ok := s.resolvePromptEnhancerTarget(ctx, cfg, key, explicitModel)
	if !ok {
		return orig, "", ""
	}
	enhCtx, cancel := context.WithTimeout(ctx, imagePromptEnhanceTimeout)
	defer cancel()

	chatReq := map[string]any{
		"model": chatTarget.ModelName,
		"messages": []map[string]any{
			{"role": "system", "content": imagePromptEnhanceSystemPrompt},
			{"role": "user", "content": orig},
		},
		"temperature": 0.6,
		"max_tokens":  450,
		"stream":      false,
		"chat_template_kwargs": map[string]any{
			"enable_thinking":  false,
			"reasoning_effort": disabledReasoningEffortForModel(chatTarget.ModelName),
		},
	}
	respBody, _, err := func() ([]byte, http.Header, error) {
		release := s.beginNodeInFlight(chatTarget.NodeID)
		defer release()
		return s.postJSONToTarget(enhCtx, chatTarget, "/v1/chat/completions", "提示词扩写引擎", chatReq, imagePromptEnhanceTimeout)
	}()
	if err != nil {
		slog.Warn("网关生图提示词扩写失败，已优雅回退原始提示词", "chat_model", chatTarget.ModelName, "err", RedactSecretText(err.Error()))
		return orig, "", ""
	}
	var parsed struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(respBody, &parsed) != nil || len(parsed.Choices) == 0 {
		return orig, "", ""
	}
	expanded := cleanExpandedImagePrompt(parsed.Choices[0].Message.Content)
	if expanded == "" {
		return orig, "", ""
	}
	forward["prompt"] = expanded
	forward["enhance_prompt"] = false
	return orig, expanded, chatTarget.ModelName
}

// patchEnhancedRevisedPrompt 将网关扩写后的提示词与元数据写回生图 JSON 响应，便于前端试验场展示与复用。
func patchEnhancedRevisedPrompt(body []byte, origPrompt, expandedPrompt, enhancerModel string) []byte {
	if expandedPrompt == "" || len(body) == 0 {
		return body
	}
	var doc map[string]any
	if err := json.Unmarshal(body, &doc); err != nil || doc == nil {
		return body
	}
	if data, ok := doc["data"].([]any); ok {
		for _, item := range data {
			if m, ok := item.(map[string]any); ok {
				m["revised_prompt"] = expandedPrompt
			}
		}
	}
	doc["x_nexus_prompt_enhancer"] = map[string]any{
		"original_prompt": origPrompt,
		"revised_prompt":  expandedPrompt,
		"enhancer_model":  enhancerModel,
	}
	patched, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return patched
}
