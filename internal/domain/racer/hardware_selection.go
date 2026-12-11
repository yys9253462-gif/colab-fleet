package racer

import (
	"fmt"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func allocationRejection(priorities []string, minGB float64, result *AllocateResult) string {
	device := strings.ToUpper(strings.TrimSpace(result.GPUType))
	if device == "" {
		return "未能核对云端返回的显卡型号"
	}
	if minGB > 0 && result.VerifiedVRAMGB < minGB {
		return fmt.Sprintf("分配到 %s，显存 %.1f GB 低于下限 %.1f GB", result.GPUType, result.VerifiedVRAMGB, minGB)
	}
	spec, known := colab.OfficialGPUSpecs[device]
	if !known {
		spec, known = colab.OfficialGPUSpecs[colab.NormalizeGPULabel(device, result.VerifiedVRAMGB)]
	}
	if spec.Accelerator == "A100" && (result.VerifiedVRAMGB <= 0 || device == "A100") {
		return "分配到 A100，但未能核对设备型号与显存"
	}
	for _, tier := range priorities {
		upper := strings.ToUpper(tier)
		if !known {
			if device != "" && upper == device {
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
	return fmt.Sprintf("实测为 %s（%.1f GB），不在所选档位 %s 中", result.GPUType, result.VerifiedVRAMGB, strings.Join(priorities, " / "))
}
