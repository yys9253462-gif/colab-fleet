package colab

import (
	"math"
	"os/exec"
	"reflect"
	"strings"
	"testing"
)

// TestS68AuthoritativeSpecsAndHelpers 验证 S68 包 A 唯一权威硬件规格、真实物理显存与计算单元基准费率注册表。
func TestS68AuthoritativeSpecsAndHelpers(t *testing.T) {
	type expectSpec struct {
		canonicalTier   string
		accelerator     string
		acceleratorKind string
		vramGB          float64
		usableVRAMGB    float64
		cuPerHour       float64
		minRateRatio    float64
		maxRateRatio    float64
		aliases         []string
	}

	cases := []expectSpec{
		{
			canonicalTier:   "T4-16GB",
			accelerator:     "T4",
			acceleratorKind: AcceleratorKindGPU,
			vramGB:          16.0,
			usableVRAMGB:    15.00,
			cuPerHour:       1.32,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"T4-16GB", "T4", "t4", " T4 ", "NVIDIA Tesla T4"},
		},
		{
			canonicalTier:   "L4-24GB",
			accelerator:     "L4",
			acceleratorKind: AcceleratorKindGPU,
			vramGB:          24.0,
			usableVRAMGB:    22.49,
			cuPerHour:       2.73,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"L4-24GB", "L4", "l4 ", "NVIDIA L4"},
		},
		{
			canonicalTier:   "A100-40GB",
			accelerator:     "A100",
			acceleratorKind: AcceleratorKindGPU,
			vramGB:          40.0,
			usableVRAMGB:    39.59,
			cuPerHour:       11.77,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"A100-40GB", "A100", "a100", "NVIDIA A100-SXM4-40GB"},
		},
		{
			canonicalTier:   "A100-80GB",
			accelerator:     "A100",
			acceleratorKind: AcceleratorKindGPU,
			vramGB:          80.0,
			usableVRAMGB:    79.15,
			cuPerHour:       14.50,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"A100-80GB", "a100-80gb", "NVIDIA A100-SXM4-80GB"},
		},
		{
			canonicalTier:   "H100-80GB",
			accelerator:     "H100",
			acceleratorKind: AcceleratorKindGPU,
			vramGB:          80.0,
			usableVRAMGB:    79.15,
			cuPerHour:       19.60,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"H100-80GB", "H100", "h100 ", "A100/H100-80GB", "NVIDIA H100 80GB HBM3"},
		},
		{
			canonicalTier:   "G4-Blackwell-96GB",
			accelerator:     "G4",
			acceleratorKind: AcceleratorKindGPU,
			vramGB:          96.0,
			usableVRAMGB:    95.59,
			cuPerHour:       12.35,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases: []string{
				"G4-Blackwell-96GB",
				"G4",
				"g4",
				"RTX PRO 6000 BLACKWELL SERVER EDITION",
				"rtx pro 6000 blackwell server edition",
			},
		},
		{
			canonicalTier:   "V5E1",
			accelerator:     "V5E1",
			acceleratorKind: AcceleratorKindTPU,
			vramGB:          16.0,
			usableVRAMGB:    16.00,
			cuPerHour:       2.00,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"V5E1", "v5e1 ", "V5E", "V5E-1", "TPU-v5e-1", "V5P", "V2-8", "V28", "TPU", " tpu "},
		},
		{
			canonicalTier:   "V6E1",
			accelerator:     "V6E1",
			acceleratorKind: AcceleratorKindTPU,
			vramGB:          32.0,
			usableVRAMGB:    32.00,
			cuPerHour:       3.50,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"V6E1", "v6e1 ", "V6E", "V6E-1", "TPU-v6e-1"},
		},
		{
			canonicalTier:   "RTX-4090",
			accelerator:     "NONE",
			acceleratorKind: AcceleratorKindSSH,
			vramGB:          24.0,
			usableVRAMGB:    24.00,
			cuPerHour:       0.0,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"RTX-4090", "NVIDIA GeForce RTX 4090"},
		},
		{
			canonicalTier:   "CPU",
			accelerator:     "CPU",
			acceleratorKind: AcceleratorKindCPU,
			vramGB:          0.0,
			usableVRAMGB:    0.0,
			cuPerHour:       0.0,
			minRateRatio:    0.5,
			maxRateRatio:    1.6,
			aliases:         []string{"CPU", "cpu", "NONE", "None", "VARIANT_CPU"},
		},
	}

	for _, tc := range cases {
		for _, alias := range tc.aliases {
			spec, ok := LookupGPUSpec(alias)
			if !ok {
				t.Fatalf("LookupGPUSpec(%q) 未命中权威注册表，预期档位 %s", alias, tc.canonicalTier)
			}
			if spec.CanonicalTier != tc.canonicalTier || spec.Label != tc.canonicalTier {
				t.Fatalf("LookupGPUSpec(%q) 规范档位不符：got=(tier=%q,label=%q) want=%q", alias, spec.CanonicalTier, spec.Label, tc.canonicalTier)
			}
			if spec.Accelerator != tc.accelerator || spec.AcceleratorKind != tc.acceleratorKind {
				t.Fatalf("LookupGPUSpec(%q) 加速器属性不符：got=(acc=%q,kind=%q) want=(%q,%q)", alias, spec.Accelerator, spec.AcceleratorKind, tc.accelerator, tc.acceleratorKind)
			}
			if math.Abs(spec.VRAMGB-tc.vramGB) > 1e-9 || math.Abs(spec.UsableVRAMGB-tc.usableVRAMGB) > 1e-9 {
				t.Fatalf("LookupGPUSpec(%q) 显存参数不符：got=(vram=%.2f,usable=%.2f) want=(%.2f,%.2f)", alias, spec.VRAMGB, spec.UsableVRAMGB, tc.vramGB, tc.usableVRAMGB)
			}
			if math.Abs(spec.CUPerHour-tc.cuPerHour) > 1e-9 {
				t.Fatalf("LookupGPUSpec(%q) 费率不符：got=%.4f want=%.4f", alias, spec.CUPerHour, tc.cuPerHour)
			}
			if math.Abs(spec.MinRateRatio-tc.minRateRatio) > 1e-9 || math.Abs(spec.MaxRateRatio-tc.maxRateRatio) > 1e-9 {
				t.Fatalf("LookupGPUSpec(%q) 围栏比例不符：got=[%.2f,%.2f] want=[%.2f,%.2f]", alias, spec.MinRateRatio, spec.MaxRateRatio, tc.minRateRatio, tc.maxRateRatio)
			}
			if gotTier := CanonicalGPUTier(alias); gotTier != tc.canonicalTier {
				t.Fatalf("CanonicalGPUTier(%q)=%q, want %q", alias, gotTier, tc.canonicalTier)
			}
			if gotRate := DefaultCURateForGPU(alias); math.Abs(gotRate-tc.cuPerHour) > 1e-9 {
				t.Fatalf("DefaultCURateForGPU(%q)=%.4f, want %.4f", alias, gotRate, tc.cuPerHour)
			}
			if gotUsable := UsableVRAMForGPU(alias); math.Abs(gotUsable-tc.usableVRAMGB) > 1e-9 {
				t.Fatalf("UsableVRAMForGPU(%q)=%.2f, want %.2f", alias, gotUsable, tc.usableVRAMGB)
			}
			wantTPU := tc.acceleratorKind == AcceleratorKindTPU
			if gotTPU := IsTPUAccelerator(alias); gotTPU != wantTPU {
				t.Fatalf("IsTPUAccelerator(%q)=%v, want %v", alias, gotTPU, wantTPU)
			}
		}
	}

	// 空字符串归属 CPU 档位（CanonicalGPUTier/费率/显存），但 LookupGPUSpec("") 保持 false 以保留游离扫描缺失型号告警。
	if CanonicalGPUTier("") != "CPU" || CanonicalGPUTier("   ") != "CPU" {
		t.Fatalf("空字符串应规范化为 CPU，实际 %q / %q", CanonicalGPUTier(""), CanonicalGPUTier("   "))
	}
	if DefaultCURateForGPU("") != 0 || UsableVRAMForGPU("") != 0 {
		t.Fatalf("空字符串费率与可用显存必须为 0")
	}
	if _, ok := LookupGPUSpec(""); ok {
		t.Fatalf("LookupGPUSpec(\"\") 不应视为已识别的硬件型号")
	}

	// 未知型号绝不静默回退 T4。
	for _, unknown := range []string{"V100-32GB", "B200-192GB", "TPU-X"} {
		if _, ok := LookupGPUSpec(unknown); ok {
			t.Fatalf("LookupGPUSpec(%q) 不应识别未知型号", unknown)
		}
		if DefaultCURateForGPU(unknown) != 0 || UsableVRAMForGPU(unknown) != 0 {
			t.Fatalf("未知型号 %q 费率与可用显存必须为 0", unknown)
		}
	}
	if !IsTPUAccelerator("TPU-X") {
		t.Fatalf("IsTPUAccelerator 应识别含 TPU 标识的变体")
	}
}

// TestS68AllCanonicalSpecsOrderAndImmutability 验证 AllCanonicalSpecs 排序稳定且返回隔离副本。
func TestS68AllCanonicalSpecsOrderAndImmutability(t *testing.T) {
	first := AllCanonicalSpecs()
	wantOrder := []string{
		"T4-16GB",
		"L4-24GB",
		"A100-40GB",
		"A100-80GB",
		"H100-80GB",
		"G4-Blackwell-96GB",
		"V5E1",
		"V6E1",
		"RTX-4090",
		"CPU",
	}
	gotOrder := make([]string, 0, len(first))
	for _, s := range first {
		gotOrder = append(gotOrder, s.CanonicalTier)
	}
	if !reflect.DeepEqual(gotOrder, wantOrder) {
		t.Fatalf("AllCanonicalSpecs 档位排序不符：got=%v want=%v", gotOrder, wantOrder)
	}

	// 修改返回副本不得污染全局注册表。
	first[0].CUPerHour = 999.0
	second := AllCanonicalSpecs()
	if math.Abs(second[0].CUPerHour-1.32) > 1e-9 {
		t.Fatalf("修改 AllCanonicalSpecs 返回值污染了全局注册表：got=%.2f", second[0].CUPerHour)
	}
}

// TestS68PublicHardwareSpecEliminatesTPUZeroAndCaseMismatch 验证 PublicHardwareSpec 彻底走 LookupGPUSpec，消除大小写/空白与 TPU 冷启动归零。
func TestS68PublicHardwareSpecEliminatesTPUZeroAndCaseMismatch(t *testing.T) {
	cases := []struct {
		raw      string
		wantTier string
		wantRate float64
		wantVRAM float64
	}{
		{"v5e1 ", "V5E1", 2.00, 16.0},
		{"V6E1", "V6E1", 3.50, 32.0},
		{"TPU", "V5E1", 2.00, 16.0},
		{"v2-8", "V5E1", 2.00, 16.0},
		{"t4 ", "T4-16GB", 1.32, 16.0},
		{"l4", "L4-24GB", 2.73, 24.0},
		{"RTX PRO 6000 BLACKWELL SERVER EDITION", "G4-Blackwell-96GB", 12.35, 96.0},
		{"None", "CPU", 0.0, 0.0},
		{"VARIANT_CPU", "CPU", 0.0, 0.0},
	}
	for _, tc := range cases {
		got := (ListedAssignment{Accelerator: tc.raw}).PublicHardwareSpec()
		if got.Label != tc.wantTier || got.CanonicalTier != tc.wantTier || math.Abs(got.CUPerHour-tc.wantRate) > 1e-9 || math.Abs(got.VRAMGB-tc.wantVRAM) > 1e-9 {
			t.Fatalf("PublicHardwareSpec(%q) 结果不符：got=%+v want=(tier=%s,rate=%.2f,vram=%.1f)", tc.raw, got, tc.wantTier, tc.wantRate, tc.wantVRAM)
		}
	}

	unknown := (ListedAssignment{Accelerator: " B200-192GB "}).PublicHardwareSpec()
	if unknown.Label != "B200-192GB" || unknown.CUPerHour != 0 || unknown.VRAMGB != 0 {
		t.Fatalf("未知加速器 PublicHardwareSpec 不应回退计费档位：got=%+v", unknown)
	}
}

// TestS68CLIEntitlementsPreservesFourDecimalPrecision 验证 cli_entitlements.py 保留 4 位小数精度且保持纯 LF 与语法合法。
func TestS68CLIEntitlementsPreservesFourDecimalPrecision(t *testing.T) {
	if strings.Contains(cliEntitlementsScript, "\r\n") {
		t.Fatal("cli_entitlements.py 必须为纯 LF 换行，禁止包含 CRLF")
	}

	python, err := exec.LookPath("python3")
	if err != nil || strings.Contains(python, "WindowsApps") {
		python, err = exec.LookPath("python")
	}
	if err != nil {
		t.Skip("未安装 Python 3")
	}

	const harness = `
import ast, json, sys
src = sys.stdin.buffer.read().decode("utf-8")
ast.parse(src)
ns = {}
exec(compile(src, "cli_entitlements.py", "exec"), ns)
class FakeClient:
    def _issue_request(self, url, **kwargs):
        return {
            "currentBalance": 123.45678,
            "consumptionRateHourly": 2.67564,
            "assignmentsCount": 1,
            "eligibleGpus": ["G4", "L4", "T4"],
            "eligibleTpus": ["V5E1", "V6E1"],
        }
res = ns["usage"](FakeClient())
print(json.dumps(res, sort_keys=True))
`
	cmd := exec.CommandContext(t.Context(), python, "-I", "-B", "-c", harness)
	cmd.Stdin = strings.NewReader(cliEntitlementsScript)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("执行 cli_entitlements.py 精度检验失败：%v 输出=%s", err, string(out))
	}
	info, err := parseCCUInfo(out)
	if err != nil {
		t.Fatalf("解析 cli_entitlements.py 输出失败：%v raw=%q", err, string(out))
	}
	if math.Abs(info.CurrentBalance-123.4568) > 1e-9 {
		t.Fatalf("currentBalance 未保留 4 位小数精度：got=%.6f want=123.4568", info.CurrentBalance)
	}
	if math.Abs(info.ConsumptionRateHourly-2.6756) > 1e-9 {
		t.Fatalf("consumptionRateHourly 未保留 4 位小数精度：got=%.6f want=2.6756", info.ConsumptionRateHourly)
	}
}
