package racer

import (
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
