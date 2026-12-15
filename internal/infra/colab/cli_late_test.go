package colab

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func lateTestProfile(t *testing.T) *CLIProfile {
	t.Helper()
	p := fixtureCLIProfile(t)
	if _, err := p.WhoAmI(t.Context()); err != nil {
		t.Fatal(err)
	}
	writeCLIState(t, p, "late-guard", "yes")
	return p
}

func TestCLIConfirmedTimeoutCatchesLateAllocation(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name                            string
		priorConcurrent, nextConcurrent bool
		alias, stop                     string
	}{
		{"跨档单路", false, true, "late-guard", "late-guard"},
		{"跨轮次无别名", true, false, "?", "late-ep"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			ctx := WithCLIAllocationShutdown(t.Context(), t.Context())
			p := lateTestProfile(t)
			old := "[old] original-ep | Hardware: T4 | Shape: STANDARD | Variant: GPU\n"
			writeCLIState(t, p, "sessions", old)
			writeCLIState(t, p, "read-timeout", "new")
			receipt := AllocationReceipt{}
			start := time.Now()
			begin := p.AllocateViaProxyWithReceipt
			if tc.priorConcurrent {
				begin = p.AllocateConcurrentWithReceipt
			}
			round, cancel := context.WithCancel(ctx)
			got, err := begin(round, "late-guard", "G4", false, nil, &receipt)
			cancel()
			if !errors.Is(err, ErrCLITimeoutNoAllocation) || got != nil || !receipt.TimedOut || time.Since(start) < 60*time.Second {
				t.Fatalf("60秒连续清单及用量核对未完成 %v", err)
			}
			writeCLIState(t, p, "read-timeout", "")
			writeCLIState(t, p, "sessions", "["+tc.alias+"] late-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"+old)
			next := p.AllocateViaProxyWithReceipt
			if tc.nextConcurrent {
				next = p.AllocateConcurrentWithReceipt
			}
			var nextReceipt AllocationReceipt
			got, err = next(ctx, "next-tier", "T4", false, nil, &nextReceipt)
			if err != nil || got == nil || got.Name != "next-tier" {
				t.Fatalf("下一档未获得正常回执 %v", err)
			}
			rows, err := p.Sessions(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if len(nextReceipt.LateReleases) != 1 || nextReceipt.LateReleases[0].Endpoint != "late-ep" {
				t.Fatal("迟到卡未作为重复回收上报")
			}
			stopped, _ := os.ReadFile(filepath.Join(p.home, "late-stopped"))
			if string(stopped) != tc.stop || len(rows) != 2 || rows[0].Name != "old" || rows[1].Name != "next-tier" {
				t.Fatalf("迟到实例被吞入下一次基线，释放次数 %d，当前实例数 %d，预期仅剩原实例及本档回执", len(stopped)/len(tc.stop), len(rows))
			}
		})
	}
}

func TestDirectCLICancelAfterDispatchRetainsReceipt(t *testing.T) {
	p := lateTestProfile(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	name := "parallel-wait-late"
	result := make(chan error, 1)
	go func() {
		row, err := p.AllocateViaProxyWithReceipt(ctx, name, "G4", false, nil, &AllocationReceipt{})
		if err == nil && (row == nil || row.Name != name) {
			err = errors.New("丢失直连回执")
		}
		result <- err
	}()
	awaitSignal(t, func() bool { _, err := os.Stat(filepath.Join(p.home, name+".started")); return err == nil })
	cancel()
	time.Sleep(120 * time.Millisecond)
	if os.WriteFile(filepath.Join(p.home, name+".continue"), nil, 0600) != nil {
		t.Fatal("未能放行测试命令")
	}
	if err := <-result; err != nil {
		t.Fatalf("已发出的单路直连 CLI 被取消中断 %v", err)
	}
}

func TestCLILocalDeadlineNeverConfirmsNoAllocation(t *testing.T) {
	t.Parallel()
	p := lateTestProfile(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var rec AllocationReceipt
	row, err := p.AllocateConcurrentWithReceipt(ctx, "parallel-deadline", "G4", false, nil, &rec)
	if !rec.Started {
		t.Fatal("测试申请未发出")
	}
	if row != nil || rec.TimedOut || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || errors.Is(err, ErrNoCapacity) {
		t.Fatalf("控制面截止误报，慢节点=%t，待核对=%t，可换档=%t", rec.TimedOut, errors.Is(err, ErrRuntimeCleanupUnconfirmed), errors.Is(err, ErrNoCapacity))
	}
}

func TestCLIReceiptOnlyMarksRemoteTimeoutSlow(t *testing.T) {
	for _, err := range []error{context.DeadlineExceeded, context.Canceled, ErrCLIAllocationTimeout} {
		rec := AllocationReceipt{}
		rec.observeCLI(err)
		if rec.TimedOut != errors.Is(err, ErrCLIAllocationTimeout) {
			t.Errorf("错误分类 %v，慢节点=%t", err, rec.TimedOut)
		}
	}
}

func TestCLILateGuardRejectsAmbiguity(t *testing.T) {
	for _, tt := range []struct {
		name, alias, accel          string
		ambiguous, changed, missing bool
	}{
		{"他人会话", "foreign", "G4", false, false, false},
		{"设备不符", "mine", "T4", false, false, false},
		{"无名设备不符", "?", "T4", false, false, false},
		{"同型多路超量", "?", "G4", true, false, false},
		{"换账号", "mine", "G4", false, true, false},
		{"旧基线丢失", "?", "G4", false, false, true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			ctx := WithCLIAllocationTracking(t.Context())
			p := lateTestProfile(t)
			pending := map[string]string{"mine": "G4"}
			if tt.ambiguous {
				pending["mine2"] = "G4"
			}
			guard := p.lateGuard(ctx)
			guard.remember(p, &cliBillingBaseline{known: map[string]string{"old-ep": "old"}}, pending)
			if tt.changed {
				owner := "another@example.invalid"
				p.initialIdentity.Store(&owner)
			}
			rows := "[" + tt.alias + "] foreign-ep | Hardware: " + tt.accel + " | Shape: STANDARD | Variant: GPU\n"
			if tt.ambiguous {
				rows += "[?] extra1 | Hardware: G4 | Shape: STANDARD | Variant: GPU\n[?] extra2 | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"
			}
			if !tt.missing {
				rows += "[old] old-ep | Hardware: T4 | Shape: STANDARD | Variant: GPU\n"
			}
			writeCLIState(t, p, "sessions", rows)
			var receipt AllocationReceipt
			item, err := p.AllocateConcurrentWithReceipt(ctx, "next-tier", "T4", false, nil, &receipt)
			if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || item != nil || receipt.Started {
				t.Errorf("归属不明时不应继续申请，错误 %v", err)
			}
			if _, err := os.Stat(filepath.Join(p.home, "late-stopped")); !errors.Is(err, os.ErrNotExist) {
				t.Error("误停归属不明的卡")
			}
		})
	}
}

func TestCLILateGuardScopedToTaskAndAccount(t *testing.T) {
	ctx := WithCLIAllocationTracking(t.Context())
	p, q := lateTestProfile(t), lateTestProfile(t)
	p.lateGuard(ctx).remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{"mine": "G4"})
	if len(q.lateGuard(ctx).pending) != 0 || len(p.lateGuard(WithCLIAllocationTracking(t.Context())).pending) != 0 {
		t.Fatal("不同任务或账号复用了超时信息")
	}
	other, err := NewCLIProfile(p.bin, p.home)
	if err != nil {
		t.Fatal(err)
	}
	if other.lateGuard(ctx).pending["mine"] != "G4" {
		t.Fatal("同任务重建 CLIProfile 后丢失超时信息")
	}
}

func TestLateCLILocalOnlySessionCannotEnterNextBaseline(t *testing.T) {
	ctx := WithCLIAllocationTracking(t.Context())
	p := lateTestProfile(t)
	p.lateGuard(ctx).remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{"mine": "G4"})
	if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(`{"mine":{"name":"mine","endpoint":"local-only","accelerator":"G4"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	var receipt AllocationReceipt
	_, err := p.AllocateConcurrentWithReceipt(ctx, "next-tier", "T4", false, nil, &receipt)
	if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || receipt.Started {
		t.Fatalf("仅本地可见的迟到实例被计入新基线，继续申请=%t", receipt.Started)
	}
}

func TestMultiTimeoutAnonymousThenNamedUsesTwoSlots(t *testing.T) {
	ctx := WithCLIAllocationTracking(t.Context())
	p := lateTestProfile(t)
	guard := p.lateGuard(ctx)
	guard.remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{"mine": "G4", "mine2": "G4", "other": "L4"})
	check := func(sessions string) (int, error) {
		t.Helper()
		writeCLIState(t, p, "sessions", sessions)
		rows, err := p.sessions(ctx)
		if err != nil {
			t.Fatal(err)
		}
		var rec AllocationReceipt
		_, err = p.checkLateBeforeBaseline(ctx, nil, rows, nil, &rec)
		return len(rec.LateReleases), err
	}
	if n, err := check("[?] one-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"); err != nil || n != 1 {
		t.Fatalf("同任务两条超时线路不能认领首台无名迟到卡，释放 %d 次，异常 %v", n, err)
	}
	if len(guard.pending) != 3 {
		t.Fatal("无名回执不能随意抹去一个具体申请名")
	}
	if n, err := check("[mine] two-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n[mine2] three-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"); !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || n != 0 {
		t.Fatal("同档可用名额只剩一次，不应误停两张")
	}
	if n, err := check("[mine] two-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"); err != nil || n != 1 {
		t.Fatalf("剩余具名回执释放失败 %d %v", n, err)
	}
	if len(guard.pending) != 1 || guard.pending["other"] != "L4" {
		t.Fatal("已处理完的 G4 申请名未回收或误删其他型号")
	}
	if n, err := check("[?] third-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"); !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || n != 0 {
		t.Fatal("重复释放超过本任务 G4 申请总数")
	}
}

func TestCLILateGuardLimitsNames(t *testing.T) {
	ctx := WithCLIAllocationTracking(t.Context())
	p := lateTestProfile(t)
	guard := p.lateGuard(ctx)
	for i := 0; i <= maxLateCLINames; i++ {
		guard.remember(p, &cliBillingBaseline{known: map[string]string{}}, map[string]string{fmt.Sprintf("name-%d", i): "G4"})
	}
	if len(guard.pending) > maxLateCLINames {
		t.Fatal("超时别名无上限")
	}
	_, err := p.checkLateBeforeBaseline(ctx, nil, nil, nil, nil)
	if !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
		t.Fatal("容量耗尽不能继续接收新申请")
	}
}
