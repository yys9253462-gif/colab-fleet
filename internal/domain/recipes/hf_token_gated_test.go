package recipes

import (
	"context"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestGatedImageRecipeRequiresHFTokenAndEncryptsOnSave(t *testing.T) {
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
	ctx := context.Background()
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	svc.SetVault(core.NewVaultWithSecret(t.TempDir(), "FAKE-HF-TOKEN-VAULT-TEST-ONLY"))
	nodeID := "node-g4-gated"
	insertTestNode(t, store, nodeID, "G4 旗舰测试卡", "G4-Blackwell-96GB", 96, 236, "live", core.UTCNowISO())

	// 1. 门禁旗舰 recipe 应声明 requires_hf_token=true
	rec, err := svc.GetRecipe(ctx, "model-flux3-image-klein")
	if err != nil {
		t.Fatalf("查询 FLUX.3 配方失败: %v", err)
	}
	if !rec.RequiresHFToken {
		t.Fatal("model-flux3-image-klein 必须声明 RequiresHFToken=true")
	}

	// 2. 导出配方不得误脱敏 gated_access 字段
	exp, err := svc.ExportRecipeTemplate(ctx, "model-flux3-image-klein")
	if err != nil {
		t.Fatalf("导出配方失败: %v", err)
	}
	if exp.WorkflowJSON["gated_access"] != true {
		t.Fatalf("导出工作流的 gated_access 被误改写: %#v", exp.WorkflowJSON["gated_access"])
	}

	// 3. 实时模式无令牌部署门禁模型必须快速报错拦截，不浪费远端执行
	if _, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-flux3-image-klein",
		NodeID:   &nodeID,
	}, "https://panel.example", "admin"); err == nil || !strings.Contains(err.Error(), "门禁") {
		t.Fatalf("无令牌部署门禁模型应立即拦截，实际 err=%v", err)
	}

	// 4. 传入令牌并勾选加密保存：远端脚本拿到令牌，数据库 params_json / logs 不含明文，system_settings 密文可复用
	fakeTok := "hf_FAKE_DEPLOY_ONLY_7788"
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:    "model-flux3-image-klein",
		NodeID:      &nodeID,
		HFToken:     fakeTok,
		SaveHFToken: true,
	}, "https://panel.example", "admin")
	if err != nil {
		t.Fatalf("携带令牌部署门禁旗舰失败: %v", err)
	}
	for _, line := range dep.Logs {
		if strings.Contains(line, fakeTok) {
			t.Fatalf("部署日志泄露令牌明文: %s", line)
		}
	}
	var rawParams, rawLogs string
	if err := store.SQL.QueryRow(`SELECT params_json, logs_json FROM recipe_deployments WHERE id=?`, dep.ID).Scan(&rawParams, &rawLogs); err != nil {
		t.Fatalf("读取部署记录失败: %v", err)
	}
	if strings.Contains(rawParams, fakeTok) || strings.Contains(rawLogs, fakeTok) {
		t.Fatalf("部署库表严禁写入令牌明文")
	}
	executor.mu.Lock()
	lastCmd := ""
	if len(executor.calls) > 0 {
		lastCmd = executor.calls[len(executor.calls)-1]
	}
	executor.mu.Unlock()
	if !strings.Contains(lastCmd, fakeTok) {
		t.Fatal("远端启动脚本未注入本次授权的 HF_TOKEN")
	}

	// 5. 二次复用系统设置加密令牌（不再手动传 req.HFToken）
	_, resolved := svc.resolveHFEnv(ctx, "")
	if resolved != fakeTok {
		t.Fatalf("未能从系统设置加密库还原 HF_TOKEN: got=%q", resolved)
	}
}
