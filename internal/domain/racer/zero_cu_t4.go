package racer

import (
	"fmt"
	"strings"
)

// prepareZeroCUT4 固定单次标准 T4 派发边界；不能把错误的账号选择退化为全池。
func prepareZeroCUT4(req *StartRacerRequest) error {
	if len(req.AccountIDs) != 1 || strings.TrimSpace(req.AccountIDs[0]) == "" {
		return fmt.Errorf("%w: 0 CU 档位需要指定一个算力账号", ErrInvalidRacerInput)
	}
	if len(req.GPUPriority) != 0 {
		if len(req.GPUPriority) != 1 {
			return fmt.Errorf("%w: 0 CU 档位只支持标准 T4", ErrInvalidRacerInput)
		}
		g := strings.ToUpper(strings.TrimSpace(req.GPUPriority[0]))
		if g != "T4" && g != "T4-16GB" {
			return fmt.Errorf("%w: 0 CU 档位只支持标准 T4", ErrInvalidRacerInput)
		}
	}
	if req.MultiRegionEnabled || len(req.RegionCodes) != 0 || (req.IncludeDirectRegion != nil && !*req.IncludeDirectRegion) {
		return fmt.Errorf("%w: 0 CU 档位仅支持本机直连", ErrInvalidRacerInput)
	}
	if req.MaxAttempts > 1 || req.RegionProbeConcurrency > 1 || req.MinVRAMGB != 0 {
		return fmt.Errorf("%w: 0 CU 档位仅支持单次申请标准 T4", ErrInvalidRacerInput)
	}
	if strings.TrimSpace(req.Name) == "" {
		req.Name = "0 CU · 尝试 T4"
	}
	req.AccountIDs = []string{strings.TrimSpace(req.AccountIDs[0])}
	req.GPUPriority = []string{"T4-16GB"}
	req.MaxAttempts = 1
	req.RegionProbeConcurrency = 1
	return nil
}

func (a accountAvailability) reason(zeroCUT4 bool) string {
	if len(a.reasons) > 0 {
		reason := strings.Join(a.reasons, "。")
		if len(a.deniedIDs) > 0 {
			reason += "。请同步账号权益或选择其他显卡"
		}
		if !zeroCUT4 && a.zeroBalance > 0 {
			reason += "。零余额账号可以尝试「0 CU · 尝试 T4」"
		}
		return reason
	}
	if zeroCUT4 {
		return "所选账号无法申请 0 CU 档位，请确认已接入算力账号、状态正常并已同步余额为 0 CU"
	}
	return "当前暂无可用的健康算力账号，请先在「账号」页接入账号后再启动抢卡"
}
