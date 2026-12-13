package migratev1

import (
	"database/sql"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"os"
	"path/filepath"
	"testing"
)

func TestAuditMigrationConflicts(t *testing.T) {
	src, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "source.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "dest.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	for _, db := range []*sql.DB{src, dst} {
		if _, err = db.Exec("CREATE TABLE recipes(id TEXT PRIMARY KEY,builtin INTEGER); INSERT INTO recipes VALUES ('fixture',1)"); err != nil {
			t.Fatal(err)
		}
	}
	tx, err := dst.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	report, _, _, err := migrateTable(t.Context(), src, tx, "recipes", []string{"id", "builtin"}, t.TempDir(), nil, nil, false)
	if err != nil || report.PreservedRows != 1 || report.MigratedRows != 0 || report.SourceRows != 1 {
		t.Errorf("受保护配方被记为已写入：%+v %v", report, err)
	}
}
func TestAuditLegacyAccountID(t *testing.T) {
	if _, _, _, err := recoverAccountExternalCredentials(t.TempDir(), "..", "", nil, nil); err == nil {
		t.Error("无法映射为目录名的账号标识未拒绝")
	}
}
func TestAuditMigrationSecretCount(t *testing.T) {
	src, err := sql.Open("sqlite", filepath.Join(t.TempDir(), "source.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	v := core.NewVaultWithSecret(t.TempDir(), "unit-test-only")
	first, err := v.EncryptJSON(map[string]string{"name": "example"})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "vault"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "vault", "account_demo.enc"), []byte(first), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err = src.Exec("CREATE TABLE accounts(id TEXT PRIMARY KEY,credentials_encrypted TEXT)"); err != nil {
		t.Fatal(err)
	}
	if _, err = src.Exec("INSERT INTO accounts VALUES ('demo',?)", first); err != nil {
		t.Fatal(err)
	}
	report, _, _, err := migrateTable(t.Context(), src, nil, "accounts", []string{"id", "credentials_encrypted"}, dir, v, nil, true)
	if err != nil || report.SecretsReencrypted != 1 {
		t.Errorf("单账号字段不应重复计数：%+v %v", report, err)
	}
}
