package recipes

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func (s *Service) assembleDeploymentOut(raw deploymentRawRecord, rec *RecipeOut, publicOrigin string, oneTimeRawKey *string) RecipeDeploymentOut {
	out := raw.out
	out.ElapsedSeconds = computeDeploymentElapsedSeconds(out.CreatedAt, out.ReadyAt, out.Status, s.nowUTC())
	out.Params = map[string]any{}
	_ = json.Unmarshal([]byte(raw.paramsRaw), &out.Params)
	if raw.accessURL.Valid && raw.accessURL.String != "" {
		v := raw.accessURL.String
		out.AccessURL = &v
	}
	out.Logs = []string{}
	_ = json.Unmarshal([]byte(raw.logsRaw), &out.Logs)

	protocol := raw.protocol
	if protocol == "" {
		protocol = string(catalog.ProtocolChat)
	}
	if rec != nil {
		out.EngineType = ResolveAdapter(*rec).EngineKind()
		// 历史内置音频合成部署兼容：旧版 openai-audio 自动识别为 audio-speech，但不影响内置语音转写 ASR。
		// 克隆或社区导入且未声明协议的 tts-server 历史部署同样只提供语音合成。
		if protocol == string(catalog.ProtocolAudio) && (rec.Builtin && rec.Category == string(catalog.CategoryAudio) || isUndeclaredTTSServer(*rec)) {
			if declaredGatewayProtocol(rec.WorkflowJSON) == catalog.ProtocolAudioTranscriptions {
				protocol = string(catalog.ProtocolAudioTranscriptions)
			} else {
				protocol = string(catalog.ProtocolAudioSpeech)
			}
		}
		out.TuningProtocol = protocol
		deriveTuningParamMeta(&out, *rec)
	} else {
		out.TuningProtocol = protocol
	}
	out.RuntimeTuning = parseRuntimeTuning(raw.tuningRaw, out.TuningProtocol)
	out.SupportsTuning = catalog.SupportsTuningProtocol(catalog.Protocol(out.TuningProtocol))

	// 动态刷新公网接入地址与开箱即用客户端代码模板
	baseURL, endpointURL := raw.baseURL, raw.endpointURL
	if strings.TrimSpace(publicOrigin) != "" {
		baseURL, endpointURL = s.buildGatewayURLs(publicOrigin, protocol)
	}
	// 优先使用本次刚签发/重签的明文，否则自动解密库内静态密文（历史空密文老密钥安全回退仅展示前缀）
	var effectiveKeyPtr *string
	var unavailable, version string
	active := core.IsActiveDeploymentStatus(out.Status)
	if active {
		version = core.GatewayKeyVersion(raw.apiKeyID.String, raw.apiKeyHash)
		out.FixedModelKey = raw.apiKeyModel != "" && raw.apiKeyMode == out.Mode && raw.apiKeyModel == out.ModelName
		restricted := raw.apiKeyMode != "" || raw.apiKeyModel != ""
		hasKey := raw.apiKeyID.Valid && strings.TrimSpace(raw.apiKeyID.String) != ""
		if hasKey {
			unavailable = modelKeyBlockReason(raw.apiKeyEnabled, raw.apiKeyExpires, s.nowUTC())
		}
		if restricted && (raw.apiKeyMode != out.Mode || raw.apiKeyModel != "" && !out.FixedModelKey) {
			unavailable = "密钥与当前部署不匹配，请在网关密钥管理中核对"
		}
		if unavailable == "" && raw.apiKeyEnabled == 1 {
			if oneTimeRawKey != nil && core.HashToken(*oneTimeRawKey) == raw.apiKeyHash {
				effectiveKeyPtr = oneTimeRawKey
			} else if dec := s.decryptGatewayKey(raw.apiKeyEnc, raw.apiKeyHash); dec != "" {
				effectiveKeyPtr = &dec
			} else if restricted {
				unavailable = keyUnreadable
			}
		}
	}
	keyShow := "sk-nexus-YOUR_API_KEY"
	if effectiveKeyPtr != nil && *effectiveKeyPtr != "" {
		keyShow = *effectiveKeyPtr
	}
	curlEx, pyEx, presets := buildGatewayExamples(baseURL, endpointURL, protocol, out.ModelName, keyShow)
	var keyIDPtr *string
	if raw.apiKeyID.Valid && raw.apiKeyID.String != "" {
		v := raw.apiKeyID.String
		keyIDPtr = &v
	}
	keyNotice := "历史早期密钥未存静态密文，当前仅展示前缀；如需明文展示与一键复制可随时重签新密钥。"
	if effectiveKeyPtr != nil {
		keyNotice = "专属接口密钥已采用 AES-256-GCM 静态加密落盘，管理后台可直接复制使用。"
	}
	if unavailable != "" {
		keyNotice = unavailable
	} else if out.FixedModelKey {
		keyNotice = "同一模式下相同模型共用固定密钥，停服后保留，重签对全部显卡生效。"
	} else if !active {
		keyNotice = "历史部署不显示可用密钥。"
	}
	out.GatewayAccess = &GatewayAccessInfo{
		KeyVersion: version, KeyUnavailableReason: unavailable,
		BaseURL:       baseURL,
		EndpointURL:   endpointURL,
		Protocol:      protocol,
		ModelName:     out.ModelName,
		APIKey:        effectiveKeyPtr,
		APIKeyPrefix:  raw.apiKeyPref,
		APIKeyID:      keyIDPtr,
		CurlExample:   curlEx,
		PythonExample: pyEx,
		ClientPresets: presets,
		KeyNotice:     keyNotice,
	}
	return out
}

func deriveTuningParamMeta(out *RecipeDeploymentOut, rec RecipeOut) {
	out.AvailableQuantOptions = []string{}
	out.QuantParamKey = nil
	out.ContextParamKey = nil
	if out.TuningProtocol != string(catalog.ProtocolChat) {
		return
	}

	paramByKey := make(map[string]map[string]any, len(rec.ExtractedParams))
	for _, p := range rec.ExtractedParams {
		if k := strings.TrimSpace(toString(p["key"])); k != "" {
			paramByKey[k] = p
		}
	}
	for _, qk := range []string{"quantization", "quant_tag"} {
		if p, ok := paramByKey[qk]; ok {
			keyCopy := qk
			out.QuantParamKey = &keyCopy
			switch opts := p["options"].(type) {
			case []any:
				for _, raw := range opts {
					if s := strings.TrimSpace(toString(raw)); s != "" {
						out.AvailableQuantOptions = append(out.AvailableQuantOptions, s)
					}
				}
			case []string:
				for _, raw := range opts {
					if s := strings.TrimSpace(raw); s != "" {
						out.AvailableQuantOptions = append(out.AvailableQuantOptions, s)
					}
				}
			}
			break
		}
	}
	for _, ck := range []string{"max_model_len", "ctx_size"} {
		if _, ok := paramByKey[ck]; ok {
			keyCopy := ck
			out.ContextParamKey = &keyCopy
			break
		}
	}

	switch out.EngineType {
	case string(catalog.EngineVLLM):
		if out.ContextParamKey == nil {
			ck := "max_model_len"
			out.ContextParamKey = &ck
		}
		actualModel := strings.TrimSpace(out.ModelName)
		recipeRepo := strings.TrimSpace(rec.ModelRepo)
		modelOverridden := actualModel != "" && recipeRepo != "" && !strings.EqualFold(actualModel, recipeRepo)
		repoOrModel := actualModel
		defaultQuant := rec.DefaultQuant
		if repoOrModel == "" {
			repoOrModel = recipeRepo
		} else if modelOverridden {
			defaultQuant = ""
		}
		if isPrequantizedRepo(repoOrModel, defaultQuant) {
			// 实际运行原生预量化仓库（如 -FP8 / -AWQ / -GPTQ / -NVFP4 / -INT4 / -INT8）时，
			// 无论是否覆盖 model_id 均无条件清除动态量化选项，避免重配向 vLLM 注入非法动态量化参数。
			out.AvailableQuantOptions = []string{}
			out.QuantParamKey = nil
		} else if len(out.AvailableQuantOptions) == 0 {
			if out.QuantParamKey == nil {
				qk := "quantization"
				out.QuantParamKey = &qk
			}
			out.AvailableQuantOptions = []string{"bf16", "fp8", "bitsandbytes"}
		}
	case string(catalog.EngineLlamaServer):
		if out.ContextParamKey == nil {
			ck := "ctx_size"
			out.ContextParamKey = &ck
		}
		if out.QuantParamKey == nil {
			qk := "quant_tag"
			out.QuantParamKey = &qk
		}
		if len(out.AvailableQuantOptions) == 0 {
			out.AvailableQuantOptions = []string{"Q4_K_M", "Q4_K_S", "IQ4_XS", "Q5_K_M", "Q6_K", "Q8_0"}
		}
	case string(catalog.EngineStrata):
		if out.ContextParamKey == nil {
			ck := "ctx_size"
			out.ContextParamKey = &ck
		}
		// 若配方未显式声明多档 strata_variant 选项，保持 QuantParamKey 为空，防止前端展示无关量化下拉项。
		if p, ok := paramByKey["strata_variant"]; ok {
			var opts []string
			switch rawOpts := p["options"].(type) {
			case []any:
				for _, raw := range rawOpts {
					if s := strings.TrimSpace(toString(raw)); s != "" {
						opts = append(opts, s)
					}
				}
			case []string:
				for _, raw := range rawOpts {
					if s := strings.TrimSpace(raw); s != "" {
						opts = append(opts, s)
					}
				}
			}
			if len(opts) > 0 {
				qk := "strata_variant"
				out.QuantParamKey = &qk
				out.AvailableQuantOptions = opts
			}
		}
	case string(catalog.EngineBasalt):
		if out.ContextParamKey == nil {
			ck := "ctx_size"
			out.ContextParamKey = &ck
		}
		var opts []string
		if p, ok := paramByKey["basalt_variant"]; ok {
			switch rawOpts := p["options"].(type) {
			case []any:
				for _, raw := range rawOpts {
					if s := strings.TrimSpace(toString(raw)); s != "" {
						opts = append(opts, s)
					}
				}
			case []string:
				for _, raw := range rawOpts {
					if s := strings.TrimSpace(raw); s != "" {
						opts = append(opts, s)
					}
				}
			}
		}
		if len(opts) == 0 {
			opts = []string{"NVFP4", "MXFP8"}
		}
		qk := "basalt_variant"
		out.QuantParamKey = &qk
		out.AvailableQuantOptions = opts
	}
}

func (s *Service) buildGatewayURLs(publicOrigin, protocol string) (baseURL, endpointURL string) {
	origin := strings.TrimRight(strings.TrimSpace(publicOrigin), "/")
	if origin == "" {
		origin = strings.TrimRight(strings.TrimSpace(s.settings.PublicBaseURL), "/")
	}
	if origin == "" {
		port := s.settings.Port
		if port <= 0 {
			port = 8765
		}
		origin = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	baseURL = origin + "/v1"
	endpointURL = origin + endpointPathForProtocol(protocol)
	return baseURL, endpointURL
}

func parseRuntimeTuning(raw, protocol string) RuntimeTuningConfig {
	isChat := strings.EqualFold(strings.TrimSpace(protocol), string(catalog.ProtocolChat))
	var cfg RuntimeTuningConfig
	if isChat {
		cfg.ThinkingMode = "auto"
	}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cfg)
	}
	if isChat {
		if cfg.ThinkingMode == "" {
			cfg.ThinkingMode = "auto"
		}
	} else {
		// 非对话模态不携带思考开关及思考扩展字段，确保图像/视频/音频部署读回洁净无污染
		cfg.ThinkingMode = ""
		cfg.ReasoningEffort = nil
		cfg.ReasoningBudget = nil
	}
	return cfg
}
