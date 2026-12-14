// 本文件针对 v2.2.29 核心底座加固项（C-01、C-04、CORE-P2-3、CORE-P2-4、CORE-P2-5）执行真实行为回归验证。
package core

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
)

func TestR29C01VaultFallbackRejectsCorruptedKeyAndHandlesSlowConcurrentInit(t *testing.T) {
	t.Run("残缺截断或含空字节的主密钥文件必须报错绝不静默接受", func(t *testing.T) {
		badPayloads := []struct {
			name string
			data []byte
		}{
			{"截断半写短密钥", []byte("ab12")},
			{"含空字节损坏文件", []byte("FAKE-CORRUPTED-KEY\x00TRAILING\n")},
			{"多行损坏文件", []byte("FAKE-LINE-ONE-KEY-123456\nFAKE-LINE-TWO-KEY-789012\n")},
		}
		for _, tc := range badPayloads {
			t.Run(tc.name, func(t *testing.T) {
				dir := t.TempDir()
				if err := os.WriteFile(filepath.Join(dir, "master.key"), tc.data, 0o600); err != nil {
					t.Fatal(err)
				}
				if _, err := OpenVault(dir, ""); err == nil {
					t.Fatalf("安全断言失败：损坏/残缺主密钥（%s）被 OpenVault 静默放行", tc.name)
				}
			})
		}
	})

	t.Run("不支持硬链接卷上并发冷启动慢写入不空读且无损坏残留", func(t *testing.T) {
		origLink := linkFileFunc
		linkFileFunc = func(_, _ string) error {
			return &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.ENOTSUP}
		}
		t.Cleanup(func() { linkFileFunc = origLink })

		dir := t.TempDir()
		const workers = 16
		vaults := make([]*Vault, workers)
		errs := make([]error, workers)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				vaults[idx], errs[idx] = OpenVault(dir, "")
			}(i)
		}
		close(start)
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("回退路径并发冷启动协程 %d 失败: %v", i, err)
			}
		}
		cipher, err := vaults[0].Encrypt("FAKE-R29-CONCURRENT-SECRET")
		if err != nil {
			t.Fatalf("主密钥加密失败: %v", err)
		}
		for i := 1; i < workers; i++ {
			plain, decErr := vaults[i].Decrypt(cipher)
			if decErr != nil || plain != "FAKE-R29-CONCURRENT-SECRET" {
				t.Fatalf("协程 %d 主密钥不一致: plain=%q err=%v", i, plain, decErr)
			}
		}
		if leftovers := listVaultTempFiles(t, dir); len(leftovers) != 0 {
			t.Fatalf("并发冷启动后残留临时文件: %v", leftovers)
		}
	})

	t.Run("环境变量模式目录已存在时也会清理过期临时密钥文件", func(t *testing.T) {
		dir := t.TempDir()
		stale := filepath.Join(dir, ".vault-envmode-stale")
		if err := os.WriteFile(stale, []byte("FAKE-ORPHAN-KEY\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-10 * time.Minute)
		if err := os.Chtimes(stale, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenVault(dir, "FAKE-ENV-MASTER-KEY-TEST-ONLY-2026"); err != nil {
			t.Fatalf("环境变量模式打开保险箱失败: %v", err)
		}
		if _, err := os.Stat(stale); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("环境变量模式未清理过期 .vault-* 残留文件: err=%v", err)
		}
	})

	t.Run("初始化锁超时必须显式报错且不静默放行", func(t *testing.T) {
		origLink := linkFileFunc
		origWait := vaultInitWaitLimit
		linkFileFunc = func(_, _ string) error {
			return &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.ENOTSUP}
		}
		vaultInitWaitLimit = 60 * time.Millisecond
		t.Cleanup(func() {
			linkFileFunc = origLink
			vaultInitWaitLimit = origWait
		})

		dir := t.TempDir()
		lockPath := filepath.Join(dir, vaultInitLockName)
		if err := os.WriteFile(lockPath, []byte("99999 locked\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := OpenVault(dir, ""); err == nil || !strings.Contains(err.Error(), "超时") {
			t.Fatalf("锁长期被占用时必须显式超时报错，实际: %v", err)
		}
		if leftovers := listVaultTempFiles(t, dir); len(leftovers) != 0 {
			t.Fatalf("超时退出后残留临时文件: %v", leftovers)
		}
	})

	t.Run("原子重命名失败时绝不残留损坏 master.key 或锁文件", func(t *testing.T) {
		origLink := linkFileFunc
		origRename := renameFileFunc
		linkFileFunc = func(_, _ string) error {
			return &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.ENOTSUP}
		}
		renameFileFunc = func(_, _ string) error {
			return errors.New("模拟存储卷重命名失败")
		}
		t.Cleanup(func() {
			linkFileFunc = origLink
			renameFileFunc = origRename
		})

		dir := t.TempDir()
		if _, err := OpenVault(dir, ""); err == nil {
			t.Fatal("重命名失败必须返回错误")
		}
		if _, err := os.Stat(filepath.Join(dir, "master.key")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("重命名失败后绝不能残留 master.key: err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, vaultInitLockName)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("重命名失败后绝不能残留初始化锁文件: err=%v", err)
		}
		if leftovers := listVaultTempFiles(t, dir); len(leftovers) != 0 {
			t.Fatalf("重命名失败后绝不能残留临时文件: %v", leftovers)
		}
	})

	t.Run("过期崩溃锁自动恢复且慢落盘超过原200ms上限仍安全收敛", func(t *testing.T) {
		origLink := linkFileFunc
		origRename := renameFileFunc
		linkFileFunc = func(_, _ string) error {
			return &os.LinkError{Op: "link", Old: "tmp", New: "master.key", Err: syscall.ENOTSUP}
		}
		var renameOnce sync.Once
		renameFileFunc = func(oldpath, newpath string) error {
			renameOnce.Do(func() {
				time.Sleep(260 * time.Millisecond)
			})
			return os.Rename(oldpath, newpath)
		}
		t.Cleanup(func() {
			linkFileFunc = origLink
			renameFileFunc = origRename
		})

		dir := t.TempDir()
		// 预埋一个过期崩溃锁文件，验证会自动清理并恢复。
		staleLock := filepath.Join(dir, vaultInitLockName)
		if err := os.WriteFile(staleLock, []byte("crashed\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Now().Add(-2 * time.Minute)
		if err := os.Chtimes(staleLock, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}

		const workers = 6
		vaults := make([]*Vault, workers)
		errs := make([]error, workers)
		var wg sync.WaitGroup
		start := make(chan struct{})
		for i := 0; i < workers; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				<-start
				vaults[idx], errs[idx] = OpenVault(dir, "")
			}(i)
		}
		close(start)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("慢落盘并发协程 %d 失败: %v", i, err)
			}
		}
		ct, err := vaults[0].Encrypt("FAKE-SLOW-SYNC-CHECK")
		if err != nil {
			t.Fatal(err)
		}
		for i := 1; i < workers; i++ {
			pt, decErr := vaults[i].Decrypt(ct)
			if decErr != nil || pt != "FAKE-SLOW-SYNC-CHECK" {
				t.Fatalf("慢落盘并发协程 %d 解密失败: pt=%q err=%v", i, pt, decErr)
			}
		}
	})
}

func TestR29CoreP23NewVaultWithSecretRejectsEmptyMasterKey(t *testing.T) {
	for _, tc := range []struct {
		name string
		v    *Vault
	}{
		{"空字符串主密钥", NewVaultWithSecret(t.TempDir(), "")},
		{"纯空白主密钥", NewVaultWithSecret(t.TempDir(), "   \t\n  ")},
		{"空指针保险箱", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.v.Encrypt("FAKE-SECRET-PAYLOAD"); err == nil {
				t.Fatalf("安全断言失败：%s 执行 Encrypt 必须报错", tc.name)
			}
			if _, err := tc.v.Decrypt("v2gcm:AAAA"); err == nil {
				t.Fatalf("安全断言失败：%s 执行 Decrypt 必须报错", tc.name)
			}
			if _, err := tc.v.EncryptFernet("FAKE-SECRET-PAYLOAD"); err == nil {
				t.Fatalf("安全断言失败：%s 执行 EncryptFernet 必须报错", tc.name)
			}
			if _, err := tc.v.DecryptFernet("gAAAAABtest"); err == nil {
				t.Fatalf("安全断言失败：%s 执行 DecryptFernet 必须报错", tc.name)
			}
			if _, err := tc.v.EncryptJSON(map[string]string{"k": "v"}); err == nil {
				t.Fatalf("安全断言失败：%s 执行 EncryptJSON 必须报错", tc.name)
			}
			var out map[string]string
			if err := tc.v.DecryptJSON("v2gcm:AAAA", &out); err == nil {
				t.Fatalf("安全断言失败：%s 执行 DecryptJSON 必须报错", tc.name)
			}
		})
	}
}

func TestR29C04LoadDotEnvStripsBOMAndInlineComments(t *testing.T) {
	envPath := filepath.Join(t.TempDir(), ".env")
	// 模拟 Windows 记事本 / PowerShell UTF-8 BOM 保存的 .env，并混合行内注释、引号尾注释与 export 前缀。
	content := "\ufeffCOLAB_NEXUS_R29_FIRST=FAKE-BOM-MASTER-KEY-2026\r\n" +
		"COLAB_NEXUS_R29_PORT=8765 # 行内端口注释\r\n" +
		"COLAB_NEXUS_R29_QUOTED=\"value # kept inside\" # 引号后尾部注释\r\n" +
		"COLAB_NEXUS_R29_SINGLE='single # kept' # 单引号后注释\r\n" +
		"export COLAB_NEXUS_R29_EXPORT=simulation # 兼容 export 前缀\r\n" +
		"COLAB_NEXUS_R29_EMPTY=   # 仅注释应为空串\r\n"
	if err := os.WriteFile(envPath, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	keys := []string{
		"COLAB_NEXUS_R29_FIRST",
		"COLAB_NEXUS_R29_PORT",
		"COLAB_NEXUS_R29_QUOTED",
		"COLAB_NEXUS_R29_SINGLE",
		"COLAB_NEXUS_R29_EXPORT",
		"COLAB_NEXUS_R29_EMPTY",
	}
	for _, k := range keys {
		t.Setenv(k, "")
		_ = os.Unsetenv(k)
		t.Cleanup(func() { _ = os.Unsetenv(k) })
	}

	LoadDotEnv(envPath)

	wants := map[string]string{
		"COLAB_NEXUS_R29_FIRST":  "FAKE-BOM-MASTER-KEY-2026",
		"COLAB_NEXUS_R29_PORT":   "8765",
		"COLAB_NEXUS_R29_QUOTED": "value # kept inside",
		"COLAB_NEXUS_R29_SINGLE": "single # kept",
		"COLAB_NEXUS_R29_EXPORT": "simulation",
		"COLAB_NEXUS_R29_EMPTY":  "",
	}
	for k, want := range wants {
		got, ok := os.LookupEnv(k)
		if !ok || got != want {
			t.Errorf("LoadDotEnv 键 %s 解析不符: ok=%v got=%q want=%q", k, ok, got, want)
		}
	}
}

func TestR29CoreP24ResolveOriginFromHeadersStrictHostValidation(t *testing.T) {
	rejectedHosts := []string{
		"evil<script>.example.com",
		`evil.example.com"onload=1`,
		"evil.example.com'x",
		"evil.example.com%2fpath",
		"evil.example.com\x00",
		"evil.example.com\x7f",
		"example.com:99999",
		"example.com:0",
		"example.com:",
		"::1",
		"2001:db8::1",
		"[::1]:99999",
		"[not-ipv6]:8080",
		"-bad.example.com",
		"bad..example.com",
	}
	for _, bad := range rejectedHosts {
		if got := ResolveOriginFromHeaders(bad, "https"); got != "" {
			t.Errorf("反向断言失败：非法 Host %q 应被拒绝返回空串，实际返回 %q", bad, got)
		}
	}

	validCases := []struct {
		host, proto, want string
	}{
		{"colab.example.test", "https", "https://colab.example.test"},
		{"127.0.0.1:8765", "http", "http://127.0.0.1:8765"},
		{"[::1]:8765", "https", "https://[::1]:8765"},
		{"[2001:db8::1]:443", "https", "https://[2001:db8::1]:443"},
		{"localhost:3000", "", "http://localhost:3000"},
	}
	for _, tc := range validCases {
		if got := ResolveOriginFromHeaders(tc.host, tc.proto); got != tc.want {
			t.Errorf("合法 Host %q 解析失败: got=%q want=%q", tc.host, got, tc.want)
		}
	}
}

func TestR29CoreP25HumanizePostgresLocksAndChineseValidationFallback(t *testing.T) {
	pgCases := []struct {
		raw  string
		want string
	}{
		{"ERROR: deadlock detected (SQLSTATE 40P01)", "正忙"},
		{"ERROR: could not serialize access due to concurrent update (SQLSTATE 40001)", "正忙"},
		{"ERROR: canceling statement due to lock timeout (SQLSTATE 55P03)", "正忙"},
		{"ERROR: new row for relation accounts violates check constraint accounts_cu_nonneg", "约束"},
		{"ERROR: value \"99999999999\" is out of range for type integer", "范围"},
	}
	for _, tc := range pgCases {
		got := HumanizeInternalError("通用兜底文案", errors.New(tc.raw))
		if !strings.Contains(got, tc.want) {
			t.Errorf("PG 错误 %q 应映射到含 %q 的中文提示，实际 %q", tc.raw, tc.want, got)
		}
		if strings.Contains(got, "SQLSTATE") || strings.Contains(got, "deadlock") {
			t.Errorf("PG 错误映射泄露了原始英文: %q", got)
		}
	}

	// 校验未覆盖的英文 Huma/Go 结构体报错必须走安全中文兜底，严禁透出英文与 Go 内部结构体字段名。
	englishDetails := []string{
		"expected string to be RFC 3339 date-time",
		"expected string to be RFC 3986 URI",
		"json: cannot unmarshal number into Go struct field CreateAccountReq.InternalSecret of type string",
		"some unexpected internal validation error from schema",
	}
	for _, raw := range englishDetails {
		got := TranslateValidationMessageCN(raw)
		if strings.Contains(got, "CreateAccountReq") || strings.Contains(got, "InternalSecret") || strings.Contains(got, "expected string") || strings.Contains(got, "unexpected internal") {
			t.Errorf("TranslateValidationMessageCN(%q) 泄露原始英文/内部结构: %q", raw, got)
		}
	}
	// 已是中文的业务校验提示应完整保留。
	if got := TranslateValidationMessageCN("账号邮箱格式无效"); got != "账号邮箱格式无效" {
		t.Errorf("中文校验提示不应被覆盖: got=%q", got)
	}

	// 常见 HTTP 状态码（405/413/415/502/504）应输出中文标题与中文默认详情。
	InstallHumaChineseErrors()
	for _, status := range []int{
		http.StatusMethodNotAllowed,
		http.StatusRequestEntityTooLarge,
		http.StatusUnsupportedMediaType,
		http.StatusBadGateway,
		http.StatusGatewayTimeout,
	} {
		se := huma.NewError(status, "")
		em := se.(*huma.ErrorModel)
		if em.Title == http.StatusText(status) || em.Detail == http.StatusText(status) {
			t.Errorf("状态码 %d 仍回退为英文 StatusText: title=%q detail=%q", status, em.Title, em.Detail)
		}
	}
}
