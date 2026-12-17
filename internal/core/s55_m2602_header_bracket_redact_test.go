// 本文件为 S55-P1-38（M26-02/X8-03）协议头左方括号凭据截断漏尾、嵌套方括号切片与行尾反斜杠防跨行吞噬回归测试。
package core

import (
	"strings"
	"testing"
)

func TestS55M2602HeaderBracketAndEOLBackslashRedaction(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "原始 Cookie 头值以左方括号开头不提前截断漏尾",
			input:     "Cookie: [v1]sid=FAKE-COOKIE-1; session=FAKE-COOKIE-2\nHost: keep.invalid",
			forbidden: []string{"FAKE-COOKIE-1", "FAKE-COOKIE-2", "session="},
			mustKeep:  []string{"Cookie: [已脱敏]", "Host: keep.invalid"},
		},
		{
			name:      "Cookie 左方括号键值前缀后接真实 session 不泄露",
			input:     "Cookie: [pref]=1; session=FAKE-SESSION-0001\nSet-Cookie: [meta]tok=FAKE-SET-0002; HttpOnly\nProxy-Authorization: [tag]FAKE-PROXY-0003",
			forbidden: []string{"FAKE-SESSION-0001", "FAKE-SET-0002", "FAKE-PROXY-0003"},
			mustKeep:  []string{"Cookie: [已脱敏]", "Set-Cookie: [已脱敏]", "Proxy-Authorization: [已脱敏]"},
		},
		{
			name:      "冒号紧贴左方括号但闭合后紧跟正文非切片边界时整行脱敏",
			input:     "Cookie:[pref]=1; session=FAKE-NOSPACE-0001\nx-api-key:[k1]FAKE-API-NOSPACE-TAIL, status=403",
			forbidden: []string{"FAKE-NOSPACE-0001", "FAKE-API-NOSPACE-TAIL"},
			mustKeep:  []string{"Cookie:[已脱敏]", "x-api-key:[已脱敏], status=403"},
		},
		{
			name:      "x-api-key 与 x-goog-colab-token 冒号带空格且值以左方括号开头",
			input:     "x-api-key: [k1]FAKE-API-TAIL\nX-Goog-Colab-Token: [tag]FAKE-COLAB-TAIL, code=401",
			forbidden: []string{"FAKE-API-TAIL", "FAKE-COLAB-TAIL"},
			mustKeep:  []string{"x-api-key: [已脱敏]", "X-Goog-Colab-Token: [已脱敏], code=401"},
		},
		{
			name:      "Go http.Header 切片内部嵌套方括号深度配对不提前截断",
			input:     "map[Cookie:[a=[b]c; sid=FAKE-NEST-1] X-Api-Key:[k[1]FAKE-NEST-2] X-Goog-Colab-Token:[g[2]FAKE-NEST-3] Host:[keep.invalid]]",
			forbidden: []string{"FAKE-NEST-1", "FAKE-NEST-2", "FAKE-NEST-3", "sid="},
			mustKeep:  []string{"Cookie:[[已脱敏]]", "X-Api-Key:[[已脱敏]]", "X-Goog-Colab-Token:[[已脱敏]]", "Host:[keep.invalid]"},
		},
		{
			name:      "Go http.Header 切片内嵌孤立右方括号加空格不截断泄露后半凭据",
			input:     "map[Cookie:[tag] sid=FAKE-UNBALANCED-1] X-Api-Key:[pfx] FAKE-UNBALANCED-2] Host:[keep.invalid]]",
			forbidden: []string{"FAKE-UNBALANCED-1", "FAKE-UNBALANCED-2", "sid="},
			mustKeep:  []string{"Cookie:[[已脱敏]]", "X-Api-Key:[[已脱敏]]", "Host:[keep.invalid]"},
		},
		{
			name:      "双引号包裹 Cookie 截断日志行尾反斜杠不得跨行吞噬下一行",
			input:     "curl -H \"Cookie: sid=FAKE-BS-EOL\\\nHost: next-line-must-keep.invalid",
			forbidden: []string{"FAKE-BS-EOL"},
			mustKeep:  []string{"\"Cookie: [已脱敏]", "Host: next-line-must-keep.invalid"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("M26-02/X8-03 漏脱敏 %q\n输入: %q\n输出: %q", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("M26-02/X8-03 破坏预期上下文 %q\n输入: %q\n输出: %q", keep, tc.input, got)
				}
			}
			if again := RedactSecrets(got); again != got {
				t.Fatalf("M26-02/X8-03 脱敏不幂等：\n首次: %q\n二次: %q", got, again)
			}
		})
	}
}
