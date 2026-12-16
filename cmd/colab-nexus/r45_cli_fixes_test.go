// 本文件提供命令行入口（外部 PostgreSQL 缺 Redis 预警、migrate-v1 属主护栏、cli-login 只读主密钥与 VaultDir 属主护栏）红变绿测试。
package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TestR45P1PostgresWithoutRedisStartupWarning 验证 role=all 配置外部 PostgreSQL 但缺 Redis 时产出中文架构预警。
func TestR45P1PostgresWithoutRedisStartupWarning(t *testing.T) {
	warns := splitRoleWarnings(core.Settings{
		Role:        core.RoleAll,
		DatabaseURL: "postgres://nexus:FAKE-PG-PASS-TEST-ONLY@pg.internal:5432/colab_nexus?sslmode=require",
		RedisURL:    "",
	})
	if len(warns) == 0 {
		t.Fatal("role=all 配置外部 PostgreSQL 但缺失 Redis 时必须输出架构预警")
	}
	joined := strings.Join(warns, "\n")
	if !strings.Contains(joined, "PostgreSQL") || !strings.Contains(joined, "Redis") || !strings.Contains(joined, "[架构预警]") {
		t.Fatalf("外部 PostgreSQL 缺 Redis 预警文案不完整: %s", joined)
	}
}

// TestR45P2MigrateV1OwnershipGuardAndCLILoginReadOnlyMasterKey 验证 migrate-v1 非演练属主拦截与 cli-login 不自动生成 master.key。
func TestR45P2MigrateV1OwnershipGuardAndCLILoginReadOnlyMasterKey(t *testing.T) {
	// 1. migrate-v1 非演练模式必须触发 guardCrossUserWriteOwnership 拦截。
	origEUID := currentEUIDFunc
	origOwner := pathOwnerUIDFunc
	origUser := lookupUserNameFn
	origEnforce := enforceOwnerGuard
	t.Cleanup(func() {
		currentEUIDFunc = origEUID
		pathOwnerUIDFunc = origOwner
		lookupUserNameFn = origUser
		enforceOwnerGuard = origEnforce
	})

	targetDir := t.TempDir()
	vaultDir := filepath.Join(targetDir, "vault")
	if err := os.MkdirAll(vaultDir, 0o700); err != nil {
		t.Fatal(err)
	}
	v1Dir := t.TempDir()
	t.Setenv("COLAB_NEXUS_DATA_DIR", targetDir)
	t.Setenv("COLAB_NEXUS_DB_PATH", filepath.Join(targetDir, "nexus_v2.db"))
	t.Setenv("COLAB_NEXUS_DATABASE_URL", "")
	t.Setenv("COLAB_NEXUS_MASTER_KEY", "")

	enforceOwnerGuard = true
	currentEUIDFunc = func() int { return 0 }
	lookupUserNameFn = func(uid int) string { return "colab-svc" }
	pathOwnerUIDFunc = func(path string) (int, bool, error) {
		if filepath.Clean(path) == filepath.Clean(vaultDir) {
			return 999, true, nil
		}
		return 0, false, nil
	}

	err := runMigrateV1([]string{"--from", v1Dir})
	if err == nil || !strings.Contains(err.Error(), "安全拦截") || !strings.Contains(err.Error(), "migrate-v1") {
		t.Fatalf("migrate-v1 非演练模式在跨用户属主目录上必须被拦截，实际 err=%v", err)
	}

	// 2. resolveCLILoginDefaultProxy 在无环境变量主密钥且 master.key 不存在时必须只读报错，绝不新建目录或写入 master.key。
	enforceOwnerGuard = false
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "cli_login_ro.db")
	store, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	// 写入一条合法密文（用独立密钥加密），再让 resolveCLILoginDefaultProxy 指向缺失 master.key 的全新空目录。
	srcVault := core.NewVaultWithSecret(t.TempDir(), "FAKE-PROXY-ENC-KEY-TEST-ONLY")
	enc, err := srcVault.Encrypt("http://127.0.0.1:18080")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings(key, value_json, updated_at) VALUES('default_proxy_encrypted', ?, ?)`,
		`"`+enc+`"`, core.UTCNowISO(),
	); err != nil {
		t.Fatal(err)
	}

	missingVaultDir := filepath.Join(t.TempDir(), "missing-vault")
	_, proxyErr := resolveCLILoginDefaultProxy(ctx, store, core.Settings{
		VaultDir:     missingVaultDir,
		MasterKeyEnv: "",
	})
	if proxyErr == nil {
		t.Fatal("缺少 master.key 时解密系统默认代理必须返回错误")
	}
	if _, statErr := os.Stat(filepath.Join(missingVaultDir, "master.key")); !os.IsNotExist(statErr) {
		t.Fatalf("resolveCLILoginDefaultProxy 绝不能在缺失目录中自动生成新 master.key，statErr=%v", statErr)
	}
	if _, dirErr := os.Stat(missingVaultDir); !os.IsNotExist(dirErr) {
		t.Fatalf("resolveCLILoginDefaultProxy 绝不能自动创建缺失的保险箱目录，dirErr=%v", dirErr)
	}
}
