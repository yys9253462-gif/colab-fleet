package colab

import (
	"errors"
	"testing"
	"time"
)

// TestS55M0802UnnamedLateRecoveryConsumesFreshWindowQuotaAcrossRounds 验证 M08-02：
// 迟到守卫跨轮回收无名 [?] 卡后必须扣减 10 分钟窗口内的新鲜名额，
// 防止剩余超窗旧超时申请在下一轮反复借用同一窗口内新申请名额误停用户手开无名卡。
func TestS55M0802UnnamedLateRecoveryConsumesFreshWindowQuotaAcrossRounds(t *testing.T) {
	newGuard := func(pending map[string]string, sent map[string]time.Time) (*cliLateGuard, *CLIProfile) {
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		g := p.lateGuard(ctx)
		g.rememberSent(p, &cliBillingBaseline{known: map[string]string{}}, pending, sent)
		return g, p
	}

	t.Run("超窗旧申请与窗口内新申请并存_第k轮回收无名卡后第k+1轮必须拒绝再停无名卡", func(t *testing.T) {
		now := time.Now()
		g, _ := newGuard(
			map[string]string{"old-g4": "G4", "new-g4": "G4"},
			map[string]time.Time{"old-g4": now.Add(-15 * time.Minute), "new-g4": now.Add(-2 * time.Minute)},
		)
		// 第 k 轮：允许回收 1 张无名卡。
		first := CLIListedSession{Name: "", Endpoint: "ep-anon-r1", Accelerator: "G4"}
		matched1, err1 := g.candidates([]CLIListedSession{first})
		if err1 != nil || len(matched1) != 1 {
			t.Fatalf("第 k 轮有 1 个窗口内名额应允许回收首张无名卡：matched=%+v err=%v", matched1, err1)
		}
		g.mu.Lock()
		g.confirmedLocked(first)
		g.mu.Unlock()

		// 第 k+1 轮：仅剩超窗旧申请 old-g4，窗口内名额已耗尽，用户手开无名卡必须被拒绝停卡！
		second := CLIListedSession{Name: "", Endpoint: "ep-manual-r2", Accelerator: "G4"}
		matched2, err2 := g.candidates([]CLIListedSession{second})
		if !errors.Is(err2, errCLIWrongSession) || len(matched2) != 0 {
			t.Fatalf("窗口内唯一新鲜名额已在第 k 轮被无名卡消耗，第 k+1 轮绝不得再放行手开无名卡：matched=%+v err=%v", matched2, err2)
		}
	})

	t.Run("跨轮无名加具名合计耗尽全部窗口名额后_拒绝额外无名卡", func(t *testing.T) {
		now := time.Now()
		g, _ := newGuard(
			map[string]string{"old-g4": "G4", "new-1": "G4", "new-2": "G4"},
			map[string]time.Time{
				"old-g4": now.Add(-15 * time.Minute),
				"new-1":  now.Add(-3 * time.Minute),
				"new-2":  now.Add(-2 * time.Minute),
			},
		)
		first := CLIListedSession{Name: "", Endpoint: "ep-anon-1", Accelerator: "G4"}
		if matched, err := g.candidates([]CLIListedSession{first}); err != nil || len(matched) != 1 {
			t.Fatalf("第 1 轮应允许回收 1 张无名卡：matched=%+v err=%v", matched, err)
		}
		g.mu.Lock()
		g.confirmedLocked(first)
		g.mu.Unlock()

		// 第 2 轮同时出现具名 new-1 与手开无名卡：2 个窗口内名额已被轮 1 无名 + 轮 2 具名 new-1 耗尽，不得再放行无名卡。
		matched, err := g.candidates([]CLIListedSession{
			{Name: "new-1", Endpoint: "ep-new-1", Accelerator: "G4"},
			{Name: "", Endpoint: "ep-manual-2", Accelerator: "G4"},
		})
		if !errors.Is(err, errCLIWrongSession) || len(matched) != 0 {
			t.Fatalf("跨轮无名与本轮具名已耗尽全部窗口内名额，不得再放行额外无名卡：matched=%+v err=%v", matched, err)
		}
	})

	t.Run("对照正例_两条窗口内申请允许跨两轮各回收1张无名卡并在归零后清空", func(t *testing.T) {
		now := time.Now()
		g, _ := newGuard(
			map[string]string{"new-1": "G4", "new-2": "G4"},
			map[string]time.Time{"new-1": now.Add(-3 * time.Minute), "new-2": now.Add(-2 * time.Minute)},
		)
		s1 := CLIListedSession{Name: "", Endpoint: "ep-anon-1", Accelerator: "G4"}
		if matched, err := g.candidates([]CLIListedSession{s1}); err != nil || len(matched) != 1 {
			t.Fatalf("第 1 轮应放行首张无名卡：matched=%+v err=%v", matched, err)
		}
		g.mu.Lock()
		g.confirmedLocked(s1)
		g.mu.Unlock()

		s2 := CLIListedSession{Name: "", Endpoint: "ep-anon-2", Accelerator: "G4"}
		if matched, err := g.candidates([]CLIListedSession{s2}); err != nil || len(matched) != 1 {
			t.Fatalf("第 2 轮仍有第 2 个窗口内名额应放行：matched=%+v err=%v", matched, err)
		}
		g.mu.Lock()
		g.confirmedLocked(s2)
		g.mu.Unlock()

		s3 := CLIListedSession{Name: "", Endpoint: "ep-anon-3", Accelerator: "G4"}
		if matched, err := g.candidates([]CLIListedSession{s3}); !errors.Is(err, errCLIWrongSession) || len(matched) != 0 {
			t.Fatalf("名额归零后第 3 张无名卡必须拒绝：matched=%+v err=%v", matched, err)
		}
	})

	t.Run("对照正例_第k轮回收无名卡后第k+1轮精确具名迟到卡仍正常放行", func(t *testing.T) {
		now := time.Now()
		g, _ := newGuard(
			map[string]string{"old-g4": "G4", "new-g4": "G4"},
			map[string]time.Time{"old-g4": now.Add(-15 * time.Minute), "new-g4": now.Add(-2 * time.Minute)},
		)
		first := CLIListedSession{Name: "", Endpoint: "ep-anon-r1", Accelerator: "G4"}
		g.mu.Lock()
		g.confirmedLocked(first)
		g.mu.Unlock()

		named := CLIListedSession{Name: "new-g4", Endpoint: "ep-new-g4", Accelerator: "G4"}
		if matched, err := g.candidates([]CLIListedSession{named}); err != nil || len(matched) != 1 {
			t.Fatalf("精确具名迟到卡应不受无名窗口扣减影响正常放行：matched=%+v err=%v", matched, err)
		}
	})

	t.Run("对照正例_旧申请在其窗口内认领历史无名卡后不误扣后续新超时申请名额", func(t *testing.T) {
		base := time.Now()
		cur := base.Add(-8 * time.Minute)
		ctx := WithCLIAllocationTracking(t.Context())
		p := lateTestProfile(t)
		g := p.lateGuard(ctx)
		g.nowFn = func() time.Time { return cur }

		// req1 在 T-12m 发出，在 T-8m（差 4m 在窗口内）回收了 1 张无名卡。
		g.rememberSent(p, &cliBillingBaseline{known: map[string]string{}},
			map[string]string{"req1": "G4", "req1b": "G4"},
			map[string]time.Time{"req1": base.Add(-12 * time.Minute), "req1b": base.Add(-12 * time.Minute)},
		)
		first := CLIListedSession{Name: "", Endpoint: "ep-anon-old", Accelerator: "G4"}
		g.mu.Lock()
		g.confirmedLocked(first)
		g.mu.Unlock()

		// 随后 req2 在 T-3m 超时入队；到 T 时刻，req1 已超窗，但历史 T-8m 认领归属 req1，req2 仍保留 1 个新鲜名额。
		cur = base
		g.rememberSent(p, &cliBillingBaseline{known: map[string]string{}},
			map[string]string{"req2": "G4"},
			map[string]time.Time{"req2": base.Add(-3 * time.Minute)},
		)
		second := CLIListedSession{Name: "", Endpoint: "ep-anon-new", Accelerator: "G4"}
		if matched, err := g.candidates([]CLIListedSession{second}); err != nil || len(matched) != 1 {
			t.Fatalf("历史 T-8m 认领归属旧申请 req1，新超时 req2 应保留 1 个新鲜名额：matched=%+v err=%v", matched, err)
		}
	})
}
