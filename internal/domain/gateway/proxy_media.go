// 包 gateway 的多模态转发数据面（图像、视频、语音合成 512 字符限制、语音转写）与 chi /v1/* 挂载入口。
package gateway

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptrace"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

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
	r.Post("/v1/images/jobs", svc.handleCreateImageJob)
	r.Get("/v1/images/jobs/{id}", svc.handleGetImageJob)
	r.Get("/v1/images/jobs/{id}/events", svc.handleImageJobSSE)
	r.Get("/v1/images/jobs/{id}/ws", svc.handleImageJobWS)
	r.Post("/v1/images/jobs/{id}/cancel", svc.handleCancelImageJob)
	r.Get("/v1/images/files/{filename}", svc.handleServeImageFile)
	r.Post("/v1/videos/generations", svc.handleVideosGenerations)
	r.Post("/v1/videos/jobs", svc.handleCreateVideoJob)
	r.Get("/v1/videos/jobs/{id}", svc.handleGetVideoJob)
	r.Get("/v1/videos/jobs/{id}/events", svc.handleVideoJobSSE)
	r.Post("/v1/videos/jobs/{id}/cancel", svc.handleCancelVideoJob)
	r.Get("/v1/videos/files/{filename}", svc.handleServeVideoFile)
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
	var payload map[string]any
	var err error
	switch modality {
	case "image":
		payload, err = readJSONMapUseNumber(w, r)
	case "video":
		payload, err = readVideoJSONMap(w, r)
	default:
		payload, err = readJSONMap(w, r)
	}
	if err != nil {
		writeJSONBodyReadError(w, "openai", err)
		return
	}
	modelName, modelErrCode, modelErrMsg := validateRequestModelName(payload["model"])
	if modelErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, modelErrMsg, "invalid_request_error", modelErrCode)
		return
	}
	if modality == "image" {
		if asyncFlag, ok := payload["async"].(bool); ok && asyncFlag {
			s.submitAsyncImageJob(w, r, key, payload, started)
			return
		}
	}
	if modality == "video" {
		if asyncFlag, ok := payload["async"].(bool); ok && asyncFlag {
			s.submitAsyncVideoJob(w, r, key, payload, started)
			return
		}
	}
	if !s.enforceKeyModelAccess(w, r, key, modelName, protocol, started) {
		return
	}

	reqDepID, depErr := extractRequestedDeploymentID(r)
	if depErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, depErr.Error(), "invalid_request_error", "invalid_deployment_id")
		return
	}
	cfg, _ := s.GetConfig(r.Context())
	// B05-F-10：单次数据面请求在路由前固定运行模式快照，杜绝并发切换 live/simulation 导致路由、执行与审计分裂。
	mode := s.RuntimeMode(r.Context())
	r = r.WithContext(withRequestedDeploymentID(withSampledMode(r.Context(), mode), reqDepID))
	var videoMedia videoMediaRefs
	if modality == "video" {
		var vErr error
		videoMedia, vErr = normalizeAndValidateVideoPayload(payload)
		if vErr != nil {
			code := writeVideoValidationError(w, vErr)
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: protocol, Model: modelName, KeyID: key.ID,
				RoutingStrategy: cfg.RoutingStrategy, StatusCode: code, Mode: string(mode),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: vErr.Error(),
			})
			return
		}
	}
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, modality, key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, protocol, started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: protocol, Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(mode),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}
	if modality == "video" {
		var cErr error
		targets, cErr = compatibleVideoTargets(targets, videoMedia.HasFirstFrame, videoMedia.HasLastFrame)
		if cErr != nil {
			code := writeVideoValidationError(w, cErr)
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: protocol, Model: modelName, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: code, Mode: string(mode),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: cErr.Error(),
			})
			return
		}
	}

	if mode == core.ModeSimulation {
		target := targets[0]
		loggedModel := canonicalLoggedModelName(target.ModelName, modelName)
		if modality == "video" {
			forward := prepareVideoForward(payload, target)
			if err := validateVideoSteps(target.ModelName, forward); err != nil {
				s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
					Protocol: protocol, Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
					RoutingStrategy: strategy, StatusCode: http.StatusUnprocessableEntity, Mode: string(core.ModeSimulation),
					LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: err.Error(),
				})
				setGatewayAttemptHeaders(w, target.NodeID, string(core.ModeSimulation))
				writeOpenAIError(w, http.StatusUnprocessableEntity, err.Error(), "invalid_request_error", "invalid_video_steps")
				return
			}
		}
		simBody, _ := json.Marshal(map[string]any{
			"created":      time.Now().Unix(),
			"data":         []any{simulationMediaItem(modality, loggedModel)},
			"x_nexus_meta": map[string]any{"node_id": target.NodeID, "mode": string(core.ModeSimulation), "modality": modality},
		})
		if modality == "image" && resolveImageDeliveryMode(payload, false) == "file_url" {
			if rewritten, ok := s.rewriteImageBodyToFileURLs(simBody); ok {
				simBody = rewritten
				w.Header().Set("X-Nexus-Image-Delivery", "file_url")
			}
		}
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: protocol, Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeSimulation),
			LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Nexus-Node-Id", target.NodeID)
		w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(simBody)
		return
	}

	imageDelivery := "b64_json"
	imageCacheKey := ""
	if modality == "image" {
		imageDelivery = resolveImageDeliveryMode(payload, false)
		imageCacheKey = buildImageCacheKey(mode, key.ID, targets[0], payload, imageDelivery)
		if hit, ok := s.getImageCache(imageCacheKey); ok {
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: protocol, Model: canonicalLoggedModelName(targets[0].ModelName, modelName), KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(mode),
				LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
			})
			hitCT := hit.contentType
			if hitCT == "" {
				hitCT = "application/json; charset=utf-8"
			}
			w.Header().Set("Content-Type", hitCT)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Nexus-Node-Id", hit.nodeID)
			w.Header().Set("X-Nexus-Mode", hit.mode)
			w.Header().Set("X-Nexus-Cache", "HIT")
			if hit.delivery != "" {
				w.Header().Set("X-Nexus-Image-Delivery", hit.delivery)
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(hit.body)
			return
		}
	}

	// B05-F-06：对大体积图像/视频整包响应施加并发与预占字节背压保护，防止多路 64~128 MiB 响应叠加触发 OOM。
	reserveBytes := mediaImageAudioReserveBytes
	if modality == "video" {
		reserveBytes = mediaVideoReserveBytes
	}
	releaseMediaBudget, budgetOK := s.acquireMediaResponseBudget(reserveBytes)
	if !budgetOK {
		errMsg := "媒体生成响应内存背压保护已触发，请稍后重试"
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: protocol, Model: canonicalLoggedModelName(targets[0].ModelName, modelName), KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusServiceUnavailable, Mode: string(mode),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
		})
		w.Header().Set("Retry-After", "5")
		writeOpenAIError(w, http.StatusServiceUnavailable, errMsg, "service_unavailable_error", "media_backpressure")
		return
	}
	defer releaseMediaBudget()

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	// 视频与图像模态通过 EffectiveUpstreamTimeout 均强制保底 >=600s（防长视频与 65B 超大生图旗舰首图冷推撞死在 300s 报 502）
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, modality)
	failoverDeadline := started.Add(computeFailoverBudget(timeout, maxAttempts))

	// 请求级生图扩词记忆：客户端请求开启扩词时提前在多卡重试循环之外执行一次，并在取消后立即短路跳过生图节点调用。
	var enhanceMemo imagePromptEnhanceMemo
	if modality == "image" && len(targets) > 0 {
		preForward := prepareImageForward(payload, targets[0])
		_, _, _ = s.maybeEnhanceImagePromptCached(r.Context(), cfg, key, targets[0], preForward, &enhanceMemo)
		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: protocol, Model: canonicalLoggedModelName(targets[0].ModelName, modelName), NodeID: targets[0].NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			return
		}
	}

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
		var origPrompt, expandedPrompt, enhancerModel string
		syncJobHex := ""
		if modality == "image" {
			forward = prepareImageForward(payload, target)
			origPrompt, expandedPrompt, enhancerModel = s.maybeEnhanceImagePromptCached(r.Context(), cfg, key, target, forward, &enhanceMemo)
			if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
				Protocol: protocol, Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
			}) {
				s.releaseCircuitProbe(cbTok)
				return
			}
			// 同步生图同样由网关生成内部任务标识与远端绑定，传输中断时可核实远端是否真正停止，防盲目切换造成重复推理。
			syncJobHex = strings.TrimPrefix(newRandomJobID(), "imgjob-")
			forward["nexus_job_id"] = syncJobHex
			forward["nexus_timeout_seconds"] = min(1800, max(1, int((attemptTimeout+time.Second-1)/time.Second)))
		} else {
			forward = prepareVideoForward(payload, target)
			// 同步视频转发同样剥离客户端可能伪造的内部调度控制键（含大小写变体），与异步队列 prepareVideoForward 保持同源安全护栏。
			for k := range forward {
				switch strings.ToLower(strings.TrimSpace(k)) {
				case "nexus_job_id", "nexus_timeout_seconds":
					delete(forward, k)
				}
			}
			if err := validateVideoSteps(target.ModelName, forward); err != nil {
				s.releaseCircuitProbe(cbTok)
				s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{Protocol: protocol, Model: loggedModel, KeyID: key.ID, NodeID: target.NodeID,
					RoutingStrategy: strategy, StatusCode: http.StatusUnprocessableEntity, Mode: string(core.ModeLive), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: err.Error()})
				setGatewayAttemptHeaders(w, target.NodeID, string(core.ModeLive))
				writeOpenAIError(w, http.StatusUnprocessableEntity, err.Error(), "invalid_request_error", "invalid_video_steps")
				return
			}
			// 同步视频由网关生成受控内部任务标识与当前上游绑定，兼容旧节点时未确认停止一律按未知处理。
			syncJobHex = strings.TrimPrefix(newRandomVideoJobID(), "vidjob-")
			forward["nexus_job_id"] = syncJobHex
			forward["nexus_timeout_seconds"] = min(defaultVideoMaxTimeoutSeconds, max(1, int((attemptTimeout+time.Second-1)/time.Second)))
		}

		body, respHeaders, remoteOutcome, resolvedBaseURL, callErr := func() ([]byte, http.Header, syncMediaRemoteState, string, error) {
			release := s.beginNodeInFlight(target.NodeID)
			defer release()
			return s.postJSONToTargetTracked(r.Context(), target, upstreamPath, label, forward, attemptTimeout)
		}()
		if callErr == nil {
			rewrittenToFileURL := false
			if modality == "image" && imageDelivery == "file_url" {
				normalized, rewritten, errCode, errMsg := s.normalizeSyncImageToFileURL(body, respHeaders.Get("Content-Type"))
				if errCode != "" {
					s.releaseCircuitProbe(cbTok)
					s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
						Protocol: protocol, Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
						RoutingStrategy: strategy, StatusCode: http.StatusInternalServerError, Mode: string(core.ModeLive),
						LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
					})
					setGatewayAttemptHeaders(w, target.NodeID, string(core.ModeLive))
					writeOpenAIError(w, http.StatusInternalServerError, errMsg, "server_error", errCode)
					return
				}
				body = normalized
				rewrittenToFileURL = rewritten
			}
			if modality == "image" && expandedPrompt != "" {
				body = patchEnhancedRevisedPrompt(body, origPrompt, expandedPrompt, enhancerModel)
			}
			ct := respHeaders.Get("Content-Type")
			if rewrittenToFileURL || ct == "" {
				ct = "application/json; charset=utf-8"
			}
			if modality == "image" {
				imageCacheKey = buildImageCacheKey(mode, key.ID, target, payload, imageDelivery)
			}
			cacheMiss := false
			if modality == "image" && imageCacheKey != "" {
				s.imageCache.put(imageCacheKey, cachedImageResult{
					body:        body,
					contentType: ct,
					nodeID:      target.NodeID,
					mode:        string(core.ModeLive),
					delivery:    imageDelivery,
				})
				cacheMiss = true
			}
			s.recordNodeSuccessWithToken(cbTok)
			s.recordDeploymentSuccess(deploymentCircuitKey(target))
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: protocol, Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(),
			})
			copyPassthroughHeaders(w.Header(), respHeaders)
			if rewrittenToFileURL {
				w.Header().Del("Content-Disposition")
				w.Header().Set("X-Nexus-Image-Delivery", "file_url")
			}
			if cacheMiss {
				w.Header().Set("X-Nexus-Cache", "MISS")
			}
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.Header().Set("X-Nexus-Node-Id", target.NodeID)
			w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
			w.Header().Set("Content-Type", ct)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(body)
			return
		}
		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: protocol, Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			if remoteOutcome == syncMediaRemoteUncertain && resolvedBaseURL != "" && syncJobHex != "" {
				// 客户端主动取消后异步通知已派发且未确认结束的远端节点尽早释放显卡，绝不阻断 499 返回亦不切备用节点。
				go s.notifySyncMediaCancellation(resolvedBaseURL, modality, syncJobHex)
			}
			s.releaseCircuitProbe(cbTok)
			return
		}
		lastErr = callErr
		hasMoreTargets := i+1 < len(targets) && attempted < maxAttempts
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.releaseCircuitProbe(cbTok)
			lastUpErr = upErr
			if upErr.ShouldTripDeployment {
				s.recordDeploymentEngineFailure(r.Context(), deploymentCircuitKey(target), target.NodeID, upErr.Message)
				if upErr.ShouldFailover && hasMoreTargets {
					// 远端返回可重试的 500 引擎错误时，仅当先可靠核实远端任务已停止后才允许切备节点，防止显存孤儿并发。
					if remoteOutcome == syncMediaRemoteNotDispatched || s.confirmSyncMediaCancellation(resolvedBaseURL, modality, syncJobHex) {
						continue
					}
					s.writeSyncMediaTerminationUnconfirmed(w, r, started, protocol, loggedModel, target.NodeID, key.ID, strategy, upErr.StatusCode, modality)
					return
				}
			}
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: protocol, Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			setGatewayAttemptHeaders(w, target.NodeID, string(core.ModeLive))
			writeUpstreamStatusError(w, upErr)
			return
		}
		lastUpErr = nil
		s.recordNodeFailureWithToken(r.Context(), cbTok, lastErr.Error())
		if remoteOutcome == syncMediaRemoteUncertain {
			// 已派发且未收到完整确定性 HTTP 响应（如连接中断、超时、EOF 或 502/503/504）：
			// 仅当远端明确确认目标任务已停止（stopped=true）时才允许继续尝试下一候选节点；
			// 核实失败、返回 unknown/404 或旧节点不支持取消接口时一律保守返回 uncertain，禁止盲目重投。
			if !s.confirmSyncMediaCancellation(resolvedBaseURL, modality, syncJobHex) {
				s.writeSyncMediaTerminationUnconfirmed(w, r, started, protocol, loggedModel, target.NodeID, key.ID, strategy, http.StatusBadGateway, modality)
				return
			}
		}
	}

	if attempted == 0 && skippedByCircuit > 0 {
		code := writeRouteError(w, ErrNoHealthyNodes)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: protocol, Model: lastModelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: ErrNoHealthyNodes.Error(),
		})
		return
	}

	if lastUpErr != nil && !lastUpErr.ShouldTripCircuit {
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: protocol, Model: lastModelName, NodeID: lastNodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: lastUpErr.StatusCode, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: lastUpErr.Message,
		})
		setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
		writeUpstreamStatusError(w, lastUpErr)
		return
	}

	errMsg := fmt.Sprintf("%s全部候选节点不可用", label)
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: protocol, Model: lastModelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
}

func validateVideoSteps(model string, payload map[string]any) error {
	// 对 num_inference_steps 与 steps 逐一校验严格整数类型与范围，杜绝双字段并存漏检后者或放行字符串数字。
	for _, field := range []string{"num_inference_steps", "steps"} {
		raw, exists := payload[field]
		if !exists || raw == nil {
			continue
		}
		n, ok := extractStrictInt64(raw)
		if !ok || n < 1 || n > 200 {
			return errors.New("视频推理步数必须是 1 至 200 的整数")
		}
		if err := catalog.ValidateInferenceSteps(model, int(n)); err != nil {
			return err
		}
		// 兼容自定义导入未带组织前缀的 MiniMax-H3 短名，保持与完整名同口径护栏。
		short := strings.TrimSpace(model)
		if idx := strings.LastIndex(short, "/"); idx >= 0 && idx+1 < len(short) {
			short = short[idx+1:]
		}
		if strings.EqualFold(short, "MiniMax-H3") {
			if err := catalog.ValidateInferenceSteps("MiniMaxAI/MiniMax-H3", int(n)); err != nil {
				return err
			}
		}
	}
	return nil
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
	if utf8.RuneCountInString(inputText) > maxAudioInputRunes {
		writeOpenAIError(
			w,
			http.StatusUnprocessableEntity,
			fmt.Sprintf("合成文本 input 长度超出 %d 字符上限", maxAudioInputRunes),
			"invalid_request_error",
			"input_too_long",
		)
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

	reqDepID, depErr := extractRequestedDeploymentID(r)
	if depErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, depErr.Error(), "invalid_request_error", "invalid_deployment_id")
		return
	}
	cfg, _ := s.GetConfig(r.Context())
	// B05-F-10：单次数据面请求在路由前固定运行模式快照，杜绝并发切换 live/simulation 导致路由、执行与审计分裂。
	mode := s.RuntimeMode(r.Context())
	r = r.WithContext(withRequestedDeploymentID(withSampledMode(r.Context(), mode), reqDepID))
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "audio-speech", key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "openai-audio", started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(mode),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	// 「我的音色」与 G-07 顺序修复：按每个候选部署先独立应用部署级调优覆写（含 OverrideClient=true），再查自定义音色并校验最终待转发载荷。
	type preparedSpeechTarget struct {
		target     RouteTarget
		cloneVoice *resolvedVoice
		clientRefs []clientAudioReference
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

	parsedClientRefs, hasClientRefs, clientRefErr := parseClientSGLangReferences(payload)
	prepared := make([]preparedSpeechTarget, 0, len(targets))
	var cloneUnsupportedMsg string
	var sglangLoraRejected bool
	var paramUnsupportedErr error
	clientPassedLoraID := hasNonEmptyLoraIDField(payload)
	streamRequested := isAudioStreamRequested(payload, r)
	cleanClientVoice := strings.TrimSpace(clientVoice)
targetLoop:
	for _, t := range targets {
		isSGLang := isSGLangOmniSpeechTarget(t)
		if clientPassedLoraID && isSGLang {
			sglangLoraRejected = true
			continue
		}
		effVoice := effectiveTargetVoice(clientVoice, t.Tuning)
		var cloneVoice *resolvedVoice
		var vErr error
		controls := catalog.BuiltinAudioControlsForBackend(t.ModelName, t.AudioBackend, t.PipelineKind)
		// 仅内置、平台托管语音合成（tts-server）及支持克隆的 SGLang Omni 部署联查本地「我的音色」库，
		// 自定义启动命令或非内置家族模型直接透传原生音色名，防止重名误封杀 422。
		if t.builtinAudio || isSGLang {
			// 支持自由描述且不支持克隆的内置模型，曲风不应作为本地音色名查询。
			shouldLookup := false
			if controls.IsKnown() {
				shouldLookup = controls.SupportsCustomVoice() || !controls.AcceptsVoice(effVoice)
			} else if isSGLang && isSGLangOmniCloneCapable(t) && strings.TrimSpace(effVoice) != "" && !isDefaultSpeechVoiceAlias(effVoice) {
				shouldLookup = true
			}
			if shouldLookup {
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
		var candClientRefs []clientAudioReference
		if cloneVoice != nil {
			if isSGLang && cloneVoice.kind == "lora" {
				sglangLoraRejected = true
				continue
			}
			supported, msg := targetSupportsCustomVoice(t, cloneVoice, modelName)
			if !supported {
				cloneUnsupportedMsg = msg
				continue
			}
		} else if isSGLang && hasClientRefs {
			// 外部 API 直传 references 安全透传（仅限 SGLang Omni 支持克隆的模型，且严格限定合法内联音频 data: URI；命中「我的音色」时以音色库优先）。
			if clientRefErr != nil {
				paramUnsupportedErr = clientRefErr
				continue
			}
			if !isSGLangOmniCloneCapable(t) || (controls.IsKnown() && !controls.Clone) {
				cloneUnsupportedMsg = fmt.Sprintf("模型 %s 的当前检查点不支持参考音克隆，请改用 Base 克隆档或其他支持克隆的 SGLang Omni 配方", modelName)
				continue
			}
			if controls.RequiresRefText {
				for _, ref := range parsedClientRefs {
					if strings.TrimSpace(ref.Text) == "" {
						cloneUnsupportedMsg = fmt.Sprintf("模型 %s 声音克隆必须同时提供参考录音与参考文本，请在 references 中补填参考文本 text 字段后重试", modelName)
						continue targetLoop
					}
				}
			}
			candClientRefs = parsedClientRefs
		}
		checkPayload := cloneShallowMap(payload)
		// 统一剥离客户端传入的全部私有参考音频/训练音色字段（含 SGLang references、ref_audio、ref_text、spk_audio_prompt、lora_id），
		// 仅允许后续由网关按已登记音色或已校验规范化的安全内联 references 写入上游载荷。
		stripPrivateAudioReferenceFields(checkPayload)
		for k := range checkPayload {
			if strings.EqualFold(strings.TrimSpace(k), "ref_text") {
				delete(checkPayload, k)
			}
		}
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
			}
		}
		if cloneVoice != nil {
			delete(checkPayload, "voice") // 克隆或训练音色由参考录音/权重决定声音，按默认音色通过参数校验
		}
		validatePayload := checkPayload
		// 原生增量真流式后端（SGLang Omni 流式 TTS 与内置 Kokoro）在 stream=true 时同时支持 wav 与 pcm，
		// 校验内置其余参数时对合法流式 pcm 放行，其余非流式或非支持后端仍严守 wav 护栏。
		if streamRequested && supportsNativeAudioStreaming(t) {
			if rf, ok := checkPayload["response_format"].(string); ok && strings.EqualFold(rf, "pcm") {
				validatePayload = cloneShallowMap(checkPayload)
				validatePayload["response_format"] = "wav"
			}
		}
		if vErr := validateSpeechTarget(t, validatePayload); vErr != nil {
			paramUnsupportedErr = vErr
			continue
		}
		prepared = append(prepared, preparedSpeechTarget{
			target:     t,
			cloneVoice: cloneVoice,
			clientRefs: candClientRefs,
			payload:    checkPayload,
		})
	}
	if len(prepared) == 0 {
		if sglangLoraRejected {
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-audio", Model: modelName, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusBadRequest, Mode: string(mode),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errSGLangOmniLoraUnsupported,
			})
			writeOpenAIError(w, http.StatusBadRequest, errSGLangOmniLoraUnsupported, "invalid_request_error", "sglang_omni_lora_unsupported")
			return
		}
		if cloneUnsupportedMsg != "" {
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{Protocol: "openai-audio", Model: modelName, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusUnprocessableEntity, Mode: string(mode), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: cloneUnsupportedMsg})
			writeOpenAIError(w, http.StatusUnprocessableEntity, cloneUnsupportedMsg, "invalid_request_error", "voice_clone_unsupported")
			return
		}
		errMsg := "音频合成请求包含当前模型不支持的参数"
		if paramUnsupportedErr != nil {
			errMsg = paramUnsupportedErr.Error()
		}
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{Protocol: "openai-audio", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusUnprocessableEntity, Mode: string(mode), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg})
		writeOpenAIError(w, http.StatusUnprocessableEntity, errMsg, "invalid_request_error", "unsupported_audio_parameter")
		return
	}
	if mode == core.ModeSimulation {
		target := prepared[0].target
		loggedModel := canonicalLoggedModelName(target.ModelName, modelName)
		if f, _ := prepared[0].payload["response_format"].(string); strings.TrimSpace(f) != "" && !strings.EqualFold(strings.TrimSpace(f), "wav") {
			errMsg := "演练音频仅提供 WAV，请使用 response_format=wav"
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusUnprocessableEntity, Mode: string(core.ModeSimulation),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
			})
			setGatewayAttemptHeaders(w, target.NodeID, string(core.ModeSimulation))
			writeOpenAIError(w, http.StatusUnprocessableEntity, errMsg, "invalid_request_error", "unsupported_audio_format")
			return
		}
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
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

	// B05-F-06：对大体积语音/音乐合成整包响应施加并发与预占字节背压保护，防止多路 64 MiB 响应叠加触发 OOM。
	releaseMediaBudget, budgetOK := s.acquireMediaResponseBudget(mediaImageAudioReserveBytes)
	if !budgetOK {
		errMsg := "语音合成响应内存背压保护已触发，请稍后重试"
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio", Model: canonicalLoggedModelName(prepared[0].target.ModelName, modelName), KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusServiceUnavailable, Mode: string(mode),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
		})
		w.Header().Set("Retry-After", "5")
		writeOpenAIError(w, http.StatusServiceUnavailable, errMsg, "service_unavailable_error", "media_backpressure")
		return
	}
	defer releaseMediaBudget()

	maxAttempts := min(len(prepared), max(1, cfg.MaxRetries+1))
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "audio")
	failoverDeadline := started.Add(computeFailoverBudget(timeout, maxAttempts))
	workCtx, workCancel := context.WithDeadline(r.Context(), failoverDeadline)
	defer workCancel()
	workReq := r.WithContext(workCtx)

	var lastErr error
	var lastUpErr *UpstreamStatusError
	var lastNodeID string
	lastModelName := canonicalLoggedModelName(prepared[0].target.ModelName, modelName)
	attempted := 0
	skippedByCircuit := 0
	// 请求级缓存已编码的克隆录音 Base64，避免多卡故障切换时重复编码高达 3 MiB 的音频数据。
	encodedCloneB64 := make(map[string]string)
	getCloneAudioB64 := func(v *resolvedVoice) string {
		if b64, ok := encodedCloneB64[v.id]; ok {
			return b64
		}
		b64 := base64.StdEncoding.EncodeToString(v.audio)
		encodedCloneB64[v.id] = b64
		return b64
	}
	for i := 0; i < len(prepared) && attempted < maxAttempts; i++ {
		if attempted > 0 && time.Until(failoverDeadline) <= 0 {
			break
		}
		cand := prepared[i]
		target := cand.target
		cloneVoice := cand.cloneVoice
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
		forward := cloneShallowMap(cand.payload)
		if strings.TrimSpace(target.ModelName) != "" {
			forward["model"] = target.ModelName
		}
		if cloneVoice != nil {
			forward["voice"] = "default"
			if isSGLangOmniSpeechTarget(target) {
				// 严格按 sglang-omni 契约组装 references 数组（严禁再发 ref_audio / reference_audio_b64 / reference_text / lora_id）。
				refEntry := map[string]any{
					"audio_path": "data:audio/wav;base64," + getCloneAudioB64(cloneVoice),
				}
				if cleanRefText := strings.TrimSpace(cloneVoice.refText); cleanRefText != "" {
					refEntry["text"] = cleanRefText
				}
				forward["references"] = []map[string]any{refEntry}
				delete(forward, "ref_audio")
				delete(forward, "ref_text")
				delete(forward, "reference_audio_b64")
				delete(forward, "reference_text")
				delete(forward, "lora_id")
			} else if cloneVoice.kind == "lora" {
				forward["lora_id"] = cloneVoice.id
			} else {
				forward["reference_audio_b64"] = getCloneAudioB64(cloneVoice)
				if cloneVoice.refText != "" {
					forward["reference_text"] = cloneVoice.refText
				}
			}
		} else if len(cand.clientRefs) > 0 && isSGLangOmniSpeechTarget(target) {
			refs := make([]map[string]any, 0, len(cand.clientRefs))
			for _, ref := range cand.clientRefs {
				entry := map[string]any{
					"audio_path": ref.AudioPath,
				}
				if ref.Text != "" {
					entry["text"] = ref.Text
				}
				refs = append(refs, entry)
			}
			forward["references"] = refs
			delete(forward, "ref_audio")
			delete(forward, "ref_text")
			delete(forward, "reference_audio_b64")
			delete(forward, "reference_text")
			delete(forward, "lora_id")
		}
		inputForTarget := strings.TrimSpace(toStringOrEmpty(forward["input"]))
		useNativeStream := streamRequested &&
			supportsNativeAudioStreaming(target) &&
			utf8.RuneCountInString(inputForTarget) <= defaultTTSSplitThresholdRunes
		var chunks []string
		if !useNativeStream {
			chunks = splitTTSSentences(toStringOrEmpty(forward["input"]), target.ModelName, streamRequested)
			// 非 WAV 格式无法安全拼接音频帧，改为整段单次合成。
			if f, ok := forward["response_format"].(string); ok && strings.TrimSpace(f) != "" && !strings.EqualFold(f, "wav") {
				chunks = []string{toStringOrEmpty(forward["input"])}
			}
		}
		ttsPriority := 20
		if !streamRequested && utf8.RuneCountInString(inputText) > defaultTTSSplitThresholdRunes {
			ttsPriority = 15
		}
		releaseSched, coresident, schedErr := s.audioSched.acquireForDeployment(
			workCtx, target.NodeID, deploymentCircuitKey(target), "tts", ttsPriority, resolveAudioTargetMaxConcurrent(target),
		)
		if schedErr != nil {
			s.releaseCircuitProbe(cbTok)
			if errors.Is(schedErr, ErrAudioQueueFull) {
				s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
					Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
					RoutingStrategy: strategy, StatusCode: http.StatusTooManyRequests, Mode: string(core.ModeLive),
					LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: schedErr.Error(),
				})
				w.Header().Set("Retry-After", "2")
				writeOpenAIError(w, http.StatusTooManyRequests, schedErr.Error(), "rate_limit_error", "audio_queue_full")
				return
			}
			if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
				Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
			}) {
				return
			}
			lastErr = schedErr
			continue
		}
		var attemptErr error
		if streamRequested && (useNativeStream || len(chunks) > 0) {
			sentHeader, streamErr := func() (bool, error) {
				defer releaseSched()
				release := s.beginNodeInFlight(target.NodeID)
				defer release()
				if useNativeStream {
					return s.streamNativeAudioSpeech(w, workReq, target, forward, attemptTimeout, coresident, started)
				}
				return s.streamSegmentedAudioSpeech(w, workReq, target, forward, chunks, cloneVoice, attemptTimeout, coresident, started)
			}()
			if streamErr == nil {
				s.recordNodeSuccessWithToken(cbTok)
				s.recordDeploymentSuccess(deploymentCircuitKey(target))
				s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
					Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
					RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeLive),
					LatencyMS: time.Since(started).Milliseconds(),
				})
				return
			}
			if sentHeader {
				code := http.StatusBadGateway
				if r.Context().Err() != nil {
					code = 499
				} else if errors.Is(workCtx.Err(), context.DeadlineExceeded) {
					code = http.StatusGatewayTimeout
				}
				var upErr *UpstreamStatusError
				if code == http.StatusBadGateway && errors.As(streamErr, &upErr) && upErr.ShouldTripCircuit {
					s.recordNodeFailureWithToken(r.Context(), cbTok, upErr.Message)
				} else {
					s.releaseCircuitProbe(cbTok)
				}
				s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
					RoutingStrategy: strategy, StatusCode: code, Mode: string(mode), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: "Audio stream interrupted"})
				return
			}
			// 首帧响应头尚未发出，统一落入下方非熔断审计/追踪头/音色切换与部署级故障转移收尾逻辑。
			attemptErr = streamErr
		} else {
			body, respHeaders, callErr := func() ([]byte, http.Header, error) {
				defer releaseSched()
				release := s.beginNodeInFlight(target.NodeID)
				defer release()
				delete(forward, "stream")
				if len(chunks) > 1 {
					segs := make([][]byte, 0, len(chunks))
					var lastHdr http.Header
					var segmentBytes int64
					for _, segText := range chunks {
						part := cloneShallowMap(forward)
						part["input"] = segText
						b, h, err := s.postJSONToTarget(workCtx, target, "/v1/audio/speech", "语音与音乐合成引擎", part, attemptTimeout)
						if pushErr, retried := s.retryAfterLoraPush(workCtx, err, cloneVoice, target); retried {
							if pushErr != nil {
								err = pushErr
							} else {
								b, h, err = s.postJSONToTarget(workCtx, target, "/v1/audio/speech", "语音与音乐合成引擎", part, attemptTimeout)
							}
						}
						if err != nil {
							return nil, h, err
						}
						segmentBytes += int64(len(b))
						if segmentBytes > mediaImageAudioReserveBytes/2 {
							return nil, h, &UpstreamStatusError{StatusCode: http.StatusBadGateway, ErrorCode: "audio_segment_response_too_large", ErrorType: "upstream_model_error", Message: "Accumulated audio segments exceed memory budget"}
						}
						lastHdr = h
						segs = append(segs, b)
					}
					if merged, ok := stitchWAVSegments(segs); ok {
						if lastHdr == nil {
							lastHdr = make(http.Header)
						}
						lastHdr.Set("X-Nexus-Audio-Chunks", fmt.Sprintf("%d", len(segs)))
						return merged, lastHdr, nil
					}
					return nil, lastHdr, &UpstreamStatusError{StatusCode: http.StatusBadGateway, ErrorCode: "audio_segment_format_mismatch", ErrorType: "upstream_model_error", Message: "Audio segment formats do not match; synthesis not repeated"}
				}
				b, h, err := s.postJSONToTarget(workCtx, target, "/v1/audio/speech", "语音与音乐合成引擎", forward, attemptTimeout)
				if pushErr, retried := s.retryAfterLoraPush(workCtx, err, cloneVoice, target); retried {
					if pushErr != nil {
						err = pushErr
					} else {
						b, h, err = s.postJSONToTarget(workCtx, target, "/v1/audio/speech", "语音与音乐合成引擎", forward, attemptTimeout)
					}
				}
				return b, h, err
			}()
			if callErr == nil && coresident {
				w.Header().Set("X-Nexus-Audio-Coresident", "1")
			}
			if callErr == nil {
				s.recordNodeSuccessWithToken(cbTok)
				s.recordDeploymentSuccess(deploymentCircuitKey(target))
				s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
					Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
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
			attemptErr = callErr
		}
		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			s.releaseCircuitProbe(cbTok)
			return
		}
		lastErr = attemptErr
		if errors.Is(workCtx.Err(), context.DeadlineExceeded) {
			s.releaseCircuitProbe(cbTok)
			break
		}
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.releaseCircuitProbe(cbTok)
			lastUpErr = upErr
			// 大权重触发后台上传（voice_uploading）或单卡同步权重推送失败（voice_push_failed）且仍有备节点时，
			// 跳过熔断继续尝试池内已缓存权重的备节点（流式首帧前与非流式共用一致逻辑）。
			if (upErr.ErrorCode == "voice_uploading" || upErr.ErrorCode == "voice_push_failed") && i+1 < len(prepared) && attempted < maxAttempts {
				continue
			}
			if upErr.ShouldTripDeployment {
				s.recordDeploymentEngineFailure(r.Context(), deploymentCircuitKey(target), target.NodeID, upErr.Message)
				if upErr.ShouldFailover && i+1 < len(prepared) && attempted < maxAttempts {
					continue
				}
			}
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-audio", Model: loggedModel, NodeID: target.NodeID, KeyID: key.ID,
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

	if errors.Is(workCtx.Err(), context.DeadlineExceeded) && r.Context().Err() == nil {
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{Protocol: "openai-audio", Model: lastModelName, NodeID: lastNodeID, KeyID: key.ID, RoutingStrategy: strategy, StatusCode: http.StatusGatewayTimeout, Mode: string(mode), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: "Audio request budget exceeded"})
		setGatewayAttemptHeaders(w, lastNodeID, string(mode))
		writeOpenAIError(w, http.StatusGatewayTimeout, "Audio request budget exceeded", "server_error", "audio_timeout")
		return
	}
	if attempted == 0 && skippedByCircuit > 0 {
		code := writeRouteError(w, ErrNoHealthyNodes)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio", Model: lastModelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: ErrNoHealthyNodes.Error(),
		})
		return
	}

	if lastUpErr != nil && !lastUpErr.ShouldTripCircuit {
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio", Model: lastModelName, NodeID: lastNodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: lastUpErr.StatusCode, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: lastUpErr.Message,
		})
		setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
		writeUpstreamStatusError(w, lastUpErr)
		return
	}

	errMsg := "语音合成上游全部候选节点不可用"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-audio", Model: lastModelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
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

const errSGLangOmniLoraUnsupported = "当前高并发 SGLang Omni 引擎暂不支持专属训练音色热加载，请改用单路原生配方（如 VoxCPM2 原生档）"

// clientAudioReference 表示经网关校验并规范化的外部 API 裸传内联参考音频项。
type clientAudioReference struct {
	AudioPath string
	Text      string
}

// isSafeInlineAudioDataURI 限定客户端裸传参考音频仅允许 data:audio/* 或 data:application/octet-stream 内联数据，
// 严防外链、本地路径或非音频 MIME（如 data:text/html）绕过安全防线。
func isSafeInlineAudioDataURI(raw string) bool {
	trimmed := strings.TrimSpace(raw)
	if !isInlineMediaURL(trimmed) {
		return false
	}
	low := strings.ToLower(trimmed)
	return strings.HasPrefix(low, "data:audio/") || strings.HasPrefix(low, "data:application/octet-stream")
}

// parseClientSGLangReferences 解析并规范化外部 API 裸传的 references 数组：
// 兼容 audio 与 audio_path 两种字段名，统一映射为上游标准 audio_path 并保留可选 text；
// 仅接收安全内联音频数据，拒绝外链、本地路径、非字符串或畸形结构。
func parseClientSGLangReferences(payload map[string]any) ([]clientAudioReference, bool, error) {
	var rawVal any
	found := false
	for k, v := range payload {
		if strings.EqualFold(strings.TrimSpace(k), "references") && v != nil {
			rawVal = v
			found = true
			break
		}
	}
	if !found {
		return nil, false, nil
	}
	rawList, ok := rawVal.([]any)
	if !ok {
		return nil, true, errors.New("参数 references 必须为合法参考音频数组")
	}
	if len(rawList) == 0 {
		return nil, false, nil
	}
	if len(rawList) > 32 {
		return nil, true, errors.New("参数 references 项数超出上限（最多 32 项）")
	}
	out := make([]clientAudioReference, 0, len(rawList))
	for _, item := range rawList {
		obj, ok := item.(map[string]any)
		if !ok || obj == nil {
			return nil, true, errors.New("references 数组中每一项均须为对象")
		}
		var audioRaw any
		if v, exists := obj["audio_path"]; exists && v != nil {
			audioRaw = v
		} else if v, exists := obj["audio"]; exists && v != nil {
			audioRaw = v
		}
		audioStr, ok := audioRaw.(string)
		audioStr = strings.TrimSpace(audioStr)
		if !ok || !isSafeInlineAudioDataURI(audioStr) {
			return nil, true, errors.New("references 项必须提供合法内联音频（data:audio/...）的 audio_path 或 audio 字段")
		}
		var textStr string
		if rawText, exists := obj["text"]; exists && rawText != nil {
			s, ok := rawText.(string)
			if !ok {
				return nil, true, errors.New("references 项的 text 字段必须为字符串类型")
			}
			textStr = strings.TrimSpace(s)
		}
		out = append(out, clientAudioReference{
			AudioPath: audioStr,
			Text:      textStr,
		})
	}
	return out, true, nil
}

// hasNonEmptyLoraIDField 检测客户端请求 JSON 中是否显式传入了非空 lora_id 字段（含大小写变体）。
func hasNonEmptyLoraIDField(payload map[string]any) bool {
	for k, v := range payload {
		if !strings.EqualFold(strings.TrimSpace(k), "lora_id") || v == nil {
			continue
		}
		if s, ok := v.(string); ok {
			if strings.TrimSpace(s) != "" {
				return true
			}
			continue
		}
		return true
	}
	return false
}

func isDefaultSpeechVoiceAlias(voice string) bool {
	switch strings.ToLower(strings.TrimSpace(voice)) {
	case "", "default", "alloy", "nova", "shimmer", "echo", "onyx", "fable":
		return true
	default:
		return false
	}
}

// targetSupportsCustomVoice 判断目标部署是否支持指定的克隆或训练自定义音色。
func targetSupportsCustomVoice(t RouteTarget, v *resolvedVoice, modelName string) (bool, string) {
	if v == nil {
		return true, ""
	}
	isLora := v.kind == "lora"
	ctrl := catalog.BuiltinAudioControlsForBackend(t.ModelName, t.AudioBackend, t.PipelineKind)
	if isSGLangOmniSpeechTarget(t) {
		if isLora {
			return false, errSGLangOmniLoraUnsupported
		}
		if !isSGLangOmniCloneCapable(t) || (ctrl.IsKnown() && !ctrl.Clone) {
			return false, fmt.Sprintf("模型 %s 的当前检查点不支持参考音克隆，请改用 Base 克隆档或其他支持克隆的 SGLang Omni 配方", modelName)
		}
		if ctrl.RequiresRefText && strings.TrimSpace(v.refText) == "" {
			return false, fmt.Sprintf("模型 %s 声音克隆必须同时提供参考录音与参考文本，请先为音色「%s」补填参考文本后重试", modelName, v.name)
		}
		return true, ""
	}
	if t.builtinAudio && ((isLora && ctrl.TrainFamily != "" && ctrl.TrainFamily == v.trainModel) || (!isLora && ctrl.Clone)) {
		if !isLora && ctrl.RequiresRefText && strings.TrimSpace(v.refText) == "" {
			return false, fmt.Sprintf("模型 %s 声音克隆必须同时提供参考录音与参考文本，请先为音色「%s」补填参考文本后重试", modelName, v.name)
		}
		return true, ""
	}
	if isLora {
		return false, fmt.Sprintf("「%s」是用 %s 训练的音色，只能用 %s 合成，当前模型是 %s", v.name, catalog.TrainModelLabel(v.trainModel), catalog.TrainModelLabel(v.trainModel), modelName)
	}
	return false, fmt.Sprintf("模型 %s 不支持克隆音色「%s」，请改用 VoxCPM2、Qwen3-TTS Base、CosyVoice3、IndexTTS-2.5、MOSS-TTS、Drama-3、ZONOS3-Mini、Ming-3.0-tts、Fish S2-Pro、dots.tts-mf、OmniVoice 或 Chatterbox 部署", modelName, v.name)
}

func (s *Service) postJSONToTarget(
	ctx context.Context,
	target RouteTarget,
	path, label string,
	payload map[string]any,
	timeout time.Duration,
) ([]byte, http.Header, error) {
	// 视频生成响应体（含高帧率 MP4 的 Base64 编码）体积较大，放宽至 128 MiB；其他 JSON/音频响应维持 64 MiB 安全上限。
	var maxRespBytes int64 = 64 * 1024 * 1024
	if path == "/v1/videos/generations" {
		maxRespBytes = 128 * 1024 * 1024
	}
	return s.postJSONToTargetWithLimit(ctx, target, path, label, payload, timeout, maxRespBytes)
}

// syncMediaRemoteState 表示同步媒体请求相对远端执行面的确定性状态：
// - syncMediaRemoteNotDispatched：在建立连接/发送请求前明确失败，远端必然未启动，可安全切换下一候选；
// - syncMediaRemoteFinished：远端已完整返回 HTTP 响应（含完整 HTTP 200 脏响应/协议错误），该次同步处理已结束；
// - syncMediaRemoteUncertain：请求可能已抵达远端，但发生连接断开、超时、EOF、响应体读取中断或 5xx 异常，
//   在未通过远端取消接口可靠核实 stopped=true 前，严禁盲目切换其他候选节点。
type syncMediaRemoteState uint8

const (
	syncMediaRemoteNotDispatched syncMediaRemoteState = iota
	syncMediaRemoteFinished
	syncMediaRemoteUncertain
)

func (s *Service) postJSONToTargetWithLimit(
	ctx context.Context,
	target RouteTarget,
	path, label string,
	payload map[string]any,
	timeout time.Duration,
	maxRespBytes int64,
) ([]byte, http.Header, error) {
	raw, hdr, _, _, err := s.postJSONToTargetWithLimitTracked(ctx, target, path, label, payload, timeout, maxRespBytes)
	return raw, hdr, err
}

func (s *Service) postJSONToTargetTracked(
	ctx context.Context,
	target RouteTarget,
	path, label string,
	payload map[string]any,
	timeout time.Duration,
) ([]byte, http.Header, syncMediaRemoteState, string, error) {
	var maxRespBytes int64 = 64 * 1024 * 1024
	if path == "/v1/videos/generations" {
		maxRespBytes = 128 * 1024 * 1024
	}
	return s.postJSONToTargetWithLimitTracked(ctx, target, path, label, payload, timeout, maxRespBytes)
}

// isPreDispatchDialError 判断错误是否明确发生在建立连接之前（拨号拒绝或域名解析失败），
// 供未触发标准 httptrace 钩子的自定义传输层做保守兜底判定。
func isPreDispatchDialError(err error) bool {
	if err == nil {
		return false
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return true
	}
	var opErr *net.OpError
	if errors.As(err, &opErr) && opErr.Op == "dial" {
		return true
	}
	return false
}

// postJSONToTargetWithLimitTracked 发送 JSON 请求并精确追踪远端任务状态（未派发 / 已完整结束 / 状态未确认），
// 同时返回本次解析到的上游基础地址供同节点取消核实复用，避免重复触发端点解析。
func (s *Service) postJSONToTargetWithLimitTracked(
	ctx context.Context,
	target RouteTarget,
	path, label string,
	payload map[string]any,
	timeout time.Duration,
	maxRespBytes int64,
) ([]byte, http.Header, syncMediaRemoteState, string, error) {
	upCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	baseURL, err := s.resolveEndpoint(upCtx, target)
	if err != nil {
		return nil, nil, syncMediaRemoteNotDispatched, "", err
	}
	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, nil, syncMediaRemoteNotDispatched, baseURL, err
	}
	var sawGetConn atomic.Bool
	var connectedOrWrote atomic.Bool
	trace := &httptrace.ClientTrace{
		GetConn: func(string) {
			sawGetConn.Store(true)
		},
		GotConn: func(httptrace.GotConnInfo) {
			connectedOrWrote.Store(true)
		},
		WroteHeaders: func() {
			connectedOrWrote.Store(true)
		},
		WroteRequest: func(httptrace.WroteRequestInfo) {
			connectedOrWrote.Store(true)
		},
	}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(upCtx, trace), http.MethodPost, baseURL+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, nil, syncMediaRemoteNotDispatched, baseURL, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		// 仅当标准传输层正向证明未获取连接，或错误本身明确为拨号/域名解析前失败时，才认定尚未派发；其余一律保守视为远端状态未确认。
		definitelyNotDispatched := (sawGetConn.Load() && !connectedOrWrote.Load()) || (!sawGetConn.Load() && isPreDispatchDialError(err))
		state := syncMediaRemoteUncertain
		if definitelyNotDispatched {
			state = syncMediaRemoteNotDispatched
		}
		return nil, nil, state, baseURL, errors.New(formatUpstreamConnError(label, err))
	}
	defer resp.Body.Close()

	if maxRespBytes <= 0 {
		maxRespBytes = 64 * 1024 * 1024
	}
	raw, err := readBodyWithLimit(resp.Body, maxRespBytes)
	if err != nil {
		if errors.Is(err, ErrResponseTooLarge) {
			return nil, nil, syncMediaRemoteUncertain, baseURL, fmt.Errorf("读取%s响应失败：%w", label, err)
		}
		return nil, nil, syncMediaRemoteUncertain, baseURL, errors.New(formatUpstreamConnError(label, err))
	}
	if resp.StatusCode >= 400 {
		if upErr := classifyImageTerminationUnconfirmed(path, resp.StatusCode, raw); upErr != nil {
			return nil, resp.Header, syncMediaRemoteUncertain, baseURL, upErr
		}
		if upErr := classifyVideoTerminationUnconfirmed(path, resp.StatusCode, raw); upErr != nil {
			return nil, resp.Header, syncMediaRemoteUncertain, baseURL, upErr
		}
		state := syncMediaRemoteFinished
		if resp.StatusCode >= 500 {
			state = syncMediaRemoteUncertain
		}
		return nil, resp.Header, state, baseURL, ClassifyUpstreamHTTPStatus(label, resp.StatusCode, raw)
	}
	format, _ := payload["response_format"].(string)
	format = strings.ToLower(strings.TrimSpace(format))
	expectedEmbeddings := 0
	if path == "/v1/embeddings" {
		expectedEmbeddings = expectedEmbeddingCount(payload["input"])
	}
	if err := validateModelResponseWithExpectedEmbeddings(path, resp.Header.Get("Content-Type"), format, raw, expectedEmbeddings); err != nil {
		// 远端已完整返回 HTTP 200 响应体但内容未通过协议校验（例如错配反代页、错误 MIME 或向量条数/下标异常）：
		// 该同步请求在远端已完整应答结束，允许按现有熔断/故障切换契约路由到健康备节点。
		return nil, resp.Header, syncMediaRemoteFinished, baseURL, err
	}
	if path != "/v1/audio/speech" && bytes.HasPrefix(bytes.TrimSpace(raw), []byte("{")) {
		resp.Header.Set("Content-Type", "application/json; charset=utf-8")
	}
	return raw, resp.Header, syncMediaRemoteFinished, baseURL, nil
}

const (
	imageTerminationUnconfirmedCode = "image_termination_unconfirmed"
	videoTerminationUnconfirmedCode = "video_termination_unconfirmed"
)

// classifyImageTerminationUnconfirmed 仅识别图像运行时显式返回的结构化终止未确认标记；
// 绝不把普通 500/503 文案或其他模态响应误判为终止未确认。
func classifyImageTerminationUnconfirmed(path string, status int, raw []byte) *UpstreamStatusError {
	if path != "/v1/images/generations" || status != http.StatusInternalServerError {
		return nil
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error.Code != imageTerminationUnconfirmedCode {
		return nil
	}
	return &UpstreamStatusError{
		StatusCode: status,
		ErrorType:  "upstream_model_error",
		ErrorCode:  imageTerminationUnconfirmedCode,
		Message:    "Remote image termination unconfirmed; do not resubmit.",
	}
}

// classifyVideoTerminationUnconfirmed 仅识别视频运行时显式返回的结构化终止未确认标记；
// 绝不因该标记触发自动切换候选节点或整机/部署熔断，同时保留机器可读错误码供同步与异步路径消费。
func classifyVideoTerminationUnconfirmed(path string, status int, raw []byte) *UpstreamStatusError {
	if path != "/v1/videos/generations" || status != http.StatusInternalServerError {
		return nil
	}
	var envelope struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &envelope) != nil || envelope.Error.Code != videoTerminationUnconfirmedCode {
		return nil
	}
	return &UpstreamStatusError{
		StatusCode: status,
		ErrorType:  "upstream_model_error",
		ErrorCode:  videoTerminationUnconfirmedCode,
		Message:    "远端视频任务终止状态尚未核实，请勿重复提交。",
	}
}

func syncMediaCancelPath(modality, jobHex string) string {
	if modality == "video" {
		return "/v1/videos/jobs/" + jobHex + "/cancel"
	}
	return "/v1/images/jobs/" + jobHex + "/cancel"
}

// notifySyncMediaCancellation 在同步客户端取消且请求已派发后，异步通知远端尽早中断显卡任务。
func (s *Service) notifySyncMediaCancellation(baseURL, modality, jobHex string) {
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(jobHex) == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, baseURL+syncMediaCancelPath(modality, jobHex), nil)
	if err != nil {
		return
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
}

// confirmSyncMediaCancellation 向已派发的远端节点轮询核实同步图像/视频任务是否已可靠停止；
// 仅在收到 HTTP 200 且 job_id 精确匹配、status=="cancelled" 且 stopped==true 时返回 true。
func (s *Service) confirmSyncMediaCancellation(baseURL, modality, jobHex string) bool {
	if strings.TrimSpace(baseURL) == "" || strings.TrimSpace(jobHex) == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	cancelURL := baseURL + syncMediaCancelPath(modality, jobHex)
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, cancelURL, nil)
		if err != nil {
			return false
		}
		resp, err := s.httpClient.Do(req)
		if err != nil {
			return false
		}
		var result struct {
			JobID   string `json:"job_id"`
			Status  string `json:"status"`
			Stopped bool   `json:"stopped"`
		}
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decErr != nil || result.JobID != jobHex {
			return false
		}
		if result.Status == "cancelled" && result.Stopped {
			return true
		}
		if result.Status != "cancelling" && result.Status != "not_found" {
			return false
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return false
}

// writeSyncMediaTerminationUnconfirmed 在同步图像/视频已派发且无法核实远端已停止时写出结构化 uncertain 错误，
// 明确告知调用方状态未确认并禁止盲目重投。
func (s *Service) writeSyncMediaTerminationUnconfirmed(
	w http.ResponseWriter,
	r *http.Request,
	started time.Time,
	protocol, modelName, nodeID, keyID, strategy string,
	statusCode int,
	modality string,
) {
	if statusCode < 400 {
		statusCode = http.StatusBadGateway
	}
	errCode := "job_upstream_unconfirmed"
	msg := "远端图像任务终止状态未确认（uncertain），已中止自动切换节点以防重复推理，请勿盲目重复提交。"
	if modality == "video" {
		msg = "远端视频任务终止状态未确认（uncertain），已中止自动切换节点以防重复推理，请勿盲目重复提交。"
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: protocol, Model: modelName, NodeID: nodeID, KeyID: keyID,
		RoutingStrategy: strategy, StatusCode: statusCode, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: msg,
	})
	setGatewayAttemptHeaders(w, nodeID, string(core.ModeLive))
	w.Header().Set("X-Nexus-Outcome", "uncertain")
	writeOpenAIError(w, statusCode, msg, "upstream_error", errCode)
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

// serviceLifecycleContext 返回与服务停机生命周期绑定的后台上下文；
// 若已启用异步计量写手（生产标准模式），继承其可取消上下文以便 FlushRequestLogs 停机时优雅中止长时后台任务。
func (s *Service) serviceLifecycleContext() context.Context {
	if s != nil && s.logWriter != nil && s.logWriter.ctx != nil {
		return s.logWriter.ctx
	}
	return context.Background()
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
			baseCtx := s.serviceLifecycleContext()
			go func() {
				defer func() {
					s.pushMu.Lock()
					delete(s.pushing, key)
					s.pushMu.Unlock()
				}()
				defer func() {
					if rv := recover(); rv != nil {
						slog.Error("后台推送训练音色发生未预期异常并已安全恢复", "node", target.NodeID, "voice", voice.id, "panic", rv)
					}
				}()
				pctx, cancel := context.WithTimeout(baseCtx, 90*time.Minute)
				defer cancel()
				if err := s.loraPusher(pctx, target.NodeID, voice.id, dir); err != nil {
					slog.Warn("后台推送训练音色失败", "node", target.NodeID, "voice", voice.id, "error", RedactSecretText(err.Error()))
				}
			}()
		}
		mins := max(1, int(size/(6<<20)/60)+1)
		return &UpstreamStatusError{StatusCode: http.StatusServiceUnavailable, ErrorCode: "voice_uploading",
			Message: fmt.Sprintf("正在把训练音色「%s」（%.1f GB）传到这张卡，约需 %d 分钟，请稍后重试", voice.name, float64(size)/(1<<30), mins)}, true
	}
	// 改用非阻塞通道等待共享推送：客户端取消时立即释放请求协程，后台共享推送仍脱离请求取消并绑定服务关闭生命周期。
	baseCtx := s.serviceLifecycleContext()
	ch := s.voiceFlights.DoChan(target.NodeID+"|"+voice.id, func() (any, error) {
		pushCtx, cancel := context.WithTimeout(baseCtx, 10*time.Minute)
		defer cancel()
		return nil, s.loraPusher(pushCtx, target.NodeID, voice.id, dir)
	})
	select {
	case <-ctx.Done():
		return ctx.Err(), true
	case res := <-ch:
		if res.Err != nil {
			// 单音色权重同步推送失败属于业务/传输异常，明确置 ShouldTripCircuit=false 避免误熔断健康显卡节点；
			// 同步走安全错误摘要避免暴露宿主机回环隧道端口或本地路径。
			return &UpstreamStatusError{
				StatusCode:        http.StatusBadGateway,
				ErrorType:         "upstream_error",
				ErrorCode:         "voice_push_failed",
				Message:           formatUpstreamConnError("推送训练音色", res.Err),
				ShouldTripCircuit: false,
			}, true
		}
		// 推送完成时调用方可能已经断开，此时跳过同一节点上的第二次推理。
		return ctx.Err(), true
	}
}

// dirSize 递归统计本地权重目录内全部常规文件总字节数，跳过符号链接防止循环引用或目录逃逸。
func dirSize(dir string) (int64, error) {
	if dir == "" {
		return 0, errors.New("empty")
	}
	var total int64
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() || !d.Type().IsRegular() {
			return nil
		}
		info, infoErr := d.Info()
		if infoErr != nil {
			return infoErr
		}
		total += info.Size()
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}
