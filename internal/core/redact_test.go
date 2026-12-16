// 本文件验证全局统一脱敏函数 RedactSecrets 对全部敏感凭据类别、转义段连接串、幂等性及非敏感文本零误伤。
package core

import (
	"strings"
	"testing"
)

func TestRedactSecretsCoversAllRequiredCredentialTypes(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "通用 sk 密钥与网关 sk-nexus 密钥",
			input:     "调用失败：key1=sk-FAKE-OPENAI-0000-TEST-ONLY key2=sk-nexus-FAKE-GW-0000-TEST",
			forbidden: []string{"sk-FAKE-OPENAI-0000-TEST-ONLY", "sk-nexus-FAKE-GW-0000-TEST"},
			mustKeep:  []string{"调用失败", "[已脱敏]"},
		},
		{
			name:      "Bearer 与 Basic 鉴权头",
			input:     "Authorization: Bearer FAKE-BEARER-TOKEN-0000\nProxy-Authorization: Basic dXNlcjpGQUtFLVBBU1M=",
			forbidden: []string{"FAKE-BEARER-TOKEN-0000", "dXNlcjpGQUtFLVBBU1M="},
			mustKeep:  []string{"Authorization: Bearer [已脱敏]", "Proxy-Authorization: Basic [已脱敏]"},
		},
		{
			name:      "谷歌客户端密钥 GOCSPX",
			input:     "oauth error secret=GOCSPX-FAKE-GOOGLE-SECRET-0000",
			forbidden: []string{"GOCSPX-FAKE-GOOGLE-SECRET-0000"},
			mustKeep:  []string{"oauth error"},
		},
		{
			name:      "谷歌访问令牌 ya29 含多段点号",
			input:     "token=ya29.a0FAKE0000.seg2.seg3_test-999 expired.",
			forbidden: []string{"ya29.a0FAKE0000", "seg2", "seg3_test-999"},
			mustKeep:  []string{"expired."},
		},
		{
			name:      "谷歌刷新令牌 1// 前缀",
			input:     "refresh failed: 1//0eFAKE-REFRESH-TOKEN-0000.test",
			forbidden: []string{"1//0eFAKE-REFRESH-TOKEN-0000.test", "0eFAKE-REFRESH-TOKEN"},
			mustKeep:  []string{"refresh failed:"},
		},
		{
			name:      "GitHub 经典 gh*_ 与细粒度 github_pat_ 令牌",
			input:     "ghp_FAKECLASSIC0000TEST gho_FAKEOAUTH0000TEST ghs_FAKESERVER0000TEST github_pat_FAKEFINEGRAINED0000TEST",
			forbidden: []string{"ghp_FAKECLASSIC0000TEST", "gho_FAKEOAUTH0000TEST", "ghs_FAKESERVER0000TEST", "github_pat_FAKEFINEGRAINED0000TEST"},
			mustKeep:  []string{"[已脱敏]"},
		},
		{
			name:      "AWS 长期 AKIA 与临时 ASIA 访问密钥标识",
			input:     "aws keys: AKIAFAKE0000TESTONLY and ASIAFAKE0000TEMPONLY in env",
			forbidden: []string{"AKIAFAKE0000TESTONLY", "ASIAFAKE0000TEMPONLY"},
			mustKeep:  []string{"aws keys:", "in env"},
		},
		{
			name:      "本系统管理员会话令牌 nxs_ 与一次性流票据 nxt_",
			input:     "session=nxs_FAKE-SESSION-0000 ticket=nxt_FAKE-TICKET-0000",
			forbidden: []string{"nxs_FAKE-SESSION-0000", "nxt_FAKE-TICKET-0000"},
			mustKeep:  []string{"session=", "ticket="},
		},
		{
			name:      "HuggingFace 令牌与 JWT 令牌",
			input:     "hf=hf_FAKEHUGGINGFACE0000 jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJGQUtFLTAwMDAifQ.FAKE_SIGNATURE_0000",
			forbidden: []string{"hf_FAKEHUGGINGFACE0000", "eyJhbGciOiJIUzI1NiJ9", "FAKE_SIGNATURE_0000"},
			mustKeep:  []string{"hf=", "jwt="},
		},
		{
			name:      "x-api-key 请求头与键值与 JSON 形式",
			input:     `x-api-key: FAKE-HEADER-KEY-0000; X-API-KEY=FAKE-KV-KEY-0000; {"x-api-key": "FAKE-JSON-KEY-0000"}`,
			forbidden: []string{"FAKE-HEADER-KEY-0000", "FAKE-KV-KEY-0000", "FAKE-JSON-KEY-0000"},
			mustKeep:  []string{"x-api-key: [已脱敏]", `{"x-api-key": "[已脱敏]"}`},
		},
		{
			name:      "client_secret= 与 code= 表单及查询串及 JSON 形式",
			input:     `client_secret=FAKE-CLI-SEC-0000&code=4/0AfJoh-FAKE-CODE-0000&grant_type=authorization_code {"client_secret": "FAKE-JSON-SEC"}`,
			forbidden: []string{"FAKE-CLI-SEC-0000", "4/0AfJoh-FAKE-CODE-0000", "FAKE-JSON-SEC"},
			mustKeep:  []string{"client_secret=[已脱敏]", "&code=[已脱敏]", "&grant_type=authorization_code", `{"client_secret": "[已脱敏]"}`},
		},
		{
			name:      "Colab 运行时代理查询令牌 ?colab-runtime-proxy-token=",
			input:     "GET https://colab.example.invalid/tun/m/gpu?colab-runtime-proxy-token=FAKE-COLAB-PROXY-TOK-0000&region=us",
			forbidden: []string{"FAKE-COLAB-PROXY-TOK-0000"},
			mustKeep:  []string{"https://colab.example.invalid/tun/m/gpu?colab-runtime-proxy-token=[已脱敏]&region=us"},
		},
		{
			name:      "带密数据库与代理 URI 连接串（含查询 sslpassword 与畸形密码字符）",
			input:     "pg=postgresql://nexus:FAKE#PG/PASS@10.0.0.1:5432/colab?sslmode=require&sslpassword=FAKE-TLS-KEYPASS-0000 proxy=socks5h://puser:FAKE-PROXY-PASS@127.0.0.1:10808 redis=rediss://:FAKE-REDIS-PASS@10.0.0.2:6379/0",
			forbidden: []string{"FAKE#PG/PASS", "FAKE-TLS-KEYPASS-0000", "FAKE-PROXY-PASS", "FAKE-REDIS-PASS"},
			mustKeep:  []string{"postgresql://[已脱敏]@10.0.0.1:5432/colab?sslmode=require&sslpassword=[已脱敏]", "socks5h://[已脱敏]@127.0.0.1:10808", "rediss://[已脱敏]@10.0.0.2:6379/0"},
		},
		{
			name:      "libpq 键值对含 sslpassword、反斜杠转义空格与分号防截断",
			input:     `host=10.0.0.1 port=5432 user=nexus password=FAKE\ ESCAPED\ SECRET sslpassword=FAKE-TLS;TAIL-SECRET;dbname=colab sslmode=require`,
			forbidden: []string{"FAKE", "ESCAPED", "SECRET", "TAIL-SECRET", "FAKE-TLS"},
			mustKeep:  []string{"host=10.0.0.1", "port=5432", "user=nexus", "password=[已脱敏]", "sslpassword=[已脱敏];dbname=colab", "sslmode=require"},
		},
		{
			name:      "libpq 引号转义 sslpassword",
			input:     `host=db.internal sslpassword='FAKE \'QUOTED\' KEYPASS' dbname=nexus`,
			forbidden: []string{"FAKE", "QUOTED", "KEYPASS"},
			mustKeep:  []string{"host=db.internal", "sslpassword=[已脱敏]", "dbname=nexus"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := RedactSecrets(tc.input)
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("脱敏失败：输出仍包含敏感片段 %q\n输入: %s\n输出: %s", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("脱敏过度：输出丢失预期上下文 %q\n输入: %s\n输出: %s", keep, tc.input, got)
				}
			}
			// 幂等性校验：二次调用必须产生逐字节一致的输出，不出现括号套娃。
			again := RedactSecrets(got)
			if again != got {
				t.Fatalf("脱敏不满足幂等性：\n首次: %s\n二次: %s", got, again)
			}
		})
	}
}

func TestRedactSecretsPreservesBenignText(t *testing.T) {
	benign := []string{
		"",
		"普通中文日志：任务 task-1234567890 执行完成，exit code=0，status code=200",
		"区域 asia-northeast1 节点 healthy，disk-abcdefgh1234 挂载正常",
		"https://api.example.invalid/v1/chat/completions?model=qwen2.5&stream=true",
		"https://example.invalid/users/alice@example.invalid/profile",
		"Bearer\n下一行日志不应被误吞",
	}
	for _, s := range benign {
		if got := RedactSecrets(s); got != s {
			t.Fatalf("无敏感信息的正常文本被误改：\n原文: %q\n结果: %q", s, got)
		}
	}
}
