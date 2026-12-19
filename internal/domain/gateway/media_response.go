package gateway

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

//go:embed samples/simulation.png
var simulationImage []byte

//go:embed samples/simulation.mp4
var simulationVideo []byte

//go:embed samples/simulation.wav
var simulationAudio []byte

func simulationMediaItem(modality, model string) map[string]any {
	asset, mediaType := simulationImage, "image/png"
	item := map[string]any{"model": model}
	if modality == "video" {
		asset, mediaType = simulationVideo, "video/mp4"
		item["frames"], item["fps"] = 12, 12
	}
	item["b64_json"] = base64.StdEncoding.EncodeToString(asset)
	item["mime_type"] = mediaType
	return item
}

// Validate the protocol envelope before returning success or recording successful inference.
// Binary audio can legitimately be raw PCM, and silent recordings can produce an empty text or srt transcription.
func validateModelResponse(path, mediaType, format string, body []byte) error {
	mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(mediaType, ";", 2)[0]))
	format = strings.ToLower(strings.TrimSpace(format))
	raw := bytes.TrimSpace(body)
	// G-06：上游返回与请求契约不符的 200 脏响应/错页时必须置 ShouldTripCircuit=true，触发多节点故障切换与节点熔断。
	bad := &UpstreamStatusError{
		StatusCode:        http.StatusBadGateway,
		Message:           "上游返回了与请求不符的模型响应",
		ErrorType:         "upstream_error",
		ErrorCode:         "invalid_upstream_response",
		ShouldTripCircuit: true,
	}
	if len(raw) == 0 {
		// 静音录音的合法空结果：text 为空串，srt 只有一个换行（无字幕条目），都不是上游故障。
		if path == "/v1/audio/transcriptions" && (format == "text" && mediaType == "text/plain" ||
			format == "srt" && isSafeTranscriptionTextMIME(mediaType)) {
			return nil
		}
		return bad
	}
	sniffed := strings.ToLower(strings.TrimSpace(strings.SplitN(http.DetectContentType(raw), ";", 2)[0]))
	// G-02：全部媒体/音频/转写/向量端点全局拒绝可执行标记文档类型（HTML/SVG/XHTML/XML）。
	if isForbiddenMarkupMIME(mediaType) || isForbiddenMarkupMIME(sniffed) {
		return bad
	}
	// G-01：严禁事件流早退放行图像、视频、语音合成、语音转写或向量响应，仅允许对话/文本流式路径。
	if mediaType == "text/event-stream" {
		if path != "/v1/chat/completions" && path != "/v1/messages" {
			return bad
		}
		sawEvent := false
		for _, line := range bytes.Split(raw, []byte{'\n'}) {
			data, ok := bytes.CutPrefix(line, []byte("data:"))
			if !ok {
				continue
			}
			data = bytes.TrimSpace(data)
			if bytes.Equal(data, []byte("[DONE]")) {
				continue
			}
			var event struct {
				Type  string
				Error json.RawMessage
			}
			if json.Unmarshal(data, &event) != nil || event.Type == "error" || hasResponseError(event.Error) {
				return bad
			}
			sawEvent = true
		}
		if sawEvent {
			return nil
		}
		return bad
	}
	wantsWAV := path == "/v1/audio/speech" && format == "wav"
	switch path {
	case "/v1/images/generations", "/v1/videos/generations":
		kind := "image"
		if path == "/v1/videos/generations" {
			kind = "video"
		}
		if raw[0] != '{' {
			if looksLikeExecutableMarkup(raw) {
				return bad
			}
			// 裸二进制响应若携带显式 Content-Type，须命中安全栅格图或安全视频白名单（仅额外豁免通用二进制流）。
			if mediaType != "" && mediaType != "application/octet-stream" && !isSafeMediaMIME(mediaType, kind) {
				return bad
			}
			if matchesMediaFormat(raw, kind) {
				return nil
			}
			return bad
		}
		var res struct {
			Data []struct {
				URL      string          `json:"url"`
				Base64   base64MediaHead `json:"b64_json"`
				MimeType string          `json:"mime_type"`
			}
			ID, Status, Object string
			MimeType           string `json:"mime_type"`
			Error              json.RawMessage
		}
		if json.Unmarshal(raw, &res) != nil || hasResponseError(res.Error) {
			return bad
		}
		if res.MimeType != "" && !isSafeMediaMIME(res.MimeType, kind) {
			return bad
		}
		if len(res.Data) == 0 {
			if kind == "video" && res.ID != "" && res.Object == "video" &&
				(res.Status == "queued" || res.Status == "in_progress" || res.Status == "completed") {
				return nil
			}
			return bad
		}
		for _, item := range res.Data {
			// 严格校验响应条目中的 mime_type，阻断多态载荷携带 text/html 或 image/svg+xml 穿透网关。
			if item.MimeType != "" && !isSafeMediaMIME(item.MimeType, kind) {
				return bad
			}
			if !item.Base64.present && item.URL == "" {
				return bad
			}
			if item.Base64.present && !validBase64Media(item.Base64.prefix, kind) {
				return bad
			}
			if item.URL != "" && !validMediaReference(item.URL, kind) {
				return bad
			}
		}
	case "/v1/audio/speech":
		if strings.Contains(mediaType, "json") || (mediaType == "text/plain" && format != "pcm") || json.Valid(raw) || looksLikeExecutableMarkup(raw) {
			return bad
		}
		validOgg := isValidOggBOSHeader(raw)
		// 即使客户端请求原始 PCM，也严禁上游透传非音频/非二进制流类型（如 SVG、XML、脚本等）；
		// 对标准 OGG/Opus（Go 与上游常标为 application/ogg）在严格通过 RFC 3533 起始页头校验后放行。
		if mediaType != "" && !strings.HasPrefix(mediaType, "audio/") && mediaType != "application/octet-stream" && !(mediaType == "application/ogg" && validOgg) {
			return bad
		}
		isWAV := hasWAVHeader(body)
		if (wantsWAV || isWAV || mediaType == "audio/wav" || mediaType == "audio/wave" || mediaType == "audio/x-wav") && !validWAV(body) {
			bad.Message = "上游返回的 WAV 缺少可播放采样或文件结构不完整"
			return bad
		}
		if isWAV && format != "" && format != "wav" {
			return bad
		}
		if !strings.HasPrefix(mediaType, "audio/") && mediaType != "application/octet-stream" && !(mediaType == "application/ogg" && validOgg) && format != "pcm" &&
			!strings.HasPrefix(sniffed, "audio/") && !bytes.HasPrefix(raw, []byte("ID3")) && !bytes.HasPrefix(raw, []byte("fLaC")) && !validOgg {
			return bad
		}
	case "/v1/audio/transcriptions":
		// 当请求 format=text 且上游显式返回 text/plain 时，豁免纯文本正文恰好为合法 JSON 的误判，避免误熔断健康节点。
		isJSON := strings.Contains(mediaType, "json")
		if !isJSON && raw[0] == '{' {
			if format != "text" || (mediaType != "text/plain" && json.Valid(raw)) {
				isJSON = true
			}
		}
		switch format {
		case "json", "verbose_json":
			if !isJSON {
				return bad
			}
		case "text", "srt", "vtt":
			if isJSON {
				return bad
			}
		}
		if isJSON {
			var res struct {
				Text            *string
				Duration        *float64
				Segments, Words []json.RawMessage
				Error           json.RawMessage
			}
			if json.Unmarshal(raw, &res) != nil || hasResponseError(res.Error) || res.Text == nil && res.Segments == nil && res.Words == nil {
				return bad
			}
			// verbose_json 必须包含 text 与至少一项结构化时间戳元数据（segments/words/duration），拒绝上游静默降级为纯 {"text":"..."}。
			if format == "verbose_json" && (res.Text == nil || (res.Segments == nil && res.Words == nil && res.Duration == nil)) {
				return bad
			}
		} else {
			if mediaType != "" {
				if !isSafeTranscriptionTextMIME(mediaType) {
					return bad
				}
			} else if !strings.HasPrefix(sniffed, "text/plain") || looksLikeExecutableMarkup(raw) {
				return bad
			}
		}
	case "/v1/embeddings":
		var res struct {
			Data []struct {
				Embedding embeddingVectorValidator `json:"embedding"`
			} `json:"data"`
			Error json.RawMessage `json:"error"`
		}
		if json.Unmarshal(raw, &res) != nil || hasResponseError(res.Error) || len(res.Data) == 0 {
			return bad
		}
		for _, item := range res.Data {
			if !item.Embedding.valid {
				return bad
			}
		}
	}
	return nil
}

var errInvalidEmbeddingVector = errors.New("无效的向量嵌入数组")

// embeddingVectorValidator 原位流式校验单条向量字段，消除 []*float64 逐元素指针与 json.RawMessage 拷贝造成的内存放大。
type embeddingVectorValidator struct {
	valid bool
}

func (v *embeddingVectorValidator) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errInvalidEmbeddingVector
	}
	switch trimmed[0] {
	case '[':
		if !validateJSONFiniteFloatArray(trimmed) {
			return errInvalidEmbeddingVector
		}
		v.valid = true
		return nil
	case '"':
		if !validateJSONBase64Float32String(trimmed) {
			return errInvalidEmbeddingVector
		}
		v.valid = true
		return nil
	default:
		return errInvalidEmbeddingVector
	}
}

// validateJSONFiniteFloatArray 零分配原位扫描 JSON 数字数组，确保非空、全为有限浮点数且无 null/字符串/嵌套。
func validateJSONFiniteFloatArray(b []byte) bool {
	if len(b) < 2 || b[0] != '[' || b[len(b)-1] != ']' {
		return false
	}
	i := 1
	end := len(b) - 1
	skipWS := func() {
		for i < end {
			switch b[i] {
			case ' ', '\t', '\r', '\n':
				i++
			default:
				return
			}
		}
	}
	skipWS()
	if i >= end {
		return false // 拒绝空向量 []
	}
	count := 0
	for {
		skipWS()
		if i >= end {
			return false
		}
		start := i
		c := b[i]
		if c != '-' && (c < '0' || c > '9') {
			return false // 立即拒绝 null、true、false、字符串、嵌套对象/数组
		}
		for i < end {
			ch := b[i]
			if (ch >= '0' && ch <= '9') || ch == '-' || ch == '+' || ch == '.' || ch == 'e' || ch == 'E' {
				i++
				continue
			}
			break
		}
		val, err := strconv.ParseFloat(string(b[start:i]), 64)
		if err != nil || math.IsNaN(val) || math.IsInf(val, 0) {
			return false
		}
		count++
		skipWS()
		if i >= end {
			return count > 0
		}
		if b[i] != ',' {
			return false
		}
		i++
	}
}

// validateJSONBase64Float32String 校验 base64 编码浮点向量字符串：流式解码确认合法且字节长度非零、按 4 字节 float32 对齐。
func validateJSONBase64Float32String(b []byte) bool {
	var encoded string
	if json.Unmarshal(b, &encoded) != nil || encoded == "" {
		return false
	}
	n, err := io.Copy(io.Discard, base64.NewDecoder(base64.StdEncoding, strings.NewReader(encoded)))
	return err == nil && n > 0 && n%4 == 0
}

// base64MediaHead 仅提取 b64_json 字段用于前 512 字节魔数嗅探的头部前缀，避免将 64~128 MiB 大图/视频整串拷贝进堆内存。
type base64MediaHead struct {
	present bool
	prefix  string
}

func (h *base64MediaHead) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return nil
	}
	if len(trimmed) < 2 || trimmed[0] != '"' || trimmed[len(trimmed)-1] != '"' {
		return errors.New("b64_json 必须是字符串")
	}
	if len(trimmed) == 2 {
		return nil
	}
	// 短字符串直接走标准解码确保完全兼容转义语义；大媒体仅提取前 768 个有效 Base64 字符（可解码 576B > 512B）。
	if len(trimmed) <= 2048 {
		var full string
		if err := json.Unmarshal(trimmed, &full); err != nil {
			return err
		}
		if full != "" {
			h.present = true
			h.prefix = full
		}
		return nil
	}
	inner := trimmed[1 : len(trimmed)-1]
	const maxHeadChars = 768
	buf := make([]byte, 0, maxHeadChars)
	for i := 0; i < len(inner) && len(buf) < maxHeadChars; i++ {
		if inner[i] == '\\' {
			if i+1 >= len(inner) {
				return errors.New("b64_json 包含非法转义")
			}
			next := inner[i+1]
			if next == '/' {
				buf = append(buf, '/')
				i++
				continue
			}
			// 遇到非常规转义（如 \u002b）时回退标准解码小段。
			var full string
			if err := json.Unmarshal(trimmed, &full); err != nil {
				return err
			}
			if full != "" {
				h.present = true
				h.prefix = full
			}
			return nil
		}
		buf = append(buf, inner[i])
	}
	h.present = len(buf) > 0
	h.prefix = string(buf)
	return nil
}

func hasResponseError(raw json.RawMessage) bool { return len(raw) != 0 && string(raw) != "null" }

// isForbiddenMarkupMIME 拦截浏览器可执行脚本或含活动内容的标记文档类型。
func isForbiddenMarkupMIME(rawMIME string) bool {
	mt := strings.ToLower(strings.TrimSpace(strings.SplitN(rawMIME, ";", 2)[0]))
	switch mt {
	case "text/html", "image/svg+xml", "application/xhtml+xml", "text/xml", "application/xml":
		return true
	default:
		return strings.HasSuffix(mt, "+xml")
	}
}

// isSafeTranscriptionTextMIME 仅放行语音转写纯文本及标准字幕媒体类型。
func isSafeTranscriptionTextMIME(mt string) bool {
	switch mt {
	case "text/plain", "text/vtt", "text/srt", "application/x-subrip":
		return true
	default:
		return false
	}
}

// looksLikeExecutableMarkup 识别以 HTML/SVG/XML/注释等活动标记开头的文本多态载荷。
func looksLikeExecutableMarkup(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	trimmed = bytes.TrimPrefix(trimmed, []byte{0xEF, 0xBB, 0xBF})
	trimmed = bytes.TrimSpace(trimmed)
	if len(trimmed) == 0 || trimmed[0] != '<' {
		return false
	}
	head := strings.ToLower(string(trimmed[:min(len(trimmed), 256)]))
	for _, prefix := range []string{
		"<!doctype", "<html", "<head", "<body", "<script", "<iframe",
		"<object", "<embed", "<svg", "<?xml", "<!--",
	} {
		if strings.HasPrefix(head, prefix) {
			return true
		}
	}
	return false
}

// isSafeMediaMIME 仅放行安全栅格图（PNG/JPEG/WebP/GIF）与安全视频容器（MP4/WebM/Ogg），严禁 SVG、HTML 等可执行类型。
func isSafeMediaMIME(rawMIME, kind string) bool {
	mt := strings.ToLower(strings.TrimSpace(rawMIME))
	switch kind {
	case "image":
		return mt == "image/png" || mt == "image/jpeg" || mt == "image/webp" || mt == "image/gif"
	case "video":
		return mt == "video/mp4" || mt == "video/webm" || mt == "video/ogg"
	default:
		return false
	}
}

func validMediaReference(raw, kind string) bool {
	if len(raw) >= 5 && strings.EqualFold(raw[:5], "data:") {
		meta, encoded, ok := strings.Cut(raw, ",")
		if !ok {
			return false
		}
		lowMeta := strings.ToLower(strings.TrimSpace(meta))
		if !strings.HasPrefix(lowMeta, "data:") || !strings.HasSuffix(lowMeta, ";base64") {
			return false
		}
		mediaMIME := lowMeta[len("data:") : len(lowMeta)-len(";base64")]
		return isSafeMediaMIME(mediaMIME, kind) && validBase64Media(encoded, kind)
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

func validBase64Media(raw, kind string) bool {
	if raw == "" {
		return false
	}
	// 最多解码嗅探前 512 字节，避免对大体积视频整包分配内存。
	buf := make([]byte, 512)
	n, err := io.ReadFull(base64.NewDecoder(base64.StdEncoding, strings.NewReader(raw)), buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		return false
	}
	return n != 0 && matchesMediaFormat(buf[:n], kind)
}

func matchesMediaFormat(raw []byte, kind string) bool {
	sniffed := strings.ToLower(strings.TrimSpace(strings.SplitN(http.DetectContentType(raw), ";", 2)[0]))
	if isForbiddenMarkupMIME(sniffed) || looksLikeExecutableMarkup(raw) {
		return false
	}
	if kind == "video" {
		// WebM 由 EBML 魔数精确识别；MP4 与 Ogg 严禁直接采信标准库宽松嗅探，必须经严格盒头/页头校验。
		if sniffed == "video/webm" {
			return true
		}
		if isValidMP4FTYPHeader(raw) {
			return true
		}
		if isValidOggBOSHeader(raw) {
			return true
		}
		return false
	}
	return isSafeMediaMIME(sniffed, kind)
}

// isValidMP4FTYPHeader 严格校验 ISO BMFF MP4 ftyp 盒头：
// 1) 前 4 字节大端盒长必须在 [16, 1024] 且按 4 字节对齐（前 2 字节必为 0x0000，杜绝 "<!--" / "<svg" 等文本多态载荷）；
// 2) 非截断样本长度须覆盖完整 ftyp 盒；
// 3) 主品牌必须命中安全视频品牌白名单（排除 AVIF/HEIF 图像品牌与任意伪造文本）。
func isValidMP4FTYPHeader(raw []byte) bool {
	if len(raw) < 16 || raw[0] == '<' || string(raw[4:8]) != "ftyp" {
		return false
	}
	boxSize := binary.BigEndian.Uint32(raw[0:4])
	if boxSize < 16 || boxSize > 1024 || boxSize%4 != 0 {
		return false
	}
	if len(raw) < int(boxSize) && len(raw) < 512 {
		return false
	}
	return isSafeVideoFTYPBrand(string(raw[8:12]))
}

func isSafeVideoFTYPBrand(brand string) bool {
	switch brand {
	case "isom", "iso2", "iso3", "iso4", "iso5", "iso6",
		"mp41", "mp42", "mp71", "avc1", "hvc1", "hev1",
		"M4V ", "m4v ", "f4v ", "dash", "msdh", "msix",
		"3gp4", "3gp5", "3gp6", "3gp7", "3g2a", "qt  ":
		return true
	default:
		return false
	}
}

// isValidOggBOSHeader 按 RFC 3533 严格校验 Ogg 首帧起始页（BOS）：
// 版本号=0、保留标志位=0、含起始页标志 0x02、严禁续页标志 0x01、分段表边界完整且声明载荷非空。
func isValidOggBOSHeader(raw []byte) bool {
	if len(raw) < 28 || !bytes.HasPrefix(raw, []byte("OggS")) {
		return false
	}
	if raw[4] != 0 || (raw[5]&0xf8) != 0 || (raw[5]&0x02) == 0 || (raw[5]&0x01) != 0 {
		return false
	}
	numSegments := int(raw[26])
	if numSegments <= 0 || len(raw) < 27+numSegments {
		return false
	}
	payloadLen := 0
	for i := 0; i < numSegments; i++ {
		payloadLen += int(raw[27+i])
	}
	if payloadLen <= 0 || len(raw) <= 27+numSegments {
		return false
	}
	if 27+numSegments+payloadLen <= 512 && len(raw) < 27+numSegments+payloadLen {
		return false
	}
	return true
}
