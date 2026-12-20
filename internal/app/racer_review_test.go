package app

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestStopRetryIsReviewablePerAccount(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("review-uncertain-peer"), 0600); err != nil {
		t.Fatal(err)
	}
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	out := make(chan error, 2)
	for _, card := range []string{"G4", "L4"} {
		go func() {
			_, err := bridge.Allocate(ctx, racer.AllocateRequest{Mode: "live", AccountID: "acc-cli-rt", IsDirect: true, ConcurrentCLI: true, GPUPriority: []string{card, "T4"}, OnReviewClaim: func(racer.ReviewClaim) error { return nil }})
			out <- err
		}()
	}
	unconfirmedCount, noCapacityCount := 0, 0
	for range 2 {
		err := <-out
		switch {
		case errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed):
			unconfirmedCount++
		case errors.Is(err, colab.ErrNoCapacity):
			noCapacityCount++
		default:
			t.Errorf("非预期返回错误：%v", err)
		}
	}
	// 至少真正未确认路必须传递待核对隔离标记；503 同伴仅在批组显式回报 HasUnconfirmed 时才转待核对，否则保留原无库存错误并停止换档。
	if unconfirmedCount < 1 || unconfirmedCount+noCapacityCount != 2 {
		t.Errorf("同批未确认场景返回分布异常：待核对=%d 无库存=%d", unconfirmedCount, noCapacityCount)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "entered-*"))
	if len(files) != 2 {
		t.Errorf("待核对时不应继续申请，实际 %d 次", len(files))
	}
}

func TestReviewPreservesCLIReceipt(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	provider, ok := any(bridge).(racer.ReviewProvider)
	if !ok {
		t.Fatal("实际抢卡桥接器没有复核入口")
	}
	req := racer.ReviewRequest{AccountID: "acc-cli-rt", Mode: "live"}
	ctx := t.Context()
	before, err := provider.ReviewAllocation(ctx, req)
	if err != nil || before.Uncertain || before.Rate != 0 || len(before.Endpoints) > 0 || before.Kind != "cli" {
		t.Fatal("空清单基线不正确")
	}
	req.Baseline = &before
	req.Claims = []racer.ReviewClaim{{Kind: "cli", Name: "owned", Accelerator: "G4", Region: "JP", ObservedAt: time.Now()}}
	for _, tc := range []struct {
		name string
		want bool
	}{{"owned", true}, {"?", true}, {"foreign", false}} {
		if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("["+tc.name+"] late-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
			t.Fatal(err)
		}
		snap, err := provider.ReviewAllocation(ctx, req)
		if err != nil || len(snap.Endpoints) != 1 || snap.Rate <= 0 || (len(snap.Owned) == 1) != tc.want || snap.Uncertain == tc.want {
			t.Fatalf("CLI 复核归属不正确，预期可归属=%t，实际 %d", tc.want, len(snap.Owned))
		}
		if tc.want {
			card := snap.Owned[0]
			if !card.ManagedCLI || card.ColabEndpoint != "late-ep" || card.VerifiedVRAMGB != 96 || card.AccountID != req.AccountID || card.Mode != "live" {
				t.Fatal("迟到卡入池字段缺失")
			}
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-usage-lag"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	if snap, err := provider.ReviewAllocation(ctx, req); err == nil && !snap.Uncertain {
		t.Error("清单和用量不一致不能解封")
	}
}

func TestUnboundedClaimDurableBeforeCreate(t *testing.T) {
	for _, public := range []bool{true, false} {
		t.Run(map[bool]string{true: "公开", false: "旧网页"}[public], func(t *testing.T) {
			posts, deletes := 0, 0
			var observed racer.ReviewClaim
			c := receiptClient(t, public, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					if public {
						return replyReceipt(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`), nil
					}
					return replyReceipt(`{"token":"fixture"}`), nil
				}
				if r.Method == http.MethodDelete {
					deletes++
					return replyReceipt("{}"), nil
				}
				posts++
				if (public && (observed.Endpoint == "" || observed.Endpoint != r.URL.Query().Get("runtimeId"))) || (!public && (observed.NotebookHash == "" || observed.NotebookHash != r.URL.Query().Get("nbh"))) {
					t.Error("申请前未持久化运行时身份线索")
				}
				return nil, errors.New("模拟提交后连接中断")
			})
			req := racer.AllocateRequest{Mode: "live", AccountID: "test", GPUPriority: []string{"T4", "L4"}, OnReviewClaim: func(claim racer.ReviewClaim) error { observed = claim; return nil }}
			if _, err := allocateWithColabClient(t.Context(), c, "fixture", req); !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || posts != 1 || deletes != 0 {
				t.Errorf("提交中断后应保留实例交付复核，提交 %d、误删 %d", posts, deletes)
			}
			req.OnReviewClaim = func(racer.ReviewClaim) error { return errors.New("写库失败") }
			if _, err := allocateWithColabClient(t.Context(), c, "fixture", req); err == nil || posts != 1 {
				t.Error("写入身份线索失败后仍发出了创建")
			}
		})
	}
}
func TestCLIRefusesDispatchWhenClaimNotSaved(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	failed := errors.New("保存失败")
	_, err := b.Allocate(t.Context(), racer.AllocateRequest{Mode: "live", AccountID: "acc-cli-rt", GPUPriority: []string{"G4"}, OnReviewClaim: func(racer.ReviewClaim) error { return failed }})
	raw, _ := os.ReadFile(filepath.Join(dir, "fixture-sessions"))
	if !errors.Is(err, failed) || strings.TrimSpace(string(raw)) != "" {
		t.Fatal("申请未持久化仍然创建 CLI 会话")
	}
}

func TestReviewWebUsesExactIdentityWithoutCreating(t *testing.T) {
	for _, public := range []bool{true, false} {
		t.Run(map[bool]string{true: "公开", false: "旧网页"}[public], func(t *testing.T) {
			const id = "nexus-owned"
			nbh := colab.GenerateNotebookHash()
			mode := "owned"
			reads := 0
			c := receiptClient(t, public, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Error("复核时发生写请求")
					return nil, errors.New("禁止写入")
				}
				switch r.URL.Path {
				case "/v1beta/runtimes":
					return replyReceipt(`{"runtimes":[]}`), nil
				case "/v1beta/runtimes/" + id:
					reads++
					if mode != "owned" {
						resp := replyReceipt(`{"error":{"code":404,"status":"NOT_FOUND"}}`)
						resp.StatusCode = 404
						return resp, nil
					}
					return replyReceipt(`{"name":"runtimes/nexus-owned","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4"},"connectionInfo":{"url":"https://example.invalid","token":"fixture","expireTime":"2099-01-01T00:00:00Z"}}`), nil
				case "/v1/operations/example":
					if mode == "pending" {
						return replyReceipt(`{"name":"operations/example","done":false}`), nil
					}
					// 按 P1-50 契约，公开接口明确失败的后台操作才可视为空闲，已成功完成但无 error 的操作仍须视为待定。
					return replyReceipt(`{"name":"operations/example","done":true,"error":{"code":8,"message":"RESOURCE_EXHAUSTED"}}`), nil
				case "/tun/m/ccu-info":
					if mode == "idle" {
						return replyReceipt(`{"currentBalance":100,"assignmentsCount":0,"consumptionRateHourly":0}`), nil
					}
					return replyReceipt(`{"currentBalance":100,"assignmentsCount":1,"consumptionRateHourly":12.35}`), nil
				case "/tun/m/assignments":
					if mode == "idle" {
						return replyReceipt(`{"assignments":[]}`), nil
					}
					return replyReceipt(`{"assignments":[{"endpoint":"nexus-owned","accelerator":"G4"}]}`), nil
				case "/tun/m/assign":
					reads++
					if r.URL.Query().Get("nbh") != nbh || r.URL.Query().Get("accelerator") != "G4" {
						t.Error("旧版未携带准确的申请线索")
					}
					if mode == "idle" {
						return replyReceipt(`{}`), nil
					}
					if mode != "owned" {
						return replyReceipt(`{"endpoint":"foreign"}`), nil
					}
					return replyReceipt(`{"endpoint":"nexus-owned","acc":"G4","runtimeProxyInfo":{"url":"https://example.invalid"}}`), nil
				default:
					t.Error("未预期的读取")
					return nil, errors.New("未知请求")
				}
			})
			claim := racer.ReviewClaim{Kind: "legacy", NotebookHash: nbh, Accelerator: "G4", Region: "JP"}
			if public {
				claim = racer.ReviewClaim{Kind: "public", Endpoint: id, Operation: "operations/example", Accelerator: "G4", Region: "JP"}
			}
			q := racer.ReviewRequest{Mode: "live", AccountID: "test", Claims: []racer.ReviewClaim{claim}, Baseline: &racer.ReviewSnapshot{Kind: claim.Kind}}
			for _, name := range []string{"owned", "pending", "idle"} {
				mode = name
				snap := racer.ReviewSnapshot{Kind: claim.Kind}
				if err := reviewWeb(t.Context(), c, "fixture", q, &snap); err != nil {
					t.Fatalf("复核异常：%T", err)
				}
				if name == "owned" {
					if reads != 1 || len(snap.Owned) != 1 || len(snap.BoundClaims) != 1 || snap.BoundClaims[0].Endpoint != id || snap.Uncertain || snap.Owned[0].ColabEndpoint != id || snap.Owned[0].PublicV1Beta != public || snap.Owned[0].VerifiedVRAMGB != 96 {
						t.Fatal("迟到实例未被准确核对")
					}
				} else if len(snap.Owned) > 0 || snap.Uncertain != (name == "pending") {
					t.Errorf("未区分等待和真实空闲，场景 %s", name)
				}
			}
		})
	}
}

func TestReviewCLIAnonymousReleaseChecksUsage(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[?] late-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-command-log"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	req := racer.ReleaseRequest{AccountID: "acc-cli-rt", ColabEndpoint: "late-ep", Mode: "live", EnforceDoubleCheck: true}
	if ok, err := b.Release(t.Context(), req); err == nil || ok {
		t.Fatal("未复核的无名卡不得释放")
	}
	req.Reviewed = true
	if ok, err := b.Release(t.Context(), req); err != nil || !ok {
		t.Fatal("已复核的无名重复卡未释放")
	}
	log, _ := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
	if strings.Count(string(log), "stop\n") != 1 || !strings.Contains(string(log), "stop\nsessions\nusage\nsessions\nusage\n") {
		t.Error("无名卡未双重核对")
	}
}

func TestUnboundedCLITimeoutDefersToOwner(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("late-after-timeout"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-command-log"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	var claims []racer.ReviewClaim
	req := racer.AllocateRequest{AccountID: "acc-cli-rt", IsDirect: true, Mode: "live", GPUPriority: []string{"G4", "T4"}, OnReviewClaim: func(claim racer.ReviewClaim) error { claims = append(claims, claim); return nil }}
	if card, err := b.Allocate(ctx, req); card != nil || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || len(claims) != 1 || claims[0].Resolved || claims[0].Name == "" || claims[0].Accelerator != "G4" || ctx.Err() != nil {
		t.Fatal("无上限任务超时后未隔离或丢失申请线索")
	}
	log, _ := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
	if strings.Count(string(log), "new\n") != 1 || strings.Contains(string(log), "stop\n") {
		t.Error("复核前不允许擅自追加申请或停止")
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[?] late-cli | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
		t.Fatal(err)
	}
	snap, err := b.ReviewAllocation(ctx, racer.ReviewRequest{AccountID: req.AccountID, Mode: req.Mode, Baseline: &racer.ReviewSnapshot{Kind: "cli"}, Claims: claims})
	if err != nil || len(snap.Owned) != 1 || snap.Uncertain || snap.Owned[0].ColabEndpoint != "late-cli" {
		t.Error("无名迟到实例应留给抢卡引擎裁决")
	}
}

func TestReviewLegacyExistingBeforeDispatchPausesAccount(t *testing.T) {
	c := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Error("预检命中已有实例仍继续创建")
		}
		return replyReceipt(`{"endpoint":"existing","runtimeProxyInfo":{"url":"https://example.invalid"}}`), nil
	})
	var records int
	got, err := allocateWithColabClient(t.Context(), c, "fixture", racer.AllocateRequest{
		Mode: "live", AccountID: "example", GPUPriority: []string{"T4", "G4"}, OnReviewClaim: func(racer.ReviewClaim) error { records++; return nil },
	})
	if got != nil || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || records != 0 {
		t.Error("旧网页账号预检命中已有实例未隔离或已误认领")
	}
}

func TestReviewCommitFailureStopsPublicAndLegacy(t *testing.T) {
	for _, public := range []bool{false, true} {
		t.Run(map[bool]string{false: "网页", true: "公开"}[public], func(t *testing.T) {
			var calls, posts int
			c := receiptClient(t, public, func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodDelete:
					t.Error("记录失败不能盲删")
				case r.Method == http.MethodPost:
					posts++
					if public {
						return replyReceipt(`{"name":"operations/test"}`), nil
					}
					return replyReceipt(`{"endpoint":"late-ep","accelerator":"G4"}`), nil
				case public:
					return replyReceipt(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"eligible":true}]}`), nil
				}
				return replyReceipt(`{"token":"fixture"}`), nil
			})
			got, err := allocateWithColabClient(t.Context(), c, "fixture", racer.AllocateRequest{Mode: "live", AccountID: "example", GPUPriority: []string{"G4", "T4"}, OnReviewClaim: func(claim racer.ReviewClaim) error {
				calls++
				if calls == 1 {
					return nil
				}
				if public && claim.Operation != "operations/test" || !public && claim.Endpoint != "late-ep" {
					t.Error("真实回执未记入线索")
				}
				return errors.New("持久化失败")
			}})
			if got != nil || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || posts != 1 || calls != 2 {
				t.Fatalf("后续落盘失败未停止当前账号，创建 %d 次，写入 %d 次", posts, calls)
			}
		})
	}
}

func TestReviewRecoveryBindsEndpointAndRejectsMissingBaseline(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	q := racer.ReviewRequest{Mode: "live", AccountID: "acc-cli-rt"}
	before, err := bridge.ReviewAllocation(t.Context(), q)
	if err != nil || before.Uncertain || len(before.Endpoints) > 0 {
		t.Fatal("无法记录最初基线")
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-new-mode"), []byte("timeout-first"), 0600); err != nil {
		t.Fatal(err)
	}
	req := racer.AllocateRequest{AccountID: q.AccountID, Mode: q.Mode, IsDirect: true, GPUPriority: []string{"G4", "T4"}, OnReviewClaim: func(c racer.ReviewClaim) error { q.Claims = append(q.Claims, c); return nil }}
	if got, err := bridge.Allocate(t.Context(), req); got != nil || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || len(q.Claims) != 1 {
		t.Fatal("未捕获待核对实例")
	}
	// B03-04：遗失基线时严禁按无名启发式认领未知实例，但对携本任务唯一会话名的具名实例可精确找回止损并保持 Uncertain=true。
	if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[?] late-anon | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
		t.Fatal(err)
	}
	recovered := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	unsafeAnon, err := recovered.ReviewAllocation(t.Context(), q)
	if err != nil || !unsafeAnon.Uncertain || len(unsafeAnon.Owned) > 0 {
		t.Fatalf("遗失基线仍可按无名启发式认领运行中实例：err=%v snap=%+v", err, unsafeAnon)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("["+q.Claims[0].Name+"] late-restart | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
		t.Fatal(err)
	}
	unsafeNamed, err := recovered.ReviewAllocation(t.Context(), q)
	if err != nil || !unsafeNamed.Uncertain || len(unsafeNamed.Owned) != 1 || unsafeNamed.Owned[0].ColabEndpoint != "late-restart" {
		t.Fatalf("遗失基线对精确具名会话应保持 Uncertain=true 并找回实例止损：err=%v snap=%+v", err, unsafeNamed)
	}
	q.Baseline = &before
	got, err := recovered.ReviewAllocation(t.Context(), q)
	if err != nil || len(got.Owned) != 1 || len(got.BoundClaims) != 1 || got.BoundClaims[0].Name != q.Claims[0].Name || got.BoundClaims[0].Endpoint != "late-restart" {
		t.Error("重启后未恢复真实归属并绑定端点")
	}
	q.Claims = got.BoundClaims
	if len(q.Claims) == 1 {
		raw, err := json.Marshal(got)
		if err != nil || strings.Contains(string(raw), q.Claims[0].Name) || strings.Contains(string(raw), "Owned") || strings.Contains(string(raw), "BoundClaims") {
			t.Error("观测持久化时携带完整实例")
		}
	}
}

func TestUnboundedCLINeedsConsistentBaselineAtDispatch(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(map[bool]string{false: "单档", true: "并行"}[concurrent], func(t *testing.T) {
			app, dir := cliRuntimeFixture(t)
			b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
			if err := os.WriteFile(filepath.Join(dir, "fixture-usage-lag"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			var claims int
			req := racer.AllocateRequest{Mode: "live", AccountID: "acc-cli-rt", GPUPriority: []string{"G4"}, ConcurrentCLI: concurrent, OnReviewClaim: func(racer.ReviewClaim) error { claims++; return nil }}
			card, err := b.Allocate(t.Context(), req)
			if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || claims > 0 || card != nil {
				t.Errorf("清单为空但仍报告计费实例，错误建立线索 %d 次，重复分配=%t", claims, card != nil)
			}
		})
	}
}
