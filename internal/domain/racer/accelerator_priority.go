package racer

import (
	"math"
	"slices"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// tpuAccelerator 判断输入是否对应已知 TPU 加速器（V5E1/V6E1），是则返回其标准名，否则返回空串。
func tpuAccelerator(raw string) string {
	switch accel := colab.ToAccelerator(raw); accel {
	case "V5E1", "V6E1":
		return accel
	default:
		return ""
	}
}

// expandTierTokens 将单个档位（兼容历史 A100/H100 及任意带容量斜杠混合写法）拆分为无歧义的单档列表。
func expandTierTokens(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if !strings.Contains(trimmed, "/") {
		return []string{trimmed}
	}
	parts := strings.Split(trimmed, "/")
	cleaned := make([]string, 0, len(parts))
	for _, p := range parts {
		if s := strings.TrimSpace(p); s != "" {
			cleaned = append(cleaned, s)
		}
	}
	if len(cleaned) == 0 {
		return nil
	}
	// 兼容历史混合写法「A100/H100」「A100/H100-80GB」「A100/H100-40GB」：
	// 保持 H100 优先于 A100 的历史顺序，且前段裸 A100 继承整体末尾容量后缀。
	if len(cleaned) == 2 {
		leftUpper := strings.ToUpper(cleaned[0])
		rightUpper := strings.ToUpper(cleaned[1])
		if leftUpper == "A100" && strings.HasPrefix(rightUpper, "H100") {
			a100Tier := "A100"
			h100Tier := cleaned[1]
			switch {
			case strings.Contains(rightUpper, "80"):
				a100Tier = "A100-80GB"
			case strings.Contains(rightUpper, "40"):
				a100Tier = "A100-40GB"
				h100Tier = "H100"
			}
			return []string{h100Tier, a100Tier}
		}
	}
	return cleaned
}

func normalizeDispatchableTier(tier string) (string, bool) {
	trimmed := strings.TrimSpace(tier)
	if trimmed == "" {
		return "", false
	}
	switch accel := colab.ToAccelerator(trimmed); accel {
	case "NONE":
		return "", false
	case "V5E1", "V6E1":
		// 将 TPU 别名（如 TPU-V5E1）规范化为谷歌标准加速器名，确保派发与验收口径一致。
		return accel, true
	case "T4":
		if !strings.Contains(strings.ToUpper(trimmed), "T4") {
			return "T4", true
		}
		return trimmed, true
	default:
		return trimmed, true
	}
}

// 旧分配器将未知型号按 T4 处理，全空时回退到 G4。按实际会发出的型号核对，
// 避免把旧参数中的空档位、TPU 别名或混合串留在被裁剪的队列中，触发未经权限验证的回退或派发验收失配。
func dispatchableGPUChoices(priority []string) []string {
	out := make([]string, 0, len(priority))
	for _, raw := range priority {
		for _, part := range expandTierTokens(raw) {
			mapped, ok := normalizeDispatchableTier(part)
			if !ok {
				continue
			}
			if !slices.Contains(out, mapped) {
				out = append(out, mapped)
			}
		}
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

// acceptableGPUChoices 返回派发与验收共用的档位：按 dispatchableGPUChoices 的规则拆分并改写，
// 再去掉标称显存上限达不到下限的档位。不做 G4 回退，结果为空表示没有能通过验收的组合。
// 未限定容量的 A100 可能分到 80 GB 档，按 80 GB 计；TPU 无 GPU 显存（按 0 GB 计），设置显存下限时剔除。
func acceptableGPUChoices(priority []string, minGB float64) []string {
	out := make([]string, 0, len(priority))
	for _, raw := range priority {
		for _, part := range expandTierTokens(raw) {
			mapped, ok := normalizeDispatchableTier(part)
			if !ok {
				continue
			}
			if minGB > 0 && tierCapacityGB(mapped) < minGB {
				continue
			}
			if !slices.Contains(out, mapped) {
				out = append(out, mapped)
			}
		}
	}
	return out
}

// tierCapacityGB 返回档位可能分到的最大标称显存；TPU/NONE 返回 0，其他未知返回极大值。
func tierCapacityGB(tier string) float64 {
	if strings.Contains(tier, "/") {
		largest := 0.0
		for _, part := range expandTierTokens(tier) {
			largest = max(largest, tierCapacityGB(part))
		}
		return largest
	}
	upper := strings.ToUpper(strings.TrimSpace(tier))
	switch colab.ToAccelerator(upper) {
	case "A100":
		if strings.Contains(upper, "40") && !strings.Contains(upper, "80") {
			return 40
		}
		return 80
	case "H100":
		return 80
	case "G4", "L4", "T4":
		return colab.GetGPUSpec(tier).VRAMGB
	case "V5E1", "V6E1", "NONE":
		return 0
	default:
		return math.MaxFloat64
	}
}

// AcceleratorPriority 将抢卡优先级列表展开并去重为谷歌标准加速器队列（兼容历史及带容量斜杠混合写法）。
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
		for _, part := range expandTierTokens(raw) {
			add(colab.ToAccelerator(part))
		}
	}
	if len(out) == 0 {
		out = append(out, "G4")
	}
	return out
}
