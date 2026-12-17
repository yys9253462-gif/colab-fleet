package racer

import (
	"math"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 旧分配器将未知型号按 T4 处理，全空时回退到 G4。按实际会发出的型号核对，
// 避免把旧参数中的空档位留在被裁剪的队列中，触发未经权限验证的回退。
func dispatchableGPUChoices(priority []string) []string {
	out := make([]string, 0, len(priority))
	for _, tier := range priority {
		switch colab.ToAccelerator(tier) {
		case "NONE":
			continue
		case "T4":
			if !strings.Contains(strings.ToUpper(tier), "T4") {
				tier = "T4"
			}
		}
		out = append(out, tier)
	}
	if len(out) == 0 {
		return []string{"G4"}
	}
	return out
}

// legacyDefaultGPUPriority 是未指定档位时的原默认三档（40 GB 以内按此顺序，避免无故改抢更贵的大卡）。
var legacyDefaultGPUPriority = []string{"A100-40GB", "L4-24GB", "T4-16GB"}

// largeDefaultGPUPriority 在显存下限超过原默认三档时补充的大显存档位，按显存从小到大。
var largeDefaultGPUPriority = []string{"A100-80GB", "H100-80GB", "G4-Blackwell-96GB"}

// defaultGPUPriority 返回未指定档位时的默认候选：原默认三档里有达标的就只用它们，
// 否则改用达到下限的大显存档位。下限超过全部档位时返回空。
func defaultGPUPriority(minGB float64) []string {
	if choices := acceptableGPUChoices(legacyDefaultGPUPriority, minGB); len(choices) > 0 {
		return slices.Clone(legacyDefaultGPUPriority)
	}
	return acceptableGPUChoices(largeDefaultGPUPriority, minGB)
}

// maxDefaultTierVRAMGB 返回默认档位里最大的标称显存，用于下限超出时的提示。
func maxDefaultTierVRAMGB() float64 {
	largest := 0.0
	for _, tier := range largeDefaultGPUPriority {
		largest = max(largest, tierCapacityGB(tier))
	}
	return largest
}

// acceptableGPUChoices 返回派发与验收共用的档位：按 dispatchableGPUChoices 的规则改写，
// 再去掉标称显存上限达不到下限的档位。不做 G4 回退，结果为空表示没有能通过验收的组合。
// 未限定容量的 A100 可能分到 80 GB 档，按 80 GB 计；TPU 等未知显存的档位不按显存剔除。
func acceptableGPUChoices(priority []string, minGB float64) []string {
	out := make([]string, 0, len(priority))
	for _, tier := range priority {
		if strings.TrimSpace(tier) == "" || colab.ToAccelerator(tier) == "NONE" {
			continue
		}
		mapped := dispatchableGPUChoices([]string{tier})[0]
		if minGB > 0 && tierCapacityGB(mapped) < minGB {
			continue
		}
		if !slices.Contains(out, mapped) {
			out = append(out, mapped)
		}
	}
	return out
}

// tierCapacityGB 返回档位可能分到的最大标称显存，未知返回极大值。
func tierCapacityGB(tier string) float64 {
	upper := strings.ToUpper(tier)
	switch colab.ToAccelerator(tier) {
	case "A100":
		if strings.Contains(upper, "40") && !strings.Contains(upper, "80") {
			return 40
		}
		return 80
	case "H100":
		return 80
	case "G4", "L4", "T4":
		return colab.GetGPUSpec(tier).VRAMGB
	default:
		return math.MaxFloat64
	}
}

// AcceleratorPriority 将抢卡优先级列表展开并去重为谷歌标准加速器队列（兼容历史混合写法 A100/H100）。
func AcceleratorPriority(priority []string) []string {
	seen := make(map[string]struct{}, len(priority)+1)
	out := make([]string, 0, len(priority)+1)
	add := func(accel string) {
		if accel == "" || accel == "NONE" {
			return
		}
		if _, ok := seen[accel]; ok {
			return
		}
		seen[accel] = struct{}{}
		out = append(out, accel)
	}
	for _, raw := range priority {
		upper := strings.ToUpper(strings.TrimSpace(raw))
		if upper == "" {
			continue
		}
		if strings.Contains(upper, "A100/H100") || strings.Contains(upper, "H100/A100") {
			add("H100")
			add("A100")
			continue
		}
		add(colab.ToAccelerator(raw))
	}
	if len(out) == 0 {
		out = append(out, "G4")
	}
	return out
}
