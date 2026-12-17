package accounts

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M1502ResolveCLIEnvironmentProxyReadOnly 验证 S55-P1-20（M15-02）：
// 终端 cli-login 按环境编号解析有效出口代理时，必须与网页侧一致：
// 定向重授权与已注册原生 CLI 环境优先只读解密并校验目标账号 accounts.proxy_encrypted，
// 仅当目标账号未配专属代理或为新账号环境时才回退系统默认出口代理；
// 任一解密、主密钥缺失、目标账号不存在或格式异常均须显式报错阻断直连谷歌，且绝不自动建目录或生成 master.key。
func TestS55M1502ResolveCLIEnvironmentProxyReadOnly(t *testing.T) {
	ctx := t.Context()
	svc, store, vault, _ := newTestEnv(t, core.ModeLive)
	// 将测试主密钥写入独立只读保险箱文件，真实覆盖 cli-login 从磁盘只读加载 master.key 的生产路径。
	vaultDir := filepath.Join(t.TempDir(), "vault")
	if err := os.MkdirAll(vaultDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(vaultDir, "master.key"), []byte("FAKE-MASTER-KEY-TEST-ONLY-1234567890\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	settings := svc.settings
	settings.VaultDir = vaultDir
	settings.MasterKeyEnv = ""

	// 配置全局系统默认出口代理。
	defaultProxy := "http://198.51.100.99:9090"
	defaultEnc, err := vault.Encrypt(defaultProxy)
	if err != nil {
		t.Fatal(err)
	}
	setSystemDefaultProxy := func(rawJSON string) {
		t.Helper()
		if rawJSON == "" {
			if _, execErr := store.SQL.ExecContext(ctx, `DELETE FROM system_settings WHERE key='default_proxy_encrypted'`); execErr != nil {
				t.Fatal(execErr)
			}
			return
		}
		if _, execErr := store.SQL.ExecContext(ctx,
			`INSERT INTO system_settings(key,value_json,updated_at) VALUES('default_proxy_encrypted',?,?)
			 ON CONFLICT(key) DO UPDATE SET value_json=excluded.value_json, updated_at=excluded.updated_at`,
			rawJSON, formatISOUTC(svc.now()),
		); execErr != nil {
			t.Fatal(execErr)
		}
	}

	// 准备三个账号：带专属代理账号、未配专属代理账号、专属代理损坏账号。
	accProxy1 := "http://198.51.100.10:8080"
	accWithProxy, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "m1502-with-proxy", Email: "m1502-with@example.invalid",
		Role: "compute", Tier: "pro", ProxyURL: &accProxy1,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	accNoProxy, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "m1502-no-proxy", Email: "m1502-no@example.invalid",
		Role: "compute", Tier: "pro",
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	accProxy2 := "http://198.51.100.20:8080"
	accBadProxy, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "m1502-bad-proxy", Email: "m1502-bad@example.invalid",
		Role: "compute", Tier: "pro", ProxyURL: &accProxy2,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE accounts SET proxy_encrypted='corrupted-cipher-text' WHERE id=?`, accBadProxy.ID); err != nil {
		t.Fatal(err)
	}

	insertEnv := func(id, alias, status, accountID string) {
		t.Helper()
		var accArg any
		if accountID != "" {
			accArg = accountID
		}
		if _, execErr := store.SQL.ExecContext(ctx, `
			INSERT INTO cli_account_environments(id, alias, expires_at, result_status, account_id)
			VALUES(?, ?, ?, ?, ?)`,
			id, alias, formatISOUTC(svc.now().Add(30*60*1e9)), status, accArg,
		); execErr != nil {
			t.Fatal(execErr)
		}
	}
	envReauthProxy := "cli-11111111111111111111111111111111"
	envRegProxy := "cli-22222222222222222222222222222222"
	envReauthNoProxy := "cli-33333333333333333333333333333333"
	envNewAccount := "cli-44444444444444444444444444444444"
	envBadProxy := "cli-55555555555555555555555555555555"
	envMissing := "cli-66666666666666666666666666666666"
	insertEnv(envReauthProxy, "重授权专属", "pending", accWithProxy.ID)
	insertEnv(envRegProxy, "已注册专属", "registered", accWithProxy.ID)
	insertEnv(envReauthNoProxy, "重授权回退", "pending", accNoProxy.ID)
	insertEnv(envNewAccount, "新账号环境", "pending", "")
	insertEnv(envBadProxy, "损坏专属代理", "pending", accBadProxy.ID)

	t.Run("定向重授权优先使用目标账号专属代理而非系统默认代理", func(t *testing.T) {
		setSystemDefaultProxy(`"` + defaultEnc + `"`)
		got, err := ResolveCLIEnvironmentProxyReadOnly(ctx, store, settings, envReauthProxy)
		if err != nil {
			t.Fatalf("解析定向重授权专属代理失败：%v", err)
		}
		if got != "http://198.51.100.10:8080" {
			t.Fatalf("期望优先使用账号专属代理 http://198.51.100.10:8080，实际 %q", got)
		}
	})

	t.Run("已注册原生环境在无系统默认代理时仍命中账号专属代理严防直连", func(t *testing.T) {
		setSystemDefaultProxy("")
		got, err := ResolveCLIEnvironmentProxyReadOnly(ctx, store, settings, envRegProxy)
		if err != nil {
			t.Fatalf("解析已注册原生环境专属代理失败：%v", err)
		}
		if got != "http://198.51.100.10:8080" {
			t.Fatalf("期望命中账号专属代理，实际 %q（存在直连泄漏风险）", got)
		}
	})

	t.Run("账号专属代理损坏时立即报错阻断绝不回退系统默认代理或直连", func(t *testing.T) {
		setSystemDefaultProxy(`"` + defaultEnc + `"`)
		got, err := ResolveCLIEnvironmentProxyReadOnly(ctx, store, settings, envBadProxy)
		if err == nil || got != "" {
			t.Fatalf("专属代理损坏时必须报错阻断直连，实际 got=%q err=%v", got, err)
		}
		if !strings.Contains(err.Error(), "已拒绝直连") {
			t.Fatalf("错误信息应明确提示已拒绝直连谷歌，实际：%v", err)
		}
	})

	t.Run("目标账号未配专属代理及新账号环境正确回退系统默认代理", func(t *testing.T) {
		setSystemDefaultProxy(`"` + defaultEnc + `"`)
		gotReauth, err := ResolveCLIEnvironmentProxyReadOnly(ctx, store, settings, envReauthNoProxy)
		if err != nil || gotReauth != defaultProxy {
			t.Fatalf("未配专属代理的定向重授权应回退系统默认代理，实际 got=%q err=%v", gotReauth, err)
		}
		gotNew, err := ResolveCLIEnvironmentProxyReadOnly(ctx, store, settings, envNewAccount)
		if err != nil || gotNew != defaultProxy {
			t.Fatalf("新账号环境应使用系统默认代理，实际 got=%q err=%v", gotNew, err)
		}
	})

	t.Run("环境不存在时报错阻断绝不退回系统默认代理", func(t *testing.T) {
		setSystemDefaultProxy(`"` + defaultEnc + `"`)
		got, err := ResolveCLIEnvironmentProxyReadOnly(ctx, store, settings, envMissing)
		if !errors.Is(err, ErrNotFound) || got != "" {
			t.Fatalf("不存在的登录环境应返回 ErrNotFound 阻断，实际 got=%q err=%v", got, err)
		}
	})

	t.Run("只读打开主密钥缺失时报错阻断且绝不自动建目录或生成master.key", func(t *testing.T) {
		setSystemDefaultProxy("")
		missingVaultDir := filepath.Join(t.TempDir(), "nonexistent-vault-dir")
		roSettings := settings
		roSettings.MasterKeyEnv = ""
		roSettings.VaultDir = missingVaultDir
		got, err := ResolveCLIEnvironmentProxyReadOnly(ctx, store, roSettings, envReauthProxy)
		if err == nil || got != "" {
			t.Fatalf("主密钥缺失时应报错阻断直连，实际 got=%q err=%v", got, err)
		}
		if _, statErr := os.Stat(missingVaultDir); !os.IsNotExist(statErr) {
			t.Fatalf("只读解析绝不能自动创建缺失的保险箱目录，statErr=%v", statErr)
		}
	})
}

// TestS55M1505RegisteredCLITerminalRefreshEmailCheckAndStateRecovery 验证 S55-P2-35（M15-05）：
// 已注册原生 CLI 环境通过终端原地刷新时，必须在隔离临时目录核对登录后邮箱：
//  1. 误登他号邮箱时返回 ErrConflict 且原凭据目录零污染、数据库状态不变；
//  2. 邮箱一致时原子替换凭据目录、恢复 status='expired'->'active'、清空 last_error 与 colab_entitlements、
//     同步推进 sync_revision/sync_applied_revision 并原子写入 9 位纳秒 account.reauthorize 审计。
func TestS55M1505RegisteredCLITerminalRefreshEmailCheckAndStateRecovery(t *testing.T) {
	ctx := t.Context()
	svc, store, _, _ := newTestEnv(t, core.ModeLive)
	nowISO := formatISOUTC(svc.now())

	acc, err := svc.CreateAccount(ctx, AccountCreateInput{
		Alias: "m1505-native", Email: "m1505-owner@example.invalid",
		Role: "compute", Tier: "pro", CUBalance: 100,
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	envID := "cli-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	pendingEnvID := "cli-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO cli_account_environments(id, alias, expires_at, result_status, account_id, balance_synced)
		VALUES(?, 'm1505-native', ?, 'registered', ?, 1),
		      (?, 'm1505-pending', ?, 'pending', NULL, 0)`,
		envID, formatISOUTC(svc.now().Add(30*60*1e9)), acc.ID,
		pendingEnvID, formatISOUTC(svc.now().Add(30*60*1e9)),
	); err != nil {
		t.Fatal(err)
	}
	// 将账号设为已绑定原生 CLI 环境且处于过期错误态，带旧权益缓存与版本号 2。
	if _, err := store.SQL.ExecContext(ctx, `
		UPDATE accounts
		SET cli_profile_dir=?, status='expired', last_error='refresh token revoked',
		    colab_entitlements='{"hardware_status":"ok"}', sync_revision=2, sync_applied_revision=2, updated_at=?
		WHERE id=?`,
		envID, nowISO, acc.ID,
	); err != nil {
		t.Fatal(err)
	}

	if err := os.MkdirAll(filepath.Join(svc.settings.DataDir, "cli_profiles", envID), 0o700); err != nil {
		t.Fatal(err)
	}
	dir, err := checkedCLIProfile(svc.settings.DataDir, envID)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "config"), 0o700); err != nil {
		t.Fatal(err)
	}
	origCredPath := filepath.Join(dir, "config", "credentials.json")
	if err := os.WriteFile(origCredPath, []byte(`{"token":"OLD-VALID-CRED"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	// 1. InspectCLIProfileLoginTarget 准确区分已注册原生环境与普通待登录环境。
	pendingTarget, err := InspectCLIProfileLoginTarget(ctx, store, pendingEnvID)
	if err != nil || pendingTarget.Registered {
		t.Fatalf("pending 环境不应识别为已注册刷新目标：target=%+v err=%v", pendingTarget, err)
	}
	regTarget, err := InspectCLIProfileLoginTarget(ctx, store, envID)
	if err != nil || !regTarget.Registered || regTarget.AccountID != acc.ID || regTarget.Email != "m1505-owner@example.invalid" {
		t.Fatalf("已注册原生环境识别异常：target=%+v err=%v", regTarget, err)
	}

	// 2. 误登他号邮箱：隔离目录核验拒绝、原凭据目录零污染、账号仍保持 expired 且不写重授权审计。
	badStaging, cleanupBad, err := PrepareRegisteredCLIRefreshStaging(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(badStaging, "config"), 0o700); err != nil {
		cleanupBad()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(badStaging, "config", "credentials.json"), []byte(`{"token":"WRONG-ACCOUNT-CRED"}`), 0o600); err != nil {
		cleanupBad()
		t.Fatal(err)
	}
	_, badErr := FinalizeRegisteredCLIRefresh(ctx, store, dir, badStaging, envID, "wrong-other@example.invalid")
	cleanupBad()
	if !errors.Is(badErr, ErrConflict) {
		t.Fatalf("误登他号邮箱应返回 ErrConflict，实际：%v", badErr)
	}
	rawOrig, err := os.ReadFile(origCredPath)
	if err != nil || string(rawOrig) != `{"token":"OLD-VALID-CRED"}` {
		t.Fatalf("误登他号后原凭据目录被污染：raw=%q err=%v", string(rawOrig), err)
	}
	var stAfterBad string
	if err := store.Reader().QueryRowContext(ctx, `SELECT status FROM accounts WHERE id=?`, acc.ID).Scan(&stAfterBad); err != nil || stAfterBad != "expired" {
		t.Fatalf("误登他号不应修改账号状态：status=%q err=%v", stAfterBad, err)
	}

	// 3. 正确邮箱原地刷新：原子替换凭据、恢复 active、清空 last_error 与权益缓存、同步推进版本号并写入 9 位纳秒重授权审计。
	okStaging, cleanupOK, err := PrepareRegisteredCLIRefreshStaging(dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(okStaging, "config"), 0o700); err != nil {
		cleanupOK()
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(okStaging, "config", "credentials.json"), []byte(`{"token":"NEW-REFRESHED-CRED"}`), 0o600); err != nil {
		cleanupOK()
		t.Fatal(err)
	}
	alias, err := FinalizeRegisteredCLIRefresh(ctx, store, dir, okStaging, envID, "M1505-Owner@Example.Invalid")
	cleanupOK()
	if err != nil {
		t.Fatalf("正确邮箱终端原地刷新失败：%v", err)
	}
	if alias != "m1505-native" {
		t.Fatalf("返回别名不符：got=%q want=m1505-native", alias)
	}
	rawNew, err := os.ReadFile(origCredPath)
	if err != nil || string(rawNew) != `{"token":"NEW-REFRESHED-CRED"}` {
		t.Fatalf("原凭据目录未原子替换为新凭据：raw=%q err=%v", string(rawNew), err)
	}
	var status, rights string
	var lastErr *string
	var rev, appliedRev int64
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT status, last_error, colab_entitlements, sync_revision, sync_applied_revision FROM accounts WHERE id=?`,
		acc.ID,
	).Scan(&status, &lastErr, &rights, &rev, &appliedRev); err != nil {
		t.Fatal(err)
	}
	if status != "active" || lastErr != nil || rights != "{}" || rev != 3 || appliedRev != 3 {
		t.Fatalf("原地刷新后账号状态未完整恢复：status=%q lastErr=%v rights=%q rev=%d appliedRev=%d",
			status, lastErr, rights, rev, appliedRev)
	}
	var auditCreatedAt string
	if err := store.Reader().QueryRowContext(ctx,
		`SELECT created_at FROM audit_logs WHERE resource=? AND action='account.reauthorize' AND status='ok'`,
		acc.ID,
	).Scan(&auditCreatedAt); err != nil {
		t.Fatalf("终端原地刷新未写入 account.reauthorize 审计：%v", err)
	}
	if !strings.HasSuffix(auditCreatedAt, "Z") || len(auditCreatedAt) != len("2006-01-02T15:04:05.000000000Z") {
		t.Fatalf("重授权审计时间应为固定 9 位小数 UTC 格式，实际：%q", auditCreatedAt)
	}
}
