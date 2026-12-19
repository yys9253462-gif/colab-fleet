// 本文件为 S62 核心脱敏、安全字符截断、逗号小数时间戳与环境配置告警的先红后绿回归测试。
package core

import (
	"bytes"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestS62RedactJSONKeysAIzaAndInlineKV(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "JSON 敏感键补齐 api_key/apikey/id_token/secret/hf_token/access_key",
			input:     `{"api_key":"FAKE-OPAQUE-APIKEY-1","apikey":"FAKE-OPAQUE-APIKEY-2","api-key":"FAKE-OPAQUE-APIKEY-3","id_token":"FAKE-OPAQUE-IDTOK-4","secret":"FAKE-OPAQUE-SEC-5","hf_token":"FAKE-OPAQUE-HF-6","access_key":"FAKE-OPAQUE-AK-7","model":"qwen"}`,
			forbidden: []string{"FAKE-OPAQUE-APIKEY-1", "FAKE-OPAQUE-APIKEY-2", "FAKE-OPAQUE-APIKEY-3", "FAKE-OPAQUE-IDTOK-4", "FAKE-OPAQUE-SEC-5", "FAKE-OPAQUE-HF-6", "FAKE-OPAQUE-AK-7"},
			mustKeep:  []string{`"api_key":"[已脱敏]"`, `"apikey":"[已脱敏]"`, `"api-key":"[已脱敏]"`, `"id_token":"[已脱敏]"`, `"secret":"[已脱敏]"`, `"hf_token":"[已脱敏]"`, `"access_key":"[已脱敏]"`, `"model":"qwen"`},
		},
		{
			name:      "谷歌 AIza 独立密钥脱敏",
			input:     "google error key AIzaSyFAKE0000TEST0000KEY0000123456 rejected",
			forbidden: []string{"AIzaSyFAKE0000TEST0000KEY0000123456"},
			mustKeep:  []string{"google error key [已脱敏] rejected"},
		},
		{
			name:      "行内赋值无引号与带引号及等号空格形态",
			input:     `api_key=FAKE-INLINE-1 apikey = FAKE-INLINE-2 hf_token="FAKE-QUOTED-HF-3" secret='FAKE-QUOTED-SEC-4' access_key=FAKE-AK-5 status=ok`,
			forbidden: []string{"FAKE-INLINE-1", "FAKE-INLINE-2", "FAKE-QUOTED-HF-3", "FAKE-QUOTED-SEC-4", "FAKE-AK-5"},
			mustKeep:  []string{`api_key=[已脱敏]`, `apikey = [已脱敏]`, `hf_token="[已脱敏]"`, `secret='[已脱敏]'`, `access_key=[已脱敏]`, `status=ok`},
		},
		{
			name:      "冒号形式 api_key 与 hf_token 脱敏",
			input:     "api_key: FAKE-COLON-KEY-1\nhf_token: FAKE-COLON-HF-2\nhost: keep.invalid",
			forbidden: []string{"FAKE-COLON-KEY-1", "FAKE-COLON-HF-2"},
			mustKeep:  []string{"api_key: [已脱敏]", "hf_token: [已脱敏]", "host: keep.invalid"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("脱敏漏网 %q\n输入: %s\n输出: %s", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("脱敏丢失预期上下文 %q\n输入: %s\n输出: %s", keep, tc.input, got)
				}
			}
			if again := RedactSecrets(got); again != got {
				t.Fatalf("脱敏不满足幂等性：\n首次: %s\n二次: %s", got, again)
			}
		})
	}

	// 验证备份脚本模式下标准环境变量占位与空引号依然豁免，且普通英文文本零误伤。
	exempt := `export HF_TOKEN="$HF_TOKEN" api_key="${API_KEY}" secret=""`
	if got := RedactSecretsForBackup(exempt); got != exempt {
		t.Fatalf("备份脚本模式不应误脱敏环境变量占位或空引号：\n期望: %s\n实际: %s", exempt, got)
	}
	benign := `the secret ingredient is patience and api_key=""`
	if got := RedactSecrets(benign); got != benign {
		t.Fatalf("普通文本不应被误伤：\n期望: %s\n实际: %s", benign, got)
	}
}

func TestS62TruncateRunesAndRedactOrder(t *testing.T) {
	// 1. 多字节中文按 UTF-8 字符安全截断，绝不产生非法 UTF-8 字节。
	zh := "令牌测试一二三四五六"
	got := TruncateRunes(zh, 4)
	if got != "令牌测试" || !utf8.ValidString(got) {
		t.Fatalf("中文按字符截断结果异常：got=%q validUTF8=%v", got, utf8.ValidString(got))
	}
	if TruncateRunes(zh, 20) != zh {
		t.Fatalf("未超长文本不应被改动")
	}
	if TruncateRunes(zh, 0) != "" {
		t.Fatalf("maxRunes<=0 应返回空串")
	}
	withSuffix := TruncateRunesWithSuffix(zh, 4, "...")
	if withSuffix != "令牌测试..." || !utf8.ValidString(withSuffix) {
		t.Fatalf("带后缀截断异常：got=%q", withSuffix)
	}

	// 2. 先脱敏再截断：构造跨 160 字符边界的代理账密与 JWT，绝不可泄露半截明文。
	prefix := strings.Repeat("日志前缀A", 28) // 140 字符
	rawProxy := prefix + " http://fakeuser:FAKE-PASS-9999@proxy.example.invalid:8080/path"
	outProxy := RedactAndTruncateRunes(rawProxy, 160)
	if strings.Contains(outProxy, "FAKE-PASS") || strings.Contains(outProxy, "fakeuser") {
		t.Fatalf("先脱敏后截断仍泄露代理账密：%q", outProxy)
	}
	if !utf8.ValidString(outProxy) || len([]rune(outProxy)) > 160 {
		t.Fatalf("输出 UTF-8 合法性或字符长度不达标：len=%d valid=%v", len([]rune(outProxy)), utf8.ValidString(outProxy))
	}

	rawJWT := prefix + " eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJGQUtFLVN1YiJ9.FAKE_SIG_0000123456"
	outJWT := RedactAndTruncateRunes(rawJWT, 160)
	if strings.Contains(outJWT, "eyJhbGciOiJIUzI1NiJ9") || strings.Contains(outJWT, "eyJzdWI") {
		t.Fatalf("先脱敏后截断仍泄露 JWT 片段：%q", outJWT)
	}
	if !utf8.ValidString(outJWT) || len([]rune(outJWT)) > 160 {
		t.Fatalf("JWT 截断结果异常：len=%d valid=%v", len([]rune(outJWT)), utf8.ValidString(outJWT))
	}
}

func TestS62ParseUTCTimestampCommaFractionAndDateLowerBound(t *testing.T) {
	cases := []struct {
		raw  string
		want time.Time
		ok   bool
	}{
		{
			raw:  "2026-12-10T01:00:00,900Z",
			want: time.Date(2026, 12, 10, 1, 0, 0, 900_000_000, time.UTC),
			ok:   true,
		},
		{
			raw:  "2026-12-10 09:00:00,123456+08:00",
			want: time.Date(2026, 12, 10, 1, 0, 0, 123_456_000, time.UTC),
			ok:   true,
		},
		{
			raw:  "2026-12-10 02:30:00,000001",
			want: time.Date(2026, 12, 10, 2, 30, 0, 1_000, time.UTC),
			ok:   true,
		},
		{
			raw: "2026-12-10T01:00:00,",
			ok:  false,
		},
		{
			raw: "2026-12-10T01:00:00,Z",
			ok:  false,
		},
	}

	for _, tc := range cases {
		got, ok := ParseUTCTimestamp(tc.raw)
		if ok != tc.ok {
			t.Fatalf("ParseUTCTimestamp(%q) ok=%v want=%v", tc.raw, ok, tc.ok)
		}
		if ok && !got.Equal(tc.want) {
			t.Fatalf("ParseUTCTimestamp(%q) = %s want %s", tc.raw, got.Format(time.RFC3339Nano), tc.want.Format(time.RFC3339Nano))
		}
	}

	// 验证 10 位 UTC 日期下界在字典序上同时覆盖同日空格分隔与 T 分隔行。
	ts := time.Date(2026, 12, 10, 15, 4, 5, 0, time.FixedZone("CST", 8*3600))
	bound := UTCTimelineDateLowerBound(ts)
	if bound != "2026-12-10" {
		t.Fatalf("UTCTimelineDateLowerBound = %q want 2026-12-10", bound)
	}
	if !("2026-12-10 00:00:00" >= bound && "2026-12-10T00:00:00Z" >= bound) {
		t.Fatalf("10 位日期下界 %q 必须字典序 <= 同日空格和 T 分隔时间戳", bound)
	}
}

func TestS62LoadDotEnvWarnsOnNonNotExistError(t *testing.T) {
	// 传入目录路径触发非 ErrNotExist 打开/读取告警（Linux 读目录报 is a directory，Windows 读目录或权限错亦可验证）。
	dir := filepath.Join(t.TempDir(), "not-a-file")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelWarn})))
	t.Cleanup(func() { slog.SetDefault(orig) })

	// 1. 不存在的文件应静默不告警。
	LoadDotEnv(filepath.Join(dir, "missing.env"))
	if buf.Len() != 0 {
		t.Fatalf("不存在的 .env 不应输出告警日志：%s", buf.String())
	}

	// 2. 传入目录应产生告警日志。
	LoadDotEnv(dir)
	if buf.Len() == 0 {
		t.Fatalf("传入目录路径给 LoadDotEnv 时应输出告警日志，实际静默无日志")
	}
}
