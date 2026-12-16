package accounts

import (
	"encoding/json"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

const hardwareTTL = 24 * time.Hour

type hardwareSnapshot struct {
	EligibleGPUs      []string `json:"eligible_gpus"`
	IneligibleGPUs    []string `json:"ineligible_gpus"`
	EligibleTPUs      []string `json:"eligible_tpus"`
	IneligibleTPUs    []string `json:"ineligible_tpus"`
	HardwareStatus    string   `json:"hardware_status"`
	HardwareCheckedAt string   `json:"hardware_checked_at,omitempty"`
}

func recentObservation(at string, now time.Time, ttl time.Duration) bool {
	t, ok := core.ParseUTCTimestamp(at)
	return ok && !t.After(now) && now.Sub(t) < ttl
}

func (h hardwareSnapshot) fresh(now time.Time) bool {
	return h.HardwareStatus == "ok" && recentObservation(h.HardwareCheckedAt, now, hardwareTTL)
}

func (h hardwareSnapshot) permits(family string) bool {
	switch family {
	case "T4", "L4", "A100", "H100", "G4":
		return !slices.Contains(h.IneligibleGPUs, family) && (h.EligibleGPUs == nil || slices.Contains(h.EligibleGPUs, family))
	case "V5E1", "V6E1":
		return !slices.Contains(h.IneligibleTPUs, family) && (h.EligibleTPUs == nil || slices.Contains(h.EligibleTPUs, family))
	}
	return true
}

// FilterAllowedGPUs 只使用有效期内的云端证据。保留请求的具体型号与顺序，未知权限按原流程处理。
func FilterAllowedGPUs(raw string, requested []string, now time.Time) []string {
	var h hardwareSnapshot
	if raw == "" || raw == "{}" || json.Unmarshal([]byte(raw), &h) != nil || !h.fresh(now) {
		return requested
	}
	out := make([]string, 0, len(requested))
	for _, tier := range requested {
		name := strings.ToUpper(strings.TrimSpace(tier))
		if strings.Contains(name, "A100/H100") || strings.Contains(name, "H100/A100") {
			a, b := h.permits("A100"), h.permits("H100")
			switch {
			case a && b:
				out = append(out, tier)
			case a:
				out = append(out, "A100")
			case b:
				out = append(out, "H100")
			}
			continue
		}
		family := colab.ToAccelerator(tier)
		if family == "T4" && !strings.Contains(name, "T4") || h.permits(family) {
			out = append(out, tier)
		}
	}
	return out
}
