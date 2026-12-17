package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type s54FakeSingleLockStopper struct {
	gotEndpoint, gotSession, gotEmail string
	calls                             int
	err                               error
}

func (f *s54FakeSingleLockStopper) StopEndpointVerified(_ context.Context, endpoint, expectedSessionName, registeredEmail string) error {
	f.calls++
	f.gotEndpoint = endpoint
	f.gotSession = expectedSessionName
	f.gotEmail = registeredEmail
	return f.err
}

// TestS54O04ReleaseCLIVerifiedSingleLockContract 验证 O-04：
// 对接 colab-cli 的单锁合并停卡方法 StopEndpointVerified(ctx, endpoint, expectedSessionName, registeredEmail)，
// 正确传递全部参数、保留身份失配错误链并将无匹配会话错误包装为 pool.ErrStopNotVerified。
func TestS54O04ReleaseCLIVerifiedSingleLockContract(t *testing.T) {
	req := pool.ReleaseRuntimeRequest{
		ColabEndpoint:      "m-s-ep-o04",
		CLISessionName:     "nexus-o04",
		EnforceDoubleCheck: true,
	}

	t.Run("正常单锁合并停卡透传全部参数并返回双查标记", func(t *testing.T) {
		stopper := &s54FakeSingleLockStopper{}
		verified, err := releaseCLIVerifiedSingleLock(t.Context(), stopper, "owner@example.invalid", req)
		if err != nil || !verified || stopper.calls != 1 {
			t.Fatalf("单锁合并停卡结果异常：verified=%t err=%v calls=%d", verified, err, stopper.calls)
		}
		if stopper.gotEndpoint != "m-s-ep-o04" || stopper.gotSession != "nexus-o04" || stopper.gotEmail != "owner@example.invalid" {
			t.Fatalf("参数透传顺序异常：ep=%q session=%q email=%q", stopper.gotEndpoint, stopper.gotSession, stopper.gotEmail)
		}
	})

	t.Run("会话名不匹配错误自动包装为ErrStopNotVerified", func(t *testing.T) {
		stopper := &s54FakeSingleLockStopper{err: errors.New("本账号的 CLI 环境没有该实例的匹配会话")}
		verified, err := releaseCLIVerifiedSingleLock(t.Context(), stopper, "owner@example.invalid", req)
		if verified || !errors.Is(err, pool.ErrStopNotVerified) {
			t.Fatalf("期望包装为 pool.ErrStopNotVerified，实际 verified=%t err=%v", verified, err)
		}
	})

	t.Run("外部切号身份失配错误原样保留ErrCLIIdentityMismatch链", func(t *testing.T) {
		stopper := &s54FakeSingleLockStopper{err: fmt.Errorf("停止前校验失败：%w", colab.ErrCLIIdentityMismatch)}
		verified, err := releaseCLIVerifiedSingleLock(t.Context(), stopper, "owner@example.invalid", req)
		if verified || !errors.Is(err, colab.ErrCLIIdentityMismatch) {
			t.Fatalf("必须保留 colab.ErrCLIIdentityMismatch 供上层驱逐缓存，实际 verified=%t err=%v", verified, err)
		}
	})
}
