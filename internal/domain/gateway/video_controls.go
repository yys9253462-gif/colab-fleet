// 包 gateway 的图生视频参考图严格安全校验、字段归一化与同仓多实例路由筛选护栏。
package gateway

import (
	"bytes"
	"encoding/base64"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

const (
	// maxVideoInlineImageBase64Bytes 单张视频内联参考图 Base64 载荷快速熔断上限（14 MiB）。
	maxVideoInlineImageBase64Bytes = 14 << 20
	// maxVideoInlineImageDecodedBytes 单张视频内联参考图解码后的原始二进制字节上限（10 MiB）。
	maxVideoInlineImageDecodedBytes = 10 << 20
)

// videoInlineImagePrefixRe 严格限定视频内联参考图仅允许 PNG / JPEG / JPG / WebP 四种栅格图片 Base64 data URI。
var videoInlineImagePrefixRe = regexp.MustCompile(`(?i)^data:image/(png|jpeg|jpg|webp);base64,`)

// videoValidationError 表示视频参考图、提示词改写开关或模型能力不兼容等客户端校验错误。
// 错误文本严格保持简明简体中文，绝不回显原始图片 Base64 载荷。
type videoValidationError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *videoValidationError) Error() string {
	return e.Message
}

// videoMediaRefs 描述归一化校验后的视频首尾帧参考图存在状态。
type videoMediaRefs struct {
	HasFirstFrame bool
	HasLastFrame  bool
}

// writeVideoValidationError 将视频参数与能力校验错误写入 OpenAI 标准结构化 JSON 响应。
func writeVideoValidationError(w http.ResponseWriter, err error) int {
	status := http.StatusUnprocessableEntity
	code := "invalid_video_request"
	msg := "视频生成请求参数不合法"
	if err != nil {
		msg = err.Error()
		var ve *videoValidationError
		if errors.As(err, &ve) {
			if ve.StatusCode > 0 {
				status = ve.StatusCode
			}
			if ve.Code != "" {
				code = ve.Code
			}
			if ve.Message != "" {
				msg = ve.Message
			}
		}
	}
	writeOpenAIError(w, status, msg, "invalid_request_error", code)
	return status
}

// normalizeAndValidateVideoPayload 校验并就地归一化视频生成载荷中的首尾帧参考图与 enhance_prompt 开关：
// 1）将首帧别名 image 归一为 image_url，尾帧别名 last_image 归一为 last_image_url，冲突返 400；
// 2）严格校验内联图片格式、14 MiB Base64 上限、10 MiB 解码上限、真实文件魔数及防可执行标记伪装；
// 3）校验 enhance_prompt（若传入）必须为严格 JSON 布尔类型。
func normalizeAndValidateVideoPayload(payload map[string]any) (videoMediaRefs, error) {
	if payload == nil {
		return videoMediaRefs{}, nil
	}
	hasFirst, err := normalizeAndValidateVideoFrameField(payload, "image_url", "image", "首帧参考图")
	if err != nil {
		return videoMediaRefs{}, err
	}
	hasLast, err := normalizeAndValidateVideoFrameField(payload, "last_image_url", "last_image", "尾帧参考图")
	if err != nil {
		return videoMediaRefs{}, err
	}
	if rawEnhance, exists := payload["enhance_prompt"]; exists && rawEnhance != nil {
		if _, ok := rawEnhance.(bool); !ok {
			return videoMediaRefs{}, &videoValidationError{
				StatusCode: http.StatusUnprocessableEntity,
				Code:       "invalid_enhance_prompt",
				Message:    "参数 enhance_prompt 必须为布尔类型（true 或 false）",
			}
		}
	}
	return videoMediaRefs{
		HasFirstFrame: hasFirst,
		HasLastFrame:  hasLast,
	}, nil
}

// normalizeAndValidateVideoFrameField 处理单组参考图规范字段与别名字段的提取、冲突检测、安全校验与归一化写回。
func normalizeAndValidateVideoFrameField(payload map[string]any, canonicalKey, aliasKey, label string) (bool, error) {
	canonVal, canonPresent, err := readVideoFrameString(payload, canonicalKey, label)
	if err != nil {
		return false, err
	}
	aliasVal, aliasPresent, err := readVideoFrameString(payload, aliasKey, label)
	if err != nil {
		return false, err
	}
	if canonPresent && aliasPresent && canonVal != aliasVal {
		return false, &videoValidationError{
			StatusCode: http.StatusBadRequest,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s不能同时传入值不同的 %s 与 %s 字段，请仅保留其一", label, canonicalKey, aliasKey),
		}
	}
	chosen := canonVal
	if !canonPresent {
		chosen = aliasVal
	}
	// 清理别名键，避免上游收到重复参考图字段；若未提供参考图同时清理空串或 null 规范键。
	delete(payload, aliasKey)
	if chosen == "" {
		delete(payload, canonicalKey)
		return false, nil
	}
	normalized, err := validateInlineVideoImageDataURI(chosen, label)
	if err != nil {
		return false, err
	}
	payload[canonicalKey] = normalized
	return true, nil
}

// readVideoFrameString 读取并检查指定参考图字段的类型：未传入、null 或空串视作未提供，非字符串直接返回 422 错误。
func readVideoFrameString(payload map[string]any, key, label string) (string, bool, error) {
	raw, exists := payload[key]
	if !exists || raw == nil {
		return "", false, nil
	}
	s, ok := raw.(string)
	if !ok {
		return "", false, &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s字段 %s 必须为字符串类型的内联图片数据（data:image/png|jpeg|webp;base64,...）", label, key),
		}
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return "", false, nil
	}
	return trimmed, true, nil
}

// validateInlineVideoImageDataURI 严格校验单张内联视频参考图的协议白名单、载荷体积、真实魔数与防脚本/SVG/XML 伪装。
func validateInlineVideoImageDataURI(raw, label string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	loc := videoInlineImagePrefixRe.FindStringSubmatchIndex(trimmed)
	if loc == nil {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s仅支持内联 Base64 栅格图片（data:image/png、image/jpeg 或 image/webp），已拒绝外链、本地路径或非白名单格式（如 SVG、GIF、HTML）", label),
		}
	}
	declaredSubtype := strings.ToLower(trimmed[loc[2]:loc[3]])
	canonSubtype := declaredSubtype
	if canonSubtype == "jpg" {
		canonSubtype = "jpeg"
	}
	declaredMIME := "image/" + canonSubtype

	b64Payload := strings.TrimSpace(trimmed[loc[1]:])
	if b64Payload == "" {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s的 Base64 图片内容不能为空", label),
		}
	}
	if len(b64Payload) > maxVideoInlineImageBase64Bytes {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s的 Base64 编码体积超出 14 MiB 安全上限，请压缩后再试", label),
		}
	}
	decoded, err := base64.StdEncoding.DecodeString(b64Payload)
	if err != nil {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s的 Base64 编码格式非法，无法解码为图片", label),
		}
	}
	if len(decoded) == 0 {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s解码后的图片内容为空", label),
		}
	}
	if len(decoded) > maxVideoInlineImageDecodedBytes {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s解码后体积超出 10 MiB 上限，请压缩图片尺寸或质量后再试", label),
		}
	}
	if hasForbiddenVideoImageMarkup(decoded) {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s检测到疑似 SVG、HTML、脚本或 XML 可执行标记伪装，已拦截", label),
		}
	}
	detectedMIME := detectVideoInlineImageMagic(decoded)
	if detectedMIME == "" {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s文件头魔数校验未通过，仅支持真实 PNG、JPEG 或 WebP 图片", label),
		}
	}
	if detectedMIME != declaredMIME {
		return "", &videoValidationError{
			StatusCode: http.StatusUnprocessableEntity,
			Code:       "invalid_video_image",
			Message:    fmt.Sprintf("%s声明的图片格式（%s）与实际文件头魔数（%s）不一致，已拦截", label, declaredMIME, detectedMIME),
		}
	}
	return "data:" + declaredMIME + ";base64," + b64Payload, nil
}

// detectVideoInlineImageMagic 严格按二进制文件头魔数识别真实 PNG、JPEG 与 WebP 栅格图。
func detectVideoInlineImageMagic(raw []byte) string {
	if len(raw) >= 8 && bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}) {
		return "image/png"
	}
	if len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff {
		return "image/jpeg"
	}
	if len(raw) >= 12 && bytes.Equal(raw[0:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")) {
		return "image/webp"
	}
	return ""
}

// hasForbiddenVideoImageMarkup 执行可执行标记纵深检测：
// 1）复用 looksLikeExecutableMarkup 拦截以 <svg / <html / <script / <?xml 等开头的载荷；
// 2）扫描图片前 4 KiB 拦截带合法图片魔数头部后紧跟 <svg / <html / <script / <!doctype 的多态伪装；
// 3）扫描紧贴魔数的前 32 字节拦截直接伪装拼接 <?xml 的多态头，同时避免误杀常规相机 EXIF/XMP 元数据。
func hasForbiddenVideoImageMarkup(raw []byte) bool {
	if looksLikeExecutableMarkup(raw) {
		return true
	}
	head := bytes.ToLower(raw[:min(len(raw), 4096)])
	for _, marker := range [][]byte{
		[]byte("<svg"),
		[]byte("<html"),
		[]byte("<script"),
		[]byte("<!doctype"),
	} {
		if bytes.Contains(head, marker) {
			return true
		}
	}
	nearMagic := head[:min(len(head), 32)]
	return bytes.Contains(nearMagic, []byte("<?xml"))
}

// compatibleVideoTargets 在全部在线视频候选部署中筛选支持当前首尾帧组合的实例。
// 当同仓多配方同时在线（如 Comfy-Org/Wan-2.2 同时在线 5B 图生与 A14B 纯文生）时自动筛出兼容实例；
// 若全部候选均不支持，返回 HTTP 422 与 catalog.VideoControls.ValidateMediaRefs 的清晰简体中文指引。
func compatibleVideoTargets(targets []RouteTarget, hasFirst, hasLast bool) ([]RouteTarget, error) {
	if !hasFirst && !hasLast {
		return targets, nil
	}
	eligible := make([]RouteTarget, 0, len(targets))
	var firstErr error
	var firstErrCtrl catalog.VideoControls
	var preferredErr error
	var preferredCtrl catalog.VideoControls

	for _, t := range targets {
		controls := catalog.BuiltinVideoControlsForBackend(t.ModelName, t.PipelineKind, t.RecipeID)
		err := controls.ValidateMediaRefs(hasFirst, hasLast)
		if err == nil {
			eligible = append(eligible, t)
			continue
		}
		if firstErr == nil {
			firstErr = err
			firstErrCtrl = controls
		}
		// 若池中存在支持首帧但仅不支持尾帧的实例，优先透出更精准的「仅支持首帧不支持尾帧」提示。
		if preferredErr == nil && controls.SupportsFirstFrame && hasLast && !controls.SupportsLastFrame {
			preferredErr = err
			preferredCtrl = controls
		}
	}
	if len(eligible) > 0 {
		return eligible, nil
	}
	chosenErr := firstErr
	chosenCtrl := firstErrCtrl
	if preferredErr != nil {
		chosenErr = preferredErr
		chosenCtrl = preferredCtrl
	}
	if chosenErr == nil {
		return targets, nil
	}
	code := "video_image_unsupported"
	if hasLast && (!hasFirst || chosenCtrl.SupportsFirstFrame) {
		code = "video_last_image_unsupported"
	}
	return nil, &videoValidationError{
		StatusCode: http.StatusUnprocessableEntity,
		Code:       code,
		Message:    chosenErr.Error(),
	}
}
