package app

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type inventory43Allocator struct {
	read     func(context.Context, racer.ReviewRequest) (racer.ReviewSnapshot, error)
	allocate func(racer.AllocateRequest) (*racer.AllocateResult, error)
}

func (a inventory43Allocator) Allocate(_ context.Context, r racer.AllocateRequest) (*racer.AllocateResult, error) {
	return a.allocate(r)
}
func (a inventory43Allocator) Release(context.Context, racer.ReleaseRequest) (bool, error) {
	return false, errors.New("不能释放其他实例")
}
func (a inventory43Allocator) ReviewAllocation(ctx context.Context, r racer.ReviewRequest) (racer.ReviewSnapshot, error) {
	return a.read(ctx, r)
}

func inventory43Service(t *testing.T, a inventory43Allocator) (*racer.Service, *bus.MemoryBus) {
	t.Helper()
	store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "racer.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := core.UTCNowISO()
	_, err = store.SQL.Exec("INSERT INTO accounts(id,alias,email,tier,role,status,cu_balance,cu_total_granted,created_at,updated_at) VALUES('legacy','甲','test@example.invalid','pro_plus','compute','active',100,100,?,?)", now, now)
	if err != nil {
		t.Fatal(err)
	}
	b := bus.NewMemoryBus()
	t.Cleanup(func() { _ = b.Close() })
	s := racer.NewService(store, core.NewVaultWithSecret(t.TempDir(), "test-fixture"), b, core.ModeLive, a, nil)
	t.Cleanup(s.Shutdown)
	return s, b
}

func TestR43UnlocatedBillingHour(t *testing.T) {
	for _, count := range []int{1, 0} {
		t.Run(fmt.Sprintf("计数%d", count), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var creates atomic.Int32
				var recovered atomic.Bool
				var reads []time.Time
				cli := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/tun/m/ccu-info":
						if recovered.Load() {
							return replyReceipt(`{"currentBalance":70,"assignmentsCount":0,"consumptionRateHourly":0}`), nil
						}
						reads = append(reads, time.Now())
						return replyReceipt(fmt.Sprintf(`{"currentBalance":70,"assignmentsCount":%d,"consumptionRateHourly":1.96}`, count)), nil
					case "/tun/m/assignments":
						return replyReceipt(`{"assignments":[]}`), nil
					}
					return nil, errors.New("不应调用其它接口")
				})
				a := inventory43Allocator{
					read: func(ctx context.Context, q racer.ReviewRequest) (racer.ReviewSnapshot, error) {
						snap := racer.ReviewSnapshot{Kind: "legacy"}
						err := reviewWeb(ctx, cli, "fixture", q, &snap)
						return snap, err
					},
					allocate: func(r racer.AllocateRequest) (*racer.AllocateResult, error) {
						creates.Add(1)
						return &racer.AllocateResult{Mode: "live", AccountID: r.AccountID, RuntimeID: "win", ColabEndpoint: "win", GPUType: "T4-16GB", VRAMTotalGB: 16, VerifiedVRAMGB: 16, CUPerHour: 1.96}, nil
					}}
				s, b := inventory43Service(t, a)
				stream, unsub := b.Subscribe(t.Context(), racer.TopicRacerEvents)
				defer unsub()
				var alerts []alertJob
				go func() {
					for ev := range stream {
						if job, ok := racerAlert(ev.Payload); !recovered.Load() && ok && (job.event == AlertUnlocatedAssignment || job.event == AlertRacerWaiting) {
							alerts = append(alerts, job)
						}
					}
				}()
				row, err := s.StartTask(t.Context(), racer.StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Hour)
				synctest.Wait()
				got, err := s.GetTask(t.Context(), row.ID)
				if err != nil {
					t.Fatal(err)
				}
				waiting, isolated := false, false
				for _, line := range got.Logs {
					if line.Type == "round_waiting" && strings.Contains(line.Message, "等待人工处理未定位实例") {
						waiting = true
					}
					if line.Type == "account_isolated" {
						isolated = true
					}
				}
				if !isolated || !waiting || creates.Load() != 0 || got.FinishedAt != nil || len(alerts) != 1 || alerts[0].event != AlertUnlocatedAssignment || !strings.Contains(alerts[0].body, "云端存在未列出的计费实例，请到 Colab 管理会话手动终止") {
					t.Errorf("隔离=%t 等待人工=%t 申请=%d 告警=%d 状态=%s", isolated, waiting, creates.Load(), len(alerts), got.Status)
				}
				var gaps []time.Duration
				for i := 1; i < len(reads); i++ {
					gaps = append(gaps, reads[i].Sub(reads[i-1]))
				}
				if len(gaps) < 7 || len(gaps) > 14 || gaps[0] != 30*time.Second || gaps[1] != 30*time.Second || gaps[len(gaps)-1] != 10*time.Minute {
					t.Errorf("一小时读取 %d 次，未按预期逐步退避至十分钟", len(reads))
				} else {
					for i := 2; i < len(gaps); i++ {
						if gaps[i] < gaps[i-1] || gaps[i] > 10*time.Minute {
							t.Errorf("退避间隔异常 %v", gaps)
							break
						}
					}
					t.Logf("一小时读取 %d 次，告警 %d 次，间隔 %v", len(reads), len(alerts), gaps)
				}
				recovered.Store(true)
				time.Sleep(13 * time.Minute)
				synctest.Wait()
				got, err = s.GetTask(t.Context(), row.ID)
				if err != nil || got.Status != "succeeded" || creates.Load() != 1 {
					t.Errorf("人工处理后未恢复 %s %d %v", got.Status, creates.Load(), err)
				}
			})
		})
	}
}

func TestR43CLILocalResidueAndUsage(t *testing.T) {
	for _, parallel := range []bool{false, true} {
		for _, broken := range []bool{false, true} {
			t.Run(fmt.Sprintf("并发%t_读取失败%t", parallel, broken), func(t *testing.T) {
				app, dir := cliRuntimeFixture(t)
				b := newColabRuntimeBridge(app.Store, app.Vault, app.Accounts, app.Tunnels)
				files := map[string]string{"fixture-command-log": ""}
				if broken {
					files["fixture-usage-failed"] = ""
				} else {
					files["sessions.json"] = `{"stale":{"endpoint":"old-remote","accelerator":"T4"}}`
				}
				for name, content := range files {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0600); err != nil {
						t.Fatal(err)
					}
				}
				req := racer.AllocateRequest{Mode: "live", AccountID: "acc-cli-rt", GPUPriority: []string{"T4"}, ConcurrentCLI: parallel, ReviewBaseline: &racer.ReviewSnapshot{Kind: "cli"}, OnReviewClaim: func(racer.ReviewClaim) error { return nil }}
				if !broken {
					snap, err := b.ReviewAllocation(t.Context(), racer.ReviewRequest{Mode: req.Mode, AccountID: req.AccountID})
					if err != nil || snap.Uncertain || len(snap.Endpoints) > 0 {
						t.Error("旧本地会话阻塞派发前清单")
					}
				}
				card, err := b.Allocate(t.Context(), req)
				calls, _ := os.ReadFile(filepath.Join(dir, "fixture-command-log"))
				if broken {
					if card != nil || !errors.Is(err, colab.ErrAllocationPreflight) || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || strings.Contains(string(calls), "new\n") {
						t.Error("用量读取失败未按预检暂缓")
					}
					if !parallel {
						testUsagePauses(t, err)
					}
				} else if err != nil || card == nil || strings.Count(string(calls), "new\n") != 1 {
					t.Error("仅本地残留会话仍阻断正常派发")
				}
			})
		}
	}
}

func testUsagePauses(t *testing.T, usageErr error) {
	t.Helper()
	synctest.Test(t, func(t *testing.T) {
		var calls []time.Time
		s, _ := inventory43Service(t, inventory43Allocator{
			read: func(ctx context.Context, q racer.ReviewRequest) (racer.ReviewSnapshot, error) {
				return racer.ReviewSnapshot{Kind: "cli"}, nil
			},
			allocate: func(r racer.AllocateRequest) (*racer.AllocateResult, error) {
				calls = append(calls, time.Now())
				return nil, usageErr
			},
		})
		row, err := s.StartTask(t.Context(), racer.StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1}, "test")
		if err != nil {
			t.Fatal(err)
		}
		time.Sleep(121 * time.Second)
		synctest.Wait()
		got, err := s.GetTask(t.Context(), row.ID)
		if err != nil {
			t.Fatal(err)
		}
		isolated, alerted := false, false
		for _, line := range got.Logs {
			if line.Type == "account_isolated" && strings.Contains(line.Message, "用量") {
				isolated = true
			}
			if line.Type == "racer_wait_alert" && strings.Contains(line.Message, "用量") {
				alerted = true
			}
		}
		if len(calls) != 5 || !isolated || !alerted {
			t.Errorf("连续读取失败未在第五次隔离，调用 %d，隔离 %t，告警 %t", len(calls), isolated, alerted)
		}
		for i := 1; i < len(calls); i++ {
			if d := calls[i].Sub(calls[i-1]); d != 30*time.Second {
				t.Errorf("重读间隔 %v", d)
				break
			}
		}
		_, _ = s.StopTask(t.Context(), row.ID, "test")
	})
}

func TestR43StartedWebRejectionKeepsClaim(t *testing.T) {
	for _, kind := range []string{"legacy", "public"} {
		for _, tc := range []struct {
			code int
			err  error
		}{{503, colab.ErrNoCapacity}, {429, colab.ErrRateLimit}, {400, errors.New("HTTP 400")}} {
			t.Run(fmt.Sprintf("%s_%d", kind, tc.code), func(t *testing.T) {
				n := 0
				req := racer.AllocateRequest{OnReviewClaim: func(q racer.ReviewClaim) error {
					if q.Resolved {
						n++
					}
					return nil
				}}
				c := allocationClaim{recorded: true, claim: racer.ReviewClaim{Kind: kind, Endpoint: "exact", NotebookHash: "notebook"}}
				err := c.resolve(req, colab.AllocationReceipt{Started: true, HTTPStatus: tc.code}, tc.err)
				if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || n > 0 {
					t.Fatalf("尚未复核便删除线索 %d 次，待复核=%v", n, errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed))
				}
			})
		}
	}
}

func TestR43WebRejectionRechecksBeforeResolving(t *testing.T) {
	for _, public := range []bool{false, true} {
		for _, increased := range []bool{false, true} {
			t.Run(fmt.Sprintf("公开%t_增加%t", public, increased), func(t *testing.T) {
				posts, verified, cleared := 0, 0, 0
				client := receiptClient(t, public, func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodPost {
						posts++
						ret := replyReceipt(`{"error":{"code":503,"status":"UNAVAILABLE"}}`)
						ret.StatusCode = 503
						return ret, nil
					}
					switch r.URL.Path {
					case "/v1beta/runtimespecs":
						return replyReceipt(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"eligible":true},{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`), nil
					case "/v1beta/runtimes":
						verified++
						if increased {
							return replyReceipt(`{"runtimes":[{"name":"runtimes/other","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"T4"}}]}`), nil
						}
						return replyReceipt(`{"runtimes":[]}`), nil
					case "/tun/m/ccu-info":
						if increased {
							return replyReceipt(`{"currentBalance":100,"assignmentsCount":1,"consumptionRateHourly":1.96}`), nil
						}
						return replyReceipt(`{"currentBalance":100,"assignmentsCount":0,"consumptionRateHourly":0}`), nil
					case "/tun/m/assignments":
						verified++
						if increased {
							return replyReceipt(`{"assignments":[{"endpoint":"other","accelerator":"T4"}]}`), nil
						}
						return replyReceipt(`{"assignments":[]}`), nil
					case "/tun/m/assign":
						return replyReceipt(`{"token":"fixture"}`), nil
					default:
						if strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/") {
							res := replyReceipt(`{"error":{"code":404,"status":"NOT_FOUND"}}`)
							res.StatusCode = 404
							return res, nil
						}
						return nil, errors.New("预期外请求")
					}
				})
				k := "legacy"
				if public {
					k = "public"
				}
				_, err := allocateWithColabClient(t.Context(), client, "fixture", racer.AllocateRequest{AccountID: "test", Mode: "live", GPUPriority: []string{"G4", "T4"}, ReviewBaseline: &racer.ReviewSnapshot{Kind: k}, OnReviewClaim: func(c racer.ReviewClaim) error {
					if c.Resolved {
						cleared++
						if verified < cleared {
							t.Error("先闭合后复核")
						}
					}
					return nil
				}})
				if increased {
					if verified != 1 || posts != 1 || cleared != 0 || !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) {
						t.Errorf("新增实例仍换档或闭合，申请 %d 核对 %d 闭合 %d", posts, verified, cleared)
					}
				} else if verified != 2 || posts != 2 || cleared != 2 || !errors.Is(err, colab.ErrNoCapacity) {
					t.Errorf("无新增时未按次序复核，申请 %d 核对 %d 闭合 %d", posts, verified, cleared)
				}
			})
		}
	}
}
