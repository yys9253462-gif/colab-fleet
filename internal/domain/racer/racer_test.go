// 本文件验证多区域防直连挤占、显存降级拦截、首胜即取消其余并发协程并释放重复卡、策略预设库与 SSE 实时流鉴权。
package racer

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type fakeMultiRegionProvider struct {
	slots []RegionExitSlot
}

func (f *fakeMultiRegionProvider) PickRegionDialer(_ context.Context, _ string) (DialFunc, *RegionCandidate, error) {
	return nil, nil, nil
}

func (f *fakeMultiRegionProvider) ResolveRegionSlots(_ context.Context, _ []string, includeDirect bool) ([]RegionExitSlot, error) {
	out := make([]RegionExitSlot, 0, len(f.slots))
	for _, s := range f.slots {
		if !includeDirect && s.IsDirect {
			continue
		}
		out = append(out, s)
	}
	return out, nil
}

type scriptedAllocator struct {
	fn       func(ctx context.Context, req AllocateRequest) (*AllocateResult, error)
	mu       sync.Mutex
	released []ReleaseRequest
}

func (a *scriptedAllocator) Allocate(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
	return a.fn(ctx, req)
}

func (a *scriptedAllocator) Release(_ context.Context, req ReleaseRequest) (bool, error) {
	a.mu.Lock()
	a.released = append(a.released, req)
	a.mu.Unlock()
	return true, nil
}

func (a *scriptedAllocator) releasedSnapshot() []ReleaseRequest {
	a.mu.Lock()
	defer a.mu.Unlock()
	cp := make([]ReleaseRequest, len(a.released))
	copy(cp, a.released)
	return cp
}

type racerTestEnv struct {
	store   *db.Store
	memBus  *bus.MemoryBus
	authSvc *auth.Service
	svc     *Service
	router  chi.Router
	token   string
}

// 旧回归用例用它构造已知模式的数据，正式任务入口需显式处理模式读取错误。
func (s *Service) effectiveMode(ctx context.Context) core.RuntimeMode {
	return core.ResolveRuntimeMode(ctx, s.store.Reader(), s.mode)
}

func newRacerTestEnv(t *testing.T, alloc RuntimeAllocator, regProv RegionDialerProvider) *racerTestEnv {
	t.Helper()
	ctx := context.Background()
	tmpDir := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmpDir, "racer_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(filepath.Join(tmpDir, "vault"), "FAKE-RACER-MASTER-KEY-TEST-ONLY")
	memBus := bus.NewMemoryBus()
	t.Cleanup(func() { _ = memBus.Close() })

	authSvc := auth.NewService(store, 24)
	tok, _, err := authSvc.SetupAdmin(ctx, "FAKE-RACER-ADMIN-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("初始化口令失败: %v", err)
	}

	now := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO accounts (id, alias, email, tier, role, status, cu_balance, cu_total_granted, created_at, updated_at)
		VALUES ('acc-r1', '主力竞速号A', 'r1@example.test', 'pro_plus', 'compute', 'active', 300.0, 300.0, ?, ?)`, now, now)
	if err != nil {
		t.Fatalf("写入测试账号失败: %v", err)
	}

	svc := NewService(store, vault, memBus, core.ModeLive, alloc, regProv)
	t.Cleanup(func() { svc.Shutdown() })

	r := chi.NewRouter()
	api := humachi.New(r, huma.DefaultConfig("抢卡引擎测试", "2.0.0"))
	RegisterRoutes(api, svc, authSvc)
	MountSSE(r, svc, authSvc)

	return &racerTestEnv{
		store:   store,
		memBus:  memBus,
		authSvc: authSvc,
		svc:     svc,
		router:  r,
		token:   tok,
	}
}

func (e *racerTestEnv) doJSON(t *testing.T, method, path string, body any, withAuth bool) *httptest.ResponseRecorder {
	t.Helper()
	var buf *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		buf = bytes.NewReader(raw)
	} else {
		buf = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, path, buf)
	req.Header.Set("Content-Type", "application/json")
	if withAuth {
		req.Header.Set("Authorization", "Bearer "+e.token)
	}
	rec := httptest.NewRecorder()
	e.router.ServeHTTP(rec, req)
	return rec
}

func TestPlanRegionDispatchPreventsDirectCrowding(t *testing.T) {
	accs := []candidateAccount{{id: "acc-1", alias: "A1"}}
	slots := []RegionExitSlot{
		{RegionCode: "DIRECT", RegionLabel: "本机直连", RegionFlag: "🏠", IsDirect: true, Candidates: []RegionCandidate{{NodeID: "direct", IsDirect: true}}},
		{RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸", Candidates: []RegionCandidate{{NodeID: "us-1"}}},
		{RegionCode: "JP", RegionLabel: "日本", RegionFlag: "🇯🇵", Candidates: []RegionCandidate{{NodeID: "jp-1"}}},
		{RegionCode: "SG", RegionLabel: "新加坡", RegionFlag: "🇸🇬", Candidates: []RegionCandidate{{NodeID: "sg-1"}}},
	}

	// 并发数 2 < 非直连国家数 3：即使 DIRECT 排在列表最前，也绝不允许挤占代理国家配额！
	targets, nextCursor := PlanRegionDispatch(accs, slots, 2, 0, map[string]struct{}{})
	if len(targets) != 2 || nextCursor != 2 {
		t.Fatalf("期望派发 2 路代理且游标进至 2，实际 len=%d cursor=%d", len(targets), nextCursor)
	}
	for _, tg := range targets {
		if tg.Slot.IsDirect {
			t.Fatalf("并发槽位尚未溢出国家代理数时，绝不允许本机直连挤占国家槽位: %+v", tg.Slot)
		}
	}

	// 并发数 4 > 非直连国家数 3：前 3 路占满 US/JP/SG，第 4 路富余配额才补充本机直连。
	targets4, _ := PlanRegionDispatch(accs, slots, 4, 0, map[string]struct{}{})
	if len(targets4) != 4 {
		t.Fatalf("期望派发 4 路（3代理+1直连），实际 %d", len(targets4))
	}
	if !targets4[3].Slot.IsDirect {
		t.Fatalf("第 4 路富余配额应补充本机直连，实际为 %s", targets4[3].Slot.RegionCode)
	}
}

func TestRacerDowngradeRejectionAndConcurrentCancelDuplicateRelease(t *testing.T) {
	// 子测试 1：GPU 显存降级拦截（首轮给 16GB T4 低于 40GB 门槛，必须释放并拦截，第 2 轮获 80GB A100 胜出）
	var dgStep atomic.Int32
	dgAlloc := &scriptedAllocator{
		fn: func(_ context.Context, req AllocateRequest) (*AllocateResult, error) {
			n := dgStep.Add(1)
			if n == 1 {
				return &AllocateResult{
					RuntimeID: "rt-dg-t4", AccountID: req.AccountID, GPUType: "T4-16GB",
					VRAMTotalGB: 16.0, VerifiedVRAMGB: 16.0, CUPerHour: 1.96,
					ColabEndpoint: "m-s-dg-t4", Mode: "live",
				}, nil
			}
			return &AllocateResult{
				RuntimeID: "rt-ok-a100", AccountID: req.AccountID, GPUType: "A100-80GB",
				VRAMTotalGB: 80.0, VerifiedVRAMGB: 80.0, CUPerHour: 13.08,
				ColabEndpoint: "m-s-ok-a100", Mode: "live",
			}, nil
		},
	}
	env1 := newRacerTestEnv(t, dgAlloc, nil)
	rec1 := env1.doJSON(t, http.MethodPost, "/api/racer/start", map[string]any{
		"name":             "防降级验证任务",
		"gpu_priority":     []string{"A100-80GB", "T4-16GB"},
		"min_vram_gb":      40.0,
		"max_attempts":     3,
		"interval_seconds": 0.05,
		"execute_sync":     true,
	}, true)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("启动防降级任务失败: %d %s", rec1.Code, rec1.Body.String())
	}
	var t1 RacerTaskOut
	if err := json.Unmarshal(rec1.Body.Bytes(), &t1); err != nil {
		t.Fatalf("解析防降级任务响应失败: %v", err)
	}
	if t1.Status != "succeeded" || t1.DowngradeRejections != 1 || t1.WinnerGPUType == nil || *t1.WinnerGPUType != "A100-80GB" {
		t.Fatalf("防降级拦截结果不符预期: %+v", t1)
	}
	rels1 := dgAlloc.releasedSnapshot()
	if len(rels1) != 1 || rels1[0].ColabEndpoint != "m-s-dg-t4" || !rels1[0].EnforceDoubleCheck {
		t.Fatalf("被降级拦截的 T4 卡必须立刻二次复核释放: %+v", rels1)
	}

	// 子测试 2：多区域并发竞速 -> US 率先胜出 -> 立刻取消 SG 慢协程 + 自动释放 JP 取消边界重复卡 + 节点落库 allocated_region
	var sgCancelled atomic.Bool
	jpReady := make(chan struct{})
	sgReady := make(chan struct{})
	concAlloc := &scriptedAllocator{
		fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
			switch req.RegionCode {
			case "US":
				// 等待 JP 与 SG 均就绪进入 Allocate 后再胜出，消除短 sleep 竞态。
				for _, ch := range []chan struct{}{jpReady, sgReady} {
					select {
					case <-ch:
					case <-time.After(2 * time.Second):
					}
				}
				return &AllocateResult{
					RuntimeID: "rt-us-win", AccountID: req.AccountID, GPUType: "A100-80GB",
					VRAMTotalGB: 80.0, VerifiedVRAMGB: 80.0, CUPerHour: 13.08,
					ColabEndpoint: "m-s-us-win", AllocatedRegion: req.RegionLabel, Mode: "live",
				}, nil
			case "JP":
				select {
				case <-jpReady:
				default:
					close(jpReady)
				}
				<-ctx.Done()
				// 模拟在取消边界瞬间已分配出一张多余卡，引擎必须自动 Release 防双扣费！
				return &AllocateResult{
					RuntimeID: "rt-jp-dup", AccountID: req.AccountID, GPUType: "L4-24GB",
					VRAMTotalGB: 24.0, VerifiedVRAMGB: 24.0, CUPerHour: 4.82,
					ColabEndpoint: "m-s-jp-dup", AllocatedRegion: req.RegionLabel, Mode: "live",
				}, nil
			default: // SG 慢通道：监听 ctx 取消，确保毫秒级中断绝不傻等 5 秒
				select {
				case <-sgReady:
				default:
					close(sgReady)
				}
				select {
				case <-ctx.Done():
					sgCancelled.Store(true)
					return nil, ctx.Err()
				case <-time.After(5 * time.Second):
					return nil, context.DeadlineExceeded
				}
			}
		},
	}
	regProv := &fakeMultiRegionProvider{
		slots: []RegionExitSlot{
			{RegionCode: "US", RegionLabel: "美国", RegionFlag: "🇺🇸", Candidates: []RegionCandidate{{NodeID: "us-1", NodeName: "美国1"}}},
			{RegionCode: "JP", RegionLabel: "日本", RegionFlag: "🇯🇵", Candidates: []RegionCandidate{{NodeID: "jp-1", NodeName: "日本1"}}},
			{RegionCode: "SG", RegionLabel: "新加坡", RegionFlag: "🇸🇬", Candidates: []RegionCandidate{{NodeID: "sg-1", NodeName: "新坡1"}}},
		},
	}
	env2 := newRacerTestEnv(t, concAlloc, regProv)

	startTs := time.Now()
	rec2 := env2.doJSON(t, http.MethodPost, "/api/racer/start", map[string]any{
		"name":                     "多区域并发首胜取消验证",
		"gpu_priority":             []string{"A100-80GB", "L4-24GB"},
		"min_vram_gb":              24.0,
		"max_attempts":             1,
		"interval_seconds":         0.05,
		"multi_region_enabled":     true,
		"region_codes":             []string{"us", "jp", "sg"},
		"region_probe_concurrency": 3,
		"include_direct_region":    true,
		"execute_sync":             true,
	}, true)
	elapsed := time.Since(startTs)
	if rec2.Code != http.StatusCreated {
		t.Fatalf("多区域并发任务失败: %d %s", rec2.Code, rec2.Body.String())
	}
	if elapsed > 2*time.Second || !sgCancelled.Load() {
		t.Fatalf("首胜后未立刻取消其余慢协程，耗时=%v sgCancelled=%v", elapsed, sgCancelled.Load())
	}
	var t2 RacerTaskOut
	_ = json.Unmarshal(rec2.Body.Bytes(), &t2)
	if t2.Status != "succeeded" || t2.CancelledPeersCount < 1 || t2.ReleasedDuplicatesCount < 1 {
		t.Fatalf("首胜取消/释放重复卡统计异常: %+v", t2)
	}
	rels2 := concAlloc.releasedSnapshot()
	if len(rels2) != 1 || rels2[0].ColabEndpoint != "m-s-jp-dup" {
		t.Fatalf("取消边界多余日本卡未自动释放: %+v", rels2)
	}

	var allocRegion string
	_ = env2.store.SQL.QueryRow(`SELECT allocated_region FROM pool_nodes WHERE id = ?`, *t2.WinnerNodeID).Scan(&allocRegion)
	if allocRegion != "🇺🇸 美国" {
		t.Fatalf("胜出节点应落库 allocated_region='🇺🇸 美国'，实际 %q", allocRegion)
	}
}

func TestRacerPresetsCRUDAndSSEStreamAuth(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)

	// 反向验证：未鉴权访问任务与预设严返 401
	if rec := env.doJSON(t, http.MethodGet, "/api/racer/tasks", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未鉴权应返 401，实际 %d", rec.Code)
	}
	if rec := env.doJSON(t, http.MethodGet, "/api/racer/presets", nil, false); rec.Code != http.StatusUnauthorized {
		t.Fatalf("未鉴权应返 401，实际 %d", rec.Code)
	}

	// 新增策略预设
	pRec := env.doJSON(t, http.MethodPost, "/api/racer/presets", map[string]any{
		"name":                  "旗舰A100夜间抢卡",
		"description":           "优先冲高显存",
		"gpu_tiers":             []string{"G4-Blackwell-96GB", "A100-80GB"},
		"min_vram_gb":           40.0,
		"poll_interval_seconds": 10.0,
		"continuous":            true,
	}, true)
	if pRec.Code != http.StatusCreated {
		t.Fatalf("新增预设失败: %d %s", pRec.Code, pRec.Body.String())
	}
	var created PresetOut
	_ = json.Unmarshal(pRec.Body.Bytes(), &created)

	// 反向验证：同名预设严拒 409 Conflict
	if dupRec := env.doJSON(t, http.MethodPost, "/api/racer/presets", map[string]any{
		"name":      "旗舰A100夜间抢卡",
		"gpu_tiers": []string{"L4-24GB"},
	}, true); dupRec.Code != http.StatusConflict {
		t.Fatalf("同名预设应返 409，实际 %d", dupRec.Code)
	}

	// 反向验证：删除不存在预设严拒 404
	if nfRec := env.doJSON(t, http.MethodDelete, "/api/racer/presets/preset-not-exist", nil, true); nfRec.Code != http.StatusNotFound {
		t.Fatalf("删除不存在预设应返 404，实际 %d", nfRec.Code)
	}

	// 正向列表与删除
	if listRec := env.doJSON(t, http.MethodGet, "/api/racer/presets", nil, true); listRec.Code != http.StatusOK || !strings.Contains(listRec.Body.String(), created.ID) {
		t.Fatalf("预设列表未包含新建项: %d %s", listRec.Code, listRec.Body.String())
	}
	if delRec := env.doJSON(t, http.MethodDelete, "/api/racer/presets/"+created.ID, nil, true); delRec.Code != http.StatusOK {
		t.Fatalf("删除预设失败: %d %s", delRec.Code, delRec.Body.String())
	}

	// SSE 裸端点鉴权与一次性 nxt_ 票据防重放实测
	env.svc.publishEvent(context.Background(), RacerLogEntry{Type: "probe", TaskID: "race-sse-1", Message: "测试实时日志帧"})

	if unauthSSE := env.doJSON(t, http.MethodGet, "/api/racer/stream?once=true", nil, false); unauthSSE.Code != http.StatusUnauthorized {
		t.Fatalf("未鉴权访问 SSE 应返 401，实际 %d", unauthSSE.Code)
	}

	ticket, _, _, err := env.authSvc.IssueStreamTicket("racer_sse", env.token)
	if err != nil {
		t.Fatalf("签发一次性流票据失败: %v", err)
	}
	sseOK := env.doJSON(t, http.MethodGet, "/api/racer/stream?once=true&replay=5&ticket="+ticket, nil, false)
	if sseOK.Code != http.StatusOK || !strings.Contains(sseOK.Header().Get("Content-Type"), "text/event-stream") {
		t.Fatalf("一次性票据建立 SSE 失败: code=%d ct=%s", sseOK.Code, sseOK.Header().Get("Content-Type"))
	}
	if !strings.Contains(sseOK.Body.String(), "event: ready") || !strings.Contains(sseOK.Body.String(), "测试实时日志帧") {
		t.Fatalf("SSE 输出缺少就绪帧或回放日志: %s", sseOK.Body.String())
	}

	// 反向验证：同一张 nxt_ 一次性票据再次使用必须严返 401 防重放
	sseReplay := env.doJSON(t, http.MethodGet, "/api/racer/stream?once=true&ticket="+ticket, nil, false)
	if sseReplay.Code != http.StatusUnauthorized {
		t.Fatalf("一次性流票据重放必须严返 401，实际 %d", sseReplay.Code)
	}

	// Bearer 鉴权方式同样通行
	sseBearer := env.doJSON(t, http.MethodGet, "/api/racer/stream?once=true&replay=2", nil, true)
	if sseBearer.Code != http.StatusOK {
		t.Fatalf("Bearer 鉴权访问 SSE 应返 200，实际 %d", sseBearer.Code)
	}
}
