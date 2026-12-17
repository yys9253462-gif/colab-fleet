package colab

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestS54P206CLIUsageFallbackRespectsSubscriptionProbeFlag 验证 P2-06：
// 原生命令行用量采集回退到 `colab usage` 时（缺同目录 Python 或退出码 78），
// 仅在调用方通过 WithSubscriptionProbe 显式请求订阅探测时才写入 SubscriptionStatus="unavailable"；
// 常规账单同步（未带探测标志）必须保持 SubscriptionStatus=""，不得抹除已核实的订阅缓存。
func TestS54P206CLIUsageFallbackRespectsSubscriptionProbeFlag(t *testing.T) {
	t.Run("缺同目录Python回退时按probe标志决定SubscriptionStatus", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		// 不带 WithSubscriptionProbe：必须保持为空串，不得误写 unavailable。
		plain, err := p.UsageWithEntitlements(t.Context())
		if err != nil {
			t.Fatalf("常规用量回退失败：%v", err)
		}
		if plain.SubscriptionStatus != "" {
			t.Fatalf("常规同步（probe=false）回退不得写入 SubscriptionStatus，实际 got=%q", plain.SubscriptionStatus)
		}

		// 带 WithSubscriptionProbe：回退时仍应标为 unavailable 以便后续重试探测。
		probed, err := p.UsageWithEntitlements(WithSubscriptionProbe(t.Context()))
		if err != nil {
			t.Fatalf("带探测标志的用量回退失败：%v", err)
		}
		if probed.SubscriptionStatus != "unavailable" {
			t.Fatalf("显式订阅探测（probe=true）回退应标为 unavailable，实际 got=%q", probed.SubscriptionStatus)
		}
	})

	t.Run("SDK退出码78回退时按probe标志决定SubscriptionStatus", func(t *testing.T) {
		python, err := exec.LookPath("python3")
		if err != nil || strings.Contains(python, "WindowsApps") {
			python, err = exec.LookPath("python")
		}
		if err != nil {
			t.Skip("当前环境未安装 Python 3")
		}
		root := t.TempDir()
		if err := exec.CommandContext(t.Context(), python, "-I", "-B", "-m", "venv", "--without-pip", root).Run(); err != nil {
			t.Fatal("无法创建离线 Python 虚拟环境:", err)
		}
		p := fixtureCLIProfile(t)
		binDir, binName := filepath.Join(root, "bin"), "colab"
		if runtime.GOOS == "windows" {
			binDir, binName = filepath.Join(root, "Scripts"), "colab.exe"
		}
		executable := filepath.Join(binDir, binName)
		data, err := os.ReadFile(p.bin)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(executable, data, 0700); err != nil {
			t.Fatal(err)
		}
		p.bin = executable

		// 虚拟环境中不安装 colab_cli，脚本触发 ImportError -> SystemExit(78) 走 fallback()。
		plain, err := p.UsageWithEntitlements(context.Background())
		if err != nil {
			t.Fatalf("退出码 78 常规回退失败：%v", err)
		}
		if plain.SubscriptionStatus != "" {
			t.Fatalf("退出码 78 常规回退（probe=false）不得写入 SubscriptionStatus，实际 got=%q", plain.SubscriptionStatus)
		}

		probed, err := p.UsageWithEntitlements(WithSubscriptionProbe(context.Background()))
		if err != nil {
			t.Fatalf("退出码 78 探测回退失败：%v", err)
		}
		if probed.SubscriptionStatus != "unavailable" {
			t.Fatalf("退出码 78 探测回退（probe=true）应标为 unavailable，实际 got=%q", probed.SubscriptionStatus)
		}
	})
}
