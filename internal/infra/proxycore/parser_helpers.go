// 包 proxycore 的解析辅助工具：Base64 兼容解码、宽松类型提取与安全清洗函数。
package proxycore

import (
	"encoding/base64"
	"math"
	"net/url"
	"strconv"
	"strings"
)

func safeBase64Decode(raw string) (string, bool) {
	clean := strings.Map(func(r rune) rune {
		if r == ' ' || r == '\t' || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, strings.TrimSpace(raw))
	if len(clean) < 4 || !b64TokenRE.MatchString(clean) {
		return "", false
	}
	padded := clean
	if rem := len(padded) % 4; rem != 0 {
		padded += strings.Repeat("=", 4-rem)
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
		if out, err := enc.DecodeString(padded); err == nil {
			text := string(out)
			if strings.TrimSpace(text) != "" {
				return text, true
			}
		}
	}
	return "", false
}

func anyString(v any) string {
	switch x := v.(type) {
	case string:
		return strings.TrimSpace(x)
	case int:
		return strconv.Itoa(x)
	case int64:
		return strconv.FormatInt(x, 10)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return ""
		}
		if math.Trunc(x) == x {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'f', -1, 64)
	default:
		return ""
	}
}

func anyInt(v any, def int) int {
	switch x := v.(type) {
	case int:
		return x
	case int64:
		return int(x)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return def
		}
		return int(x)
	case string:
		if iv, err := strconv.Atoi(strings.TrimSpace(x)); err == nil {
			return iv
		}
	}
	return def
}

func anyPort(v any) (int, bool) {
	if _, isBool := v.(bool); isBool || v == nil {
		return 0, false
	}
	p := anyInt(v, 0)
	if p >= 1 && p <= 65535 {
		return p, true
	}
	return 0, false
}

func anyBool(v any, def bool) bool {
	switch x := v.(type) {
	case bool:
		return x
	case int:
		return x != 0
	case float64:
		return x != 0
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "1", "true", "yes", "on":
			return true
		case "0", "false", "no", "off":
			return false
		}
	}
	return def
}

func anyPositiveMbps(v any) int {
	switch x := v.(type) {
	case int:
		if x > 0 {
			return x
		}
	case float64:
		if !math.IsNaN(x) && !math.IsInf(x, 0) && int(x) > 0 {
			return int(x)
		}
	case string:
		if m := leadingNumRE.FindStringSubmatch(x); len(m) == 2 {
			if iv, err := strconv.Atoi(m[1]); err == nil && iv > 0 {
				return iv
			}
		}
	}
	return 0
}

func anyStringSlice(v any) []string {
	switch x := v.(type) {
	case []string:
		var out []string
		for _, s := range x {
			if st := strings.TrimSpace(s); st != "" {
				out = append(out, st)
			}
		}
		return out
	case []any:
		var out []string
		for _, item := range x {
			if st := anyString(item); st != "" {
				out = append(out, st)
			}
		}
		return out
	case string:
		return splitCommaList(x)
	}
	return nil
}

func anyHeadersMap(v any) map[string]string {
	m, ok := v.(map[string]any)
	if !ok {
		return nil
	}
	out := make(map[string]string, len(m))
	for k, val := range m {
		ks := strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(k), "\r", ""), "\n", "")
		if ks == "" {
			continue
		}
		vs := ""
		if arr, isArr := val.([]any); isArr {
			for _, item := range arr {
				if s := anyString(item); s != "" {
					vs = s
					break
				}
			}
		} else {
			vs = anyString(val)
		}
		vs = strings.ReplaceAll(strings.ReplaceAll(vs, "\r", ""), "\n", "")
		if vs != "" {
			out[ks] = vs
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func formatPluginOpts(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case map[string]any:
		var pairs []string
		for k, val := range x {
			ks := strings.TrimSpace(k)
			vs := anyString(val)
			if ks != "" && vs != "" {
				pairs = append(pairs, ks+"="+vs)
			}
		}
		return strings.Join(pairs, ";")
	}
	return ""
}

func findHeaderIgnoreCase(headers map[string]string, key string) string {
	for k, v := range headers {
		if strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

func firstSliceMap(arr []any) (map[string]any, bool) {
	if len(arr) == 0 {
		return nil, false
	}
	m, ok := arr[0].(map[string]any)
	return m, ok
}

func firstQS(qs url.Values, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(qs.Get(k)); v != "" {
			return v
		}
	}
	return ""
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

func splitCommaList(raw string) []string {
	var out []string
	for _, seg := range strings.Split(raw, ",") {
		if s := strings.TrimSpace(seg); s != "" {
			out = append(out, s)
		}
	}
	return out
}

func sanitizeTUICCC(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "cubic", "new_reno", "bbr":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "bbr"
	}
}

func sanitizeTUICUDPMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "native", "quic":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return "native"
	}
}

func sanitizeHTTPMethod(raw string) string {
	m := strings.ToUpper(strings.TrimSpace(raw))
	if httpMethodRE.MatchString(m) {
		return m
	}
	return ""
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

// safePathUnescape 执行百分号路径解码（保留 '+' 不转空格）；若含非标准裸 '%' 则安全回退原串。
func safePathUnescape(raw string) string {
	if raw == "" {
		return ""
	}
	if decoded, err := url.PathUnescape(raw); err == nil {
		return decoded
	}
	return raw
}

// sanitizeHopInterval 校验并标准化 Hysteria2 端口跳跃间隔（支持纯整数秒或标准 Go 时长如 30s/1m）。
func sanitizeHopInterval(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if iv, err := strconv.Atoi(s); err == nil && iv > 0 && iv <= 86400 {
		return strconv.Itoa(iv) + "s"
	}
	low := strings.ToLower(s)
	if validDurationRE.MatchString(low) {
		return low
	}
	return ""
}

func dedupeStringSlice(items []string) []string {
	if len(items) <= 1 {
		return items
	}
	seen := make(map[string]struct{}, len(items))
	out := make([]string, 0, len(items))
	for _, it := range items {
		if _, ok := seen[it]; ok {
			continue
		}
		seen[it] = struct{}{}
		out = append(out, it)
	}
	return out
}
