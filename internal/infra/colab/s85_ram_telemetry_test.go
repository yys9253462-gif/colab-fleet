// 本文件验证 S85 物理云卡内存/磁盘规格基线、POSIX 内存遥测探针与 cgroup v1/v2 防虚报钳位，以及 observe_runtime.py 的纯 LF 格式。
package colab

import (
	"math"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

// TestS85GPUSpecUsableRAMAndDiskBaselines 验证各规范档位的保守可用系统内存与净可用磁盘基线。
func TestS85GPUSpecUsableRAMAndDiskBaselines(t *testing.T) {
	wantMain := []struct {
		tier       string
		usableRAM  float64
		usableDisk float64
	}{
		{"T4-16GB", 12.0, 175.0},
		{"L4-24GB", 50.0, 195.0},
		{"A100-40GB", 80.0, 195.0},
		{"A100-80GB", 160.0, 195.0},
		{"H100-80GB", 160.0, 195.0},
		{"G4-Blackwell-96GB", 170.0, 195.0},
	}
	for _, tc := range wantMain {
		spec, ok := LookupGPUSpec(tc.tier)
		if !ok {
			t.Fatalf("规范档位 %s 未命中权威规格表", tc.tier)
		}
		if math.Abs(spec.UsableRAMGB-tc.usableRAM) > 1e-9 || math.Abs(spec.UsableDiskGB-tc.usableDisk) > 1e-9 {
			t.Fatalf("档位 %s 内存/磁盘基线不符: got=(ram=%.1f,disk=%.1f) want=(%.1f,%.1f)",
				tc.tier, spec.UsableRAMGB, spec.UsableDiskGB, tc.usableRAM, tc.usableDisk)
		}
		if math.Abs(UsableRAMForGPU(tc.tier)-tc.usableRAM) > 1e-9 {
			t.Fatalf("UsableRAMForGPU(%q)=%.1f, want %.1f", tc.tier, UsableRAMForGPU(tc.tier), tc.usableRAM)
		}
		if math.Abs(UsableDiskForGPU(tc.tier)-tc.usableDisk) > 1e-9 {
			t.Fatalf("UsableDiskForGPU(%q)=%.1f, want %.1f", tc.tier, UsableDiskForGPU(tc.tier), tc.usableDisk)
		}
	}

	// 全量规范档位必须均为合法非负值，且可用磁盘不得超过标称磁盘。
	for _, spec := range AllCanonicalSpecs() {
		if spec.UsableRAMGB < 0 || spec.UsableDiskGB < 0 {
			t.Fatalf("档位 %s 存在负值基线: ram=%v disk=%v", spec.CanonicalTier, spec.UsableRAMGB, spec.UsableDiskGB)
		}
		if spec.DiskGB > 0 && spec.UsableDiskGB > spec.DiskGB {
			t.Fatalf("档位 %s 净可用磁盘 %.1f 超出标称总盘 %.1f", spec.CanonicalTier, spec.UsableDiskGB, spec.DiskGB)
		}
	}

	// 未知型号必须返回 0，绝不静默回退 T4。
	for _, unknown := range []string{"", "V100-32GB", "B200-192GB"} {
		if UsableRAMForGPU(unknown) != 0 || UsableDiskForGPU(unknown) != 0 {
			t.Fatalf("未知型号 %q 内存与磁盘基线应为 0", unknown)
		}
	}
}

// TestS85TelemetryProbeCommandPOSIXStrict 验证扩展后的 TelemetryProbeCommand 严守纯 POSIX 语法（不含 bash 专有特性）。
func TestS85TelemetryProbeCommandPOSIXStrict(t *testing.T) {
	if !strings.Contains(TelemetryProbeCommand, "__NEXUS_DISK__") || !strings.Contains(TelemetryProbeCommand, "__NEXUS_MEM__") {
		t.Fatalf("TelemetryProbeCommand 必须包含 __NEXUS_DISK__ 与 __NEXUS_MEM__ 分段标记: %s", TelemetryProbeCommand)
	}
	if !strings.Contains(TelemetryProbeCommand, "df -P -BG") {
		t.Fatalf("TelemetryProbeCommand 必须保留 df -P -BG 防折行")
	}
	// 静态检查严禁混入 bash 专有语法（dash/sh 会直接报语法错误）
	for _, forbidden := range []string{"[[", "]]", "$(<", "local ", "pipefail", "<<<", "&>"} {
		if strings.Contains(TelemetryProbeCommand, forbidden) {
			t.Fatalf("TelemetryProbeCommand 混入了非 POSIX 语法 %q: %s", forbidden, TelemetryProbeCommand)
		}
	}

	// 若当前环境具备 dash/sh/bash，执行真实解析器语法校验（-n）
	candidates := []struct {
		bin  string
		args []string
	}{
		{"dash", []string{"-n", "-c", TelemetryProbeCommand}},
		{"sh", []string{"-n", "-c", TelemetryProbeCommand}},
		{"bash", []string{"--posix", "-n", "-c", TelemetryProbeCommand}},
	}
	if runtime.GOOS == "windows" {
		candidates = append(candidates, struct {
			bin  string
			args []string
		}{`C:\Program Files\Git\bin\sh.exe`, []string{"--posix", "-n", "-c", TelemetryProbeCommand}})
	}
	for _, candidate := range candidates {
		path, err := exec.LookPath(candidate.bin)
		if err != nil {
			continue
		}
		// Windows system32\bash.exe 在无 WSL 发行版时会直接返回错误，跳过无发行版占位器
		if runtime.GOOS == "windows" && strings.EqualFold(candidate.bin, "bash") && strings.Contains(strings.ToLower(path), "system32") {
			continue
		}
		out, runErr := exec.CommandContext(t.Context(), path, candidate.args...).CombinedOutput()
		if runErr != nil {
			t.Fatalf("%s 语法校验失败: %v\n输出=%s", candidate.bin, runErr, string(out))
		}
	}
}

// TestS85ParseTelemetryProbeMemoryAndCgroupClamping 全面验证 __NEXUS_MEM__ 解析、cgroup v2/v1 防虚报钳位与旧版向下兼容。
func TestS85ParseTelemetryProbeMemoryAndCgroupClamping(t *testing.T) {
	const (
		giBBytes = 1024 * 1024 * 1024
		giBKiB   = 1024 * 1024
	)

	t.Run("真实L4宿主机无容器限额", func(t *testing.T) {
		sample := strings.Join([]string{
			"23034, 1024, 12, 48, NVIDIA L4",
			"__NEXUS_DISK__",
			"Filesystem     1G-blocks  Used Available Use% Mounted on",
			"/dev/sda1           236G   41G      195G  18% /content",
			"__NEXUS_MEM__",
			"mem_total_kb=54525952", // 52 GiB
			"mem_avail_kb=53477376", // 51 GiB
			"cg2_max=max",
			"cg2_cur=1073741824",
		}, "\n")
		tel := ParseTelemetryProbeOutput(sample)
		if tel == nil {
			t.Fatal("合法完整输出不应返回 nil")
		}
		if !tel.RAMObserved || tel.RAMTotalGB != 52.0 || tel.RAMAvailGB != 51.0 {
			t.Fatalf("无容器限额时应原样上报 52/51 GiB，实际 %+v", tel)
		}
		if tel.VRAMTotalGB != 22.49 || tel.DiskTotalGB != 236 || tel.DiskUsedGB != 41 {
			t.Fatalf("原有 GPU/磁盘解析受影响: %+v", tel)
		}
	})

	t.Run("cgroup_v2限额钳位防止宿主机虚报", func(t *testing.T) {
		// 宿主机 128 GiB 总/110 GiB 可用，但容器 cgroup v2 限额 52 GiB、已用 1 GiB -> 必须钳位到 52/51 GiB
		sample := strings.Join([]string{
			"23034, 2048, 20, 50, NVIDIA L4",
			"__NEXUS_DISK__",
			"Filesystem 1G-blocks Used Available Use% Mounted on",
			"/dev/root 200G 30G 170G 15% /content",
			"__NEXUS_MEM__",
			"mem_total_kb=134217728", // 128 GiB
			"mem_avail_kb=115343360", // 110 GiB
			"cg2_max=55834574848",    // 52 GiB
			"cg2_cur=1073741824",     // 1 GiB
		}, "\n")
		tel := ParseTelemetryProbeOutput(sample)
		if tel == nil || !tel.RAMObserved {
			t.Fatalf("cgroup v2 有效输出应标记 RAMObserved=true，实际 %+v", tel)
		}
		if tel.RAMTotalGB != 52.0 || tel.RAMAvailGB != 51.0 {
			t.Fatalf("cgroup v2 防虚报钳位失效：got=(total=%.2f, avail=%.2f) want=(52.00, 51.00)", tel.RAMTotalGB, tel.RAMAvailGB)
		}
	})

	t.Run("cgroup_v2受宿主机物理剩余内存更紧约束", func(t *testing.T) {
		// 宿主机物理可用仅剩 8 GiB，容器 cgroup 剩余 51 GiB -> 可用内存须取较小值 8 GiB
		sample := strings.Join([]string{
			"__NEXUS_MEM__",
			"mem_total_kb=134217728", // 128 GiB
			"mem_avail_kb=8388608",   // 8 GiB
			"cg2_max=55834574848",    // 52 GiB
			"cg2_cur=1073741824",     // 1 GiB
		}, "\n")
		tel := ParseTelemetryProbeOutput(sample)
		if tel == nil || !tel.RAMObserved || tel.RAMTotalGB != 52.0 || tel.RAMAvailGB != 8.0 {
			t.Fatalf("宿主机物理可用更低时应钳位到 52/8 GiB，实际 %+v", tel)
		}
	})

	t.Run("cgroup_v2已用量超限额防无符号下溢", func(t *testing.T) {
		sample := strings.Join([]string{
			"__NEXUS_MEM__",
			"mem_total_kb=67108864", // 64 GiB
			"mem_avail_kb=33554432", // 32 GiB
			"cg2_max=17179869184",   // 16 GiB
			"cg2_cur=18253611008",   // 17 GiB（瞬时超限）
		}, "\n")
		tel := ParseTelemetryProbeOutput(sample)
		if tel == nil || !tel.RAMObserved || tel.RAMTotalGB != 16.0 || tel.RAMAvailGB != 0.0 {
			t.Fatalf("cgroup 用量超限额时可用内存必须安全夹紧为 0，实际 %+v", tel)
		}
	})

	t.Run("cgroup_v1限额钳位与无限制大数忽略", func(t *testing.T) {
		// 场景 A：有效 v1 限额 24 GiB、已用 4 GiB，宿主机 128/100 GiB -> 钳位为 24/20 GiB
		clamped := strings.Join([]string{
			"__NEXUS_MEM__",
			"mem_total_kb=134217728", // 128 GiB
			"mem_avail_kb=104857600", // 100 GiB
			"cg1_max=25769803776",    // 24 GiB
			"cg1_cur=4294967296",     // 4 GiB
		}, "\n")
		tel1 := ParseTelemetryProbeOutput(clamped)
		if tel1 == nil || !tel1.RAMObserved || tel1.RAMTotalGB != 24.0 || tel1.RAMAvailGB != 20.0 {
			t.Fatalf("cgroup v1 限额钳位失效：got=%+v want=24/20", tel1)
		}

		// 场景 B：v1 无限制 sentinel（9223372036854771712 >= hostTotal）必须自动忽略，沿用宿主机 64/48 GiB
		unlimited := strings.Join([]string{
			"__NEXUS_MEM__",
			"mem_total_kb=67108864", // 64 GiB
			"mem_avail_kb=50331648", // 48 GiB
			"cg1_max=9223372036854771712",
			"cg1_cur=2147483648",
		}, "\n")
		tel2 := ParseTelemetryProbeOutput(unlimited)
		if tel2 == nil || !tel2.RAMObserved || tel2.RAMTotalGB != 64.0 || tel2.RAMAvailGB != 48.0 {
			t.Fatalf("cgroup v1 无限制大数不应误触发钳位：got=%+v want=64/48", tel2)
		}
		_ = giBBytes
		_ = giBKiB
	})

	t.Run("旧版不含__NEXUS_MEM__分段零报错向下兼容", func(t *testing.T) {
		legacy := strings.Join([]string{
			"24576, 6144, 67, 63, NVIDIA L4",
			"__NEXUS_DISK__",
			"Filesystem 1G-blocks Used Available Use% Mounted on",
			"/dev/sda1 236G 42G 194G 18% /content",
		}, "\n")
		tel := ParseTelemetryProbeOutput(legacy)
		if tel == nil {
			t.Fatal("旧版探针输出不应返回 nil")
		}
		if tel.RAMObserved || tel.RAMTotalGB != 0 || tel.RAMAvailGB != 0 {
			t.Fatalf("旧版不含内存段时必须保持 RAMObserved=false 且零值，实际 %+v", tel)
		}
		if tel.VRAMTotalGB != 24 || tel.DiskTotalGB != 236 {
			t.Fatalf("旧版显存或磁盘解析异常: %+v", tel)
		}
	})
}

// TestS85ObserveRuntimeScriptPureLF 验证 observe_runtime.py 严格纯 LF 且包含 strata 观测路径模式。
func TestS85ObserveRuntimeScriptPureLF(t *testing.T) {
	if strings.Contains(observeRuntimeScript, "\r\n") {
		t.Fatal("observe_runtime.py 必须保持纯 LF 换行符")
	}
	if !strings.Contains(observeRuntimeScript, "(?:mm|gguf|strata)_path_") || !strings.Contains(observeRuntimeScript, `("mm", "gguf", "strata")`) {
		t.Fatal("observe_runtime.py 缺少 strata 远端实例只读观测模式")
	}
}
