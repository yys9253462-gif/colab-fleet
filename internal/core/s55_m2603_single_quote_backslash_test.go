// 本文件为 S55-P2-63（M26-03）自由文本敏感键单引号尾反斜杠遇同行后续单引号防吞并漏密回归测试。
package core

import (
	"strings"
	"testing"
)

func TestS55M2603SingleQuoteTailBackslashWithLaterSingleQuote(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "同行两个单引号密码且首密码以反斜杠结尾",
			input:     `password='FAKE-P1\' && password='FAKE-P2'`,
			forbidden: []string{"FAKE-P1", "FAKE-P2"},
			mustKeep:  []string{"password=[已脱敏] && password=[已脱敏]"},
		},
		{
			name:      "单引号尾反斜杠后接 && 与带单引号自定义令牌赋值不吞键名",
			input:     `password='FAKE-P1\' && export MY_TOKEN='KEEP-KEY-PREFIX'`,
			forbidden: []string{"FAKE-P1"},
			mustKeep:  []string{"password=[已脱敏] && export MY_TOKEN='KEEP-KEY-PREFIX'"},
		},
		{
			name:      "单引号尾反斜杠后接分号或管道或逻辑或与新键值对",
			input:     `password='FAKE-A\' ; host=db.internal password='FAKE-B' || passwd='FAKE-C\' | grep ok && pwd='FAKE-D'`,
			forbidden: []string{"FAKE-A", "FAKE-B", "FAKE-C", "FAKE-D"},
			mustKeep:  []string{"password=[已脱敏] ; host=db.internal password=[已脱敏] || passwd=[已脱敏] | grep ok && pwd=[已脱敏]"},
		},
		{
			name:      "单引号尾反斜杠后紧邻新键值对起始不吞后续凭据",
			input:     `password='FAKE-K1\' host=db.internal password='FAKE-K2'`,
			forbidden: []string{"FAKE-K1", "FAKE-K2"},
			mustKeep:  []string{"password=[已脱敏] host=db.internal password=[已脱敏]"},
		},
		{
			name:      "偶数个尾反斜杠正常闭合不影响后续凭据",
			input:     `password='FAKE-EVEN\\' && password='FAKE-NEXT'`,
			forbidden: []string{"FAKE-EVEN", "FAKE-NEXT"},
			mustKeep:  []string{"password=[已脱敏] && password=[已脱敏]"},
		},
		{
			name:      "兼容 libpq 转义单引号密码与无后续单引号尾反斜杠",
			input:     `host=db.internal sslpassword='it\'s_FAKE_SECRET' dbname=nexus` + "\n" + `password='FAKE-SOLO\' echo safe_tail`,
			forbidden: []string{"FAKE_SECRET", "FAKE-SOLO"},
			mustKeep:  []string{"host=db.internal sslpassword=[已脱敏] dbname=nexus", "password=[已脱敏] echo safe_tail"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("M26-03 漏脱敏 %q\n输入: %q\n输出: %q", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("M26-03 丢失上下文或误吞键名 %q\n输入: %q\n输出: %q", keep, tc.input, got)
				}
			}
			if again := RedactSecrets(got); again != got {
				t.Fatalf("M26-03 脱敏不幂等：\n首次: %q\n二次: %q", got, again)
			}
		})
	}
}
