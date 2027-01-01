package gateway

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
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
	return validateModelResponseWithExpectedEmbeddings(path, mediaType, format, body, 0)
}

// validateModelResponseWithExpectedEmbeddings 在原有协议信封校验基础上，支持对 /v1/embeddings 校验返回条数与下标唯一覆盖性。
func validateModelResponseWithExpectedEmbeddings(path, mediaType, format string, body []byte, expectedEmbeddings int) error {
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
		var sseAcc sseEventAccumulator
		checkEvent := func(ev sseEvent) bool {
			data := strings.TrimSpace(ev.payload)
			if data == "[DONE]" {
				return true
			}
			var event struct {
				Type  string
				Error json.RawMessage
			}
			if json.Unmarshal([]byte(data), &event) != nil || event.Type == "error" || hasResponseError(event.Error) {
				return false
			}
			sawEvent = true
			return true
		}
		for _, line := range bytes.Split(raw, []byte{'\n'}) {
			trimmed := strings.TrimRight(string(line), "\r")
			events, _, _, accErr := sseAcc.feedLine(trimmed)
			if accErr != nil {
				return bad
			}
			for _, ev := range events {
				if !checkEvent(ev) {
					return bad
				}
			}
		}
		if ev, ok := sseAcc.flushEOF(); ok {
			if !checkEvent(ev) {
				return bad
			}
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
			if item.Base64.present && (!item.Base64.validB64 || !matchesMediaFormat(item.Base64.headBytes, kind)) {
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
		detectedFmt := detectAudioContainerFormat(body)
		mimeFmt := audioFormatFromMIME(mediaType)
		reqFmt := normalizeRequestedAudioFormat(format)
		validOgg := detectedFmt == "ogg"

		// 即使客户端请求原始 PCM，也严禁上游透传非音频/非二进制流类型（如 SVG、XML、脚本等）；
		// 对标准 OGG/Opus（Go 与上游常标为 application/ogg）在严格通过 RFC 3533 起始页头校验后放行。
		if mediaType != "" && !strings.HasPrefix(mediaType, "audio/") && mediaType != "application/octet-stream" && !(mediaType == "application/ogg" && validOgg) {
			return bad
		}
		if detectedFmt == "wav_invalid" || ((wantsWAV || mimeFmt == "wav") && detectedFmt != "wav") {
			bad.Message = "上游返回的 WAV 缺少可播放采样或文件结构不完整"
			return bad
		}
		if reqFmt == "pcm" {
			// 合法 raw PCM 不带容器头；若上游返回了 WAV 或其他封装容器或声明了非 PCM 封装 MIME，一律按错配拦截。
			if detectedFmt != "" {
				return bad
			}
			if mimeFmt != "" && mimeFmt != "pcm" {
				return bad
			}
			return nil
		}
		// 非 PCM 请求必须检出真实音频容器或帧头魔数，严禁仅凭声明 audio/* MIME 放行普通文本或损坏字节。
		if detectedFmt == "" {
			return bad
		}
		if reqFmt != "" && !audioFormatCompatible(reqFmt, detectedFmt) {
			return bad
		}
		if mimeFmt != "" && !audioFormatCompatible(mimeFmt, detectedFmt) {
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
		return validateEmbeddingsResponse(raw, expectedEmbeddings)
	}
	return nil
}

var (
	errInvalidEmbeddingVector = errors.New("无效的向量嵌入数组")
	errInvalidEmbeddingIndex  = errors.New("无效的向量嵌入下标 index")
)

// embeddingIndexValidator 原位零分配校验单条向量对象的 index 字段，确保其显式存在且为严格非负整数。
type embeddingIndexValidator struct {
	present bool
	value   int
}

func (v *embeddingIndexValidator) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 {
		return errInvalidEmbeddingIndex
	}
	const maxIndexInt = int(^uint(0) >> 1)
	n := 0
	for _, b := range trimmed {
		if b < '0' || b > '9' {
			return errInvalidEmbeddingIndex
		}
		d := int(b - '0')
		if n > (maxIndexInt-d)/10 {
			return errInvalidEmbeddingIndex
		}
		n = n*10 + d
	}
	v.present = true
	v.value = n
	return nil
}

// validateEmbeddingsResponse 校验 /v1/embeddings 上游响应体：
// 1）无顶层 error 且 data 非空；
// 2）若已知期望条数（expectedCount > 0），len(data) 必须严格等于 expectedCount；
// 3）每条记录必须包含合法向量（有限浮点数组或 4 字节对齐 Base64）及显式非负整数 index；
// 4）所有 index 必须严格无重复且完整覆盖 0..len(data)-1（允许上游合法乱序返回如 [1, 0]）。
func validateEmbeddingsResponse(raw []byte, expectedCount int) error {
	bad := &UpstreamStatusError{
		StatusCode:        http.StatusBadGateway,
		Message:           "上游返回了与请求不符的模型响应",
		ErrorType:         "upstream_error",
		ErrorCode:         "invalid_upstream_response",
		ShouldTripCircuit: true,
	}
	var res struct {
		Data []struct {
			Index     embeddingIndexValidator  `json:"index"`
			Embedding embeddingVectorValidator `json:"embedding"`
		} `json:"data"`
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(raw, &res) != nil || hasResponseError(res.Error) || len(res.Data) == 0 {
		return bad
	}
	n := len(res.Data)
	if expectedCount > 0 && n != expectedCount {
		return &UpstreamStatusError{
			StatusCode:        http.StatusBadGateway,
			Message:           fmt.Sprintf("上游向量嵌入返回条数不符（期望 %d 条，实际 %d 条）", expectedCount, n),
			ErrorType:         "upstream_error",
			ErrorCode:         "invalid_upstream_response",
			ShouldTripCircuit: true,
		}
	}
	// 常见批处理（<=64）使用栈上数组零分配标记已出现下标，超过 64 按需分配切片。
	var stackSeen [64]bool
	var seen []bool
	if n <= len(stackSeen) {
		seen = stackSeen[:n]
	} else {
		seen = make([]bool, n)
	}
	for _, item := range res.Data {
		if !item.Embedding.valid {
			return bad
		}
		if !item.Index.present || item.Index.value < 0 || item.Index.value >= n {
			return &UpstreamStatusError{
				StatusCode:        http.StatusBadGateway,
				Message:           "上游向量嵌入返回了缺失或越界的 index 下标",
				ErrorType:         "upstream_error",
				ErrorCode:         "invalid_upstream_response",
				ShouldTripCircuit: true,
			}
		}
		if seen[item.Index.value] {
			return &UpstreamStatusError{
				StatusCode:        http.StatusBadGateway,
				Message:           fmt.Sprintf("上游向量嵌入返回了重复的 index 下标（%d）", item.Index.value),
				ErrorType:         "upstream_error",
				ErrorCode:         "invalid_upstream_response",
				ShouldTripCircuit: true,
			}
		}
		seen[item.Index.value] = true
	}
	return nil
}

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

// base64StreamValidator 在恒定栈空间内流式校验完整标准 Base64 编码合法性（含中间/尾部非法字符与填充语义），
// 同时提取前 512 字节解码结果供魔数嗅探，彻底消除大媒体全量拷贝与堆内存放大。
type base64StreamValidator struct {
	head     [512]byte
	headLen  int
	quantum  [4]byte
	qLen     int
	padCount int
	sawPad   bool
	totalOut int64
	invalid  bool
}

func decodeStdBase64Char(c byte) (byte, bool) {
	switch {
	case c >= 'A' && c <= 'Z':
		return c - 'A', true
	case c >= 'a' && c <= 'z':
		return c - 'a' + 26, true
	case c >= '0' && c <= '9':
		return c - '0' + 52, true
	case c == '+':
		return 62, true
	case c == '/':
		return 63, true
	default:
		return 0, false
	}
}

func (v *base64StreamValidator) writeDecodedByte(b byte) {
	if v.headLen < len(v.head) {
		v.head[v.headLen] = b
		v.headLen++
	}
	v.totalOut++
}

func (v *base64StreamValidator) feedByte(c byte) {
	if v.invalid {
		return
	}
	// 与 Go 标准库 base64.StdEncoding 保持一致，忽略合法换行符 \r 与 \n。
	if c == '\r' || c == '\n' {
		return
	}
	if c == '=' {
		v.sawPad = true
		v.padCount++
		if v.qLen < 2 || v.padCount > 2 {
			v.invalid = true
			return
		}
		v.quantum[v.qLen] = 0
		v.qLen++
		if v.qLen == 4 {
			q0, q1, q2 := v.quantum[0], v.quantum[1], v.quantum[2]
			v.writeDecodedByte((q0 << 2) | (q1 >> 4))
			if v.padCount == 1 {
				v.writeDecodedByte((q1 << 4) | (q2 >> 2))
			}
			v.qLen = 0
		}
		return
	}
	if v.sawPad {
		v.invalid = true
		return
	}
	val, ok := decodeStdBase64Char(c)
	if !ok {
		v.invalid = true
		return
	}
	v.quantum[v.qLen] = val
	v.qLen++
	if v.qLen == 4 {
		q0, q1, q2, q3 := v.quantum[0], v.quantum[1], v.quantum[2], v.quantum[3]
		v.writeDecodedByte((q0 << 2) | (q1 >> 4))
		v.writeDecodedByte((q1 << 4) | (q2 >> 2))
		v.writeDecodedByte((q2 << 6) | q3)
		v.qLen = 0
	}
}

func (v *base64StreamValidator) finish() ([]byte, bool) {
	if v.invalid || v.qLen != 0 || v.totalOut <= 0 {
		return nil, false
	}
	return v.head[:v.headLen], true
}

func parseHexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	default:
		return 0, false
	}
}

// base64MediaHead 零全量拷贝流式校验整个 b64_json 字段的 Base64 编码完整性，并仅保留前 512 字节解码结果用于魔数嗅探。
type base64MediaHead struct {
	present   bool
	validB64  bool
	headBytes []byte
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
	inner := trimmed[1 : len(trimmed)-1]
	var validator base64StreamValidator
	for i := 0; i < len(inner); i++ {
		c := inner[i]
		if c < 0x20 || c == '"' {
			return errors.New("b64_json 包含非法未转义字符")
		}
		if c != '\\' {
			validator.feedByte(c)
			continue
		}
		if i+1 >= len(inner) {
			return errors.New("b64_json 包含非法转义")
		}
		i++
		switch inner[i] {
		case '/':
			validator.feedByte('/')
		case 'r':
			validator.feedByte('\r')
		case 'n':
			validator.feedByte('\n')
		case '"', '\\', 'b', 'f', 't':
			// 属于合法 JSON 字符串转义，但绝非合法 Base64 字符。
			validator.invalid = true
		case 'u':
			if i+4 >= len(inner) {
				return errors.New("b64_json 包含截断的 unicode 转义")
			}
			var code uint16
			for j := 1; j <= 4; j++ {
				nib, ok := parseHexNibble(inner[i+j])
				if !ok {
					return errors.New("b64_json 包含非法的 unicode 转义")
				}
				code = (code << 4) | uint16(nib)
			}
			i += 4
			if code > 0x7f {
				validator.invalid = true
			} else {
				validator.feedByte(byte(code))
			}
		default:
			return errors.New("b64_json 包含未知 JSON 转义")
		}
	}
	h.present = true
	if head, ok := validator.finish(); ok {
		h.validB64 = true
		h.headBytes = make([]byte, len(head))
		copy(h.headBytes, head)
	}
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
	var validator base64StreamValidator
	for i := 0; i < len(raw); i++ {
		validator.feedByte(raw[i])
		if validator.invalid {
			return false
		}
	}
	head, ok := validator.finish()
	if !ok {
		return false
	}
	return matchesMediaFormat(head, kind)
}

func normalizeRequestedAudioFormat(format string) string {
	switch strings.ToLower(strings.TrimSpace(format)) {
	case "wav", "wave":
		return "wav"
	case "mp3", "mpeg":
		return "mp3"
	case "opus", "ogg":
		return "ogg"
	case "flac":
		return "flac"
	case "aac":
		return "aac"
	case "m4a", "mp4":
		return "m4a"
	case "webm":
		return "webm"
	case "pcm", "raw", "l16":
		return "pcm"
	default:
		return strings.ToLower(strings.TrimSpace(format))
	}
}

func audioFormatFromMIME(mediaType string) string {
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "audio/wav", "audio/wave", "audio/x-wav":
		return "wav"
	case "audio/mpeg", "audio/mp3":
		return "mp3"
	case "audio/ogg", "application/ogg", "audio/opus":
		return "ogg"
	case "audio/flac", "audio/x-flac":
		return "flac"
	case "audio/aac", "audio/aacp", "audio/x-aac":
		return "aac"
	case "audio/mp4", "audio/m4a", "audio/x-m4a":
		return "m4a"
	case "audio/webm":
		return "webm"
	case "audio/pcm", "audio/l16", "audio/raw", "audio/x-raw":
		return "pcm"
	default:
		return ""
	}
}

func audioFormatCompatible(expected, detected string) bool {
	if expected == detected {
		return true
	}
	// AAC 可封装为裸 ADTS 帧流（aac）或 MP4/M4A 容器（m4a）。
	if (expected == "aac" && detected == "m4a") || (expected == "m4a" && detected == "aac") {
		return true
	}
	return false
}

// detectAudioContainerFormat 基于字节魔数与容器帧头识别真实音频格式，杜绝普通文本借声明 MIME 蒙混过关。
func detectAudioContainerFormat(body []byte) string {
	if hasWAVHeader(body) {
		if validWAV(body) {
			return "wav"
		}
		return "wav_invalid"
	}
	if isValidOggBOSHeader(body) {
		return "ogg"
	}
	if isValidFLACHeader(body) {
		return "flac"
	}
	if isValidID3OrMP3Header(body) {
		return "mp3"
	}
	if isValidADTSHeader(body) {
		return "aac"
	}
	if isValidAudioMP4Header(body) {
		return "m4a"
	}
	if isValidWebMHeader(body) {
		return "webm"
	}
	return ""
}

func isValidID3OrMP3Header(raw []byte) bool {
	if len(raw) >= 10 && bytes.HasPrefix(raw, []byte("ID3")) && !looksLikeExecutableMarkup(raw) {
		return true
	}
	return isValidMP3FrameSync(raw)
}

// isValidMP3FrameSync 校验标准 MPEG Audio 帧同步头（11 位同步字、非保留版本/层级、合法码率与采样率索引）。
func isValidMP3FrameSync(raw []byte) bool {
	if len(raw) < 4 {
		return false
	}
	if raw[0] != 0xff || (raw[1]&0xe0) != 0xe0 {
		return false
	}
	version := (raw[1] >> 3) & 0x03
	layer := (raw[1] >> 1) & 0x03
	bitrateIdx := (raw[2] >> 4) & 0x0f
	sampleRateIdx := (raw[2] >> 2) & 0x03
	return version != 0x01 && layer != 0x00 && bitrateIdx != 0x0f && sampleRateIdx != 0x03
}

// isValidFLACHeader 校验标准 FLAC 魔数与首个 STREAMINFO 元数据块结构（至少 42 字节）。
func isValidFLACHeader(raw []byte) bool {
	if len(raw) < 42 || !bytes.HasPrefix(raw, []byte("fLaC")) {
		return false
	}
	blockType := raw[4] & 0x7f
	blockLen := int(raw[5])<<16 | int(raw[6])<<8 | int(raw[7])
	return blockType == 0 && blockLen == 34
}

// isValidADTSHeader 校验标准 AAC ADTS 音频帧头（12 位同步字、layer=00、合法采样率索引及帧长 >= 7）。
func isValidADTSHeader(raw []byte) bool {
	if len(raw) < 7 {
		return false
	}
	if raw[0] != 0xff || (raw[1]&0xf6) != 0xf0 {
		return false
	}
	sampleRateIdx := (raw[2] >> 2) & 0x0f
	if sampleRateIdx == 0x0f {
		return false
	}
	frameLen := (int(raw[3]&0x03) << 11) | (int(raw[4]) << 3) | int(raw[5]>>5)
	return frameLen >= 7
}

func isValidAudioMP4Header(raw []byte) bool {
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
	brand := string(raw[8:12])
	switch brand {
	case "M4A ", "m4a ", "M4B ", "m4b ", "isom", "iso2", "mp41", "mp42", "dash", "3gp4", "3gp5":
		return true
	default:
		return false
	}
}

func isValidWebMHeader(raw []byte) bool {
	return len(raw) >= 16 && raw[0] == 0x1a && raw[1] == 0x45 && raw[2] == 0xdf && raw[3] == 0xa3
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
