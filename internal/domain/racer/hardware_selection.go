package racer

import (
	"fmt"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func allocationRejection(priorities []string, minGB float64, result *AllocateResult) string {
	if anonymousCLICard(result) {
		return "复核找回的官方 CLI 实例没有会话名，无法建立连接"
	}
	device := strings.ToUpper(strings.TrimSpace(result.GPUType))
	if device == "" {
		return "未能核对云端返回的显卡型号"
	}
	spec, known := colab.OfficialGPUSpecs[device]
	if !known {
		spec, known = colab.OfficialGPUSpecs[colab.NormalizeGPULabel(device, result.VerifiedVRAMGB)]
	}
	if spec.Accelerator == "A100" && (result.VerifiedVRAMGB <= 0 || device == "A100") {
		return "分配到 A100，但未能核对设备型号与显存"
	}
	// 驱动会预留部分显存。只对已实测确认的 A100 档位按标称容量选卡，入池仍保存原始读数。
	capacity := result.VerifiedVRAMGB
	if spec.Accelerator == "A100" && (device == "A100-40GB" || device == "A100-80GB") &&
		capacity >= spec.VRAMGB*0.9 && capacity <= spec.VRAMGB+1 {
		capacity = spec.VRAMGB
	}
	if minGB > 0 && capacity < minGB {
		return fmt.Sprintf("分配到 %s，显存 %g GB 低于下限 %g GB", result.GPUType, capacity, minGB)
	}
	deviceTPU := ""
	if !known {
		deviceTPU = tpuAccelerator(device)
	}
	for _, rawTier := range priorities {
		for _, tier := range expandTierTokens(rawTier) {
			upper := strings.ToUpper(strings.TrimSpace(tier))
			if !known {
				if device != "" && upper == device {
					return ""
				}
				if deviceTPU != "" && tpuAccelerator(upper) == deviceTPU {
					return ""
				}
				continue
			}
			if !strings.Contains(upper, spec.Accelerator) && !(spec.Accelerator == "G4" && strings.Contains(upper, "BLACKWELL")) {
				continue
			}
			if spec.Accelerator != "A100" {
				return ""
			}
			switch {
			case strings.Contains(upper, "80"):
				if strings.Contains(device, "80") {
					return ""
				}
			case strings.Contains(upper, "40"):
				if strings.Contains(device, "40") {
					return ""
				}
			default:
				// 历史优先级「A100」和「A100/H100」均未限定容量。
				return ""
			}
		}
	}
	return fmt.Sprintf("实测为 %s（%.1f GB），不在所选档位 %s 中", result.GPUType, result.VerifiedVRAMGB, strings.Join(priorities, " / "))
}

// 复核按型号认领的 [?] 实例没有本地会话名，官方 CLI 无法为它建隧道，部署与训练都不可用。
// 这类卡只能释放，不能入池；它也不是“型号暂不可核实”，不应惩罚出口或账号。
func anonymousCLICard(result *AllocateResult) bool {
	return result != nil && result.ManagedCLI && !result.PublicV1Beta && strings.TrimSpace(result.CLISessionName) == ""
}
