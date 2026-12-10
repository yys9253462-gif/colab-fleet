// 本文件验证第 5 轮运维生命线：doctor 与 migrate-v1 --dry-run 在空目录严格零写盘（绝不偷偷建库建密钥）、帮助菜单正常、reset-admin-password 统一支持 12 位口令。
package main

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func captureStdout(t *testing.T, fn func() error) (string, error) {
	t.Helper()
	orig := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout = w
	runErr := fn()
	_ = w.Close()
	os.Stdout = orig
	raw, _ := io.ReadAll(r)
	_ = r.Close()
	return string(raw), runErr
}

func assertDirZeroFiles(t *testing.T, dir, label string) {
	t.Helper()
	if _, err := os.Stat(dir); os.IsNotExist(err) {
		return
	}
	var found []string
	_ = filepath.Walk(dir, func(path string, info os.FileInfo, err error) error {
		if err == nil && info != nil && !info.IsDir() {
			found = append(found, path)
		}
		return nil
	})
	if len(found) > 0 {
		t.Fatalf("%s 违反零写盘契约，在目标目录偷偷创建了文件: %v", label, found)
	}
}

func TestR5DoctorAndMigrateDryRunStrictZeroWriteAnd12CharRecovery(t *testing.T) {
	// 1. 验证全新空数据目录跑 doctor：返回成功、明确提示未初始化、且目标目录 0 文件生成（不建库不写 master.key）。
	emptyDoctorDir := filepath.Join(t.TempDir(), "fresh_doctor_data")
	t.Setenv("COLAB_NEXUS_DATABASE_URL", "")
	t.Setenv("COLAB_NEXUS_DATA_DIR", emptyDoctorDir)
	t.Setenv("COLAB_NEXUS_DB_PATH", filepath.Join(emptyDoctorDir, "nexus_v2.db"))
	t.Setenv("COLAB_NEXUS_MODE", "live")

	outDoctor, err := captureStdout(t, func() error { return runDoctor(nil) })
	if err != nil {
		t.Fatalf("空目录执行 runDoctor 失败: %v", err)
	}
	if !strings.Contains(outDoctor, "未初始化") {
		t.Fatalf("空目录执行 runDoctor 必须明确提示数据库未初始化，实际输出:\n%s", outDoctor)
	}
	assertDirZeroFiles(t, emptyDoctorDir, "doctor 空目录体检")

	// 验证 doctor --help 正常输出并退出 0。
	helpOut, err := captureStdout(t, func() error { return runDoctor([]string{"--help"}) })
	if err != nil || !strings.Contains(helpOut, "只读") {
		t.Fatalf("doctor --help 异常: err=%v out=%s", err, helpOut)
	}

	// 2. 验证 migrate-v1 --dry-run 指向空目标数据目录时 0 文件生成（绝不初始化二代库或主密钥）。
	ctx := context.Background()
	v1Dir := t.TempDir()
	v1Secret := "FAKE-V1-CLI-DRYRUN-KEY-TEST-ONLY"
	if err := os.MkdirAll(filepath.Join(v1Dir, "vault"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(v1Dir, "vault", "master.key"), []byte(v1Secret+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	v1Store, err := db.Open(ctx, filepath.Join(v1Dir, "nexus.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	_ = v1Store.Close()

	emptyV2Dir := filepath.Join(t.TempDir(), "fresh_v2_target")
	t.Setenv("COLAB_NEXUS_DATA_DIR", emptyV2Dir)
	t.Setenv("COLAB_NEXUS_DB_PATH", filepath.Join(emptyV2Dir, "nexus_v2.db"))

	dryOut, err := captureStdout(t, func() error {
		return runMigrateV1([]string{"--from", v1Dir, "--dry-run"})
	})
	if err != nil || !strings.Contains(dryOut, `"dry_run": true`) || !strings.Contains(dryOut, `"integrity_ok": true`) {
		t.Fatalf("migrate-v1 --dry-run 执行失败: err=%v out=%s", err, dryOut)
	}
	assertDirZeroFiles(t, emptyV2Dir, "migrate-v1 --dry-run 目标目录")

	// 3. 验证 reset-admin-password 最低口令长度与初始化规则统一为 12 位（11 位拒、12/14 位通）。
	recDBPath := filepath.Join(t.TempDir(), "recovery_12.db")
	recStore, err := db.Open(ctx, recDBPath, "")
	if err != nil {
		t.Fatal(err)
	}
	defer recStore.Close()
	authSvc := auth.NewService(recStore, 24)
	if _, _, err := authSvc.SetupAdmin(ctx, "InitialPass12345!"); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	// 11 位应被拒
	if err := runResetAdmin([]string{"--password-stdin", "--db-path", recDBPath}, strings.NewReader("Short11Char\n"), &buf); !errors.Is(err, auth.ErrRecoveryPassword) {
		t.Fatalf("11 位口令应被 ErrRecoveryPassword 拦截，实际 err=%v", err)
	}
	// 12 位与 14 位应放行并可用新口令正常登录
	for _, pass := range []string{"Valid12Chars", "ValidPass14Chr"} {
		buf.Reset()
		if err := runResetAdmin([]string{"--password-stdin", "--db-path", recDBPath}, strings.NewReader(pass+"\n"), &buf); err != nil {
			t.Fatalf("%d 位恢复口令应放行，实际报错: %v", len(pass), err)
		}
		if _, _, _, err := authSvc.Login(ctx, pass, "normal"); err != nil {
			t.Fatalf("使用刚重置的 %d 位口令登录失败: %v", len(pass), err)
		}
	}

	// 4. 验证顶层通用帮助覆盖全部 7 个核心子命令（防止漏文档）。
	for _, cmd := range []string{"serve", "migrate-v1", "doctor", "reset-admin-password", "cli-login", "openapi", "version"} {
		if !strings.Contains(rootCLIUsage, cmd) {
			t.Fatalf("顶层帮助缺少子命令 %q:\n%s", cmd, rootCLIUsage)
		}
	}
	_ = core.Version
}
