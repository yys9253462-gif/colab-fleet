// 本文件验证网关密钥回显前校验明文哈希：密文被替换为同一主密钥下的其他凭据时不回显明文。
package gateway

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR9RevealRejectsCiphertextNotMatchingKeyHash(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "r9.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	vault := core.NewVaultWithSecret(filepath.Join(tmp, "vault"), "FAKE-R9-VAULT-KEY-TEST-ONLY")
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithVault(vault))

	realKey := "sk-nexus-r9-real-key-test-only"
	goodEnc, _ := vault.Encrypt(realKey)
	swappedEnc, _ := vault.Encrypt("FAKE-OTHER-CREDENTIAL-TEST-ONLY")
	now := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO gateway_keys (id, name, key_hash, key_prefix, key_encrypted, scopes_json, allowed_models_json, rate_limit_rpm, enabled, created_at) VALUES
		('gwk-good', 'good', ?, 'sk-nexus-r9', ?, '["chat"]', '[]', 60, 1, ?),
		('gwk-swap', 'swap', ?, 'sk-nexus-r9', ?, '["chat"]', '[]', 60, 1, ?)`,
		core.HashToken(realKey), goodEnc, now, core.HashToken("sk-nexus-r9-another"), swappedEnc, now); err != nil {
		t.Fatal(err)
	}
	keys, err := svc.ListKeys(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, k := range keys {
		got[k.ID] = k.RawKey
	}
	if got["gwk-good"] != realKey {
		t.Fatalf("哈希一致的密钥应正常回显，实际 %q", got["gwk-good"])
	}
	if got["gwk-swap"] != "" {
		t.Fatalf("被替换的密文不得回显明文，实际 %q", got["gwk-swap"])
	}
}
