package colab

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// TestS55M0701HasUnconfirmedPendingDetectsClaimedAndDuplicateRecoveredEndpoints 验证 M07-01：
// 1）未决路在 g.recovered 中的端点已被同批另一路认领（g.claimed[ep] != ""）时，hasUnconfirmedPendingLocked 必须返回 true；
// 2）两条未决路在 g.recovered 中映射到同一合法新端点时，hasUnconfirmedPendingLocked 必须经 seen 去重返回 true；
// 3）端到端并发批组中，阻塞在 <-g.released 的 503 同伴在放锁瞬间即拿到 HasUnconfirmed()==true、StopRetryOnly()==false；
// 4）对照正例：两条未决路各自恢复为互不冲突的合法新端点时返回 false。
func TestS55M0701HasUnconfirmedPendingDetectsClaimedAndDuplicateRecoveredEndpoints(t *testing.T) {
	t.Run("未决路恢复端点与已认领端点冲突_返回true", func(t *testing.T) {
		g := &cliAllocationGroup{
			priorEndpoints: map[string]bool{},
			claimed:        map[string]string{"ep-1": "path-a"},
			pending:        []string{"path-b"},
			outstanding:    map[string]bool{"path-b": true},
			recovered: map[string]CLIListedSession{
				"path-b": {Name: "path-b", Endpoint: "ep-1", Accelerator: "G4"},
			},
		}
		if !g.hasUnconfirmedPendingLocked() {
			t.Fatal("未决路恢复端点已被 g.claimed 占用时，hasUnconfirmedPendingLocked 必须返回 true")
		}
	})

	t.Run("两条未决路恢复映射到同一合法新端点_去重拦截返回true", func(t *testing.T) {
		g := &cliAllocationGroup{
			priorEndpoints: map[string]bool{},
			claimed:        map[string]string{},
			pending:        []string{"path-a", "path-b"},
			outstanding:    map[string]bool{"path-a": true, "path-b": true},
			recovered: map[string]CLIListedSession{
				"path-a": {Name: "path-a", Endpoint: "ep-shared", Accelerator: "G4"},
				"path-b": {Name: "path-b", Endpoint: "ep-shared", Accelerator: "G4"},
			},
		}
		if !g.hasUnconfirmedPendingLocked() {
			t.Fatal("两条未决路映射到同一恢复端点时，hasUnconfirmedPendingLocked 必须返回 true")
		}
	})

	t.Run("对照正例_两条未决路各占独立合法新端点返回false", func(t *testing.T) {
		g := &cliAllocationGroup{
			priorEndpoints: map[string]bool{},
			claimed:        map[string]string{},
			pending:        []string{"path-a", "path-b"},
			outstanding:    map[string]bool{"path-a": true, "path-b": true},
			recovered: map[string]CLIListedSession{
				"path-a": {Name: "path-a", Endpoint: "ep-new-1", Accelerator: "G4"},
				"path-b": {Name: "path-b", Endpoint: "ep-new-2", Accelerator: "G4"},
			},
		}
		if g.hasUnconfirmedPendingLocked() {
			t.Fatal("两条未决路恢复到各自独立合法新端点时，hasUnconfirmedPendingLocked 应返回 false")
		}
	})

	t.Run("端到端并发批组_同批路乙错映已认领端点时503同伴立刻拿到HasUnconfirmed", func(t *testing.T) {
		p := fixtureCLIProfile(t)
		if _, err := p.WhoAmI(t.Context()); err != nil {
			t.Fatal(err)
		}
		writeCLIState(t, p, "s53", "s55-m0701-claimed-collision")

		type res struct {
			s   *CLIListedSession
			err error
			rec AllocationReceipt
		}
		winCh, conflictCh, peerCh := make(chan res, 1), make(chan res, 1), make(chan res, 1)
		go func() {
			var r res
			r.s, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s55-win", "G4", false, nil, &r.rec)
			winCh <- r
		}()
		go func() {
			var r res
			r.s, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s55-conflict", "G4", false, nil, &r.rec)
			conflictCh <- r
		}()
		go func() {
			var r res
			r.s, r.err = p.AllocateConcurrentWithReceipt(t.Context(), "s55-nocap", "G4", false, nil, &r.rec)
			peerCh <- r
		}()

		for _, name := range []string{"s55-win", "s55-conflict", "s55-nocap"} {
			s53WaitFile(t, filepath.Join(p.home, name+".started"))
		}
		// 1) 先放行 s55-win 写入 sessions.json 并认领 ep-s55-win；
		if err := os.WriteFile(filepath.Join(p.home, "s55-win.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		w := <-winCh
		if w.err != nil || w.s == nil || w.s.Endpoint != "ep-s55-win" {
			t.Fatalf("胜出路 s55-win 应成功认领 ep-s55-win，实际 s=%v err=%v", w.s, w.err)
		}
		// 2) 先放行 s55-conflict 退出进入 pending（此时 s55-nocap 仍在途，g.drained 尚未关闭，reconcile 未开始）；
		if err := os.WriteFile(filepath.Join(p.home, "s55-conflict.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
		awaitSignal(t, func() bool {
			cliAllocations.Lock()
			defer cliAllocations.Unlock()
			g := cliAllocations.byHome[p.home]
			return g != nil && len(g.pending) == 1
		})
		// 3) 在 reconcile 读取 sessions.json 前，将本地 sessions.json 错写为 s55-conflict 映射到已认领的 ep-s55-win；
		badSessions := `{"s55-win":{"name":"s55-win","endpoint":"ep-s55-win","accelerator":"G4"},"s55-conflict":{"name":"s55-conflict","endpoint":"ep-s55-win","accelerator":"G4"}}`
		if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(badSessions), 0600); err != nil {
			t.Fatal(err)
		}
		// 4) 最后放行 s55-nocap 返回 503，触发 g.drained 关闭并让 s55-nocap 阻塞在 <-g.released 等待 reconcile 结论！
		if err := os.WriteFile(filepath.Join(p.home, "s55-nocap.continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}

		cRes := <-conflictCh
		pRes := <-peerCh
		if !errors.Is(cRes.err, ErrRuntimeCleanupUnconfirmed) {
			t.Fatalf("归属冲突路应返回待核对错误，实际：%v", cRes.err)
		}
		var hu interface{ HasUnconfirmed() bool }
		var sro interface{ StopRetryOnly() bool }
		if !errors.Is(pRes.err, ErrNoCapacity) {
			t.Fatalf("503 同伴应保留 ErrNoCapacity，实际：%v", pRes.err)
		}
		if !errors.As(pRes.err, &hu) || !hu.HasUnconfirmed() || (errors.As(pRes.err, &sro) && sro.StopRetryOnly()) {
			t.Fatalf("503 同伴在 <-g.released 放行时必须立即拿到 HasUnconfirmed=true 且 StopRetryOnly=false，实际：%v", pRes.err)
		}
	})
}
