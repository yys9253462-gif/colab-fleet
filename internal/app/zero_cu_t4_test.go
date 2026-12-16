package app

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 同一临时账号使用 CLI 和其旁边的 Python 替身，所有调用只读写测试目录。
func runExactUsageFixture() int {
	dir := os.Getenv("HOME")
	sessions, err := os.ReadFile(filepath.Join(dir, "fixture-sessions"))
	if err != nil || os.Getenv("USERPROFILE") != dir || os.Getenv("HTTP_PROXY") != "" || os.Getenv("NO_PROXY") != "*" {
		return 2
	}
	reply := "fixture-before"
	if len(sessions) > 0 {
		reply = "fixture-after"
	}
	body, err := os.ReadFile(filepath.Join(dir, reply))
	if err != nil {
		return 1
	}
	fmt.Println(string(body))
	return 0
}

func TestZeroCUT4RequiresExactOfficialBalance(t *testing.T) {
	const zero = `{"balance":0,"rate":0,"count":0}`
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(exe)
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	suffix := ""
	if runtime.GOOS == "windows" {
		suffix = ".exe"
	}
	cli := filepath.Join(binDir, "colab"+suffix)
	for _, file := range []string{cli, filepath.Join(binDir, "python"+suffix)} {
		if err := os.WriteFile(file, data, 0700); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name, before, after string
		allowed             bool
		rate                float64
	}{
		{"zero", zero, `{"balance":0,"rate":0,"count":1}`, true, 0},
		{"rate_from_provider", zero, `{"balance":0,"rate":0.25,"count":1}`, true, 0.25},
		{"rate_pending", zero, "", true, 0},
		{"rate_shared", zero, `{"balance":0,"rate":0.25,"count":2}`, true, 0},
		{"rounded_positive", `{"balance":0.004,"rate":0,"count":0}`, "", false, 0},
		{"missing_balance", `{"rate":0,"count":0}`, "", false, 0},
		{"cannot_query", "broken", "", false, 0},
		{"busy", `{"balance":0,"rate":0,"count":1}`, "", false, 0},
		{"changed_identity", zero, "", false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			profileDir := privateCLITempDir(t)
			for key, value := range map[string]string{"fixture-sessions": "", "fixture-before": tc.before, "fixture-after": tc.after} {
				if err := os.WriteFile(filepath.Join(profileDir, key), []byte(value), 0600); err != nil {
					t.Fatal(err)
				}
			}
			profile, err := colab.NewCLIProfile(cli, profileDir)
			if err != nil {
				t.Fatal(err)
			}
			req := racer.AllocateRequest{ZeroCUT4: true, AccountID: "one", GPUPriority: []string{"T4-16GB"}, IsDirect: true, Mode: "live"}
			email := "cli-fixture@example.invalid"
			if tc.name == "changed_identity" {
				email = "another-fixture@example.invalid"
			}
			result, err := allocateCLIForIdentity(t.Context(), profile, req, email)
			data, readErr := os.ReadFile(filepath.Join(profileDir, "fixture-sessions"))
			if readErr != nil {
				t.Fatal(readErr)
			}
			if !tc.allowed {
				if result != nil || err == nil || len(data) != 0 {
					t.Fatalf("应当停止，实际申请=%t，错误=%v", len(data) > 0, err)
				}
				return
			}
			if err != nil || result == nil || result.CUPerHour != tc.rate || !strings.Contains(string(data), "Hardware: T4 | Shape: STANDARD") || strings.Count(string(data), "Hardware:") != 1 {
				t.Fatalf("标准 T4/实际费率不符，结果=%+v，错误=%v", result, err)
			}
		})
	}
}
