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
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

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
	if header.Size == 0 {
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
	if !s.enforceKeyModelAccess(w, r, key, modelName, "openai-audio-transcriptions", started) {
		return
	}

	cfg, _ := s.GetConfig(r.Context())
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "audio-transcriptions", key.AllowedModels)
	if rErr == ErrModelNotAllowed {
		s.rejectModelNotAllowed(w, r, key, modelName, "openai-audio-transcriptions", started)
		return
	}
	if rErr != nil {
		code := writeRouteError(w, rErr)
		s.LogRequest(r.Context(), GatewayRequestLog{
			Protocol: "openai-audio-transcriptions", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code,
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	if s.RuntimeMode(r.Context()) == core.ModeSimulation {
		target := targets[0]
		s.LogRequest(r.Context(), GatewayRequestLog{
			Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: http.StatusOK, Mode: string(core.ModeSimulation),
			LatencyMS: max(int64(1), time.Since(started).Milliseconds()),
		})
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Nexus-Node-Id", target.NodeID)
		w.Header().Set("X-Nexus-Mode", string(core.ModeSimulation))
		writeSimulatedTranscription(w, normalizedFormat, target.ModelName)
		return
	}

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "audio")

	var lastErr error
	var lastNodeID string
	for i := 0; i < maxAttempts; i++ {
		target := targets[i]
		lastNodeID = target.NodeID
		respBody, respCT, respHdr, callErr := func() ([]byte, string, http.Header, error) {
			release := s.beginNodeInFlight(target.NodeID)
			defer release()
			return s.forwardTranscriptionToTarget(r.Context(), target, header, file, r.MultipartForm.Value, timeout)
		}()
		if callErr == nil {
			s.RecordNodeSuccess(target.NodeID)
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
			return
		}
		lastErr = callErr
		var upErr *UpstreamStatusError
		if errors.As(lastErr, &upErr) && !upErr.ShouldTripCircuit {
			s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
				Protocol: "openai-audio-transcriptions", Model: modelName, NodeID: target.NodeID, KeyID: key.ID,
				RoutingStrategy: strategy, StatusCode: upErr.StatusCode, Mode: string(core.ModeLive),
				LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: upErr.Message,
			})
			writeUpstreamStatusError(w, upErr)
			return
		}
		s.RecordNodeFailure(r.Context(), target.NodeID, lastErr.Error())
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
	writeOpenAIError(w, http.StatusBadGateway, errMsg, "upstream_error", "upstream_unavailable")
}

func writeSimulatedTranscription(w http.ResponseWriter, format, modelName string) {
	const sample = "【语音转写演练】这是一段示例字幕。"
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
			"text": sample, "task": "transcribe", "language": "zh", "duration": 1, "model": modelName,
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
	timeout time.Duration,
) ([]byte, string, http.Header, error) {
	upCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	baseURL, bErr := s.resolveEndpoint(upCtx, target)
	if bErr != nil {
		return nil, "", nil, bErr
	}
	// 仅透传归一化后的单个 response_format，杜绝重复字段或大小写空白偏差导致上游返回格式与校验口径不一致。
	normalizedFormat := ""
	if fmtVals := formValues["response_format"]; len(fmtVals) > 0 {
		if len(fmtVals) > 1 {
			return nil, "", nil, &UpstreamStatusError{
				StatusCode:        http.StatusBadRequest,
				Message:           "语音转写请求只能提供单个 response_format 字段",
				ErrorType:         "invalid_request_error",
				ErrorCode:         "duplicate_response_format",
				ShouldTripCircuit: false,
			}
		}
		normalizedFormat = strings.ToLower(strings.TrimSpace(fmtVals[0]))
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	for k, vals := range formValues {
		if k == "model" && strings.TrimSpace(target.ModelName) != "" {
			vals = []string{target.ModelName}
		}
		if k == "response_format" {
			if normalizedFormat == "" {
				continue
			}
			vals = []string{normalizedFormat}
		}
		for _, v := range vals {
			if err := mw.WriteField(k, v); err != nil {
				return nil, "", nil, err
			}
		}
	}
	contentType := header.Header.Get("Content-Type")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	if _, err := mw.CreatePart(textproto.MIMEHeader{
		"Content-Disposition": {multipart.FileContentDisposition("file", header.Filename)},
		"Content-Type":        {contentType},
	}); err != nil {
		return nil, "", nil, err
	}
	prefixSize := buf.Len()
	if err := mw.Close(); err != nil {
		return nil, "", nil, err
	}
	// Start a fresh reader per retry without copying the audio into another buffer.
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
		return nil, "", nil, fmt.Errorf("语音转写上游连接失败：%s", RedactSecretText(doErr.Error()))
	}
	defer resp.Body.Close()

	respBody, readErr := readBodyWithLimit(resp.Body, 8*1024*1024)
	if readErr != nil {
		return nil, "", resp.Header, fmt.Errorf("读取语音转写响应失败：%w", readErr)
	}
	if resp.StatusCode >= 400 {
		return nil, "", resp.Header, ClassifyUpstreamHTTPStatus("语音转写引擎", resp.StatusCode, respBody)
	}
	if err := validateModelResponse("/v1/audio/transcriptions", resp.Header.Get("Content-Type"), normalizedFormat, respBody); err != nil {
		return nil, "", resp.Header, err
	}
	return respBody, resp.Header.Get("Content-Type"), resp.Header, nil
}
