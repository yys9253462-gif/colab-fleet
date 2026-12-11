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
	if len(req.GPUPriority) != 0 && (len(req.GPUPriority) != 1 || req.GPUPriority[0] != "T4-16GB") {
		return fmt.Errorf("%w: 0 CU 档位只支持标准 T4", ErrInvalidRacerInput)
	}
	if req.MultiRegionEnabled || len(req.RegionCodes) != 0 || (req.IncludeDirectRegion != nil && !*req.IncludeDirectRegion) {
		return fmt.Errorf("%w: 0 CU 档位仅支持本机直连", ErrInvalidRacerInput)
	}
	if req.MaxAttempts > 1 || req.RegionProbeConcurrency > 1 || req.MinVRAMGB != 0 || (req.AutoKeepAlive != nil && *req.AutoKeepAlive) {
		return fmt.Errorf("%w: 0 CU 档位仅支持单次申请标准 T4，使用该档位时请关闭自动保活", ErrInvalidRacerInput)
	}
	if strings.TrimSpace(req.Name) == "" {
		req.Name = "0 CU · 尝试 T4"
	}
	req.AccountIDs = []string{strings.TrimSpace(req.AccountIDs[0])}
	req.GPUPriority = []string{"T4-16GB"}
	req.MaxAttempts = 1
	req.RegionProbeConcurrency = 1
	keepAlive := false
	req.AutoKeepAlive = &keepAlive
	return nil
}

func (a accountAvailability) reason(zeroCUT4 bool) string {
	if zeroCUT4 {
		return "所选账号无法申请 0 CU 档位，请确认已接入算力账号、状态正常并已同步余额为 0 CU"
	}
	if a.zeroBalance > 0 {
		return fmt.Sprintf("有 %d 个算力账号的余额为 0 CU，普通抢卡没有可用账号。可以选择「0 CU · 尝试 T4」并指定一个账号。", a.zeroBalance)
	}
	return "当前暂无可用的健康算力账号，请先在「账号」页接入账号后再启动抢卡"
}
