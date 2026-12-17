// 本文件为 S55-P2-64（M26-04/X8-05）备份无引号敏感赋值 ${VAR} 后边界、花括号口令与 Shell 引号拼接漏脱敏回归测试。
package ledger

import (
	"strings"
	"testing"
)

func TestS55M2604BackupUnquotedEnvConcatBraceAndQuoteSplice(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "${VAR} 后紧跟拼接尾不得跳过漏脱敏",
			input:     "export MY_TOKEN=${NEXUS_TOKEN}_extra_secret && export API_TOKEN=${PREFIX}FAKE_SECRET_TAIL && echo ok",
			forbidden: []string{"_extra_secret", "FAKE_SECRET_TAIL", "${NEXUS_TOKEN}", "${PREFIX}"},
			mustKeep:  []string{"export MY_TOKEN=[已脱敏]", "export API_TOKEN=[已脱敏]", "echo ok"},
		},
		{
			name:      "非标准小写花括号变量与含花括号无引号口令不得被花括号截断",
			input:     "export MY_TOKEN=${lowercase_secret} && export API_KEY=HEAD{MID}TAIL && {MY_SECRET=OUTER_BRACED_SECRET}",
			forbidden: []string{"lowercase_secret", "HEAD", "MID", "TAIL", "OUTER_BRACED_SECRET"},
			mustKeep:  []string{"export MY_TOKEN=[已脱敏]", "export API_KEY=[已脱敏]", "{MY_SECRET=[已脱敏]}"},
		},
		{
			name:      "无引号前缀紧邻单双引号 Shell 词拼接（含短前缀小于4字符）不得截断漏尾",
			input:     `export API_TOKEN=abc'FAKE_SECRET_PART' && export MY_TOKEN=abcd"FAKE_DOUBLE_PART" && export MY_SECRET=x'PART1'"PART2"TAIL`,
			forbidden: []string{"FAKE_SECRET_PART", "FAKE_DOUBLE_PART", "PART1", "PART2", "TAIL"},
			mustKeep:  []string{"export API_TOKEN=[已脱敏]", "export MY_TOKEN=[已脱敏]", "export MY_SECRET=[已脱敏]"},
		},
		{
			name:      "引号开头紧邻拼接尾（含双引号变量与空引号后拼接）不得误豁免或漏尾",
			input:     `export API_TOKEN="$NEXUS_TOKEN"FAKE_AFTER_ENV && export MY_TOKEN=""'FAKE_AFTER_EMPTY' && export MY_SECRET="HEAD"'FAKE_AFTER_QUOTED'`,
			forbidden: []string{"FAKE_AFTER_ENV", "FAKE_AFTER_EMPTY", "HEAD", "FAKE_AFTER_QUOTED"},
			mustKeep:  []string{"export API_TOKEN=[已脱敏]", "export MY_TOKEN=[已脱敏]", "export MY_SECRET=[已脱敏]"},
		},
		{
			name:      "标准独立 ${VAR} 紧邻合法分隔符（分号/管道/逻辑与/括号）仍原样豁免",
			input:     `(export MY_TOKEN=${NEXUS_TOKEN}; export API_TOKEN=${PREFIX}|cat) && export HF_TOKEN=${HF_TOKEN}`,
			forbidden: []string{"[已脱敏]"},
			mustKeep:  []string{"MY_TOKEN=${NEXUS_TOKEN};", "API_TOKEN=${PREFIX}|cat)", "HF_TOKEN=${HF_TOKEN}"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, _ := sanitizeBackupString(tc.input)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("M26-04/X8-05 出现违禁内容 %q\n输入: %q\n输出: %q", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("M26-04/X8-05 丢失预期片段 %q\n输入: %q\n输出: %q", keep, tc.input, got)
				}
			}
			if again, againChanged := sanitizeBackupString(got); againChanged || again != got {
				t.Fatalf("M26-04/X8-05 脱敏不幂等：againChanged=%v\n首次: %q\n二次: %q", againChanged, got, again)
			}
		})
	}
}
