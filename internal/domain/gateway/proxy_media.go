// 包 gateway 的多模态转发数据面（图像、视频、语音合成 512 字符限制、语音转写）与 chi /v1/* 挂载入口。
package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// MountV1Routes 将全部零缓冲 /v1/* 统一多协议推理端点挂载至 chi 路由器。
func MountV1Routes(r chi.Router, svc *Service) {
	r.Get("/v1/models", svc.handleListModels)
	r.Get("/v1/models/*", svc.handleRetrieveModel)
	r.Post("/v1/chat/completions", svc.handleChatCompletions)
	r.Post("/v1/messages", svc.handleAnthropicMessages)
	r.Post("/v1/embeddings", svc.handleEmbeddings)
	r.Post("/v1/images/generations", svc.handleImagesGenerations)
	r.Post("/v1/videos/generations", svc.handleVideosGenerations)
	r.Post("/v1/audio/speech", svc.handleAudioSpeech)
	r.Post("/v1/audio/transcriptions", svc.handleAudioTranscriptions)
}

func (s *Service) handleImagesGenerations(w http.ResponseWriter, r *http.Request) {
	s.handleJSONMediaForward(w, r, "images", "image", "openai-image", "/v1/images/generations", "图像生成引擎")
}

func (s *Service) handleVideosGenerations(w http.ResponseWriter, r *http.Request) {
	s.handleJSONMediaForward(w, r, "videos", "video", "openai-video", "/v1/videos/generations", "视频生成引擎")
}

func (s *Service) handleJSONMediaForward(
	w http.ResponseWriter,
	r *http.Request,
	scope, modality, protocol, upstreamPath, label string,
) {
	started := time.Now()
	key, r := s.authenticateV1(w, r, scope, protocol)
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
	if !s.enforceKeyModelAccess(w, r, key, modelName, protocol, started) {
		return
	}

	cfg, _ := s.GetConfig(r.Context())
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, modality, key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, protocol, started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(r.Context(), GatewayRequestLog{
			Protocol: protocol, Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	if s.RuntimeMode(r.Context()) == core.ModeSimulation {
		target := targets[0]
		if modality == "video" {
			forward := cloneShallowMap(payload)
			ApplyTuningToVideoPayload(forward, target.Tuning)
			if err := validateVideoSteps(target.ModelName, forward); err != nil {
				writeOpenAIError(w, http.StatusUnprocessableEntity, err.Error(), "invalid_request_error", "invalid_video_steps")
				return
			}
		}
		s.LogRequest(r.Context(), GatewayRequestLog{
			Protocol: protocol, Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeSimulation),
			LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		w.Header().Set("X-Nexus-Node-Id", target.NodeID)
		w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
		writeJSON(w, http.StatusOK, map[string]any{
			"created":      time.Now().Unix(),
			"data":         []any{simulationMediaItem(modality, modelName)},
			"x_nexus_meta": map[string]any{"node_id": target.NodeID, "mode": string(core.ModeSimulation), "modality": modality},
		})
		return
	}

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	// 视频模态通过 EffectiveUpstreamTimeout 强制保底 >=600s（防 412s 长视频冷推撞死在 300s 报 502）
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, modality)

	var lastErr error
	var lastNodeID string
	for i := 0; i < maxAttempts; i++ {
		target := targets[i]
		lastNodeID = target.NodeID
		forward := cloneShallowMap(payload)
		if strings.TrimSpace(target.ModelName) != "" {
			forward["model"] = target.ModelName
		}
		var origPrompt, expandedPrompt, enhancerModel string
		if modality == "image" {
			ApplyTuningToImagePayload(forward, target.Tuning)
			origPrompt, expandedPrompt, enhancerModel = s.maybeEnhanceImagePrompt(r.Context(), cfg, key, target, forward)
		} else {
			ApplyTuningToVideoPayload(forward, target.Tuning)
			if err := validateVideoSteps(target.ModelName, forward); err != nil {
				s.LogRequest(r.Context(), GatewayRequestLog{Protocol: protocol, Model: modelName, KeyID: key.ID, NodeID: target.NodeID,
					RoutingStrategy: strategy, StatusCode: http.StatusUnprocessableEntity, Mode: string(core.ModeLive), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: err.Error()})
				writeOpenAIError(w, http.StatusUnprocessableEntity, err.Error(), "invalid_request_error", "invalid_video_steps")
				return
			}
		}

		body, respHeaders, callErr := func() ([]byte, http.Header, error) {
			release := s.beginNodeInFlight(target.NodeID)
			defer release()
			return s.postJSONToTarget(r.Context(), target, upstreamPath, label, forward, timeout)
		}()
		if callErr == nil {
			if modality == "image" && expandedPrompt != "" {
				body = patchEnhancedRevisedPrompt(body, origPrompt, expandedPrompt, enhancerModel)
			}
			s.RecordNodeSuccess(target.NodeID)
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: protocol, Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(),
			})
			copyPassthroughHeaders(w.Header(), respHeaders)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Nexus-Node-Id", target.NodeID)
			w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
			ct := respHeaders.Get("Content-Type")
			if ct == "" {
				ct = "application/json; charset=utf-8"
			}
			w.Header().Set("Content-Type", ct)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: protocol, Model: modelName, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			return
		}
		lastErr = callErr
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.LogRequest(r.Context(), GatewayRequestLog{
				Protocol: protocol, Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			writeUpstreamStatusError(w, upErr)
			return
		}
		s.RecordNodeFailure(r.Context(), target.NodeID, lastErr.Error())
	}

	errMsg := fmt.Sprintf("%s全部候选节点不可用", label)
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(r.Context(), GatewayRequestLog{
		Protocol: protocol, Model: modelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
}

func validateVideoSteps(model string, payload map[string]any) error {
	steps := payload["num_inference_steps"]
	if steps == nil {
		steps = payload["steps"]
	}
	if steps == nil {
		return nil
	}
	n, err := strconv.Atoi(fmt.Sprint(steps))
	if err != nil || n < 1 || n > 200 {
		return errors.New("视频推理步数必须是 1 至 200 的整数")
	}
	return catalog.ValidateInferenceSteps(model, n)
}

func (s *Service) handleAudioSpeech(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	key, r := s.authenticateV1(w, r, "audio", "openai-audio")
	if r == nil {
		return
	}
	payload, err := readJSONMap(w, r)
	if err != nil {
		writeJSONBodyReadError(w, "openai", err)
		return
	}
	modelName, modelErrCode, modelErrMsg := validateRequestModelName(payload["model"])
	if modelErrMsg != "" && modelErrCode == "invalid_model" {
		writeOpenAIError(w, http.StatusBadRequest, modelErrMsg, "invalid_request_error", modelErrCode)
		return
	}
	inputText, _ := payload["input"].(string)
	if modelName == "" || strings.TrimSpace(inputText) == "" {
		writeOpenAIError(w, http.StatusBadRequest, "语音合成请求必须提供非空 model 与 input 字段", "invalid_request_error", "invalid_audio_request")
		return
	}
	// G-07：非字符串类型 voice 显式拒收 422（杜绝数组/对象绕过 512 字符限制直达上游），字符串严格校验 512 字符上限。
	var clientVoice string
	if rawVoice, exists := payload["voice"]; exists && rawVoice != nil {
		voiceStr, ok := rawVoice.(string)
		if !ok {
			writeOpenAIError(
				w,
				http.StatusUnprocessableEntity,
				"音色参数 voice 必须为字符串类型",
				"invalid_request_error",
				"invalid_audio_voice",
			)
			return
		}
		if len([]rune(voiceStr)) > MaxAudioVoiceChars {
			writeOpenAIError(
				w,
				http.StatusBadRequest,
				fmt.Sprintf("音色或曲风描述 voice 长度超出 %d 字符上限", MaxAudioVoiceChars),
				"invalid_request_error",
				"voice_too_long",
			)
			return
		}
		clientVoice = voiceStr
	}
	if !s.enforceKeyModelAccess(w, r, key, modelName, "openai-audio", started) {
		return
	}

	cfg, _ := s.GetConfig(r.Context())
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "audio-speech", key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "openai-audio", started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(r.Context(), GatewayRequestLog{
			Protocol: "openai-audio", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	// 「我的音色」与 G-07 顺序修复：按每个候选部署先独立应用部署级调优覆写（含 OverrideClient=true），再查自定义音色并校验最终待转发载荷。
	type preparedSpeechTarget struct {
		target     RouteTarget
		cloneVoice *resolvedVoice
		payload    map[string]any
	}
	voiceLookupCache := make(map[string]*resolvedVoice)
	lookupTargetVoice := func(name string) (*resolvedVoice, error) {
		keyName := strings.ToLower(strings.TrimSpace(name))
		if keyName == "" {
			return nil, nil
		}
		if cached, ok := voiceLookupCache[keyName]; ok {
			return cached, nil
		}
		v, vErr := s.lookupVoice(r.Context(), name)
		if vErr != nil {
			return nil, vErr
		}
		voiceLookupCache[keyName] = v
		return v, nil
	}

	prepared := make([]preparedSpeechTarget, 0, len(targets))
	var cloneUnsupportedMsg string
	var paramUnsupportedErr error
	cleanClientVoice := strings.TrimSpace(clientVoice)
	for _, t := range targets {
		effVoice := effectiveTargetVoice(clientVoice, t.Tuning)
		var cloneVoice *resolvedVoice
		var vErr error
		controls := catalog.BuiltinAudioControls(t.ModelName)
		// 仅内置及平台托管语音合成（tts-server）部署联查本地「我的音色」库，自定义启动命令或非内置家族模型直接透传原生音色名，防止重名误封杀 422。
		if t.builtinAudio {
			// 支持自由描述且不支持克隆的内置模型，曲风不应作为本地音色名查询。
			if controls.SupportsCustomVoice() || !controls.AcceptsVoice(effVoice) {
				cloneVoice, vErr = lookupTargetVoice(effVoice)
			}
			// 若过时热调音色既不被内置音色接受又不在本地音色库中（随后会被 compatibleAudioTuning 丢弃），
			// 回退按客户端显式传入音色重查本地音色库，避免误拒客户端合法克隆/训练音色。
			if vErr == nil && cloneVoice == nil && t.Tuning != nil && cleanClientVoice != "" {
				tuneVoice := strings.TrimSpace(t.Tuning.Voice)
				if tuneVoice != "" && strings.EqualFold(effVoice, tuneVoice) &&
					!strings.EqualFold(effVoice, cleanClientVoice) &&
					!controls.AcceptsVoice(effVoice) &&
					(controls.SupportsCustomVoice() || !controls.AcceptsVoice(cleanClientVoice)) {
					cloneVoice, vErr = lookupTargetVoice(cleanClientVoice)
				}
			}
		}
		if vErr != nil {
			writeOpenAIError(w, http.StatusInternalServerError, "读取音色失败", "server_error", "voice_lookup_failed")
			return
		}
		if cloneVoice != nil {
			supported, msg := targetSupportsCustomVoice(t, cloneVoice, modelName)
			if !supported {
				cloneUnsupportedMsg = msg
				continue
			}
		}
		checkPayload := cloneShallowMap(payload)
		delete(checkPayload, "lora_id")
		delete(checkPayload, "reference_audio_b64")
		delete(checkPayload, "reference_text")
		// 显式空字符串 response_format 视作未指定：在注入热调前删键，既不阻断热调默认格式注入，
		// 也避免保留空串键透传内置引擎触发 422（非空纯空白串仍保留由 validateSpeechTarget 报错拦截）。
		if rawFmt, ok := checkPayload["response_format"].(string); ok && rawFmt == "" {
			delete(checkPayload, "response_format")
		}
		// 先应用部署级调优覆写（确保 OverrideClient=true 对音色、格式、语速、步数与种子在校验前生效）。
		ApplyTuningToAudioPayload(checkPayload, compatibleAudioTuning(t))
		// 统一对字符串类型的 response_format 去首尾空白并转小写，确保转发上游与响应校验口径完全一致。
		if rawFmt, ok := checkPayload["response_format"].(string); ok {
			if normFmt := strings.ToLower(strings.TrimSpace(rawFmt)); normFmt != "" {
				checkPayload["response_format"] = normFmt
			} else if rawFmt == "" {
				delete(checkPayload, "response_format")
			}
		}
		if cloneVoice != nil {
			delete(checkPayload, "voice") // 克隆或训练音色由参考录音/权重决定声音，按默认音色通过参数校验
		}
		if vErr := validateSpeechTarget(t, checkPayload); vErr != nil {
			paramUnsupportedErr = vErr
			continue
		}
		prepared = append(prepared, preparedSpeechTarget{
			target:     t,
			cloneVoice: cloneVoice,
			payload:    checkPayload,
		})
	}
	if len(prepared) == 0 {
		if cloneUnsupportedMsg != "" {
			s.LogRequest(r.Context(), GatewayRequestLog{Protocol: "openai-audio", Model: modelName, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusUnprocessableEntity, LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: cloneUnsupportedMsg})
			writeOpenAIError(w, http.StatusUnprocessableEntity, cloneUnsupportedMsg, "invalid_request_error", "voice_clone_unsupported")
			return
		}
		errMsg := "音频合成请求包含当前模型不支持的参数"
		if paramUnsupportedErr != nil {
			errMsg = paramUnsupportedErr.Error()
		}
		s.LogRequest(r.Context(), GatewayRequestLog{Protocol: "openai-audio", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusUnprocessableEntity, LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg})
		writeOpenAIError(w, http.StatusUnprocessableEntity, errMsg, "invalid_request_error", "unsupported_audio_parameter")
		return
	}
	if s.RuntimeMode(r.Context()) == core.ModeSimulation {
		target := prepared[0].target
		if f, _ := prepared[0].payload["response_format"].(string); strings.TrimSpace(f) != "" && !strings.EqualFold(strings.TrimSpace(f), "wav") {
			writeOpenAIError(w, http.StatusUnprocessableEntity, "演练音频仅提供 WAV，请使用 response_format=wav", "invalid_request_error", "unsupported_audio_format")
			return
		}
		s.LogRequest(r.Context(), GatewayRequestLog{
			Protocol: "openai-audio", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeSimulation),
			LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		w.Header().Set("Content-Type", "audio/wav")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Nexus-Node-Id", target.NodeID)
		w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(simulationAudio)
		return
	}

	maxAttempts := min(len(prepared), max(1, cfg.MaxRetries+1))
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "audio")

	var lastErr error
	var lastNodeID string
	for i := 0; i < maxAttempts; i++ {
		cand := prepared[i]
		target := cand.target
		cloneVoice := cand.cloneVoice
		lastNodeID = target.NodeID
		forward := cloneShallowMap(cand.payload)
		if strings.TrimSpace(target.ModelName) != "" {
			forward["model"] = target.ModelName
		}
		if cloneVoice != nil {
			forward["voice"] = "default"
			if cloneVoice.kind == "lora" {
				forward["lora_id"] = cloneVoice.id
			} else if strings.Contains(strings.ToLower(target.ModelName), "drama-3") {
				refEntry := map[string]any{
					"audio_path": "data:audio/wav;base64," + base64.StdEncoding.EncodeToString(cloneVoice.audio),
				}
				if cloneVoice.refText != "" {
					refEntry["text"] = cloneVoice.refText
				}
				forward["references"] = []map[string]any{refEntry}
			} else {
				forward["reference_audio_b64"] = base64.StdEncoding.EncodeToString(cloneVoice.audio)
				if cloneVoice.refText != "" {
					forward["reference_text"] = cloneVoice.refText
				}
			}
		}
		body, respHeaders, callErr := func() ([]byte, http.Header, error) {
			release := s.beginNodeInFlight(target.NodeID)
			defer release()
			b, h, err := s.postJSONToTarget(r.Context(), target, "/v1/audio/speech", "语音与音乐合成引擎", forward, timeout)
			if pushErr, retried := s.retryAfterLoraPush(r.Context(), err, cloneVoice, target); retried {
				if pushErr != nil {
					err = pushErr
				} else {
					b, h, err = s.postJSONToTarget(r.Context(), target, "/v1/audio/speech", "语音与音乐合成引擎", forward, timeout)
				}
			}
			return b, h, err
		}()
		if callErr == nil {
			s.RecordNodeSuccess(target.NodeID)
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-audio", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(),
			})
			copyPassthroughHeaders(w.Header(), respHeaders)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			ct := respHeaders.Get("Content-Type")
			if ct == "" {
				ct = "audio/wav"
			}
			w.Header().Set("Content-Type", ct)
			w.Header().Set("X-Nexus-Node-Id", target.NodeID)
			w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: "openai-audio", Model: modelName, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			return
		}
		lastErr = callErr
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			// 大权重触发后台上传返回 503 voice_uploading 且仍有备节点时，跳过熔断继续尝试已缓存权重的备节点。
			if upErr.ErrorCode == "voice_uploading" && i+1 < maxAttempts {
				continue
			}
			s.LogRequest(r.Context(), GatewayRequestLog{
				Protocol: "openai-audio", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			writeUpstreamStatusError(w, upErr)
			return
		}
		s.RecordNodeFailure(r.Context(), target.NodeID, lastErr.Error())
	}

	errMsg := "语音合成上游全部候选节点不可用"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(r.Context(), GatewayRequestLog{
		Protocol: "openai-audio", Model: modelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
}

// effectiveTargetVoice 按单个候选部署的热调规则计算实际生效的音色名，避免多节点故障切换时把主节点默认音色误带给备用节点。
func effectiveTargetVoice(clientVoice string, tune *RuntimeTuning) string {
	voice := strings.TrimSpace(clientVoice)
	if tune != nil && (tune.OverrideClient || voice == "" || strings.EqualFold(voice, "default")) {
		if def := strings.TrimSpace(tune.Voice); def != "" {
			return def
		}
	}
	return voice
}

// targetSupportsCustomVoice 判断目标部署是否支持指定的克隆或训练自定义音色。
func targetSupportsCustomVoice(t RouteTarget, v *resolvedVoice, modelName string) (bool, string) {
	if v == nil {
		return true, ""
	}
	isLora := v.kind == "lora"
	ctrl := catalog.BuiltinAudioControls(t.ModelName)
	if t.builtinAudio && ((isLora && ctrl.TrainFamily != "" && ctrl.TrainFamily == v.trainModel) || (!isLora && ctrl.Clone)) {
		return true, ""
	}
	if isLora {
		return false, fmt.Sprintf("「%s」是用 %s 训练的音色，只能用 %s 合成，当前模型是 %s", v.name, catalog.TrainModelLabel(v.trainModel), catalog.TrainModelLabel(v.trainModel), modelName)
	}
	return false, fmt.Sprintf("模型 %s 不支持克隆音色「%s」，请改用 VoxCPM2、Qwen3-TTS Base、CosyVoice3、IndexTTS-2.5、MOSS-TTS、Drama-3、OmniVoice 或 Chatterbox 部署", modelName, v.name)
}

func (s *Service) postJSONToTarget(
	ctx context.Context,
	target RouteTarget,
	path, label string,
	payload map[string]any,
	timeout time.Duration,
) ([]byte, http.Header, error) {
	upCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	baseURL, err := s.resolveEndpoint(upCtx, target)
	if err != nil {
		return nil, nil, err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, err
	}
	req, err := http.NewRequestWithContext(upCtx, http.MethodPost, baseURL+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, nil, fmt.Errorf("%s连接异常：%s", label, RedactSecretText(err.Error()))
	}
	defer resp.Body.Close()

	// 视频生成响应体（含高帧率 MP4 的 Base64 编码）体积较大，放宽至 128 MiB；其他 JSON/音频响应维持 64 MiB 安全上限。
	var maxRespBytes int64 = 64 * 1024 * 1024
	if path == "/v1/videos/generations" {
		maxRespBytes = 128 * 1024 * 1024
	}
	raw, err := readBodyWithLimit(resp.Body, maxRespBytes)
	if err != nil {
		return nil, nil, fmt.Errorf("读取%s响应失败：%w", label, err)
	}
	if resp.StatusCode >= 400 {
		return nil, resp.Header, ClassifyUpstreamHTTPStatus(label, resp.StatusCode, raw)
	}
	format, _ := payload["response_format"].(string)
	format = strings.ToLower(strings.TrimSpace(format))
	if err := validateModelResponse(path, resp.Header.Get("Content-Type"), format, raw); err != nil {
		return nil, resp.Header, err
	}
	if path != "/v1/audio/speech" && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		resp.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	return raw, resp.Header, nil
}

// copyPassthroughHeaders 透传上游自定义元数据响应头（如 X-Nexus-*、X-Video-*、Content-Disposition）。
func copyPassthroughHeaders(dst, src http.Header) {
	for k, vals := range src {
		lower := strings.ToLower(k)
		if strings.HasPrefix(lower, "x-nexus-") || strings.HasPrefix(lower, "x-video-") || strings.HasPrefix(lower, "x-audio-") || lower == "content-disposition" {
			for _, v := range vals {
				dst.Add(k, v)
			}
		}
	}
}

// retryAfterLoraPush 节点上缺少训练音色权重（409 lora_missing）时，把服务器保存的训练结果推送过去；返回是否需要重试。
// 超过 300 MB（Qwen3-TTS 完整模型约 4 GB）时转为后台推送，本次请求返回 503 并提示稍后重试。
func (s *Service) retryAfterLoraPush(ctx context.Context, callErr error, voice *resolvedVoice, target RouteTarget) (error, bool) {
	var upErr *UpstreamStatusError
	if ctx.Err() != nil || voice == nil || voice.kind != "lora" || !errors.As(callErr, &upErr) || upErr.StatusCode != http.StatusConflict ||
		!strings.Contains(upErr.Message, "lora_missing") {
		return nil, false
	}
	dir := s.VoiceLoraDir(voice.id)
	size, err := dirSize(dir)
	if s.loraPusher == nil || dir == "" || err != nil || size == 0 {
		return &UpstreamStatusError{StatusCode: http.StatusUnprocessableEntity, Message: "训练音色「" + voice.name + "」没有保存在服务器上（可能只存到了谷歌云盘），无法传到这张卡"}, true
	}
	if size > 300<<20 {
		key := target.NodeID + "|" + voice.id
		s.pushMu.Lock()
		if s.pushing == nil {
			s.pushing = map[string]bool{}
		}
		running := s.pushing[key]
		if !running {
			s.pushing[key] = true
		}
		s.pushMu.Unlock()
		if !running {
			go func() {
				defer func() {
					s.pushMu.Lock()
					delete(s.pushing, key)
					s.pushMu.Unlock()
				}()
				pctx, cancel := context.WithTimeout(context.Background(), 90*time.Minute)
				defer cancel()
				if err := s.loraPusher(pctx, target.NodeID, voice.id, dir); err != nil {
					slog.Warn("后台推送训练音色失败", "node", target.NodeID, "voice", voice.id, "error", err)
				}
			}()
		}
		mins := max(1, int(size/(6<<20)/60)+1)
		return &UpstreamStatusError{StatusCode: http.StatusServiceUnavailable, ErrorCode: "voice_uploading",
			Message: fmt.Sprintf("正在把训练音色「%s」（%.1f GB）传到这张卡，约需 %d 分钟，请稍后重试", voice.name, float64(size)/(1<<30), mins)}, true
	}
	// 改用非阻塞通道等待共享推送：客户端取消时立即释放请求协程，后台共享推送仍以脱离取消的上下文完成。
	ch := s.voiceFlights.DoChan(target.NodeID+"|"+voice.id, func() (any, error) {
		pushCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Minute)
		defer cancel()
		return nil, s.loraPusher(pushCtx, target.NodeID, voice.id, dir)
	})
	select {
	case <-ctx.Done():
		return ctx.Err(), true
	case res := <-ch:
		if res.Err != nil {
			return fmt.Errorf("把训练音色推送到节点失败：%w", res.Err), true
		}
		// 推送完成时调用方可能已经断开，此时跳过同一节点上的第二次推理。
		return ctx.Err(), true
	}
}

func dirSize(dir string) (int64, error) {
	if dir == "" {
		return 0, errors.New("empty")
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0, err
	}
	var total int64
	for _, e := range entries {
		if info, err := e.Info(); err == nil && info.Mode().IsRegular() {
			total += info.Size()
		}
	}
	return total, nil
}
