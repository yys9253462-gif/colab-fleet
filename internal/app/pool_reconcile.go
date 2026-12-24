package app

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// ConfirmRuntimeAbsent 只核对账号下的云端实例，不打开隧道，不调用释放接口。
func (b *colabRuntimeBridge) ConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error) {
	if b.accounts == nil || strings.TrimSpace(accountID) == "" || strings.TrimSpace(endpoint) == "" {
		return false, errors.New("缺少可核实的账号或云端实例")
	}
	// 即使身份缓存尚未过期，也要绕过缓存并在单次账号锁内先核对当前 CLI 所属邮箱再查会话。
	profile, err := b.accountCLIForVerifiedOp(ctx, accountID)
	if err != nil {
		return false, err
	}
	if profile != nil {
		pubID, identityErr := b.lookupPublicRuntimeIDChecked(ctx, accountID, endpoint)
		if identityErr != nil {
			return false, identityErr
		}
		if pubID != "" {
			if profile.QuotaProject() == "" {
				return false, fmt.Errorf("云端实例关联公开运行时 %s，但账号当前缺少有效配额项目，无法确认已离线", pubID)
			}
			pubAbsent, pubErr := profile.ConfirmPublicRuntimeAbsent(ctx, pubID)
			if pubErr != nil {
				return false, pubErr
			}
			if !pubAbsent {
				return false, nil
			}
		}
		return b.confirmLegacyCLIRuntimeAbsent(ctx, profile, accountID, endpoint)
	}
	client, token, err := b.newColabClientForAccount(ctx, accountID, nil)
	if err != nil {
		return false, err
	}
	return confirmRuntimeAbsent(ctx, client, token, endpoint)
}

func (b *colabRuntimeBridge) confirmLegacyCLIRuntimeAbsent(ctx context.Context, profile *colab.CLIProfile, accountID, endpoint string) (bool, error) {
	email, mailErr := b.registeredCLIEmail(ctx, accountID)
	if mailErr != nil {
		return false, mailErr
	}
	session, findErr := profile.FindSessionVerified(ctx, endpoint, email)
	if errors.Is(findErr, colab.ErrCLIIdentityMismatch) {
		b.EvictAccountCLICache(accountID)
	}
	return findErr == nil && session == nil, findErr
}

func confirmRuntimeAbsent(ctx context.Context, client *colab.Client, token, endpoint string) (bool, error) {
	item, err := confirmedAssignment(ctx, client, token, endpoint)
	if err != nil || item != nil {
		return false, err
	}
	if !client.UsesPublicAPI() {
		// 旧接口已在 confirmedAssignment 中用两次完整清单与用量交叉核验。
		return true, nil
	}
	list, err := client.ListAssignments(ctx, token)
	if err != nil {
		return false, err
	}
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item.Endpoint), strings.TrimSpace(endpoint)) {
			return false, nil
		}
	}
	return true, nil
}
