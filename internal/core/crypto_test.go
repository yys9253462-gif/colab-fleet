package core

import (
	"strings"
	"testing"
)

func TestPasswordHashAndVerify(t *testing.T) {
	hashHex, salt, err := HashPassword("Nexus-Fake-Pass-2026!", "")
	if err != nil {
		t.Fatalf("生成口令哈希失败: %v", err)
	}
	if len(salt) != 32 || len(hashHex) != 64 {
		t.Fatalf("盐值或摘要长度异常: salt=%d hash=%d", len(salt), len(hashHex))
	}
	if !VerifyPassword("Nexus-Fake-Pass-2026!", hashHex, salt) {
		t.Fatal("正确口令校验未通过")
	}
	if VerifyPassword("Wrong-Fake-Pass-2026!", hashHex, salt) {
		t.Fatal("错误口令不应校验通过")
	}
}

func TestVaultGCMAndFernetRoundTripAndTamperDetection(t *testing.T) {
	v := NewVaultWithSecret(t.TempDir(), "FAKE-MASTER-KEY-TEST-ONLY-0001")
	plain := `{"refresh_token":"FAKE-REFRESH-TOKEN-TEST-ONLY","email":"demo@example.com"}`

	// 1. 二代 AES-256-GCM 加解密闭环
	gcmCipher, err := v.Encrypt(plain)
	if err != nil {
		t.Fatalf("AES-256-GCM 加密失败: %v", err)
	}
	if !strings.HasPrefix(gcmCipher, "v2gcm:") {
		t.Fatalf("二代密文缺少 v2gcm 前缀: %s", gcmCipher)
	}
	gotGCM, err := v.Decrypt(gcmCipher)
	if err != nil || gotGCM != plain {
		t.Fatalf("AES-256-GCM 解密不匹配: got=%q err=%v", gotGCM, err)
	}

	// 2. 一代 Fernet 兼容加解密闭环
	fernetCipher, err := v.EncryptFernet(plain)
	if err != nil {
		t.Fatalf("Fernet 加密失败: %v", err)
	}
	gotFernet, err := v.Decrypt(fernetCipher)
	if err != nil || gotFernet != plain {
		t.Fatalf("Fernet 兼容解密不匹配: got=%q err=%v", gotFernet, err)
	}

	// 3. 反向破坏验证：错误主密钥必须拦截
	wrongVault := NewVaultWithSecret(t.TempDir(), "FAKE-WRONG-KEY-TEST-ONLY-9999")
	if _, err := wrongVault.Decrypt(gcmCipher); err == nil {
		t.Fatal("错误主密钥解密二代密文必须报错")
	}
	if _, err := wrongVault.Decrypt(fernetCipher); err == nil {
		t.Fatal("错误主密钥解密一代 Fernet 密文必须报错")
	}

	// 4. 反向破坏验证：篡改密文任一字符必须报错
	tampered := fernetCipher[:len(fernetCipher)-2] + "AA"
	if tampered == fernetCipher {
		tampered = fernetCipher[:len(fernetCipher)-2] + "BB"
	}
	if _, err := v.Decrypt(tampered); err == nil {
		t.Fatal("篡改 Fernet 密文后仍通过校验，安全防线失效")
	}
}
