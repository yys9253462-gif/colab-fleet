// 本文件验证 A-10、VER-P2-08 与 HC-16 命令行入口修复：
// 跨用户写盘属主护栏、cli-login LookPath 与系统默认代理注入（含故障阻断直连）、
// 全子命令多余位置参数拦截、serve --port 0 / --host / --role 校验、doctor 运行态与不可连失败返回非零以及 openapi 原子落盘。
package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR29ServeAndSubcommandArgumentValidation(t *testing.T) {
	t.Setenv("COLAB_NEXUS_MODE", "simulation")
	t.Setenv("COLAB_NEXUS_ROLE", "all")
	t.Setenv("COLAB_NEXUS_PORT", "18080")

	// 1. serve 拒绝多余位置参数与显式 --port 0 及非法 --host，且 --role 去空白小写化兼容。
	if _, err := resolveServeSettings([]string{"extra", "--port", "9999"}); err == nil || !strings.Contains(err.Error(), "多余的位置参数") {
		t.Fatalf("serve 传入多余位置参数必须报错，实际: %v", err)
	}
	if _, err := resolveServeSettings([]string{"--port", "0"}); err == nil || !strings.Contains(err.Error(), "1 至 65535") {
		t.Fatalf("serve 显式传入 --port 0 必须报错不可静默回退环境变量，实际: %v", err)
	}
	if _, err := resolveServeSettings([]string{"--host", "   "}); err == nil {
		t.Fatalf("serve 传入纯空白 --host 必须报错")
	}
	if _, err := resolveServeSettings([]string{"--host", "bad host/path"}); err == nil {
		t.Fatalf("serve 传入非法格式 --host 必须报错")
	}
	cfg, err := resolveServeSettings([]string{"--host", " 127.0.0.1 ", "--port", "18999", "--role", " GATEWAY "})
	if err != nil {
		t.Fatalf("合法清洗参数应通过校验，实际: %v", err)
	}
	if cfg.Host != "127.0.0.1" || cfg.Port != 18999 || cfg.Role != core.RoleGateway {
		t.Fatalf("serve 参数清洗结果异常: %+v", cfg)
	}

	// 2. doctor / migrate-v1 / openapi 均拒绝多余位置参数。
	if err := runDoctor([]string{"extra-pos"}); err == nil || !strings.Contains(err.Error(), "多余的位置参数") {
		t.Fatalf("doctor 多余位置参数应报错，实际: %v", err)
	}
	if err := runMigrateV1([]string{"extra-pos", "--from", t.TempDir()}); err == nil || !strings.Contains(err.Error(), "多余的位置参数") {
		t.Fatalf("migrate-v1 多余位置参数应报错，实际: %v", err)
	}
	if err := runExportOpenAPI([]string{"extra-pos"}); err == nil || !strings.Contains(err.Error(), "多余的位置参数") {
		t.Fatalf("openapi 多余位置参数应报错，实际: %v", err)
	}
	if err := runExportOpenAPI([]string{"--out", "   "}); err == nil {
		t.Fatal("openapi 空白 --out 应报错")
	}

	// 3. --help 对 reset-admin-password 与 cli-login 均返回 nil（退出码 0）。
	var out bytes.Buffer
	if err := runResetAdmin([]string{"--help"}, strings.NewReader(""), &out); err != nil || !strings.Contains(out.String(), "reset-admin-password") {
		t.Fatalf("reset-admin-password --help 应返回 nil 并打印用法: err=%v out=%q", err, out.String())
	}
	helpOut, err := captureStdout(t, func() error { return runCLILogin([]string{"--help"}) })
	if err != nil || !strings.Contains(helpOut, "cli-login") {
		t.Fatalf("cli-login --help 应返回 nil 并打印用法: err=%v out=%q", err, helpOut)
	}
}

func TestR29CrossUserOwnershipGuardResetAdminAndCLILogin(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "nexus_v2.db")

	store, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	authSvc := auth.NewService(store, 24)
	if _, _, err := authSvc.SetupAdmin(ctx, "FAKE-INIT-PASS-123456!"); err != nil {
		t.Fatal(err)
	}
	_ = store.Close()

	// 模拟类 Unix 下以 root（euid=0）操作属主为非 root 服务账号（uid=1001）的数据库与目录。
	origEnforce := enforceOwnerGuard
	origEUID := currentEUIDFunc
	origPathUID := pathOwnerUIDFunc
	origLookup := lookupUserNameFn
	t.Cleanup(func() {
		enforceOwnerGuard = origEnforce
		currentEUIDFunc = origEUID
		pathOwnerUIDFunc = origPathUID
		lookupUserNameFn = origLookup
	})
	enforceOwnerGuard = true
	currentEUIDFunc = func() int { return 0 }
	pathOwnerUIDFunc = func(p string) (int, bool, error) { return 1001, true, nil }
	lookupUserNameFn = func(uid int) string { return "colab-nexus-svc" }

	t.Setenv("COLAB_NEXUS_DATABASE_URL", "")
	t.Setenv("COLAB_NEXUS_DB_PATH", "")
	t.Setenv("COLAB_NEXUS_DATA_DIR", "")

	// 1. reset-admin-password --check 只读检查应放行；--password-stdin 写盘必须被跨用户属主护栏拦截。
	var out bytes.Buffer
	if err := runResetAdmin([]string{"--check", "--db-path", dbPath}, strings.NewReader(""), &out); err != nil {
		t.Fatalf("只读 --check 不应被写盘属主护栏误拦: %v", err)
	}
	err = runResetAdmin([]string{"--password-stdin", "--db-path", dbPath}, strings.NewReader("FAKE-NEW-PASS-123456!\n"), &out)
	if err == nil || !strings.Contains(err.Error(), "sudo -u colab-nexus-svc") {
		t.Fatalf("root 写入非 root 属主数据库必须被安全拦截并提示服务账号，实际 err=%v", err)
	}

	// 2. 切换为非 root 用户（euid=1001）后写盘正常放行。
	currentEUIDFunc = func() int { return 1001 }
	out.Reset()
	if err := runResetAdmin([]string{"--password-stdin", "--db-path", dbPath}, strings.NewReader("FAKE-NEW-PASS-123456!\n"), &out); err != nil {
		t.Fatalf("同属主账号执行 reset-admin-password 应成功: %v", err)
	}
	if !strings.Contains(out.String(), "防爆破锁定") {
		t.Fatalf("SQLite 单机恢复回执应提示防爆破锁定解除说明: %q", out.String())
	}

	// 3. guardCrossUserWriteOwnership 直接验证 cli-login 场景下的拦截。
	currentEUIDFunc = func() int { return 0 }
	if err := guardCrossUserWriteOwnership("cli-login", tmp); err == nil || !strings.Contains(err.Error(), "colab-nexus-svc") {
		t.Fatalf("cli-login 属主护栏应拦截 root 操作服务账号目录，实际 err=%v", err)
	}
}

func TestR29CLILoginLookPathAndDefaultProxyFailClosed(t *testing.T) {
	ctx := t.Context()
	tmp := t.TempDir()
	dbPath := filepath.Join(tmp, "cli_proxy.db")
	vaultDir := filepath.Join(tmp, "vault")

	store, err := db.Open(ctx, dbPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	vault, err := core.OpenVault(vaultDir, "FAKE-CLI-LOGIN-VAULT-KEY-TEST-ONLY")
	if err != nil {
		t.Fatal(err)
	}
	settings := core.Settings{
		DataDir:      tmp,
		DBPath:       dbPath,
		VaultDir:     vaultDir,
		MasterKeyEnv: "FAKE-CLI-LOGIN-VAULT-KEY-TEST-ONLY",
	}

	// 1. resolveCLILoginExecutable 使用 exec.LookPath 解析相对命令名。
	exePath, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(exePath)+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("COLAB_NEXUS_CLI_BIN", "  "+filepath.Base(exePath)+"  ")
	resolvedBin, err := resolveCLILoginExecutable()
	if err != nil || !filepath.IsAbs(resolvedBin) {
		t.Fatalf("resolveCLILoginExecutable 应通过 LookPath 解析相对命令名为绝对路径: bin=%q err=%v", resolvedBin, err)
	}

	// 2. 未配置系统默认代理时安全返回空串且无错。
	if proxy, err := resolveCLILoginDefaultProxy(ctx, store, settings); err != nil || proxy != "" {
		t.Fatalf("未配置默认代理时应返回空串无错: proxy=%q err=%v", proxy, err)
	}

	// 3. 正确配置加密默认代理时解密返回精确代理地址。
	wantProxy := "http://u:FAKE-PROXY-PASS-TEST-ONLY@198.51.100.55:8080"
	enc, err := vault.Encrypt(wantProxy)
	if err != nil {
		t.Fatal(err)
	}
	rawJSON, _ := json.Marshal(enc)
	now := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx,
		`INSERT INTO system_settings (key, value_json, updated_at) VALUES ('default_proxy_encrypted', ?, ?)`,
		string(rawJSON), now); err != nil {
		t.Fatal(err)
	}
	gotProxy, err := resolveCLILoginDefaultProxy(ctx, store, settings)
	if err != nil || gotProxy != wantProxy {
		t.Fatalf("解密系统默认代理失败: got=%q want=%q err=%v", gotProxy, wantProxy, err)
	}

	badProxy, err := vault.Encrypt("http://example.invalid:99999")
	if err != nil {
		t.Fatal(err)
	}
	badRaw, _ := json.Marshal(badProxy)
	if _, err = store.SQL.ExecContext(ctx, "UPDATE system_settings SET value_json=? WHERE key='default_proxy_encrypted'", string(badRaw)); err != nil {
		t.Fatal(err)
	}
	if _, err = resolveCLILoginDefaultProxy(ctx, store, settings); err == nil {
		t.Error("命令行接受了非法端口")
	}
	if _, err = store.SQL.ExecContext(ctx, "UPDATE system_settings SET value_json=? WHERE key='default_proxy_encrypted'", string(rawJSON)); err != nil {
		t.Fatal(err)
	}
	// 4. 密文损坏或主密钥不匹配时必须显式报错阻断直连，严禁静默降级直连谷歌！
	badSettings := settings
	badSettings.MasterKeyEnv = "FAKE-WRONG-MASTER-KEY-TEST-ONLY"
	if got, err := resolveCLILoginDefaultProxy(ctx, store, badSettings); err == nil || got != "" {
		t.Fatalf("系统默认代理解密失败必须显式报错阻断直连: got=%q err=%v", got, err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE system_settings SET value_json = '{corrupt' WHERE key = 'default_proxy_encrypted'`); err != nil {
		t.Fatal(err)
	}
	if got, err := resolveCLILoginDefaultProxy(ctx, store, settings); err == nil || got != "" {
		t.Fatalf("系统默认代理 JSON 损坏必须显式报错阻断直连: got=%q err=%v", got, err)
	}
}

func TestR29DoctorRuntimeCheckAndAtomicOpenAPIExport(t *testing.T) {
	tmp := t.TempDir()

	// 1. doctor 补检 ValidateRuntime：非法角色必须返回非零错误。
	t.Setenv("COLAB_NEXUS_DATABASE_URL", "")
	t.Setenv("COLAB_NEXUS_DATA_DIR", filepath.Join(tmp, "bad_role_data"))
	t.Setenv("COLAB_NEXUS_DB_PATH", filepath.Join(tmp, "bad_role_data", "nexus_v2.db"))
	t.Setenv("COLAB_NEXUS_MODE", "simulation")
	t.Setenv("COLAB_NEXUS_ROLE", "broken-invalid-role")
	if _, err := captureStdout(t, func() error { return runDoctor(nil) }); err == nil {
		t.Fatal("doctor 遇到非法 COLAB_NEXUS_ROLE 必须返回非零错误")
	}

	// 2. doctor 遇到不可连接的 PostgreSQL URL 必须返回非零错误（不再假绿返回 nil）。
	t.Setenv("COLAB_NEXUS_ROLE", "all")
	t.Setenv("COLAB_NEXUS_DATABASE_URL", "postgres://fake:FAKE-PASS-TEST-ONLY@127.0.0.1:1/nexus?sslmode=disable")
	if _, err := captureStdout(t, func() error { return runDoctor(nil) }); err == nil {
		t.Fatal("doctor 遇到不可连接的 PostgreSQL 必须返回非零错误")
	}

	// 3. doctor 遇到已存在但损坏的 SQLite 文件必须返回非零错误。
	t.Setenv("COLAB_NEXUS_DATABASE_URL", "")
	corruptDB := filepath.Join(tmp, "corrupt.db")
	if err := os.WriteFile(corruptDB, []byte("not-a-sqlite-file"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COLAB_NEXUS_DB_PATH", corruptDB)
	if _, err := captureStdout(t, func() error { return runDoctor(nil) }); err == nil {
		t.Fatal("doctor 遇到已存在损坏数据库文件必须返回非零错误")
	}

	// 4. openapi 原子重命名落盘：输出合法 JSON 且不残留 .tmp-* 临时文件。
	outDir := filepath.Join(tmp, "openapi_out")
	outPath := filepath.Join(outDir, "openapi.json")
	if err := runExportOpenAPI([]string{"--out", outPath}); err != nil {
		t.Fatalf("runExportOpenAPI 失败: %v", err)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil || len(entries) != 1 || entries[0].Name() != "openapi.json" {
		t.Fatalf("原子落盘后目录应仅含目标文件 openapi.json，无临时文件残留: entries=%v err=%v", entries, err)
	}
	raw, err := os.ReadFile(outPath)
	if err != nil || !json.Valid(raw) {
		t.Fatalf("导出的 OpenAPI 契约不是有效 JSON: err=%v", err)
	}
	var doc struct {
		Paths      map[string]json.RawMessage `json:"paths"`
		Components struct {
			Schemas map[string]json.RawMessage `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("解析导出的 OpenAPI 文档失败: %v", err)
	}
	for _, mustPath := range []string{"/api/auth/status", "/api/auth/login", "/api/auth/sessions", "/api/pool/nodes/{id}/ssh-host-pin"} {
		if _, ok := doc.Paths[mustPath]; !ok {
			t.Fatalf("离线导出 OpenAPI 契约缺失关键路由 %s", mustPath)
		}
	}
	for _, mustSchema := range []string{"AuthStatus", "SessionItem", "LockoutEntry", "StreamTicketOutputBody"} {
		if _, ok := doc.Components.Schemas[mustSchema]; !ok {
			t.Fatalf("离线导出 OpenAPI 契约缺失关键组件 %s", mustSchema)
		}
	}
}
