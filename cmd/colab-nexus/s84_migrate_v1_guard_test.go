// 本文件验证 BUG-04：migrate-v1 即使在 --dry-run 演练模式下，面对含未合并 WAL/活跃 -shm 的非 root 源目录时，
// 同样执行跨用户属主护栏拦截，防止 root 新建 -shm 污染原一代服务属主；干净停服源库则走 immutable=1 安全放行。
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

func TestS84Bug04MigrateV1DryRunChecksSourceCrossUserOwnership(t *testing.T) {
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

	ctx := context.Background()
	v1Dir := t.TempDir()
	v1DBPath := filepath.Join(v1Dir, "nexus.db")
	st, err := db.Open(ctx, v1DBPath, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.SQL.ExecContext(ctx,
		`INSERT INTO system_settings(key, value_json, updated_at) VALUES('s84_guard', '"ok"', ?)`, core.UTCNowISO(),
	); err != nil {
		_ = st.Close()
		t.Fatal(err)
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(v1DBPath + "-wal")
	_ = os.Remove(v1DBPath + "-shm")

	// 模拟类 Unix root 面对非 root 服务账号（uid 999）拥有的一代源目录。
	enforceOwnerGuard = true
	currentEUIDFunc = func() int { return 0 }
	lookupUserNameFn = func(uid int) string { return "colab-v1-svc" }
	pathOwnerUIDFunc = func(path string) (int, bool, error) {
		clean := filepath.Clean(path)
		if clean == filepath.Clean(v1Dir) || clean == filepath.Clean(v1DBPath) || clean == filepath.Clean(v1DBPath+"-wal") {
			return 999, true, nil
		}
		return 0, false, nil
	}

	// 1. 干净停服 WAL 库（无 -wal/-shm）：走 immutable=1 严格零写盘，--dry-run 应安全放行且不创建 -shm。
	if _, err := captureStdout(t, func() error {
		return runMigrateV1([]string{"--from", v1Dir, "--dry-run"})
	}); err != nil {
		t.Fatalf("干净停服 WAL 源库在 --dry-run 下走 immutable=1 应放行，实际 err=%v", err)
	}
	if _, statErr := os.Lstat(v1DBPath + "-shm"); !os.IsNotExist(statErr) {
		t.Fatalf("干净停服 WAL 源库 --dry-run 不应生成 -shm，statErr=%v", statErr)
	}

	// 2. 注入非空未合并 -wal（无 -shm）：此时无法走 immutable=1，--dry-run 必须触发跨用户属主拦截。
	if err := os.WriteFile(v1DBPath+"-wal", make([]byte, 4096), 0o600); err != nil {
		t.Fatal(err)
	}
	err = runMigrateV1([]string{"--from", v1Dir, "--dry-run"})
	if err == nil || !strings.Contains(err.Error(), "安全拦截") || !strings.Contains(err.Error(), "migrate-v1 --dry-run") || !strings.Contains(err.Error(), "colab-v1-svc") {
		t.Fatalf("BUG-04 未合并 WAL 源库在 --dry-run 模式下必须触发跨用户属主拦截，实际 err=%v", err)
	}
	if _, statErr := os.Lstat(v1DBPath + "-shm"); !os.IsNotExist(statErr) {
		t.Fatalf("被拦截后绝不应新建 -shm，statErr=%v", statErr)
	}

	// 3. 非演练模式同样在打开源库前立即拦截非 root 源目录的未合并 WAL。
	err = runMigrateV1([]string{"--from", v1Dir})
	if err == nil || !strings.Contains(err.Error(), "安全拦截") || !strings.Contains(err.Error(), "migrate-v1") {
		t.Fatalf("BUG-04 未合并 WAL 源库在正式迁移模式下必须触发跨用户属主拦截，实际 err=%v", err)
	}
}
