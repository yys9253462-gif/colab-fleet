package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func reviewRegisteredEndpoint(t *testing.T) (*colabRuntimeBridge, string) {
	t.Helper()
	app, dir := cliRuntimeFixture(t)
	if _, err := app.Store.SQL.Exec(`INSERT INTO pool_nodes(id,name,source_type,account_id,gpu_type,status,mode,colab_endpoint,last_heartbeat_at,created_at,updated_at) VALUES('node-adopt','already','colab','acc-cli-rt','T4','running','live','stale-ep','2026','2026','2026')`); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "fixture-command-log"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	return newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels), dir
}

func TestV242StalePoolEndpointDoesNotBlockCLI(t *testing.T) {
	for _, concurrent := range []bool{false, true} {
		t.Run(fmt.Sprintf("并行=%t", concurrent), func(t *testing.T) {
			b, dir := reviewRegisteredEndpoint(t)
			snap, err := b.ReviewAllocation(t.Context(), racer.ReviewRequest{AccountID: "acc-cli-rt", Mode: "live"})
			if err != nil {
				t.Fatalf("读取清单失败 %T", err)
			}
			if !slices.Contains(snap.Registered, "stale-ep") || len(snap.Endpoints) != 0 {
				t.Errorf("已消失的池行混入云端清单，共 %d 个端点", len(snap.Endpoints))
			}
			req := racer.AllocateRequest{AccountID: "acc-cli-rt", Mode: "live", GPUPriority: []string{"T4"}, ConcurrentCLI: concurrent, ReviewBaseline: &snap, OnReviewClaim: func(racer.ReviewClaim) error { return nil }}
			got, err := b.Allocate(t.Context(), req)
			commands, _ := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
			if err != nil || got == nil || got.ColabEndpoint == "" || got.ColabEndpoint == "stale-ep" || strings.Count(string(commands), "new\n") != 1 {
				t.Errorf("仅有过期池行却无法正常发起一次 CLI 申请，申请次数 %d，错误类型 %T", strings.Count(string(commands), "new\n"), err)
			}
		})
	}
}

func TestV242PooledReleaseExplainsGuard(t *testing.T) {
	b, dir := reviewRegisteredEndpoint(t)
	ok, err := b.Release(t.Context(), racer.ReleaseRequest{Mode: "live", AccountID: "acc-cli-rt", ColabEndpoint: "stale-ep", Reviewed: true, EnforceDoubleCheck: true})
	commands, _ := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
	if ok || err == nil || err.Error() != "该实例已由显卡池纳管，未停止" || strings.Contains(string(commands), "stop\n") {
		t.Errorf("池已纳管应说明未停止，错误 %v", err)
	}
}

func reviewLegacyReply(t *testing.T, claim racer.ReviewClaim, status int, body string, count int, listed string) (racer.ReviewSnapshot, error) {
	t.Helper()
	c := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Fatal("复核不能申请或释放")
		}
		switch r.URL.Path {
		case "/tun/m/ccu-info":
			return replyReceipt(fmt.Sprintf(`{"currentBalance":30,"assignmentsCount":%d,"consumptionRateHourly":%d}`, count, count)), nil
		case "/tun/m/assignments":
			return replyReceipt(`{"assignments":` + listed + "}"), nil
		case "/tun/m/assign":
			if r.URL.Query().Get("nbh") != claim.NotebookHash {
				t.Fatal("核对了错误的申请")
			}
			if status == 0 {
				return nil, errors.New("模拟连接中断")
			}
			res := replyReceipt(body)
			res.StatusCode = status
			return res, nil
		}
		return nil, errors.New("未预期的请求")
	})
	q := racer.ReviewRequest{Mode: "live", AccountID: "fixture", Baseline: &racer.ReviewSnapshot{Kind: "legacy", Endpoints: []string{"existing"}}, Claims: []racer.ReviewClaim{claim}}
	out := racer.ReviewSnapshot{Kind: "legacy"}
	err := reviewWeb(t.Context(), c, "fixture", q, &out)
	return out, err
}

func TestV242LegacyPOSTFromV240AndMissingURL(t *testing.T) {
	// v2.2.40 的持久化格式没有 PostIntent 和 ObservedAt。
	var legacy racer.ReviewClaim
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{"Kind":"legacy","NotebookHash":%q,"Accelerator":"G4","Endpoint":""}`, colab.GenerateNotebookHash())), &legacy); err != nil {
		t.Fatal(err)
	}
	current := legacy
	current.ObservedAt = time.Now()
	current.PostIntent = true
	const linked = `{"endpoint":"mine","acc":"G4","runtimeProxyInfo":{"url":"https://example.invalid"}}`
	const incomplete = `{"endpoint":"mine","acc":"G4"}`
	for _, tc := range []struct {
		name  string
		claim racer.ReviewClaim
		body  string
		owned bool
	}{
		{"升级前已提交", legacy, linked, true},
		{"旧记录回执缺少地址", legacy, incomplete, false},
		{"新记录回执缺少地址", current, incomplete, false},
		{"新记录收到有效回执", current, linked, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := reviewLegacyReply(t, tc.claim, 200, tc.body, 1, `[{"endpoint":"mine","accelerator":"G4"}]`)
			if err != nil || out.Uncertain == tc.owned || (len(out.Owned) == 1) != tc.owned || len(out.Owned) != len(out.BoundClaims) {
				t.Errorf("旧线索归属或地址完整性错误，认领 %d 台，不确定 %v", len(out.Owned), out.Uncertain)
			}
			if tc.owned && len(out.Owned) == 1 && (out.Owned[0].ProxyURL == "" || out.BoundClaims[0].Endpoint != "mine") {
				t.Error("未绑定可用实例")
			}
		})
	}
}

func TestV242NotebookLookupClassifiesDefinitiveReplies(t *testing.T) {
	const existing = `[{"endpoint":"existing","accelerator":"T4"}]`
	claim := racer.ReviewClaim{Kind: "legacy", NotebookHash: colab.GenerateNotebookHash(), Accelerator: "G4", PostIntent: true, ObservedAt: time.Now()}
	for _, tc := range []struct {
		name              string
		status, count     int
		listed            string
		uncertain, failed bool
	}{
		{"404说明不存在", 404, 0, "[]", false, false},
		{"412只有基线实例", 412, 1, existing, false, false},
		{"412存在未知实例", 412, 1, `[{"endpoint":"new","accelerator":"T4"}]`, true, false},
		{"412数量不一致", 412, 2, existing, true, false},
		{"404仍有未知实例", 404, 1, `[{"endpoint":"new","accelerator":"T4"}]`, true, false},
		{"网络中断", 0, 0, "[]", false, true},
		{"上游错误", 500, 0, "[]", false, true},
		{"授权失效", 401, 0, "[]", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := reviewLegacyReply(t, claim, tc.status, "{}", tc.count, tc.listed)
			if (err != nil) != tc.failed || out.Uncertain != tc.uncertain || len(out.Owned) > 0 {
				t.Errorf("状态 %d 处理不符，不确定 %t，错误类型 %T", tc.status, out.Uncertain, err)
			}
		})
	}
}

func TestV242EachA100HasIndependentBudget(t *testing.T) {
	app, dir := cliRuntimeFixture(t)
	b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
	rows := "[first] first-ep | Hardware: A100 | Shape: STANDARD | Variant: GPU\n[second] second-ep | Hardware: A100 | Shape: STANDARD | Variant: GPU\n"
	if err := os.WriteFile(filepath.Join(dir, "fixture-sessions"), []byte(rows), 0600); err != nil {
		t.Fatal(err)
	}
	q := racer.ReviewRequest{AccountID: "acc-cli-rt", Mode: "live", Baseline: &racer.ReviewSnapshot{Kind: "cli"}}
	for _, name := range []string{"first", "second"} {
		q.Claims = append(q.Claims, racer.ReviewClaim{Kind: "cli", Name: name, Accelerator: "A100", ObservedAt: time.Now()})
	}
	t.Run("两张卡分别计时", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 55*time.Second)
		defer cancel()
		q.MeasureFirst = []string{"second-ep", "first-ep"}
		var first time.Time
		n := 0
		out, err := b.reviewAllocation(ctx, q, func(probe context.Context, _ racer.AllocateRequest, _ *colab.CLIProfile, result *racer.AllocateResult) {
			n++
			deadline, ok := probe.Deadline()
			if !ok || time.Until(deadline) > 25*time.Second {
				t.Error("没有设置单卡时限")
			}
			if n == 1 {
				if result.ColabEndpoint != "second-ep" {
					t.Error("未优先测量上次延后的端点")
				}
				first = deadline
				time.Sleep(30 * time.Millisecond)
			} else if deadline.Sub(first) < 25*time.Millisecond {
				t.Errorf("两张卡共用同一截止时间，差 %v", deadline.Sub(first))
			}
			applyA100Telemetry(result, &colab.NodeTelemetry{GPUName: "NVIDIA A100-80GB", VRAMTotalGB: 79.16})
		})
		if err != nil || len(out.Owned) != 2 || n != 2 || out.Owned[1].GPUType != "A100-80GB" {
			t.Errorf("未完成双卡测量，测量 %d 次，共 %d 张", n, len(out.Owned))
		}
	})
	t.Run("不足单卡预算时延期", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
		defer cancel()
		n := 0
		out, err := b.reviewAllocation(ctx, q, func(context.Context, racer.AllocateRequest, *colab.CLIProfile, *racer.AllocateResult) { n++ })
		if err != nil || len(out.Owned) != 2 || len(out.BoundClaims) != 2 || n != 0 || !out.Owned[0].MeasurementDeferred || !out.Owned[1].MeasurementDeferred {
			t.Errorf("预算不足仍尝试测量 %d 张，保留 %d 张", n, len(out.Owned))
		}
	})
}

func TestV242RegisteredWinnerOmittedByLegacyList(t *testing.T) {
	const linked = `{"endpoint":"stored","acc":"G4","runtimeProxyInfo":{"url":"https://example.invalid"}}`
	for _, tc := range []struct {
		name               string
		count              int
		lookup             string
		visible, uncertain bool
	}{
		{"清单漏列已入池胜卡", 1, linked, true, false},
		{"原卡确实消失", 0, `{}`, false, false},
		{"仍在计费但补查无记录", 1, `{}`, false, true},
		{"清单和计数均滞后", 0, linked, false, true},
		{"已提交且精确端点缺少地址", 1, `{"endpoint":"stored","acc":"G4"}`, true, false},
		{"补查为其他端点", 1, `{"endpoint":"other","acc":"G4","runtimeProxyInfo":{"url":"https://example.invalid"}}`, false, true},
		{"数量不一致", 2, linked, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := colab.GenerateNotebookHash()
			reads := 0
			c := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet {
					t.Fatal("复核已纳管卡不得写入或停机")
				}
				switch r.URL.Path {
				case "/tun/m/ccu-info":
					return replyReceipt(fmt.Sprintf(`{"currentBalance":30,"assignmentsCount":%d,"consumptionRateHourly":%d}`, tc.count, tc.count)), nil
				case "/tun/m/assignments":
					return replyReceipt(`{"assignments":[]}`), nil
				case "/tun/m/assign":
					if r.URL.Query().Get("nbh") != h {
						t.Fatal("未使用原任务线索")
					}
					reads++
					return replyReceipt(tc.lookup), nil
				}
				return nil, errors.New("意外请求")
			})
			// 复核桥接层会临时把已登记的端点放入受保护集合，清单漏列时仍要追查确切身份。
			q := racer.ReviewRequest{Mode: "live", AccountID: "demo", Baseline: &racer.ReviewSnapshot{Kind: "legacy", Endpoints: []string{"stored"}}, Claims: []racer.ReviewClaim{{Kind: "legacy", Endpoint: "stored", NotebookHash: h, Accelerator: "G4", PostIntent: true}}}
			out := racer.ReviewSnapshot{Kind: "legacy", Registered: []string{"stored"}}
			err := reviewWeb(t.Context(), c, "fixture", q, &out)
			if err != nil || reads != 1 || len(out.Owned) != 0 || len(out.BoundClaims) != 0 || out.Uncertain != tc.uncertain || slices.Contains(out.Endpoints, "stored") != tc.visible || slices.Contains(out.Endpoints, "other") {
				t.Errorf("只读补查 %d 次，清单长度 %d，重新认领 %d 张，不确定 %t", reads, len(out.Endpoints), len(out.Owned), out.Uncertain)
			}
		})
	}
}
