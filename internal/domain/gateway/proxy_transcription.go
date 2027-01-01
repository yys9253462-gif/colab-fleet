package gateway

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/textproto"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	// maxTranscriptionFormFieldsBytes 限制非文件多段表单字段总字节数，防单次请求额外驻留并二次拷贝 10 MiB 冗余文本。
	maxTranscriptionFormFieldsBytes = 256 << 10
	maxTranscriptionFilenameBytes   = 255
)

var transcriptionLanguageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,31}$`)

// allowedTranscriptionFormFields 允许向语音转写上游透传的 OpenAI 标准表单字段白名单（绝不透传同名 file 或未知冗余字段）。
var allowedTranscriptionFormFields = map[string]bool{
	"model":                     true,
	"response_format":           true,
	"language":                  true,
	"prompt":                    true,
	"temperature":               true,
	"timestamp_granularities":   true,
	"timestamp_granularities[]": true,
	"chunking_strategy":         true,
	"include[]":                 true,
}

// sanitizeUploadFilename 剥离上传文件名中的路径分隔符（含 / 与 \）、路径穿越及控制字符，空值或点名回退 audio.bin。
func sanitizeUploadFilename(raw string) string {
	s := strings.ReplaceAll(raw, "\\", "/")
	if idx := strings.LastIndex(s, "/"); idx >= 0 {
		s = s[idx+1:]
	}
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || r == '"' {
			continue
		}
		b.WriteRune(r)
	}
	clean := strings.TrimSpace(b.String())
	if clean == "" || clean == "." || clean == ".." {
		return "audio.bin"
	}
	if len(clean) > maxTranscriptionFilenameBytes {
		// 按 UTF-8 字符边界安全截断并尽量保留合法短扩展名（如 .wav/.mp3），杜绝切碎多字节汉字导致非法编码或丢扩展名。
		ext := ""
		if dot := strings.LastIndexByte(clean, '.'); dot > 0 && dot < len(clean)-1 {
			candExt := clean[dot:]
			if len(candExt) <= 16 && !strings.ContainsAny(candExt, " \t") && utf8.ValidString(candExt) {
				ext = candExt
			}
		}
		stem := clean[:len(clean)-len(ext)]
		stemBudget := maxTranscriptionFilenameBytes - len(ext)
		var out strings.Builder
		out.Grow(maxTranscriptionFilenameBytes)
		for _, r := range stem {
			rl := utf8.RuneLen(r)
			if rl <= 0 || out.Len()+rl > stemBudget {
				break
			}
			out.WriteRune(r)
		}
		clean = strings.TrimSpace(out.String()) + ext
		if clean == "" || clean == "." || clean == ".." || clean == ext {
			return "audio.bin"
		}
	}
	return clean
}

func (s *Service) handleAudioTranscriptions(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	key, r := s.authenticateV1(w, r, "audio", "openai-audio-transcriptions")
	if r == nil {
		return
	}
	const maxAudioFile = 32 << 20
	// Bound temporary disk use while allowing room for the multipart fields and headers.
	r.Body = http.MaxBytesReader(w, r.Body, maxAudioFile+(10<<20))
	if err := r.ParseMultipartForm(1 << 20); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) || errors.Is(err, multipart.ErrMessageTooLarge) {
			writeOpenAIError(w, http.StatusRequestEntityTooLarge, "转写请求过大，单个音频文件最多 32 MiB", "invalid_request_error", "upload_too_large")
			return
		}
		writeOpenAIError(w, http.StatusBadRequest, "请使用 multipart/form-data 上传音频文件与 model 字段", "invalid_request_error", "invalid_multipart")
		return
	}
	defer r.MultipartForm.RemoveAll()

	// 限制非文件表单字段总额，防止超大冗余文本字段放大内存缓冲拷贝。
	var totalFormBytes int
	for k, vals := range r.MultipartForm.Value {
		totalFormBytes += len(k)
		for _, v := range vals {
			totalFormBytes += len(v)
		}
		if totalFormBytes > maxTranscriptionFormFieldsBytes {
			writeOpenAIError(w, http.StatusBadRequest, "语音转写表单文本参数体积超出安全上限（256 KiB）", "invalid_request_error", "form_fields_too_large")
			return
		}
	}

	rawModelName := r.PostFormValue("model")
	modelName, modelErrCode, modelErrMsg := validateRequestModelName(rawModelName)
	if modelErrMsg != "" {
		if modelErrCode == "missing_model" {
			modelErrMsg = "缺少必填表单字段 model"
		}
		writeOpenAIError(w, http.StatusBadRequest, modelErrMsg, "invalid_request_error", modelErrCode)
		return
	}
	file, header, fErr := r.FormFile("file")
	if fErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, "缺少待转写音频文件字段 file", "invalid_request_error", "missing_file")
		return
	}
	defer file.Close()
	if header.Size > maxAudioFile {
		writeOpenAIError(w, http.StatusRequestEntityTooLarge, "待转写音频文件最多 32 MiB", "invalid_request_error", "audio_file_too_large")
		return
	}
	if header.Size <= 0 {
		writeOpenAIError(w, http.StatusBadRequest, "待转写音频文件为空", "invalid_request_error", "empty_audio_file")
		return
	}
	// 入口统一校验并归一化 response_format：拒绝重复字段及非法取值，防止诱导上游返回异构格式误熔断健康节点。
	var normalizedFormat string
	if fmtVals := r.MultipartForm.Value["response_format"]; len(fmtVals) > 0 {
		if len(fmtVals) > 1 {
			writeOpenAIError(w, http.StatusBadRequest, "语音转写请求只能提供单个 response_format 字段", "invalid_request_error", "duplicate_response_format")
			return
		}
		rawFmt := fmtVals[0]
		normalizedFormat = strings.ToLower(strings.TrimSpace(rawFmt))
		if (rawFmt != "" && normalizedFormat == "") ||
			(normalizedFormat != "" && !slices.Contains([]string{"json", "verbose_json", "text", "srt", "vtt"}, normalizedFormat)) {
			writeOpenAIError(w, http.StatusUnprocessableEntity, "语音转写 response_format 仅支持 json、verbose_json、text、srt 和 vtt", "invalid_request_error", "unsupported_transcription_format")
			return
		}
	}
	// 入口显式校验并规范化 language 字段，拒绝重复或非法语言标识，确保合法 language 完整透传至上游与演练回显。
	var normalizedLang string
	if langVals := r.MultipartForm.Value["language"]; len(langVals) > 0 {
		if len(langVals) > 1 {
			writeOpenAIError(w, http.StatusBadRequest, "语音转写请求只能提供单个 language 字段", "invalid_request_error", "duplicate_transcription_language")
			return
		}
		rawLang := langVals[0]
		cleanLang := strings.TrimSpace(rawLang)
		if rawLang != "" && cleanLang == "" {
			writeOpenAIError(w, http.StatusUnprocessableEntity, "语音转写 language 不能为空白字符串", "invalid_request_error", "invalid_transcription_language")
			return
		}
		if cleanLang != "" {
			if !transcriptionLanguageRe.MatchString(cleanLang) {
				writeOpenAIError(w, http.StatusUnprocessableEntity, "语音转写 language 格式不合法（仅允许字母、数字、短横线与下划线，最长 32 字符）", "invalid_request_error", "invalid_transcription_language")
				return
			}
			normalizedLang = cleanLang
		}
	}
	if !s.enforceKeyModelAccess(w, r, key, modelName, "openai-audio-transcriptions", started) {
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
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "audio-transcriptions", key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "openai-audio-transcriptions", started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio-transcriptions", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(mode),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	if mode == core.ModeSimulation {
		target := targets[0]
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeSimulation),
			LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Nexus-Node-Id", target.NodeID)
		w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
		writeSimulatedTranscription(w, normalizedFormat, target.ModelName, normalizedLang)
		return
	}

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "audio")
	failoverDeadline := started.Add(computeFailoverBudget(timeout, maxAttempts))
	workCtx, workCancel := context.WithDeadline(r.Context(), failoverDeadline)
	defer workCancel()

	var lastErr error
	var lastUpErr *UpstreamStatusError
	var lastNodeID string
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
		attemptDeadline := time.Now().Add(attemptTimeout)
		acquireCtx, acquireCancel := context.WithDeadline(workCtx, attemptDeadline)
		releaseSched, coresident, schedErr := s.audioSched.acquireForDeployment(
			acquireCtx, target.NodeID, deploymentCircuitKey(target), "asr", 10, resolveAudioTargetMaxConcurrent(target),
		)
		acquireCancel()
		if schedErr != nil {
			s.releaseCircuitProbe(cbTok)
			if errors.Is(schedErr, ErrAudioQueueFull) {
				s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
					Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
					RoutingStrategy: strategy, StatusCode: http.StatusTooManyRequests, Mode: string(core.ModeLive),
					LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: schedErr.Error(),
				})
				w.Header().Set("Retry-After", "2")
				writeOpenAIError(w, http.StatusTooManyRequests, schedErr.Error(), "rate_limit_error", "audio_queue_full")
				return
			}
			if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
				Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
			}) {
				return
			}
			lastErr = schedErr
			if errors.Is(workCtx.Err(), context.DeadlineExceeded) {
				break
			}
			continue
		}
		remainingTimeout := time.Until(attemptDeadline)
		if remainingTimeout <= 0 {
			releaseSched()
			s.releaseCircuitProbe(cbTok)
			lastErr = context.DeadlineExceeded
			if errors.Is(workCtx.Err(), context.DeadlineExceeded) {
				break
			}
			continue
		}
		respBody, respCT, respHdr, callErr := func() ([]byte, string, http.Header, error) {
			defer releaseSched()
			release := s.beginNodeInFlight(target.NodeID)
			defer release()
			return s.forwardTranscriptionToTarget(workCtx, target, header, file, r.MultipartForm.Value, normalizedFormat, normalizedLang, remainingTimeout)
		}()
		if callErr == nil && coresident {
			w.Header().Set("X-Nexus-Audio-Coresident", "1")
		}
		if callErr == nil {
			s.recordNodeSuccessWithToken(cbTok)
			s.recordDeploymentSuccess(deploymentCircuitKey(target))
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(),
			})
			copyPassthroughHeaders(w.Header(), respHdr)
			w.Header().Set("X-Content-Type-Options", "nosniff")
			if respCT == "" {
				respCT = "application/json; charset=utf-8"
			}
			w.Header().Set("Content-Type", respCT)
			w.Header().Set("X-Nexus-Node-Id", target.NodeID)
			w.Header().Set("X-Nexus-Mode", string(core.ModeLive))
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write(respBody)
			return
		}
		if s.finishCanceledRequest(w, r, started, GatewayRequestLog{
			Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy, Mode: string(core.ModeLive),
		}) {
			s.releaseCircuitProbe(cbTok)
			return
		}
		lastErr = callErr
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.releaseCircuitProbe(cbTok)
			lastUpErr = upErr
			// 上游转写节点因并发闸门满返 429 且仍有备节点时，跳过熔断自动切换池内其他空闲转写节点。
			if upErr.StatusCode == http.StatusTooManyRequests && i+1 < len(targets) && attempted < maxAttempts {
				continue
			}
			if upErr.ShouldTripDeployment {
				s.recordDeploymentEngineFailure(r.Context(), deploymentCircuitKey(target), target.NodeID, upErr.Message)
				if upErr.ShouldFailover && i+1 < len(targets) && attempted < maxAttempts {
					continue
				}
			}
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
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

	if (errors.Is(workCtx.Err(), context.DeadlineExceeded) || errors.Is(lastErr, context.DeadlineExceeded)) && r.Context().Err() == nil {
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: lastNodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusGatewayTimeout, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: "语音转写排队或请求预算超时",
		})
		setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
		writeOpenAIError(w, http.StatusGatewayTimeout, "语音转写排队或请求预算超时", "server_error", "audio_timeout")
		return
	}

	if attempted == 0 && skippedByCircuit > 0 {
		code := writeRouteError(w, ErrNoHealthyNodes)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio-transcriptions", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: ErrNoHealthyNodes.Error(),
		})
		return
	}

	if lastUpErr != nil && !lastUpErr.ShouldTripCircuit {
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: lastNodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: lastUpErr.StatusCode, Mode: string(core.ModeLive),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: lastUpErr.Message,
		})
		setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
		writeUpstreamStatusError(w, lastUpErr)
		return
	}

	errMsg := "语音转写上游全部候选节点不可用"
	if lastErr != nil {
		errMsg = lastErr.Error()
	}
	s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
		Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: lastNodeID, KeyID: key.ID,
		RoutingStrategy: strategy, StatusCode: http.StatusBadGateway, Mode: string(core.ModeLive),
		LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: errMsg,
	})
	setGatewayAttemptHeaders(w, lastNodeID, string(core.ModeLive))
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
}

func writeSimulatedTranscription(w http.ResponseWriter, format, modelName, language string) {
	const sample = "【语音转写演练】这是一段示例字幕。"
	if language == "" {
		language = "zh"
	}
	switch format {
	case "text":
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = io.WriteString(w, sample)
	case "srt":
		w.Header().Set("Content-Type", "application/x-subrip; charset=utf-8")
		_, _ = io.WriteString(w, "1\n00:00:00,000 --> 00:00:01,000\n"+sample+"\n")
	case "vtt":
		w.Header().Set("Content-Type", "text/vtt; charset=utf-8")
		_, _ = io.WriteString(w, "WEBVTT\n\n00:00:00.000 --> 00:00:01.000\n"+sample+"\n")
	case "verbose_json":
		writeJSON(w, http.StatusOK, map[string]any{
			"text": sample, "task": "transcribe", "language": language, "duration": 1, "model": modelName,
			"segments": []map[string]any{{"id": 0, "start": 0, "end": 1, "text": sample}},
		})
	default:
		writeJSON(w, http.StatusOK, map[string]string{"text": sample})
	}
}

func (s *Service) forwardTranscriptionToTarget(
	ctx context.Context,
	target RouteTarget,
	header *multipart.FileHeader,
	file multipart.File,
	formValues map[string][]string,
	normalizedFormat, normalizedLang string,
	timeout time.Duration,
) ([]byte, string, http.Header, error) {
	upCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	baseURL, bErr := s.resolveEndpoint(upCtx, target)
	if bErr != nil {
		return nil, "", nil, bErr
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	wroteModel := false
	for k, vals := range formValues {
		if !allowedTranscriptionFormFields[k] {
			continue
		}
		if k == "model" {
			wroteModel = true
			if strings.TrimSpace(target.ModelName) != "" {
				vals = []string{target.ModelName}
			}
		}
		if k == "response_format" {
			if normalizedFormat == "" {
				continue
			}
			vals = []string{normalizedFormat}
		}
		if k == "language" {
			if normalizedLang == "" {
				continue
			}
			vals = []string{normalizedLang}
		}
		for _, v := range vals {
			if err := mw.WriteField(k, v); err != nil {
				return nil, "", nil, err
			}
		}
	}
	if !wroteModel && strings.TrimSpace(target.ModelName) != "" {
		if err := mw.WriteField("model", target.ModelName); err != nil {
			return nil, "", nil, err
		}
	}
	contentType := header.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	safeFilename := sanitizeUploadFilename(header.Filename)
	if _, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {multipart.FileContentDisposition("file", safeFilename)},
		"Content-Type":        {contentType},
	}); err != nil {
		return nil, "", nil, err
	}
	prefixSize := buf.Len()
	if err := mw.Close(); err != nil {
		return nil, "", nil, err
	}
	// 每次重试都从文件起始偏移零拷贝分段流式读取音频，不把整个音频文件复制进内存缓冲。
	envelope := buf.Bytes()
	body := io.MultiReader(bytes.NewReader(envelope[:prefixSize]), io.NewSectionReader(file, 0, header.Size), bytes.NewReader(envelope[prefixSize:]))
	upReq, err := http.NewRequestWithContext(upCtx, http.MethodPost, baseURL+"/v1/audio/transcriptions", body)
	if err != nil {
		return nil, "", nil, err
	}
	upReq.Header.Set("Content-Type", mw.FormDataContentType())
	upReq.ContentLength = int64(len(envelope)) + header.Size
	resp, doErr := s.httpClient.Do(upReq)
	if doErr != nil {
		return nil, "", nil, errors.New(formatUpstreamConnError("语音转写引擎", doErr))
	}
	defer resp.Body.Close()

	respBody, readErr := readBodyWithLimit(resp.Body, 8*1024*1024)
	if readErr != nil {
		if errors.Is(readErr, ErrResponseTooLarge) {
			return nil, "", resp.Header, fmt.Errorf("读取语音转写响应失败：%w", readErr)
		}
		return nil, "", resp.Header, errors.New(formatUpstreamConnError("语音转写引擎", readErr))
	}
	if resp.StatusCode >= 400 {
		return nil, "", resp.Header, ClassifyUpstreamHTTPStatus("语音转写引擎", resp.StatusCode, respBody)
	}
	if err := validateModelResponse("/v1/audio/transcriptions", resp.Header.Get("Content-Type"), normalizedFormat, respBody); err != nil {
		return nil, "", resp.Header, err
	}
	return respBody, resp.Header.Get("Content-Type"), resp.Header, nil
}
