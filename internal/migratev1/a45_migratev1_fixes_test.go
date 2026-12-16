// 本文件针对审计 #1644-2 ~ #1644-6（一代迁移事务回滚、读写错误不吞错、相对路径前缀与大小写碰撞、pool_nodes 空时钟兜底、裸令牌空占位判断）提供红变绿真实行为测试。
package migratev1

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestA45IntegrityFailureRollsBackWithoutAudit 验证 #1644-2 [P1]：
// 正式迁移完整性校验失败时必须原子回滚事务，绝不提交部分数据、绝不写 v1_migration_runs 与状态为 ok 的审计日志。
func TestA45IntegrityFailureRollsBackWithoutAudit(t *testing.T) {
	ctx := context.Background()
	v1Dir := t.TempDir()
	srcDBPath := filepath.Join(v1Dir, "nexus.db")
	srcDB, err := sql.Open("sqlite", srcDBPath)
	if err != nil {
		t.Fatal(err)
	}
	// accounts 正常可迁移（1 行），workbench_snippets 与二代无任何公共列（触发告警且 IntegrityOK=false）。
	if _, err := srcDB.ExecContext(ctx, `
		CREATE TABLE accounts (
			id TEXT PRIMARY KEY, alias TEXT, email TEXT, tier TEXT, role TEXT, status TEXT,
			created_at TEXT, updated_at TEXT
		);
		INSERT INTO accounts VALUES ('acc-rollback-1', '回滚测试号', 'rb@example.invalid', 'pro', 'compute', 'active', '2026-12-10T00:00:00Z', '2026-12-10T00:00:00Z');
		CREATE TABLE workbench_snippets (legacy_only_col TEXT PRIMARY KEY);
		INSERT INTO workbench_snippets VALUES ('orphan-row');
	`); err != nil {
		t.Fatal(err)
	}
	_ = srcDB.Close()

	v2Dir := t.TempDir()
	v2Store, err := db.Open(ctx, filepath.Join(v2Dir, "nexus_v2.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer v2Store.Close()
	v2Vault := core.NewVaultWithSecret(filepath.Join(v2Dir, "vault"), "FAKE-A45-ROLLBACK-KEY-TEST-ONLY")

	rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir, DryRun: false})
	if err == nil {
		t.Fatalf("完整性校验失败时正式迁移必须返回错误并回滚，实际 err=nil rep=%+v", rep)
	}
	if rep == nil || rep.IntegrityOK {
		t.Fatalf("失败返回时应保留非空报告且 IntegrityOK=false，实际 rep=%+v", rep)
	}

	var accCnt, runCnt, auditCnt int
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM accounts`).Scan(&accCnt); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM v1_migration_runs`).Scan(&runCnt); err != nil {
		t.Fatal(err)
	}
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_logs WHERE action = 'migrate_v1'`).Scan(&auditCnt); err != nil {
		t.Fatal(err)
	}
	if accCnt != 0 || runCnt != 0 || auditCnt != 0 {
		t.Fatalf("完整性校验失败后目标库必须完全回滚零落盘，实际 accounts=%d runs=%d audit=%d", accCnt, runCnt, auditCnt)
	}
}

// TestA45ExternalCredentialAndMasterKeyReadErrorsNotSwallowed 验证 #1644-3 [P1]：
// 读取 vault/master.key、vault/account_<id>.enc、keyring.enc、keyring_pass.cfg 遇非 ErrNotExist 读写故障或超长扫描错误时必须中止迁移绝不吞错。
func TestA45ExternalCredentialAndMasterKeyReadErrorsNotSwallowed(t *testing.T) {
	ctx := context.Background()

	t.Run("vault/master.key 非不存在类读取故障必须报错中止", func(t *testing.T) {
		v1Dir := t.TempDir()
		v1Store, err := db.Open(ctx, filepath.Join(v1Dir, "nexus.db"), "")
		if err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()
		// 将 master.key 建为目录，确保全平台（含 Windows）os.ReadFile 均返回非 ErrNotExist 读故障。
		if err := os.MkdirAll(filepath.Join(v1Dir, "vault", "master.key"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := resolveV1MasterKey(v1Dir, ""); err == nil {
			t.Fatal("读取 vault/master.key 遇非 ErrNotExist 故障时严禁静默吞掉并返回空密钥")
		}
	})

	t.Run("vault/account_<id>.enc 非不存在类读取故障必须报错中止", func(t *testing.T) {
		v1Dir, _, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, created_at, updated_at)
			 VALUES ('acc-verr', 'VErr', 'verr@example.invalid', 'pro', 'compute', 'active', ?, ?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()
		if err := os.MkdirAll(filepath.Join(v1Dir, "vault", "account_acc-verr.enc"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir, DryRun: true}); err == nil {
			t.Fatal("读取 vault/account_<id>.enc 遇读写故障时必须报错中止迁移，严禁静默丢失凭据")
		}
	})

	t.Run("keyring.enc 非不存在类读取故障必须报错中止", func(t *testing.T) {
		v1Dir, _, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, created_at, updated_at)
			 VALUES ('acc-kerr', 'KErr', 'kerr@example.invalid', 'pro', 'compute', 'active', ?, ?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()
		if err := os.MkdirAll(filepath.Join(v1Dir, "cli_profiles", "acc-kerr", "keyring.enc"), 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir, DryRun: true}); err == nil {
			t.Fatal("读取 keyring.enc 遇读写故障时必须报错中止迁移，严禁静默丢失凭据")
		}
	})

	t.Run("keyring_pass.cfg 读目录故障与超 1MB 行 scanner.Err 必须报错中止", func(t *testing.T) {
		// 1) 目录读故障
		v1Dir, _, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, created_at, updated_at)
			 VALUES ('acc-inierr', 'INIErr', 'ini@example.invalid', 'pro', 'compute', 'active', ?, ?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()
		cfgAsDir := filepath.Join(v1Dir, "cli_profiles", "acc-inierr", ".local", "share", "python_keyring", "keyring_pass.cfg")
		if err := os.MkdirAll(cfgAsDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir, DryRun: true}); err == nil {
			t.Fatal("读取 keyring_pass.cfg 遇非 ErrNotExist 读写故障时必须报错中止迁移")
		}

		// 2) 超 1MB 单行触发 bufio.ErrTooLong
		v1Dir2, _, v1Store2, v2Store2, v2Vault2 := setupR29V1Base(t)
		if _, err := v1Store2.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, created_at, updated_at)
			 VALUES ('acc-long', 'Long', 'long@example.invalid', 'pro', 'compute', 'active', ?, ?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store2.Close()
		krDir := filepath.Join(v1Dir2, "cli_profiles", "acc-long", ".local", "share", "python_keyring")
		if err := os.MkdirAll(krDir, 0o700); err != nil {
			t.Fatal(err)
		}
		oversized := "[google-colab-cli]\noauth_token = " + strings.Repeat("A", 1100*1024) + "\n"
		if err := os.WriteFile(filepath.Join(krDir, "keyring_pass.cfg"), []byte(oversized), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Run(ctx, v2Store2, v2Vault2, Options{SourceDataDir: v1Dir2, DryRun: true}); err == nil {
			t.Fatal("keyring_pass.cfg 超出扫描缓冲触发 scanner.Err() 时必须报错中止，严禁静默截断丢失凭据")
		}
	})
}

// TestA45ProfileDirPrefixAndCaseInsensitiveCollision 验证 #1644-4 [P1]：
// 1）相对路径 ./cli_profiles/acc-1 与 .\cli_profiles\acc-1 不得拼重前缀导致凭据漏读；
// 2）相对路径含冒号（如 C:acc-1）必须拒绝；
// 3）大小写不敏感文件系统下仅大小写不同的账号路径映射同一物理实体时必须阻断防跨账号串号。
func TestA45ProfileDirPrefixAndCaseInsensitiveCollision(t *testing.T) {
	ctx := context.Background()

	t.Run("相对路径 ./cli_profiles 与反斜杠前缀不再拼重且拒绝盘符相对路径", func(t *testing.T) {
		srcDir := t.TempDir()
		want := filepath.Join(srcDir, "cli_profiles", "acc-1")
		for _, raw := range []string{"./cli_profiles/acc-1", `.\cli_profiles\acc-1`, "cli_profiles/acc-1"} {
			got, err := resolveAccountProfileDir(srcDir, "acc-1", raw)
			if err != nil {
				t.Fatalf("合法相对路径 %q 解析失败: %v", raw, err)
			}
			if got != want {
				t.Fatalf("相对路径 %q 发生前缀拼重：got=%q want=%q", raw, got, want)
			}
		}
		// 视窗盘符相对路径（含冒号但不以 :/ 绝对路径形式出现）必须被拒绝。
		for _, bad := range []string{"C:acc-1", "D:cli_profiles/acc-1", "sub:dir/acc-1"} {
			if got, err := resolveAccountProfileDir(srcDir, "acc-1", bad); err == nil {
				t.Fatalf("相对路径含冒号 %q 应被拒绝，实际返回 %q", bad, got)
			}
		}
	})

	t.Run("端到端迁移读取 ./cli_profiles/acc-dot 真实凭据", func(t *testing.T) {
		v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, created_at, updated_at)
			 VALUES ('acc-dot', 'Dot', 'dot@example.invalid', 'pro', 'compute', 'active', './cli_profiles/acc-dot', ?, ?)`,
			now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()
		profDir := filepath.Join(v1Dir, "cli_profiles", "acc-dot")
		if err := os.MkdirAll(profDir, 0o700); err != nil {
			t.Fatal(err)
		}
		enc, _ := v1Vault.EncryptFernet(`{"google-colab-cli\u001foauth_token":"{\"refresh_token\":\"FAKE-DOT-REL-TOKEN\"}"}`)
		if err := os.WriteFile(filepath.Join(profDir, "keyring.enc"), []byte(enc+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
		if err != nil || !rep.IntegrityOK || rep.KeyringTokensRecovered != 1 {
			t.Fatalf("迁移 ./cli_profiles/acc-dot 应成功恢复凭据: rep=%+v err=%v", rep, err)
		}
	})

	t.Run("大小写不敏感文件系统上 Acc-1 与 acc-1 指向同一实体必须拦截防串号", func(t *testing.T) {
		probeDir := t.TempDir()
		probeLower := filepath.Join(probeDir, "case_probe")
		if err := os.WriteFile(probeLower, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		i1, err1 := os.Stat(probeLower)
		i2, err2 := os.Stat(filepath.Join(probeDir, "CASE_PROBE"))
		if err1 != nil || err2 != nil || !os.SameFile(i1, i2) {
			if runtime.GOOS == "windows" {
				t.Fatal("Windows 测试目录预期为大小写不敏感文件系统")
			}
			t.Skip("当前测试文件系统区分大小写，跳过大小写碰撞用例")
		}

		// 1) 隔离目录大小写碰撞
		v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, cli_profile_dir, created_at, updated_at)
			 VALUES ('acc-a', 'A', 'a@example.invalid', 'pro', 'compute', 'active', 'ProfileA', ?, ?),
			        ('acc-b', 'B', 'b@example.invalid', 'pro', 'compute', 'active', 'profilea', ?, ?)`,
			now, now, now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()
		sharedDir := filepath.Join(v1Dir, "cli_profiles", "ProfileA")
		_ = os.MkdirAll(sharedDir, 0o700)
		enc, _ := v1Vault.EncryptFernet(`{"google-colab-cli\u001foauth_token":"{\"refresh_token\":\"FAKE-CASE-COLLIDE\"}"}`)
		_ = os.WriteFile(filepath.Join(sharedDir, "keyring.enc"), []byte(enc+"\n"), 0o600)
		if _, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir}); err == nil {
			t.Fatal("大小写不敏感文件系统下 ProfileA 与 profilea 指向同一隔离目录，必须报错阻断串号")
		}

		// 2) 独立保险箱文件大小写碰撞
		v1Dir2, v1Vault2, v1Store2, v2Store2, v2Vault2 := setupR29V1Base(t)
		if _, err := v1Store2.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, created_at, updated_at)
			 VALUES ('Acc-1', 'Upper', 'u@example.invalid', 'pro', 'compute', 'active', ?, ?),
			        ('acc-1', 'Lower', 'l@example.invalid', 'pro', 'compute', 'active', ?, ?)`,
			now, now, now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store2.Close()
		vEnc, _ := v1Vault2.EncryptFernet(`{"refresh_token":"FAKE-VAULT-CASE-COLLIDE"}`)
		_ = os.WriteFile(filepath.Join(v1Dir2, "vault", "account_acc-1.enc"), []byte(vEnc+"\n"), 0o600)
		if _, err := Run(ctx, v2Store2, v2Vault2, Options{SourceDataDir: v1Dir2}); err == nil {
			t.Fatal("大小写不敏感文件系统下 Acc-1 与 acc-1 命中同一保险箱文件，必须报错阻断串号")
		}
	})
}

// TestA45PoolNodesNullClockCoalesce 验证 #1644-5 [P2]：
// 一代 pool_nodes 源表 created_at/updated_at 含 NULL 时，正式迁移与演练均需兜底为空串并成功落库。
func TestA45PoolNodesNullClockCoalesce(t *testing.T) {
	ctx := context.Background()
	v1Dir := t.TempDir()
	srcDB, err := sql.Open("sqlite", filepath.Join(v1Dir, "nexus.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srcDB.ExecContext(ctx, `
		CREATE TABLE pool_nodes (
			id TEXT PRIMARY KEY, name TEXT, gpu_type TEXT, status TEXT,
			last_heartbeat_at TEXT, created_at TEXT, updated_at TEXT
		);
		INSERT INTO pool_nodes (id, name, gpu_type, status, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-null-clock', '空时钟旧卡', 'T4', 'stopped', '', NULL, NULL);
	`); err != nil {
		t.Fatal(err)
	}
	_ = srcDB.Close()

	v2Dir := t.TempDir()
	v2Store, err := db.Open(ctx, filepath.Join(v2Dir, "nexus_v2.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer v2Store.Close()
	v2Vault := core.NewVaultWithSecret(filepath.Join(v2Dir, "vault"), "FAKE-A45-POOL-NULL-CLOCK")

	rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir, DryRun: false})
	if err != nil || !rep.IntegrityOK {
		t.Fatalf("源表 pool_nodes 时钟列含 NULL 时正式迁移应兜底空串并成功，实际 rep=%+v err=%v", rep, err)
	}
	var createdAt, updatedAt string
	if err := v2Store.SQL.QueryRowContext(ctx, `SELECT created_at, updated_at FROM pool_nodes WHERE id='node-null-clock'`).Scan(&createdAt, &updatedAt); err != nil {
		t.Fatal(err)
	}
	if createdAt != "" || updatedAt != "" {
		t.Fatalf("NULL 时钟列应兜底为空串，实际 created_at=%q updated_at=%q", createdAt, updatedAt)
	}
}

// TestA45RawKeyringTokenBackfillHandlesEmptyPlaceholders 验证 #1644-6 [P2]：
// 1）库内仅含空字符串占位 refresh_token/access_token 时，裸钥匙串令牌必须补填 oauth_token_raw 并正确计数；
// 2）库内已有有效非空 refresh_token 时，裸钥匙串令牌不得覆写也不得虚增 KeyringTokensRecovered。
func TestA45RawKeyringTokenBackfillHandlesEmptyPlaceholders(t *testing.T) {
	ctx := context.Background()

	t.Run("空占位字段必须接受裸令牌补缺", func(t *testing.T) {
		v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		emptyPlaceholderCipher, err := v1Vault.EncryptFernet(`{"refresh_token":"","access_token":"   "}`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, created_at, updated_at)
			 VALUES ('acc-empty-ph', 'EmptyPH', 'ph@example.invalid', 'pro', 'compute', 'active', ?, ?, ?)`,
			emptyPlaceholderCipher, now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()

		krDir := filepath.Join(v1Dir, "cli_profiles", "acc-empty-ph", ".local", "share", "python_keyring")
		if err := os.MkdirAll(krDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(krDir, "keyring_pass.cfg"), []byte("[google-colab-cli]\noauth_token = FAKE-RAW-BARE-TOKEN-0000\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
		if err != nil || !rep.IntegrityOK {
			t.Fatalf("迁移失败: rep=%+v err=%v", rep, err)
		}
		if rep.KeyringTokensRecovered != 1 {
			t.Fatalf("应恢复 1 条裸令牌，实际 KeyringTokensRecovered=%d", rep.KeyringTokensRecovered)
		}
		var gotCipher string
		if err := v2Store.SQL.QueryRowContext(ctx, `SELECT credentials_encrypted FROM accounts WHERE id='acc-empty-ph'`).Scan(&gotCipher); err != nil {
			t.Fatal(err)
		}
		var got map[string]any
		if err := v2Vault.DecryptJSON(gotCipher, &got); err != nil {
			t.Fatal(err)
		}
		if got["oauth_token_raw"] != "FAKE-RAW-BARE-TOKEN-0000" {
			t.Fatalf("空占位字段吞掉了裸钥匙串令牌，未写入 oauth_token_raw：got=%+v", got)
		}
	})

	t.Run("已有有效非空令牌时裸钥匙串不得虚增恢复计数", func(t *testing.T) {
		v1Dir, v1Vault, v1Store, v2Store, v2Vault := setupR29V1Base(t)
		now := core.UTCNowISO()
		validCipher, err := v1Vault.EncryptFernet(`{"refresh_token":"FAKE-EXISTING-VALID-REFRESH"}`)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := v1Store.SQL.ExecContext(ctx,
			`INSERT INTO accounts (id, alias, email, tier, role, status, credentials_encrypted, created_at, updated_at)
			 VALUES ('acc-valid-tok', 'ValidTok', 'vt@example.invalid', 'pro', 'compute', 'active', ?, ?, ?)`,
			validCipher, now, now,
		); err != nil {
			t.Fatal(err)
		}
		_ = v1Store.Close()

		krDir := filepath.Join(v1Dir, "cli_profiles", "acc-valid-tok", ".local", "share", "python_keyring")
		if err := os.MkdirAll(krDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(krDir, "keyring_pass.cfg"), []byte("[google-colab-cli]\noauth_token = FAKE-IGNORED-BARE-TOKEN\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		rep, err := Run(ctx, v2Store, v2Vault, Options{SourceDataDir: v1Dir})
		if err != nil || !rep.IntegrityOK {
			t.Fatalf("迁移失败: rep=%+v err=%v", rep, err)
		}
		if rep.KeyringTokensRecovered != 0 {
			t.Fatalf("库内已有有效令牌且裸令牌未写入时不应虚增 KeyringTokensRecovered，实际 %d", rep.KeyringTokensRecovered)
		}
	})
}
