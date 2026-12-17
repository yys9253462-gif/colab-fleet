package colab

import (
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
)

// TestS55M0703LeaderPreflightErrorNotSwallowedWhenLeaderCtxCancelled 验证 M07-03：
// 并发批组中（g.active > 1）首路执行共享预检期间自身 ctx 先被取消，但共享预检仍与远端通信并取得
// 429 限流 / 401 鉴权 / 代理故障等非 context.Canceled 的真实错误 g.err 时，
// 首路必须优先返回 g.err（不被自身 ctx.Err() 覆盖），而未拨号同伴仍返回 ErrAllocationPeerPreflightSkipped，
// 防止整批吞掉账号门控或真实预检故障。
func TestS55M0703LeaderPreflightErrorNotSwallowedWhenLeaderCtxCancelled(t *testing.T) {
	for _, tc := range []struct {
		name    string
		mode    string
		wantErr error
	}{
		{"首路ctx先取消且共享预检返429限流_首路须返ErrRateLimit", "s54-p216-ratelimit", ErrRateLimit},
		{"首路ctx先取消且共享预检返401鉴权_首路须返ErrAuth", "s54-p216-auth", ErrAuth},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			if _, err := p.WhoAmI(t.Context()); err != nil {
				t.Fatal(err)
			}
			writeCLIState(t, p, "s53", tc.mode)

			leaderCtx, cancelLeader := context.WithCancel(t.Context())
			defer cancelLeader()

			type result struct {
				name string
				err  error
			}
			results := make(chan result, 2)
			var peerDials atomic.Int32
			firstDial := func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("替身直出标准错误不联网")
			}
			peerDial := func(context.Context, string, string) (net.Conn, error) {
				peerDials.Add(1)
				return nil, errors.New("同伴不应拨号")
			}

			go func() {
				var rec AllocationReceipt
				_, err := p.AllocateConcurrentWithReceipt(leaderCtx, "s55-m0703-leader", "G4", false, firstDial, &rec)
				results <- result{"leader", err}
			}()
			awaitSignal(t, func() bool {
				cliAllocations.Lock()
				defer cliAllocations.Unlock()
				return cliAllocations.byHome[p.home] != nil
			})
			go func() {
				var rec AllocationReceipt
				_, err := p.AllocateConcurrentWithReceipt(t.Context(), "s55-m0703-peer", "G4", false, peerDial, &rec)
				results <- result{"peer", err}
			}()
			awaitSignal(t, func() bool {
				cliAllocations.Lock()
				defer cliAllocations.Unlock()
				g := cliAllocations.byHome[p.home]
				return g != nil && g.active == 2
			})

			// 在共享预检完成前先取消首路自身 ctx（g.active==2，preflightCtx 不中止，继续完成远端预检并写入 g.err）。
			cancelLeader()
			if err := os.WriteFile(filepath.Join(p.home, "s54-joined"), nil, 0600); err != nil {
				t.Fatal(err)
			}

			got := map[string]error{}
			for range 2 {
				r := <-results
				got[r.name] = r.err
			}
			if peerDials.Load() != 0 {
				t.Fatalf("同伴不应触发拨号，实际 %d 次", peerDials.Load())
			}
			if !errors.Is(got["leader"], tc.wantErr) {
				t.Fatalf("首路自身 ctx 先取消时，不得吞弃共享预检真实错误 %v，实际返回：%v", tc.wantErr, got["leader"])
			}
			if !errors.Is(got["peer"], ErrAllocationPeerPreflightSkipped) {
				t.Fatalf("非首路同伴仍应返回 ErrAllocationPeerPreflightSkipped，实际：%v", got["peer"])
			}
		})
	}
}
