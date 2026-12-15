package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestV241LegacyReviewUsesNotebookBeforeTrustingInventory(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		count                int
		listed, lookup       string
		wantOwned, uncertain bool
	}{
		{"官方有一台但清单漏列", 1, `{"assignments":[]}`, `{"endpoint":"late","acc":"G4","runtimeProxyInfo":{"url":"https://example.invalid"}}`, true, false},
		{"两份快照均滞后", 0, `{"assignments":[]}`, `{"endpoint":"late","acc":"G4"}`, false, true},
		{"新端点不在清单且计数已满", 1, `{"assignments":[{"endpoint":"other","accelerator":"G4"}]}`, `{"endpoint":"late","acc":"G4"}`, false, true},
		{"没有查询到实例", 0, `{"assignments":[]}`, `{}`, false, false},
		{"数量冲突且无法定位", 1, `{"assignments":[]}`, `{}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := colab.GenerateNotebookHash()
			reads := 0
			c := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatal("复核发送了写请求")
				}
				switch r.URL.Path {
				case "/tun/m/ccu-info":
					return replyReceipt(fmt.Sprintf(`{"currentBalance":30,"assignmentsCount":%d,"consumptionRateHourly":%d}`, tc.count, tc.count)), nil
				case "/tun/m/assignments":
					return replyReceipt(tc.listed), nil
				case "/tun/m/assign":
					if r.URL.Query().Get("nbh") != h || r.URL.Query().Get("accelerator") != "G4" {
						t.Fatal("缺少准确的申请标识")
					}
					reads++
					return replyReceipt(tc.lookup), nil
				}
				return nil, errors.New("未预期的请求")
			})
			q := racer.ReviewRequest{AccountID: "demo", Mode: "live", Baseline: &racer.ReviewSnapshot{Kind: "legacy"}, Claims: []racer.ReviewClaim{{Kind: "legacy", NotebookHash: h, Accelerator: "G4", ObservedAt: time.Now(), PostIntent: true}}}
			out := racer.ReviewSnapshot{Kind: "legacy"}
			err := reviewWeb(t.Context(), c, "fixture", q, &out)
			if reads != 1 || (err != nil || out.Uncertain) != tc.uncertain || (len(out.Owned) == 1) != tc.wantOwned {
				t.Fatalf("笔记本补查 %d 次，认领 %d 台，不确定 %t，返回异常 %t", reads, len(out.Owned), out.Uncertain, err != nil)
			}
			if tc.wantOwned && (len(out.Endpoints) != 1 || out.Endpoints[0] != "late" || out.BoundClaims[0].Endpoint != "late" || out.Owned[0].NotebookHash != h) {
				t.Error("补列未保留可核对的实例身份")
			}
		})
	}
}

func TestV241NeverAdoptReusedPreflight(t *testing.T) {
	const other = `{"endpoint":"pre-existing","acc":"G4","runtimeProxyInfo":{"url":"https://example.invalid"}}`
	h := colab.GenerateNotebookHash()
	c := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("已有实例却再次发出申请")
		}
		switch r.URL.Path {
		case "/tun/m/assign":
			return replyReceipt(other), nil
		case "/tun/m/ccu-info":
			return replyReceipt(`{"currentBalance":30,"assignmentsCount":1,"consumptionRateHourly":1}`), nil
		case "/tun/m/assignments":
			return replyReceipt(`{"assignments":[{"endpoint":"pre-existing","accelerator":"G4"}]}`), nil
		}
		return nil, errors.New("未预期的请求")
	})
	res, err := c.Assign(t.Context(), "fixture", colab.AssignOptions{NotebookHash: h, Accelerator: "G4", Variant: "GPU"})
	if err != nil || res == nil || !res.ReusedExisting {
		t.Fatal("未复现预检复用")
	}
	q := racer.ReviewRequest{AccountID: "demo", Mode: "live", Baseline: &racer.ReviewSnapshot{Kind: "legacy"}, Claims: []racer.ReviewClaim{{Kind: "legacy", NotebookHash: h, Accelerator: "G4", ObservedAt: time.Now()}}}
	out := racer.ReviewSnapshot{Kind: "legacy"}
	if err := reviewWeb(t.Context(), c, "fixture", q, &out); err == nil && len(out.Owned) != 0 {
		t.Fatal("分配时判为复用，复核却将无创建凭证的同一实例认领")
	}
}

func TestV241AnonymousCLIClaimExpiry(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stamp time.Time
		want  bool
	}{
		{"过期", time.Now().Add(-11 * time.Minute), false}, {"缺少时间", time.Time{}, false}, {"未来", time.Now().Add(1 * time.Hour), false}, {"当前", time.Now(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			q := racer.ReviewRequest{AccountID: "demo", Mode: "live", Baseline: &racer.ReviewSnapshot{Kind: "cli"}, Claims: []racer.ReviewClaim{{Kind: "cli", Name: "mine", Accelerator: "T4", ObservedAt: tc.stamp}}}
			out := racer.ReviewSnapshot{Kind: "cli"}
			err := reviewCLI(q, &out, []colab.CLIListedSession{{Endpoint: "anonymous", Accelerator: "T4"}}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96})
			if err != nil || (len(out.Owned) == 1) != tc.want || out.Uncertain == tc.want {
				t.Errorf("匿名未决线索，实际认领 %d 台，不确定 %t", len(out.Owned), out.Uncertain)
			}
		})
	}
}

func TestV241PooledEndpointIsNeverClaimedOrStopped(t *testing.T) {
	for _, kind := range []string{"node-orphan", "node-adopt"} {
		t.Run(kind, func(t *testing.T) {
			app, dir := cliRuntimeFixture(t)
			b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
			if err := os.WriteFile(filepath.Join(dir, "fixture-command-log"), nil, 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[?] adopted-ep | Hardware: G4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
				t.Fatal(err)
			}
			const acc = "acc-cli-rt"
			if _, err := app.Store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,status,mode,colab_endpoint,last_heartbeat_at,created_at,updated_at) VALUES(?,?,'colab',?,'G4','running','live','adopted-ep','2026','2026','2026')`, kind, kind, acc); err != nil {
				t.Fatal(err)
			}
			q := racer.ReviewRequest{AccountID: acc, Mode: "live", Baseline: &racer.ReviewSnapshot{Kind: "cli"}, Claims: []racer.ReviewClaim{{Kind: "cli", Name: "mine", Accelerator: "G4", ObservedAt: time.Now()}}}
			out, err := b.ReviewAllocation(t.Context(), q)
			if err != nil || len(out.Owned) != 0 || len(out.BoundClaims) != 0 || out.Uncertain || len(out.Registered) != 1 || out.Registered[0] != "adopted-ep" {
				t.Error("已登记节点不应被认领")
			}
			_, _ = b.Release(t.Context(), racer.ReleaseRequest{AccountID: acc, Mode: "live", ColabEndpoint: "adopted-ep", EnforceDoubleCheck: true, Reviewed: true})
			log, _ := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
			if strings.Contains(string(log), "stop\n") {
				t.Error("已登记节点被重复停掉")
			}
		})
	}
}

func TestV241ExistingInventoryIsBaseline(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(fmt.Sprintf("并发=%t", concurrent), func(t *testing.T) {
			app, dir := cliRuntimeFixture(t)
			b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
			if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[?] manual-ep | Hardware: T4 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
				t.Fatal(err)
			}
			snap, err := b.ReviewAllocation(t.Context(), racer.ReviewRequest{AccountID: "acc-cli-rt", Mode: "live"})
			if err != nil || snap.Uncertain || len(snap.Owned) > 0 || len(snap.Endpoints) != 1 {
				t.Error("无未决线索时将用户手动会话误报为不确定")
			}
			req := racer.AllocateRequest{AccountID: "acc-cli-rt", Mode: "live", GPUPriority: []string{"T4"}, ConcurrentCLI: concurrent, ReviewBaseline: &snap, OnReviewClaim: func(racer.ReviewClaim) error { return nil }}
			r, e := b.Allocate(t.Context(), req)
			if e != nil || r == nil || r.ColabEndpoint == "manual-ep" {
				t.Errorf("正确的可见实例基线仍阻止后续申请，错误类型 %T", e)
			}
		})
	}
}

func TestV241ClaimPreservedWhenCLIOutcomeAmbiguous(t *testing.T) {
	for _, err := range []error{colab.ErrCLIProxyFailed, colab.ErrCLITimeoutNoAllocation} {
		n := 0
		req := racer.AllocateRequest{OnReviewClaim: func(c racer.ReviewClaim) error {
			if c.Resolved {
				n++
			}
			return nil
		}}
		mark := &allocationClaim{recorded: true, claim: racer.ReviewClaim{Kind: "cli", Name: "unknown"}}
		got := mark.resolve(req, colab.AllocationReceipt{Started: true}, err)
		if n != 0 || !errors.Is(got, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Errorf("不确定的 CLI 回执被当作未分配，删除 %d，复核 %t", n, got != nil)
		}
	}
}
func TestV241SuspendedBeforeCreateIsNotPending(t *testing.T) {
	for _, reason := range []error{colab.ErrAllocationSuspended, colab.ErrAllocationClaimBusy} {
		c := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet {
				t.Fatal("线索被拒绝仍发出创建")
			}
			return replyReceipt(`{"token":"fixture"}`), nil
		})
		_, err := allocateWithColabClient(context.Background(), c, "fixture", racer.AllocateRequest{Mode: "live", AccountID: "demo", GPUPriority: []string{"T4"}, OnReviewClaim: func(racer.ReviewClaim) error { return reason }})
		if !errors.Is(err, reason) || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
			t.Error("未创建的挂起或锁忙回执进入待核对")
		}
	}
}

func TestV241ReviewA100IndependentMeasurementBudget(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	bridge := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte("[mine] mine-ep | Hardware: A100 | Shape: STANDARD | Variant: GPU\n"), 0600); err != nil {
		t.Fatal(err)
	}
	q := racer.ReviewRequest{AccountID: "acc-cli-rt", Mode: "live", Baseline: &racer.ReviewSnapshot{Kind: "cli"}, Claims: []racer.ReviewClaim{{Kind: "cli", Name: "mine", Accelerator: "A100", ObservedAt: time.Now()}}}
	ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
	defer cancel()
	var left time.Duration
	out, err := bridge.reviewAllocation(ctx, q, func(probe context.Context, _ racer.AllocateRequest, _ *colab.CLIProfile, result *racer.AllocateResult) {
		deadline, ok := probe.Deadline()
		left = time.Until(deadline)
		if !ok || left < 24*time.Second || left > 25*time.Second {
			t.Errorf("显存实测没有独立的 25 秒时限，剩余 %v", left)
		}
		applyA100Telemetry(result, &colab.NodeTelemetry{GPUName: "NVIDIA A100-80GB", VRAMTotalGB: 79.16})
	})
	if err != nil || len(out.Owned) != 1 || out.Owned[0].GPUType != "A100-80GB" || left <= 0 {
		t.Error("未使用实测档位")
	}
}

func TestV241LegacyLostPOSTCanRecoverMissingEndpoint(t *testing.T) {
	var claim racer.ReviewClaim
	posts := 0
	c := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			return replyReceipt(`{"currentBalance":30,"assignmentsCount":1,"consumptionRateHourly":3}`), nil
		case "/tun/m/assignments":
			return replyReceipt(`{"assignments":[]}`), nil
		case "/tun/m/assign":
			if r.Method == http.MethodPost {
				posts++
				return nil, errors.New("模拟丢失回执")
			}
			if posts == 0 {
				return replyReceipt(`{"token":"fixture"}`), nil
			}
			if r.URL.Query().Get("nbh") != claim.NotebookHash {
				t.Error("未使用原申请标识")
			}
			return replyReceipt(`{"endpoint":"late","acc":"G4","runtimeProxyInfo":{"url":"https://example.invalid"}}`), nil
		}
		return nil, errors.New("未预期的请求")
	})
	_, err := allocateWithColabClient(t.Context(), c, "fixture", racer.AllocateRequest{AccountID: "demo", Mode: "live", GPUPriority: []string{"G4"}, OnReviewClaim: func(x racer.ReviewClaim) error { claim = x; return nil }})
	if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || !claim.PostIntent || claim.NotebookHash == "" || claim.ObservedAt.IsZero() {
		t.Fatal("真实 POST 未保留区别于预检的创建线索")
	}
	q := racer.ReviewRequest{AccountID: "demo", Mode: "live", Baseline: &racer.ReviewSnapshot{Kind: "legacy"}, Claims: []racer.ReviewClaim{claim}}
	out := racer.ReviewSnapshot{Kind: "legacy"}
	if err := reviewWeb(t.Context(), c, "fixture", q, &out); err != nil || out.Uncertain || len(out.Owned) != 1 || out.Owned[0].ColabEndpoint != "late" || posts != 1 {
		t.Error("清单漏列的已发申请未恢复或重复申请")
	}
}

func TestV241RegisteredWebEndpointIsNotUncertain(t *testing.T) {
	for _, kind := range []string{"legacy", "public"} {
		t.Run(kind, func(t *testing.T) {
			c := receiptClient(t, kind == "public", func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1beta/runtimes":
					return replyReceipt(`{"runtimes":[{"name":"runtimes/known","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4"}}]}`), nil
				case "/tun/m/ccu-info":
					return replyReceipt(`{"currentBalance":30,"assignmentsCount":1,"consumptionRateHourly":1}`), nil
				case "/tun/m/assignments":
					return replyReceipt(`{"assignments":[{"endpoint":"known","accelerator":"G4"}]}`), nil
				case "/tun/m/assign":
					return replyReceipt(`{"endpoint":"known","acc":"G4"}`), nil
				}
				t.Errorf("不应访问已登记实例的控制接口")
				return nil, errors.New("未预期的请求")
			})
			q := racer.ReviewRequest{AccountID: "demo", Mode: "live", Baseline: &racer.ReviewSnapshot{Kind: kind, Endpoints: []string{"known"}}, Claims: []racer.ReviewClaim{{Kind: kind, Endpoint: "known", NotebookHash: colab.GenerateNotebookHash(), Accelerator: "G4", PostIntent: true}}}
			snap := racer.ReviewSnapshot{Kind: kind, Registered: []string{"known"}}
			if err := reviewWeb(t.Context(), c, "fixture", q, &snap); err != nil || snap.Uncertain || len(snap.Owned) > 0 {
				t.Errorf("已登记实例引发重复认领或不确定，异常=%t", err != nil)
			}
		})
	}
}
func TestV242ExpiredAnonymousExactEndpointIsRecoverable(t *testing.T) {
	q := racer.ReviewRequest{Mode: "live", AccountID: "demo", Baseline: &racer.ReviewSnapshot{Kind: "cli"}, Claims: []racer.ReviewClaim{{Kind: "cli", Endpoint: "manual", Accelerator: "T4", ObservedAt: time.Now().Add(-11 * time.Minute)}}}
	snap := racer.ReviewSnapshot{Kind: "cli"}
	if err := reviewCLI(q, &snap, []colab.CLIListedSession{{Endpoint: "manual", Accelerator: "T4"}}, &colab.CCUInfo{AssignmentsCount: 1, ConsumptionRateHourly: 1.96}); err != nil || snap.Uncertain || len(snap.Owned) != 1 || snap.Owned[0].ColabEndpoint != "manual" {
		t.Error("已确定的实例端点不应受无名匹配时限影响")
	}
}
