package gateway

import (
	"bytes"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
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
// Binary audio can legitimately be raw PCM, and silent recordings can produce an empty text transcription.
func validateModelResponse(path, mediaType, format string, body []byte) error {
	mediaType = strings.ToLower(strings.TrimSpace(strings.SplitN(mediaType, ";", 2)[0]))
	raw := bytes.TrimSpace(body)
	bad := &UpstreamStatusError{StatusCode: http.StatusBadGateway, Message: "上游返回了与请求不符的模型响应"}
	if len(raw) == 0 {
		if path == "/v1/audio/transcriptions" && format == "text" && mediaType == "text/plain" {
			return nil
		}
		return bad
	}
	sniffed := http.DetectContentType(raw)
	if mediaType == "text/html" || strings.HasPrefix(sniffed, "text/html") {
		return bad
	}
	wantsWAV := path == "/v1/audio/speech" && strings.EqualFold(format, "wav")
	if mediaType == "text/event-stream" && path != "/v1/embeddings" && !wantsWAV {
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
	switch path {
	case "/v1/images/generations", "/v1/videos/generations":
		kind := "image"
		if path == "/v1/videos/generations" {
			kind = "video"
		}
		if raw[0] != '{' {
			if matchesMediaFormat(raw, kind) {
				return nil
			}
			return bad
		}
		var res struct {
			Data []struct {
				URL    string
				Base64 string `json:"b64_json"`
			}
			ID, Status, Object string
			Error              json.RawMessage
		}
		if json.Unmarshal(raw, &res) != nil || hasResponseError(res.Error) {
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
			if item.Base64 != "" {
				if !validBase64Media(item.Base64, kind) {
					return bad
				}
			} else if !validMediaReference(item.URL, kind) {
				return bad
			}
		}
	case "/v1/audio/speech":
		if strings.Contains(mediaType, "json") || mediaType == "text/plain" && format != "pcm" || json.Valid(raw) {
			return bad
		}
		isWAV := hasWAVHeader(body)
		if (wantsWAV || isWAV || mediaType == "audio/wav" || mediaType == "audio/wave" || mediaType == "audio/x-wav") && !validWAV(body) {
			bad.Message = "上游返回的 WAV 缺少可播放采样或文件结构不完整"
			return bad
		}
		if isWAV && format != "" && !strings.EqualFold(format, "wav") {
			return bad
		}
		if !strings.HasPrefix(mediaType, "audio/") && mediaType != "application/octet-stream" && format != "pcm" &&
			!strings.HasPrefix(sniffed, "audio/") && !bytes.HasPrefix(raw, []byte("ID3")) && !bytes.HasPrefix(raw, []byte("fLaC")) {
			return bad
		}
	case "/v1/audio/transcriptions":
		isJSON := strings.Contains(mediaType, "json") || raw[0] == '{' && (format != "text" || json.Valid(raw))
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
				Segments, Words []json.RawMessage
				Error           json.RawMessage
			}
			if json.Unmarshal(raw, &res) != nil || hasResponseError(res.Error) || res.Text == nil && res.Segments == nil && res.Words == nil {
				return bad
			}
		} else if !strings.HasPrefix(mediaType, "text/") && mediaType != "application/x-subrip" && !strings.HasPrefix(sniffed, "text/plain") {
			return bad
		}
	case "/v1/embeddings":
		var res struct {
			Data  []struct{ Embedding json.RawMessage }
			Error json.RawMessage
		}
		if json.Unmarshal(raw, &res) != nil || hasResponseError(res.Error) || len(res.Data) == 0 {
			return bad
		}
		for _, item := range res.Data {
			e := item.Embedding
			if len(e) == 0 {
				return bad
			}
			switch e[0] {
			case '[':
				var values []*float64
				if json.Unmarshal(e, &values) != nil || len(values) == 0 {
					return bad
				}
				for _, v := range values {
					if v == nil {
						return bad
					}
				}
			case '"':
				var value string
				if json.Unmarshal(e, &value) != nil {
					return bad
				}
				decoded, err := base64.StdEncoding.DecodeString(value)
				if err != nil || len(decoded) == 0 || len(decoded)%4 != 0 {
					return bad
				}
			default:
				return bad
			}
		}
	}
	return nil
}

func hasResponseError(raw json.RawMessage) bool { return len(raw) != 0 && string(raw) != "null" }

func validMediaReference(raw, kind string) bool {
	if strings.HasPrefix(raw, "data:") {
		meta, encoded, ok := strings.Cut(raw, ",")
		return ok && strings.HasPrefix(meta, "data:"+kind+"/") && strings.HasSuffix(meta, ";base64") && validBase64Media(encoded, kind)
	}
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "https" || u.Scheme == "http") && u.Host != ""
}

func validBase64Media(raw, kind string) bool {
	if raw == "" {
		return false
	}
	// Sniff at most 512 decoded bytes without duplicating a potentially large video allocation.
	buf := make([]byte, 512)
	n, err := io.ReadFull(base64.NewDecoder(base64.StdEncoding, strings.NewReader(raw)), buf)
	if err != nil && err != io.ErrUnexpectedEOF {
		return false
	}
	return n != 0 && matchesMediaFormat(buf[:n], kind)
}

func matchesMediaFormat(raw []byte, kind string) bool {
	sniffed := http.DetectContentType(raw)
	if strings.HasPrefix(sniffed, kind+"/") {
		return true
	}
	if len(raw) >= 12 && string(raw[4:8]) == "ftyp" {
		brand := string(raw[8:12])
		image := brand == "avif" || brand == "avis" || brand == "heic" || brand == "heix" || brand == "mif1" || brand == "msf1"
		return (kind == "image") == image
	}
	if kind == "video" {
		return bytes.HasPrefix(raw, []byte("OggS")) || bytes.HasPrefix(raw, []byte{0, 0, 1, 0xba})
	}
	return bytes.HasPrefix(raw, []byte("<svg")) || (bytes.HasPrefix(raw, []byte("<?xml")) && bytes.Contains(raw, []byte("<svg"))) ||
		bytes.HasPrefix(raw, []byte{'I', 'I', 42, 0}) || bytes.HasPrefix(raw, []byte{'M', 'M', 0, 42})
}
