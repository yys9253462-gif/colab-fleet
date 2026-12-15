package colab

import (
	"context"
	"errors"
	"maps"
	"strings"
)

// 未定位消费与临时用量读取失败有不同的重试和告警策略。
var (
	ErrUnlocatedCount = errors.New("官方实例数多于可见清单")
	ErrUnlocatedRate  = errors.New("实例清单为空但仍有消费")
	ErrCLIUsageRead   = errors.New("未能读取官方 CLI 用量")
)

func UnlocatedBilling(info *CCUInfo, visible int) error {
	if info == nil || info.BalanceUnavailable {
		return nil
	}
	if info.AssignmentsCount > visible {
		return ErrUnlocatedCount
	}
	if visible == 0 && info.ConsumptionRateHourly > 0 {
		return ErrUnlocatedRate
	}
	return nil
}

// LegacyInventoryEndpoints checks the separately reported account count before
// treating a legacy inventory as complete. A paid balance is not required.
func LegacyInventoryEndpoints(info *CCUInfo, list []ListedAssignment) (map[string]bool, error) {
	endpoints := make(map[string]bool, len(list))
	for _, item := range list {
		ep := strings.TrimSpace(item.Endpoint)
		if ep == "" || endpoints[ep] {
			return nil, errors.New("Colab 返回空白或重复端点，无法核实实例清单")
		}
		endpoints[ep] = true
	}
	if info == nil || info.BalanceUnavailable || info.AssignmentsCount != len(endpoints) || len(endpoints) == 0 && info.ConsumptionRateHourly > 0 {
		return nil, errors.New("Colab 账号活跃实例数或燃速与清单不一致，暂时无法确认实例已释放")
	}
	return endpoints, nil
}

// ConfirmLegacyInventory repeats the provider's read only when an omission
// could retire a registered runtime. The two memberships must agree.
func ConfirmLegacyInventory(ctx context.Context, token string, info *CCUInfo, first map[string]bool, list func(context.Context, string) ([]ListedAssignment, error)) error {
	items, err := list(ctx, token)
	if err != nil {
		return err
	}
	second, err := LegacyInventoryEndpoints(info, items)
	if err != nil {
		return err
	}
	if !maps.Equal(first, second) {
		return errors.New("Colab 两次实例清单不同，暂时无法确认实例已释放")
	}
	return nil
}
