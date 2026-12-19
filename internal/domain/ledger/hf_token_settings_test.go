package ledger

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestHFTokenEncryptedSettingsMaskAndBackupExclusion(t *testing.T) {
	t.Setenv("HF_TOKEN", "")
	t.Setenv("HUGGING_FACE_HUB_TOKEN", "")
	env := newLedgerTestEnv(t)
	ctx := context.Background()

	// 1. 初始未配置
	st0, err := env.svc.GetSettings(ctx)
	if err != nil {
		t.Fatalf("读取初始设置失败: %v", err)
	}
	if st0.HasHFToken || st0.HFTokenMasked != "" || st0.HasEnvHFToken {
		t.Fatalf("初始不应存在令牌: %+v", st0)
	}

	// 2. 注入非法壳层字符必须拦截
	bad := "hf_FAKE_TEST;rm -rf /"
	if _, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{HFToken: &bad}, "test"); err == nil {
		t.Fatal("含非法壳层元字符的令牌未被拦截")
	}

	// 3. 保存加密令牌：仅回显掩码，库内不含明文，脱敏备份不泄露明文与密文
	fakeTok := "hf_FAKE_TEST_TOKEN_ONLY_ABCD"
	st1, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{HFToken: &fakeTok}, "test")
	if err != nil {
		t.Fatalf("保存加密令牌失败: %v", err)
	}
	if !st1.HasHFToken || st1.HFTokenMasked != "hf_****ABCD" || strings.Contains(st1.HFTokenMasked, fakeTok) {
		t.Fatalf("脱敏掩码异常: has=%v masked=%q", st1.HasHFToken, st1.HFTokenMasked)
	}
	var rawDB string
	if err := env.store.SQL.QueryRow(`SELECT value_json FROM system_settings WHERE key='hf_token_encrypted'`).Scan(&rawDB); err != nil {
		t.Fatalf("查询加密键失败: %v", err)
	}
	if strings.Contains(rawDB, fakeTok) {
		t.Fatalf("数据库严禁存储令牌明文: %s", rawDB)
	}
	snap, err := env.svc.ExportBackup(ctx, "test")
	if err != nil {
		t.Fatalf("导出脱敏备份失败: %v", err)
	}
	rawSnapBytes, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("序列化备份快照失败: %v", err)
	}
	rawSnap := string(rawSnapBytes)
	if strings.Contains(rawSnap, fakeTok) || strings.Contains(rawSnap, rawDB) {
		t.Fatalf("脱敏备份快照意外泄露令牌明文或密文: %s", rawSnap)
	}
	if snap.Settings == nil || !snap.Settings.HasHFToken || snap.Settings.HFTokenMasked != "hf_****ABCD" {
		t.Fatalf("脱敏备份应记录不可逆掩码以便跨机恢复提醒: %+v", snap.Settings)
	}

	// 4. 传空串清空令牌
	empty := ""
	st2, err := env.svc.UpdateSettings(ctx, UpdateSettingsRequest{HFToken: &empty}, "test")
	if err != nil {
		t.Fatalf("清空令牌失败: %v", err)
	}
	if st2.HasHFToken || st2.HFTokenMasked != "" {
		t.Fatalf("清空后应无令牌: %+v", st2)
	}
}
