package ledger

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestS54P143BackupSanitizeNoFalsePositiveAndFullSecretCoverage(t *testing.T) {
	t.Run("常用环境变量与命令不被误脱敏", func(t *testing.T) {
		benign := "export HF_ENDPOINT=https://hf-mirror.com && export HF_HUB_ENABLE_HF_TRANSFER=1 && pip install flask-sqlalchemy && ./disk-benchmark && export HF_TOKEN=$NEXUS_HF_TOKEN"
		got, changed := sanitizeBackupString(benign)
		if changed || got != benign {
			t.Fatalf("P1-43 误脱敏正常命令：changed=%v\n原文: %s\n结果: %s", changed, benign, got)
		}
	})

	t.Run("八类真实凭据与引号空格及美元符口令完整脱敏", func(t *testing.T) {
		secrets := []string{
			"FAKE-PG-PASS-0001",
			"FAKE-REDIS-PASS-0002",
			"FAKE-MYSQL-PASS-0003",
			"GOCSPX-FAKE-OAUTH-0004",
			"AKIAFAKE0000TEST0005",
			"eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJGQUtFLTAwMDYifQ.FAKE_SIG_0006",
			"FAKE-XAPIKEY-0007",
			"FAKE-QUOTED-HEAD",
			"FAKE-QUOTED-TAIL",
			"$FAKE-DOLLAR-SECRET-0008",
			"nxs_FAKE-SESS-0009",
			"nxt_FAKE-TICK-0010",
		}
		raw := strings.Join([]string{
			"postgres://u:FAKE-PG-PASS-0001@10.0.0.1:5432/db",
			"redis://:FAKE-REDIS-PASS-0002@10.0.0.2:6379/0",
			"mysql://u:FAKE-MYSQL-PASS-0003@10.0.0.3:3306/db",
			"oauth=GOCSPX-FAKE-OAUTH-0004",
			"aws=AKIAFAKE0000TEST0005",
			"jwt=eyJhbGciOiJIUzI1NiJ9.eyJzdWIiOiJGQUtFLTAwMDYifQ.FAKE_SIG_0006",
			"x-api-key: FAKE-XAPIKEY-0007",
			`export API_KEY="FAKE-QUOTED-HEAD FAKE-QUOTED-TAIL"`,
			`export PASSWORD="$FAKE-DOLLAR-SECRET-0008"`,
			"sess=nxs_FAKE-SESS-0009 ticket=nxt_FAKE-TICK-0010",
		}, "\n")

		got, changed := sanitizeBackupString(raw)
		if !changed {
			t.Fatalf("P1-43 应触发脱敏：got=%q", got)
		}
		for _, sec := range secrets {
			if strings.Contains(got, sec) {
				t.Fatalf("P1-43 漏脱敏凭据 %q\n输出:\n%s", sec, got)
			}
		}
		if again, againChanged := sanitizeBackupString(got); againChanged || again != got {
			t.Fatalf("P1-43 脱敏不幂等：againChanged=%v\n首次:\n%s\n二次:\n%s", againChanged, got, again)
		}
	})

	t.Run("导出与同库恢复工作台书签正常镜像脚本不误报不误跳过", func(t *testing.T) {
		env := newLedgerTestEnv(t)
		ctx := t.Context()
		const benignCmd = "export HF_ENDPOINT=https://hf-mirror.com && export HF_HUB_ENABLE_HF_TRANSFER=1 && pip install flask-sqlalchemy && ./disk-benchmark"
		if _, err := env.store.SQL.ExecContext(ctx, `
			INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
			VALUES ('snip-benign-hf', '国内镜像加速', ?, 'model', '正常环境变量命令', '2026-12-17T00:00:00Z', '2026-12-17T00:00:00Z')
		`, benignCmd); err != nil {
			t.Fatal(err)
		}
		snap, err := env.svc.ExportBackup(ctx, "admin")
		if err != nil {
			t.Fatal(err)
		}
		if len(snap.WorkbenchSnippets) != 1 || snap.WorkbenchSnippets[0].Command != benignCmd {
			t.Fatalf("导出损坏了正常镜像命令：got=%+v", snap.WorkbenchSnippets)
		}
		for _, w := range snap.Warnings {
			if strings.Contains(w, "snip-benign-hf") {
				t.Fatalf("正常命令不应产生脱敏警告：%v", snap.Warnings)
			}
		}
		rawSnap, _ := json.Marshal(snap)
		if strings.Contains(string(rawSnap), "[已脱敏]") {
			t.Fatalf("正常书签快照不应包含脱敏占位：%s", string(rawSnap))
		}
	})
}

func TestS54P120RedactedSnapshotPreservesExistingCustomRecipeAndWarnsFreshImport(t *testing.T) {
	src := newLedgerTestEnv(t)
	dst := newLedgerTestEnv(t)
	ctx := t.Context()

	const (
		origSourceURL = "https://huggingface.co/org/private-demo?token=hf_FAKEPRIVATETOKEN0001"
		origWorkflow  = `{"install_script":"curl -fsSL https://user:FAKE-SCRIPT-PASS@example.invalid/setup.sh","port":8000,"start_command":"HF_TOKEN=hf_FAKEPRIVATETOKEN0002 vllm serve org/private-demo"}`
		origParams    = `[{"default":"hf_FAKEPRIVATETOKEN0003","key":"hf_token","label":"访问令牌","type":"string"}]`
		origSnipCmd   = "curl -fsSL https://u:FAKE-SNIP-PASS@example.invalid/run"
	)

	if _, err := src.store.SQL.ExecContext(ctx, `
		INSERT INTO recipes (id, name, category, description, builtin, estimated_vram_gb, estimated_disk_gb, source_url, workflow_json, extracted_params_json, created_at, updated_at)
		VALUES ('rec-s54-p120', '私密模型配方', 'llm', '含令牌配方', 0, 16, 32, ?, ?, ?, '2026-12-17T00:00:00Z', '2026-12-17T00:00:00Z')
	`, origSourceURL, origWorkflow, origParams); err != nil {
		t.Fatal(err)
	}
	if _, err := src.store.SQL.ExecContext(ctx, `
		INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
		VALUES ('snip-s54-p120', '私密脚本', ?, 'network', '含账密命令', '2026-12-17T00:00:00Z', '2026-12-17T00:00:00Z')
	`, origSnipCmd); err != nil {
		t.Fatal(err)
	}

	snap, err := src.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatalf("导出脱敏快照失败: %v", err)
	}
	if len(snap.CustomRecipes) != 1 || len(snap.WorkbenchSnippets) != 1 {
		t.Fatalf("导出数量异常：recipes=%d snippets=%d", len(snap.CustomRecipes), len(snap.WorkbenchSnippets))
	}

	// 1. 原库恢复：同编号自定义配方与书签都必须被跳过保护，原文一丝不改且输出警告。
	sameRes, err := src.svc.RestoreBackup(ctx, snap, "admin")
	if err != nil {
		t.Fatalf("原库恢复失败: %v", err)
	}
	var gotURL, gotWF, gotEP string
	if err := src.store.SQL.QueryRowContext(ctx, `SELECT source_url, workflow_json, extracted_params_json FROM recipes WHERE id='rec-s54-p120'`).Scan(&gotURL, &gotWF, &gotEP); err != nil {
		t.Fatal(err)
	}
	var recipeSkippedWarn bool
	for _, w := range sameRes.Warnings {
		if strings.Contains(w, "rec-s54-p120") && strings.Contains(w, "跳过") {
			recipeSkippedWarn = true
		}
	}
	if sameRes.RestoredRecipesCount != 0 || !recipeSkippedWarn || gotURL != origSourceURL || gotWF != origWorkflow || gotEP != origParams {
		t.Fatalf("P1-20 原库自定义配方被脱敏占位覆写：restoredRecipes=%d warned=%v url=%q wf=%s ep=%s",
			sameRes.RestoredRecipesCount, recipeSkippedWarn, gotURL, gotWF, gotEP)
	}

	// 2. 兼容历史快照在工作流脚本中的 ://***@ 占位：同样拦截原库覆写。
	legacySnap := snap
	legacySnap.CustomRecipes = []BackupCustomRecipeItem{snap.CustomRecipes[0]}
	legacySnap.CustomRecipes[0].SourceURL = "https://huggingface.co/org/private-demo"
	legacySnap.CustomRecipes[0].Workflow = map[string]any{
		"port":           8000,
		"install_script": "curl -fsSL https://***@example.invalid/setup.sh",
	}
	legacySnap.CustomRecipes[0].ExtractedParams = []any{}
	legacyRes, err := src.svc.RestoreBackup(ctx, legacySnap, "admin")
	if err != nil {
		t.Fatalf("历史占位快照原库恢复失败: %v", err)
	}
	if legacyRes.RestoredRecipesCount != 0 {
		t.Fatalf("P1-20 未拦截历史 ://***@ 占位覆写原库自定义配方：restoredRecipes=%d", legacyRes.RestoredRecipesCount)
	}

	// 3. 跨机新库首次导入：允许落库但必须对脱敏配方与书签均追加补全凭据提醒。
	freshRes, err := dst.svc.RestoreBackup(ctx, snap, "admin")
	if err != nil {
		t.Fatalf("跨机新库恢复失败: %v", err)
	}
	if freshRes.RestoredRecipesCount != 1 || freshRes.RestoredSnippetsCount != 1 {
		t.Fatalf("跨机新库首次导入应落库配方与书签：recipes=%d snippets=%d", freshRes.RestoredRecipesCount, freshRes.RestoredSnippetsCount)
	}
	var freshRecipeWarn, freshSnippetWarn bool
	for _, w := range freshRes.Warnings {
		if strings.Contains(w, "rec-s54-p120") && strings.Contains(w, "凭据") {
			freshRecipeWarn = true
		}
		if strings.Contains(w, "snip-s54-p120") && strings.Contains(w, "凭据") {
			freshSnippetWarn = true
		}
	}
	if !freshRecipeWarn || !freshSnippetWarn {
		t.Fatalf("P1-20 跨机首次导入含脱敏占位的配方与书签缺少补全凭据提醒：recipeWarn=%v snippetWarn=%v warnings=%v",
			freshRecipeWarn, freshSnippetWarn, freshRes.Warnings)
	}
}

func TestS54REV203DoubleQuotedEnvVarPlaceholderPreserved(t *testing.T) {
	// 1. 双引号标准环境变量占位必须原样保留，不能误改写为 [已脱敏]。
	benign := `export HF_TOKEN="$NEXUS_HF_TOKEN" && export API_KEY="${NEXUS_API_KEY}" && python run.py`
	got, changed := sanitizeBackupString(benign)
	if changed || got != benign {
		t.Fatalf("REV2-03 双引号环境变量占位被误脱敏：changed=%v\n原文: %s\n结果: %s", changed, benign, got)
	}

	// 2. 单引号内 $VAR 不由 shell 展开，以及双引号内非标准变量名的 $ 口令必须继续脱敏。
	singleQuoted := `export HF_TOKEN='$NEXUS_HF_TOKEN' && export API_KEY="$secret_literal"`
	gotSq, changedSq := sanitizeBackupString(singleQuoted)
	if !changedSq || strings.Contains(gotSq, "$NEXUS_HF_TOKEN") || strings.Contains(gotSq, "$secret_literal") {
		t.Fatalf("REV2-03 单引号变量字面量或双引号小写 $ 口令漏脱敏：changed=%v out=%s", changedSq, gotSq)
	}

	// 3. 端到端导出与同库恢复：含双引号变量引用的书签不触发脱敏告警与跳过警告。
	env := newLedgerTestEnv(t)
	ctx := t.Context()
	if _, err := env.store.SQL.ExecContext(ctx, `
		INSERT INTO workbench_snippets (id, title, command, category, description, created_at, updated_at)
		VALUES ('snip-rev203', '双引号环境变量引用', ?, 'model', '不应误脱敏', '2026-12-17T00:00:00Z', '2026-12-17T00:00:00Z')
	`, benign); err != nil {
		t.Fatal(err)
	}
	snap, err := env.svc.ExportBackup(ctx, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if len(snap.WorkbenchSnippets) != 1 || snap.WorkbenchSnippets[0].Command != benign {
		t.Fatalf("REV2-03 导出损坏双引号环境变量引用：got=%+v", snap.WorkbenchSnippets)
	}
	res, err := env.svc.RestoreBackup(ctx, snap, "admin")
	if err != nil {
		t.Fatal(err)
	}
	if res.RestoredSnippetsCount != 1 {
		t.Fatalf("REV2-03 同库恢复不应误跳过正常双引号变量引用书签：res=%+v", res)
	}
}

func TestS54REV210BackupInlineSemicolonAndUnclosedQuotes(t *testing.T) {
	cases := []struct {
		name      string
		input     string
		forbidden []string
		mustKeep  []string
	}{
		{
			name:      "敏感键未闭合双引号与单引号兜底脱敏至行尾且不跨行吞噬",
			input:     "export MY_API_KEY=\"FAKE_UNCLOSED_DOUBLE\nexport MY_TOKEN='FAKE_UNCLOSED_SINGLE\necho safe_next",
			forbidden: []string{"FAKE_UNCLOSED_DOUBLE", "FAKE_UNCLOSED_SINGLE"},
			mustKeep:  []string{"export MY_API_KEY=\"[已脱敏]", "export MY_TOKEN='[已脱敏]", "echo safe_next"},
		},
		{
			name:      "无引号行内敏感赋值含分号口令不截断漏尾",
			input:     "export MY_API_KEY=FAKE_P1;FAKE_P2\nexport MY_TOKEN=FAKE_P3; echo safe_tail\nexport MY_SECRET=FAKE_P4;OTHER_VAR=1",
			forbidden: []string{"FAKE_P1", "FAKE_P2", "FAKE_P3", "FAKE_P4"},
			mustKeep:  []string{"export MY_API_KEY=[已脱敏]", "export MY_TOKEN=[已脱敏]; echo safe_tail", "export MY_SECRET=[已脱敏];OTHER_VAR=1"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, changed := sanitizeBackupString(tc.input)
			if !changed {
				t.Fatalf("REV2-10 应触发脱敏：got=%q", got)
			}
			for _, sec := range tc.forbidden {
				if strings.Contains(got, sec) {
					t.Fatalf("REV2-10 漏脱敏 %q\n输入: %q\n输出: %q", sec, tc.input, got)
				}
			}
			for _, keep := range tc.mustKeep {
				if !strings.Contains(got, keep) {
					t.Fatalf("REV2-10 丢失预期上下文 %q\n输入: %q\n输出: %q", keep, tc.input, got)
				}
			}
			if again, againChanged := sanitizeBackupString(got); againChanged || again != got {
				t.Fatalf("REV2-10 脱敏不幂等：againChanged=%v\n首次: %q\n二次: %q", againChanged, got, again)
			}
		})
	}
}
