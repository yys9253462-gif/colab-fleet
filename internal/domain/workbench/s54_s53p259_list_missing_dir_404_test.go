package workbench

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P259ListFilesMissingDirReturns404 验证 S53-P2-59：
// 真实模式下浏览不存在的远端目录（含 dir_fd 分支与回退分支）统一返回 404 ErrFileNotFound，
// 而浏览真实存在的普通文件或以普通文件为父路径时仍返回 400 ErrInvalidInput。
func TestS54S53P259ListFilesMissingDirReturns404(t *testing.T) {
	pyBin := findLocalPython(t)
	rootDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rootDir, "regular.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(rootDir, "real_dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		if err := os.Symlink("nonexistent_target", filepath.Join(rootDir, "dangling_link")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("regular.txt", filepath.Join(rootDir, "file_link")); err != nil {
			t.Fatal(err)
		}
	}

	_, _, svc, router, token := newR45TestEnv(t, core.ModeLive, localPyExec{dir: rootDir, python: pyBin})
	ctx := t.Context()

	getFiles := func(rel string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/api/workbench/node-r45-a/files?path="+rel, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 不存在的单级与嵌套目录必须返回 404 ErrFileNotFound（与演练模式一致）。
	for _, missing := range []string{"no_such_dir", "missing_parent/child"} {
		if _, err := svc.ListFiles(ctx, "node-r45-a", missing); !errors.Is(err, ErrFileNotFound) {
			t.Fatalf("浏览不存在目录 %q 期望 ErrFileNotFound，实际 err=%v", missing, err)
		}
		if rec := getFiles(missing); rec.Code != http.StatusNotFound {
			t.Fatalf("HTTP 浏览不存在目录 %q 期望 404，实际 %d body=%s", missing, rec.Code, rec.Body.String())
		}
	}

	// 2. 真实存在的普通文件及其下级路径仍返回 400 ErrInvalidInput（非目录）。
	for _, notDir := range []string{"regular.txt", "regular.txt/sub"} {
		if _, err := svc.ListFiles(ctx, "node-r45-a", notDir); !errors.Is(err, ErrInvalidInput) {
			t.Fatalf("浏览非目录路径 %q 期望 ErrInvalidInput，实际 err=%v", notDir, err)
		}
		if rec := getFiles(notDir); rec.Code != http.StatusBadRequest {
			t.Fatalf("HTTP 浏览非目录路径 %q 期望 400，实际 %d body=%s", notDir, rec.Code, rec.Body.String())
		}
	}

	// 3. POSIX 下验证悬空符号链接返 404、指向普通文件的符号链接返 400。
	if runtime.GOOS != "windows" {
		if rec := getFiles("dangling_link"); rec.Code != http.StatusNotFound {
			t.Fatalf("POSIX 浏览悬空符号链接期望 404，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		if rec := getFiles("file_link"); rec.Code != http.StatusBadRequest {
			t.Fatalf("POSIX 浏览指向普通文件的符号链接期望 400，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	}

	// 4. 真实存在的目录正常返回 200。
	if rec := getFiles("real_dir"); rec.Code != http.StatusOK {
		t.Fatalf("浏览真实目录 real_dir 期望 200，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}
