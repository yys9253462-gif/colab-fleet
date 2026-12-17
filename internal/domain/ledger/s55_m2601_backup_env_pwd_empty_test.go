// 本文件为 S55-P1-37（M26-01）备份脱敏前置调用核心脱敏器误伤标准环境变量占位、PWD 与空密码赋值回归测试。
package ledger

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestS55M2601BackupSanitizePreservesEnvPlaceholdersPWDAndEmptyPasswords(t *testing.T) {
	// 1. 7 类合法备份脚本写法：必须一字不改、changed=false，严禁误改写为 [已脱敏] 或残留孤立右花括号。
	benignCases := []struct {
		name  string
		input string
	}{
		{
			name:  "PASSWORD 双引号环境变量引用",
			input: `export PASSWORD="$VAR" && python run.py`,
		},
		{
			name:  "PASSWD 双引号花括号环境变量引用",
			input: `export PASSWD="${VAR}" && ./start.sh`,
		},
		{
			name:  "PASSWORD 与 PASSWD 无引号环境变量引用",
			input: `PASSWORD=$DB_PASSWORD PASSWD=${BACKUP_PASSWD} ./migrate.sh`,
		},
		{
			name:  "ACCESS_TOKEN 与 REFRESH_TOKEN 与 ID_TOKEN 标准环境变量引用",
			input: `export ACCESS_TOKEN=$VAR && export REFRESH_TOKEN="$RT_VAR" && export ID_TOKEN="${ID_TOK_VAR}"`,
		},
		{
			name:  "CLIENT_SECRET 花括号环境变量引用不得截断留孤立右花括号",
			input: `export CLIENT_SECRET=${CLIENT_SECRET} && curl -fsSL https://example.invalid/health`,
		},
		{
			name:  "POSIX 工作目录变量 PWD 不得按密码键误脱敏",
			input: `PWD=/workspace && export PWD=/content/work && echo "$PWD"`,
		},
		{
			name:  "空密码与空令牌引号赋值不得误脱敏",
			input: `export PASSWORD="" && export PASSWORD='' && export PASSWD="" && export ACCESS_TOKEN="" && export CLIENT_SECRET=''`,
		},
	}

	for _, tc := range benignCases {
		t.Run("豁免保留/"+tc.name, func(t *testing.T) {
			got, changed := sanitizeBackupString(tc.input)
			if changed || got != tc.input {
				t.Fatalf("M26-01 误伤正常脚本：changed=%v\n原文: %s\n结果: %s", changed, tc.input, got)
			}
		})
	}

	// 2. 反向防漏：单引号字面量、非标准 $ 口令、真实密码与令牌、小写 libpq pwd 与内嵌连接串均必须严格脱敏。
	secretCases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "单引号变量名在 shell 不展开必须脱敏",
			input:     `export PASSWORD='$VAR' && export ACCESS_TOKEN='${CLIENT_SECRET}'`,
			forbidden: []string{"$VAR", "${CLIENT_SECRET}"},
			mustKeep:  []string{"PASSWORD=", "ACCESS_TOKEN="},
		},
		{
			name:      "双引号非标准美元符口令与真实密码及紧邻拼接尾必须脱敏",
			input:     `export PASSWORD="$FAKE-DOLLAR-0001" && export PASSWD="FAKE REAL PASS" && export CLIENT_SECRET=FAKE-CLI-SEC-0002 && export PASSWORD="$VAR"FAKE_CONCAT_TAIL && export PASSWORD=""'FAKE_EMPTY_CONCAT'`,
			forbidden: []string{"$FAKE-DOLLAR-0001", "FAKE REAL PASS", "FAKE-CLI-SEC-0002", "FAKE_CONCAT_TAIL", "FAKE_EMPTY_CONCAT"},
			mustKeep:  []string{"export PASSWORD=", "export PASSWD=", "export CLIENT_SECRET="},
		},
		{
			name:      "小写 libpq pwd 连接参数与 PWD 内嵌带密连接串仍必须脱敏",
			input:     `host=10.0.0.1 pwd=FAKE-LIBPQ-PWD dbname=colab` + "\n" + `PWD=postgres://u:FAKE-URI-PWD@10.0.0.1:5432/db`,
			forbidden: []string{"FAKE-LIBPQ-PWD", "FAKE-URI-PWD"},
			mustKeep:  []string{"host=10.0.0.1", "dbname=colab", "PWD=postgres://[已脱敏]@10.0.0.1:5432/db"},
		},
	}

	for _, tc := range secretCases {
		t.Run("反向防漏/"+tc.name, func(t *testing.T) {
			got, changed := sanitizeBackupString(tc.input)
			if !changed {
				t.Fatalf("M26-01 应触发脱敏：input=%q got=%q", tc.input, got)
			}
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("M26-01 漏脱敏 %q\n输入: %q\n输出: %q", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("M26-01 破坏预期上下文 %q\n输入: %q\n输出: %q", keep, tc.input, got)
				}
			}
			if again, againChanged := sanitizeBackupString(got); againChanged || again != got {
				t.Fatalf("M26-01 脱敏不幂等：againChanged=%v\n首次: %q\n二次: %q", againChanged, got, again)
			}
		})
	}

	// 3. 端到端导出与原库恢复：包含 7 类合法脚本的书签与自定义配方导出零告警、原库恢复不误跳过。
	t.Run("端到端导出与原库恢复零误报零误跳过", func(t *testing.T) {
		env := newLedgerTestEnv(t)
		ctx := t.Context()
		const cleanCmd = `PWD=/workspace PASSWORD="$VAR" PASSWD="${VAR}" ACCESS_TOKEN=$VAR CLIENT_SECRET=${CLIENT_SECRET} PASSWORD="" python serve.py`
		const cleanWF = `{"install_script":"export CLIENT_SECRET=${CLIENT_SECRET} && PWD=/workspace && PASSWORD=\"\"","port":8000,"start_command":"PASSWORD=\"$VAR\" PASSWD=\"${VAR}\" ACCESS_TOKEN=$VAR python serve.py"}`

		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
			VALUES ('snip-m2601', '标准环境变量启动', ?, 'model', '合法脚本', '2026-12-17T00:00:00Z', '2026-12-17T00:00:00Z')
		`, cleanCmd); err != nil {
			t.Fatal(err)
		}
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO recipes (id, name, category, description, builtin, estimated_vram_gb, estimated_disk_gb, source_url, workflow_json, extracted_params_json, created_at, updated_at)
			VALUES ('rec-m2601', '环境变量模板配方', 'llm', '合法脚本', 0, 16, 32, 'https://huggingface.co/org/demo', ?, '[]', '2026-12-17T00:00:00Z', '2026-12-17T00:00:00Z')
		`, cleanWF); err != nil {
			t.Fatal(err)
		}

		snap, err := env.svc.ExportBackup(ctx, "admin")
		if err != nil {
			t.Fatalf("导出备份失败：%v", err)
		}
		rawSnap, _ := json.Marshal(snap)
		if strings.Contains(string(rawSnap), "[已脱敏]") {
			t.Fatalf("合法脚本导出快照不应出现 [已脱敏]：%s", string(rawSnap))
		}
		if len(snap.Warnings) != 0 {
			t.Fatalf("合法脚本导出不应产生任何脱敏告警，实际 warnings=%v", snap.Warnings)
		}
		if len(snap.WorkbenchSnippets) != 1 || snap.WorkbenchSnippets[0].Command != cleanCmd {
			t.Fatalf("导出损坏书签命令：got=%+v", snap.WorkbenchSnippets)
		}

		res, err := env.svc.RestoreBackup(ctx, snap, "admin")
		if err != nil {
			t.Fatalf("原库恢复失败：%v", err)
		}
		if res.RestoredSnippetsCount != 1 || res.RestoredRecipesCount != 1 {
			t.Fatalf("合法脚本原库恢复被误跳过：res=%+v", res)
		}
		for _, w := range res.Warnings {
			if strings.Contains(w, "snip-m2601") || strings.Contains(w, "rec-m2601") || strings.Contains(w, "跳过") {
				t.Fatalf("合法脚本原库恢复不应产生跳过或脱敏告警：warnings=%v", res.Warnings)
			}
		}
	})
}
