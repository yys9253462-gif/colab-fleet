// 本文件覆盖第 4 轮 cmd/colab-nexus 顶层无害只读及参数校验子命令入口（runExportOpenAPI/runDoctor/runMigrateV1/runCLILogin）。
package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestR4CLISubcommandValidationAndReadOnlyPaths(t *testing.T) {
	tmp := t.TempDir()

	// 1. 覆盖 runExportOpenAPI 导出至临时隔离目录。
	oaPath := filepath.Join(tmp, "openapi.json")
	if err := runExportOpenAPI([]string{"--out", oaPath}); err != nil {
		t.Fatalf("runExportOpenAPI 导出失败: %v", err)
	}
	raw, err := os.ReadFile(oaPath)
	if err != nil || len(raw) < 1000 || !strings.Contains(string(raw), `"openapi"`) {
		t.Fatalf("导出 OpenAPI 文件内容异常: len=%d err=%v", len(raw), err)
	}

	// 2. 覆盖 runDoctor 指向临时独立数据目录（绝不触碰默认 ./data）。
	t.Setenv("COLAB_NEXUS_DATA_DIR", filepath.Join(tmp, "doctor_data"))
	t.Setenv("COLAB_NEXUS_DB_PATH", filepath.Join(tmp, "doctor_data", "doctor.db"))
	t.Setenv("COLAB_NEXUS_MODE", "simulation")
	if err := runDoctor(nil); err != nil {
		t.Fatalf("runDoctor 隔离运行失败: %v", err)
	}

	// 3. 覆盖 runMigrateV1 缺 --from 参数校验报错。
	if err := runMigrateV1([]string{}); err == nil || !strings.Contains(err.Error(), "--from") {
		t.Fatalf("runMigrateV1 缺 --from 应返回清晰中文参数错误，实际: %v", err)
	}

	// 4. 覆盖 runCLILogin 缺 --environment 参数校验报错与非 TTY 拦截。
	if err := runCLILogin([]string{}); err == nil || !strings.Contains(err.Error(), "cli-login") {
		t.Fatalf("runCLILogin 缺参数应返回中文指引，实际: %v", err)
	}
	if err := runCLILogin([]string{"--environment", "env-test-1"}); err == nil {
		t.Fatal("非交互终端下 runCLILogin 应返回错误")
	}
}
