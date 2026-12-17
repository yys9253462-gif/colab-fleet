package core

import (
	"strings"
	"testing"
)

func TestS54P270RedactHTTPHeaders(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "X-Goog-Colab-Token 请求头与键值及 JSON",
			input:     `X-Goog-Colab-Token: FAKE-COLAB-HDR-0000, status=403; x-goog-colab-token="FAKE-COLAB-QUOTED-0000"; {"X-Goog-Colab-Token": "FAKE-COLAB-JSON-0000"}`,
			forbidden: []string{"FAKE-COLAB-HDR-0000", "FAKE-COLAB-QUOTED-0000", "FAKE-COLAB-JSON-0000"},
			mustKeep:  []string{"X-Goog-Colab-Token: [已脱敏], status=403", `x-goog-colab-token="[已脱敏]"`, `{"X-Goog-Colab-Token": "[已脱敏]"}`},
		},
		{
			name:      "Cookie 与 Set-Cookie 多行头（含分号与空格）",
			input:     "Cookie: sid=FAKE-COOKIE-A; csrftoken=FAKE-COOKIE-B\nSet-Cookie: session=FAKE-SETCOOKIE-C; Path=/; HttpOnly; Expires=Wed, 21 Oct 2026 07:28:00 GMT\nHost: colab.example.invalid",
			forbidden: []string{"FAKE-COOKIE-A", "FAKE-COOKIE-B", "FAKE-SETCOOKIE-C"},
			mustKeep:  []string{"Cookie: [已脱敏]", "Set-Cookie: [已脱敏]", "Host: colab.example.invalid"},
		},
		{
			name:      "Cookie 与 Set-Cookie JSON 字段与 curl 引号头",
			input:     `{"Cookie": "a=FAKE-J1; b=FAKE-J2", "Set-Cookie": "s=FAKE-J3; Path=/", "ok": true} curl -H 'Cookie: k=FAKE-CURL-1; v=FAKE-CURL-2' https://example.invalid`,
			forbidden: []string{"FAKE-J1", "FAKE-J2", "FAKE-J3", "FAKE-CURL-1", "FAKE-CURL-2"},
			mustKeep:  []string{`"Cookie": "[已脱敏]"`, `"Set-Cookie": "[已脱敏]"`, `"ok": true`, `'Cookie: [已脱敏]' https://example.invalid`},
		},
		{
			name:      "Go http.Header 映射格式输出",
			input:     "map[Cookie:[sid=FAKE-MAP-1; b=FAKE-MAP-2] Set-Cookie:[s=FAKE-MAP-3; Path=/] X-Goog-Colab-Token:[FAKE-MAP-4] Host:[example.invalid]]",
			forbidden: []string{"FAKE-MAP-1", "FAKE-MAP-2", "FAKE-MAP-3", "FAKE-MAP-4"},
			mustKeep:  []string{"Cookie:[[已脱敏]]", "Set-Cookie:[[已脱敏]]", "X-Goog-Colab-Token:[[已脱敏]]", "Host:[example.invalid]"},
		},
		{
			name:      "Proxy-Authorization 各类认证方案与短凭据",
			input:     "Proxy-Authorization: Digest username=\"u\", response=\"FAKE-DIGEST-RESP\"\nProxy-Authorization: Basic plainshort\nProxy-Authorization: FAKE-RAW-PROXY-CRED\n{\"Proxy-Authorization\": \"Basic FAKE-JSON-PROXY\"}\nHost: keep.invalid",
			forbidden: []string{"FAKE-DIGEST-RESP", "plainshort", "FAKE-RAW-PROXY-CRED", "FAKE-JSON-PROXY"},
			mustKeep:  []string{"Proxy-Authorization: [已脱敏]", "Proxy-Authorization: Basic [已脱敏]", `"Proxy-Authorization": "[已脱敏]"`, "Host: keep.invalid"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("P2-70 协议头脱敏遗漏 %q\n输入: %s\n输出: %s", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("P2-70 脱敏破坏预期上下文 %q\n输入: %s\n输出: %s", keep, tc.input, got)
				}
			}
			if again := RedactSecrets(got); again != got {
				t.Fatalf("P2-70 脱敏不幂等：\n首次: %s\n二次: %s", got, again)
			}
		})
	}
}

func TestS54S53P265RedactLexicalBoundaries(t *testing.T) {
	t.Run("外壳单引号尾反斜杠与未闭合引号不跨行吞噬后续密码", func(t *testing.T) {
		cases := []struct {
			name      string
			input     string
			forbidden []string
			mustKeep  []string
		}{
			{
				name:      "单引号尾反斜杠换行后接 password",
				input:     "SEP='\\'\nexport password=FAKE-AFTER-BSLASH-0000\necho done",
				forbidden: []string{"FAKE-AFTER-BSLASH-0000"},
				mustKeep:  []string{"SEP='\\'", "password=[已脱敏]", "echo done"},
			},
			{
				name:      "同行单引号尾反斜杠后接 password",
				input:     "SEP='\\' A='1' password=FAKE-SAME-LINE-0000 host=db.internal",
				forbidden: []string{"FAKE-SAME-LINE-0000"},
				mustKeep:  []string{"SEP='\\'", "A='1'", "password=[已脱敏]", "host=db.internal"},
			},
			{
				name:      "非敏感键未闭合双引号不吞噬后续行 password",
				input:     "NOTE=\"unclosed quote\npassword=FAKE-AFTER-UNCLOSED-0000\ndbname=colab",
				forbidden: []string{"FAKE-AFTER-UNCLOSED-0000"},
				mustKeep:  []string{"NOTE=\"unclosed quote", "password=[已脱敏]", "dbname=colab"},
			},
			{
				name:      "敏感键单引号尾反斜杠不吞噬同行后续命令",
				input:     "password='FAKE-TAIL-BS\\' echo safe_tail",
				forbidden: []string{"FAKE-TAIL-BS"},
				mustKeep:  []string{"password=[已脱敏]", "echo safe_tail"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := RedactSecrets(tc.input)
				for _, sec := range tc.forbidden {
					if strings.Contains(got, sec) {
						t.Fatalf("S53-P2-65 漏脱敏 %q\n输入: %q\n输出: %q", sec, tc.input, got)
					}
				}
				for _, keep := range tc.mustKeep {
					if !strings.Contains(got, keep) {
						t.Fatalf("S53-P2-65 丢失上下文 %q\n输入: %q\n输出: %q", keep, tc.input, got)
					}
				}
				if again := RedactSecrets(got); again != got {
					t.Fatalf("S53-P2-65 不幂等：\n首次: %q\n二次: %q", got, again)
				}
			})
		}
	})

	t.Run("结构化 JSON 与 x-api-key 引号转义不漏尾不破坏语法", func(t *testing.T) {
		cases := []struct {
			name      string
			input     string
			forbidden []string
			mustKeep  []string
		}{
			{
				name:      "JSON 敏感字段含转义双引号",
				input:     `{"password": "FAKE-HEAD\"FAKE-TAIL", "x-api-key": "FAKE-K1\"FAKE-K2", "ok": true}`,
				forbidden: []string{"FAKE-HEAD", "FAKE-TAIL", "FAKE-K1", "FAKE-K2"},
				mustKeep:  []string{`{"password": "[已脱敏]", "x-api-key": "[已脱敏]", "ok": true}`},
			},
			{
				name:      "JSON 敏感字段尾部为转义反斜杠",
				input:     `{"password": "FAKE-PASS\\", "next": "keep"}`,
				forbidden: []string{"FAKE-PASS"},
				mustKeep:  []string{`{"password": "[已脱敏]", "next": "keep"}`},
			},
			{
				name:      "x-api-key 双引号内含单引号与转义双引号",
				input:     `x-api-key="FAKE-A'FAKE-B\"FAKE-C" next=ok`,
				forbidden: []string{"FAKE-A", "FAKE-B", "FAKE-C"},
				mustKeep:  []string{`x-api-key="[已脱敏]" next=ok`},
			},
			{
				name:      "x-api-key 单引号内含双引号",
				input:     `x-api-key='FAKE-S1"FAKE-S2' next=ok`,
				forbidden: []string{"FAKE-S1", "FAKE-S2"},
				mustKeep:  []string{`x-api-key='[已脱敏]' next=ok`},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := RedactSecrets(tc.input)
				for _, sec := range tc.forbidden {
					if strings.Contains(got, sec) {
						t.Fatalf("S53-P2-65 转义引号漏脱敏 %q\n输入: %s\n输出: %s", sec, tc.input, got)
					}
				}
				for _, keep := range tc.mustKeep {
					if !strings.Contains(got, keep) {
						t.Fatalf("S53-P2-65 破坏结构化文本 %q\n输入: %s\n输出: %s", keep, tc.input, got)
					}
				}
				if again := RedactSecrets(got); again != got {
					t.Fatalf("S53-P2-65 不幂等：\n首次: %s\n二次: %s", got, again)
				}
			})
		}
	})

	t.Run("查询串含分号口令不提前截断漏尾且保留后续参数", func(t *testing.T) {
		cases := []struct {
			name      string
			input     string
			forbidden []string
			mustKeep  []string
		}{
			{
				name:      "查询串 password 含分号",
				input:     "https://db.example.invalid/connect?password=FAKE-HEAD;FAKE-TAIL&ssl=true",
				forbidden: []string{"FAKE-HEAD", "FAKE-TAIL"},
				mustKeep:  []string{"https://db.example.invalid/connect?password=[已脱敏]&ssl=true"},
			},
			{
				name:      "查询串 token 含分号",
				input:     "https://api.example.invalid/run?token=FAKE-TOK1;FAKE-TOK2&region=us",
				forbidden: []string{"FAKE-TOK1", "FAKE-TOK2"},
				mustKeep:  []string{"https://api.example.invalid/run?token=[已脱敏]&region=us"},
			},
			{
				name:      "查询串后分号接空白与其他字段不被误吞",
				input:     "url=https://api.example.invalid/?token=FAKE-TOK3; status=ok",
				forbidden: []string{"FAKE-TOK3"},
				mustKeep:  []string{"url=https://api.example.invalid/?token=[已脱敏]; status=ok"},
			},
			{
				name:      "前置已脱敏占位后残留分号尾段",
				input:     "password=[已脱敏];FAKE-RESIDUAL-TAIL&ssl=true",
				forbidden: []string{"FAKE-RESIDUAL-TAIL"},
				mustKeep:  []string{"password=[已脱敏]&ssl=true"},
			},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				got := RedactSecrets(tc.input)
				for _, sec := range tc.forbidden {
					if strings.Contains(got, sec) {
						t.Fatalf("S53-P2-65 查询串分号漏脱敏 %q\n输入: %s\n输出: %s", sec, tc.input, got)
					}
				}
				for _, keep := range tc.mustKeep {
					if !strings.Contains(got, keep) {
						t.Fatalf("S53-P2-65 查询串丢失上下文 %q\n输入: %s\n输出: %s", keep, tc.input, got)
					}
				}
				if again := RedactSecrets(got); again != got {
					t.Fatalf("S53-P2-65 不幂等：\n首次: %s\n二次: %s", got, again)
				}
			})
		}
	})
}

func TestS54REV204BracketedAndTruncatedHeaderRedaction(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "无引号密钥内含方括号不截断漏尾且保留外层容器括号",
			input:     "x-api-key: FAKE_HEAD[FAKE_TAIL] [x-api-key=FAKE_INNER] X-Goog-Colab-Token=FAKE_C1[FAKE_C2]",
			forbidden: []string{"FAKE_HEAD", "FAKE_TAIL", "FAKE_INNER", "FAKE_C1", "FAKE_C2"},
			mustKeep:  []string{"x-api-key: [已脱敏]", "[x-api-key=[已脱敏]]", "X-Goog-Colab-Token=[已脱敏]"},
		},
		{
			name:      "截断日志未闭合切片形态 X-Api-Key 与 X-Goog-Colab-Token",
			input:     "X-Api-Key:[FAKE_TRUNCATED_SECRET\nX-Goog-Colab-Token:[FAKE_COLAB_TRUNC\nHost: keep.invalid",
			forbidden: []string{"FAKE_TRUNCATED_SECRET", "FAKE_COLAB_TRUNC"},
			mustKeep:  []string{"X-Api-Key:[[已脱敏]", "X-Goog-Colab-Token:[[已脱敏]", "Host: keep.invalid"},
		},
		{
			name:      "截断日志未闭合切片形态 Cookie / Set-Cookie / Proxy-Authorization",
			input:     "map[Cookie:[SID=FAKE_SECRET_COOKIE\nmap[Set-Cookie:[S=FAKE_SET_TRUNC\nmap[Proxy-Authorization:[Digest username=FAKE_PROXY_TRUNC\nmap[Proxy-Authorization:[Basic FAKE_BASIC_TRUNC\nHost: keep.invalid",
			forbidden: []string{"FAKE_SECRET_COOKIE", "FAKE_SET_TRUNC", "FAKE_PROXY_TRUNC", "FAKE_BASIC_TRUNC"},
			mustKeep:  []string{"Cookie:[[已脱敏]", "Set-Cookie:[[已脱敏]", "Proxy-Authorization:[[已脱敏]", "Proxy-Authorization:[Basic [已脱敏]", "Host: keep.invalid"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("REV2-04 漏脱敏 %q\n输入: %s\n输出: %s", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("REV2-04 破坏预期输出 %q\n输入: %s\n输出: %s", keep, tc.input, got)
				}
			}
			if again := RedactSecrets(got); again != got {
				t.Fatalf("REV2-04 脱敏不幂等：\n首次: %s\n二次: %s", got, again)
			}
		})
	}
}

func TestS54REV210StandaloneKVAndHeaderSemicolonLookahead(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "表单首项 client_secret 与 code 含分号口令不截断漏尾",
			input:     "client_secret=FAKE_PART1;FAKE_TAIL&grant_type=refresh_token code=FAKE_C1;FAKE_C2&state=ok",
			forbidden: []string{"FAKE_PART1", "FAKE_TAIL", "FAKE_C1", "FAKE_C2"},
			mustKeep:  []string{"client_secret=[已脱敏]&grant_type=refresh_token", "code=[已脱敏]&state=ok"},
		},
		{
			name:      "x-api-key 与 X-Goog-Colab-Token 含分号口令不截断漏尾",
			input:     "x-api-key: FAKE_K1;FAKE_K2\nX-Goog-Colab-Token: FAKE_G1;FAKE_G2, status=403",
			forbidden: []string{"FAKE_K1", "FAKE_K2", "FAKE_G1", "FAKE_G2"},
			mustKeep:  []string{"x-api-key: [已脱敏]", "X-Goog-Colab-Token: [已脱敏], status=403"},
		},
		{
			name:      "分号后紧邻合法键值对或空白及短数字退出码不被误吞",
			input:     "client_secret=FAKE_S1;grant_type=refresh_token; exit code=0; status code=200",
			forbidden: []string{"FAKE_S1"},
			mustKeep:  []string{"client_secret=[已脱敏];grant_type=refresh_token; exit code=0; status code=200"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("REV2-10 分号前瞻漏脱敏 %q\n输入: %s\n输出: %s", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("REV2-10 丢失上下文 %q\n输入: %s\n输出: %s", keep, tc.input, got)
				}
			}
			if again := RedactSecrets(got); again != got {
				t.Fatalf("REV2-10 脱敏不幂等：\n首次: %s\n二次: %s", got, again)
			}
		})
	}
}
