package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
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

func web44Reply(code int) *http.Response {
	v := replyReceipt(fmt.Sprintf(`{"error":{"code":%d,"message":"fixture"}}`, code))
	v.StatusCode = code
	return v
}
func web44Catalog() *http.Response {
	return replyReceipt(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"T4","shape":"SHAPE_STANDARD"},"eligible":true}]}`)
}
func web44Preflight(r *http.Request) *http.Response {
	if r.URL.Path == "/v1beta/runtimespecs" {
		return web44Catalog()
	}
	return replyReceipt(`{"token":"fixture"}`)
}
func web44Request(public bool, closed *int) racer.AllocateRequest {
	kind := "legacy"
	if public {
		kind = "public"
	}
	return racer.AllocateRequest{Mode: "live", AccountID: "test", GPUPriority: []string{"T4"}, ReviewBaseline: &racer.ReviewSnapshot{Kind: kind}, OnReviewClaim: func(c racer.ReviewClaim) error {
		if c.Resolved {
			*closed++
		}
		return nil
	}}
}
func TestR44CompleteWebReplyRestoresPolicy(t *testing.T) {
	for _, public := range []bool{false, true} {
		for _, code := range []int{400, 401, 403, 412, 429, 503} {
			t.Run(fmt.Sprintf("公开%v_%d", public, code), func(t *testing.T) {
				calls, closed := 0, 0
				cli := receiptClient(t, public, func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						return web44Preflight(r), nil
					}
					if r.Method != http.MethodPost {
						return nil, errors.New("明确拒绝后不应补查")
					}
					return web44Reply(code), nil
				})
				_, err := allocateWithColabClient(t.Context(), cli, "fixture", web44Request(public, &closed))
				if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || calls != 2 || closed != 1 {
					t.Fatalf("完整回执调用 %d 次，关闭 %d 次，待核对 %v", calls, closed, errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed))
				}
				switch code {
				case 429, 412:
					var rl *racer.RateLimitError
					if !errors.As(err, &rl) || rl.CooldownSeconds != 90 || rl.StatusCode != code {
						t.Errorf("限流未保留 90 秒冷却 %T", err)
					}
				case 401, 403:
					if !errors.Is(err, colab.ErrAuth) {
						t.Errorf("认证错误被误判 %T", err)
					}
				case 400:
					if !errors.Is(err, colab.ErrAcceleratorRejected) {
						t.Errorf("拒绝档位误判 %T", err)
					}
				case 503:
					if !errors.Is(err, colab.ErrNoCapacity) {
						t.Errorf("无库存误判 %T", err)
					}
				}
			})
		}
	}
}

type breakAfterJSON struct{ io.Reader }

func (b breakAfterJSON) Read(p []byte) (int, error) {
	n, err := b.Reader.Read(p)
	if err == io.EOF {
		return n, io.ErrUnexpectedEOF
	}
	return n, err
}

func TestR44AmbiguousWebReplyRequiresRead(t *testing.T) {
	for _, public := range []bool{false, true} {
		for _, failure := range []string{"超时", "断流", "503截断", "503超长", "500", "502", "504", "成功帧截断", "2xx解析失败"} {
			t.Run(fmt.Sprintf("公开%v_%s", public, failure), func(t *testing.T) {
				checks, closed, posts := 0, 0, 0
				cli := receiptClient(t, public, func(r *http.Request) (*http.Response, error) {
					if r.Method == http.MethodGet {
						if posts == 0 {
							return web44Preflight(r), nil
						}
						checks++
						if public {
							return replyReceipt(`{"runtimes":[{"name":"runtimes/unknown","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"T4"}}]}`), nil
						}
						return nil, errors.New("临时无法读取清单")
					}
					posts++
					switch failure {
					case "超时":
						return nil, context.DeadlineExceeded
					case "断流":
						return nil, io.ErrUnexpectedEOF
					case "503截断", "成功帧截断":
						reply := web44Reply(503)
						if failure == "成功帧截断" {
							reply.StatusCode = 200
						}
						reply.Body = io.NopCloser(breakAfterJSON{strings.NewReader(`{"error":{}}`)})
						return reply, nil
					case "503超长":
						reply := web44Reply(503)
						reply.Body = io.NopCloser(io.LimitReader(neverEnd{}, 6<<20))
						return reply, nil
					case "500":
						return web44Reply(500), nil
					case "502":
						return web44Reply(502), nil
					case "504":
						return web44Reply(504), nil
					default:
						return replyReceipt("{"), nil
					}
				})
				_, err := allocateWithColabClient(t.Context(), cli, "fixture", web44Request(public, &closed))
				if !errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || closed != 0 || posts != 1 || checks == 0 {
					t.Fatalf("补查 %d，意外闭合 %d，申请 %d，待核对 %v", checks, closed, posts, errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed))
				}
			})
		}
	}
}

type neverEnd struct{}

func (neverEnd) Read(p []byte) (int, error) { clear(p); return len(p), nil }

func TestR44WebReviewThrottleAndCancel(t *testing.T) {
	for _, public := range []bool{false, true} {
		for _, code := range []int{401, 429, 412, 0} {
			t.Run(fmt.Sprintf("公开%v_%d", public, code), func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				calls, closed := 0, 0
				cli := receiptClient(t, public, func(r *http.Request) (*http.Response, error) {
					calls++
					if calls == 1 {
						return web44Preflight(r), nil
					}
					if r.Method == http.MethodPost {
						return web44Reply(502), nil
					}
					if code == 0 {
						cancel()
						return nil, r.Context().Err()
					}
					return web44Reply(code), nil
				})
				_, err := allocateWithColabClient(ctx, cli, "fixture", web44Request(public, &closed))
				if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || closed != 0 || calls != 3 {
					t.Fatalf("限流或取消被判为待核对，调用 %d 次，关闭线索 %d，错误 %T", calls, closed, err)
				}
				switch code {
				case 0:
					if !errors.Is(err, context.Canceled) {
						t.Fatal("取消被掩盖")
					}
				case 401:
					if !errors.Is(err, colab.ErrAuth) {
						t.Fatal("授权失效被掩盖")
					}
				default:
					var limit *racer.RateLimitError
					if !errors.As(err, &limit) || limit.CooldownSeconds != 90 {
						t.Fatal("补查限流未进入90秒冷却")
					}
				}
			})
		}
	}
}

type web44Allocator struct {
	allocate func(context.Context, racer.AllocateRequest) (*racer.AllocateResult, error)
	released atomic.Int32
}

func (a *web44Allocator) Allocate(ctx context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	return a.allocate(ctx, req)
}
func (a *web44Allocator) Release(_ context.Context, _ racer.ReleaseRequest) (bool, error) {
	a.released.Add(1)
	return true, nil
}
func (a *web44Allocator) ReviewAllocation(_ context.Context, _ racer.ReviewRequest) (racer.ReviewSnapshot, error) {
	return racer.ReviewSnapshot{Kind: "legacy"}, nil
}
func web44Service(t *testing.T, a *web44Allocator, ids ...string) *racer.Service {
	t.Helper()
	store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "race.db"), "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	for _, id := range ids {
		if _, err = store.SQL.Exec("INSERT INTO accounts(id,alias,email,tier,role,status,cu_balance,cu_total_granted,created_at,updated_at) VALUES(?,?,?,'pro_plus','compute','active',100,100,'2025-01-01','2025-01-01')", id, id, id+"@example.invalid"); err != nil {
			t.Fatal(err)
		}
	}
	b := bus.NewMemoryBus()
	t.Cleanup(func() { _ = b.Close() })
	s := racer.NewService(store, core.NewVaultWithSecret(t.TempDir(), "test-fixture"), b, core.ModeLive, a, isolatedRacerRegions{})
	t.Cleanup(s.Shutdown)
	return s
}
func TestR44IndependentRateLimit(t *testing.T) {
	for _, withPeer := range []bool{false, true} {
		t.Run(fmt.Sprintf("有其他账号%v", withPeer), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var limited, others atomic.Int32
				start := time.Now()
				a := &web44Allocator{}
				a.allocate = func(ctx context.Context, q racer.AllocateRequest) (*racer.AllocateResult, error) {
					cli := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet {
							if r.URL.Path == "/tun/m/assign" {
								return web44Preflight(r), nil
							}
							return nil, errors.New("不应重复读清单")
						}
						if q.AccountID == "limited" {
							if limited.Add(1) == 1 {
								time.Sleep(400 * time.Millisecond)
								return web44Reply(429), nil
							}
							if d := time.Since(start); d < 90*time.Second || d > 91*time.Second {
								t.Errorf("冷却时间 %v", d)
							}
							return replyReceipt(`{"endpoint":"win","accelerator":"T4"}`), nil
						}
						others.Add(1)
						return web44Reply(503), nil
					})
					return allocateWithColabClient(ctx, cli, "fixture", q)
				}
				ids := []string{"limited"}
				if withPeer {
					ids = append(ids, "healthy")
				}
				s := web44Service(t, a, ids...)
				ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
				defer cancel()
				task, err := s.StartTask(ctx, racer.StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 2, ExecuteSync: true}, "test")
				if err != nil || task.Status != "succeeded" || limited.Load() != 2 || withPeer && others.Load() < 40 {
					t.Errorf("限流未按时恢复，状态 %s，限流号申请 %d，健康号申请 %d", task.Status, limited.Load(), others.Load())
				}
				for _, e := range task.Logs {
					switch e.Type {
					case "release_unconfirmed", "review_alert", "racer_wait_alert", "account_isolated":
						t.Fatalf("明确 429 出现 %s", e.Type)
					}
				}
			})
		})
	}
}

func TestR44WinnerWithComplete503Peer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &web44Allocator{}
		var checks atomic.Int32
		ready := make(chan struct{})
		a.allocate = func(ctx context.Context, q racer.AllocateRequest) (*racer.AllocateResult, error) {
			cli := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet {
					if r.URL.Path == "/tun/m/assign" {
						return web44Preflight(r), nil
					}
					checks.Add(1)
					return nil, errors.New("完整拒绝不需要补查")
				}
				if q.RegionCode == "JP" {
					close(ready)
					<-ctx.Done()
					return web44Reply(503), nil
				}
				<-ready
				return replyReceipt(`{"endpoint":"owned","accelerator":"T4"}`), nil
			})
			return allocateWithColabClient(ctx, cli, "fixture", q)
		}
		svc := web44Service(t, a, "one")
		direct := false
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		task, err := svc.StartTask(ctx, racer.StartRacerRequest{GPUPriority: []string{"T4"}, RegionCodes: []string{"JP", "US"}, MultiRegionEnabled: true, IncludeDirectRegion: &direct, RegionProbeConcurrency: 2, ExecuteSync: true}, "test")
		if err != nil || task.Status != "succeeded" || checks.Load() != 0 {
			t.Fatalf("胜出状态 %s，补查 %d", task.Status, checks.Load())
		}
		for _, e := range task.Logs {
			if e.Type == "release_unconfirmed" || e.Type == "review_alert" || e.Type == "account_isolated" {
				t.Fatalf("首胜后 503 触发 %s", e.Type)
			}
		}
	})
}

func TestR44RejectedPeerIsKnownOnlyInCurrentRound(t *testing.T) {
	for _, other := range []bool{false, true} {
		t.Run(fmt.Sprintf("外来实例%v", other), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a := &web44Allocator{}
				var reads atomic.Int32
				a.allocate = func(ctx context.Context, q racer.AllocateRequest) (*racer.AllocateResult, error) {
					if q.RegionCode == "JP" {
						return &racer.AllocateResult{AccountID: q.AccountID, ColabEndpoint: "peer", GPUType: "L4-24GB", VerifiedVRAMGB: 24, Mode: q.Mode}, nil
					}
					client := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodPost {
							for i := 0; i < 100 && a.released.Load() == 0; i++ {
								time.Sleep(time.Millisecond)
							}
							return web44Reply(500), nil
						}
						switch r.URL.Path {
						case "/tun/m/ccu-info":
							return replyReceipt(`{"currentBalance":100,"assignmentsCount":1,"consumptionRateHourly":1.96}`), nil
						case "/tun/m/assignments":
							reads.Add(1)
							ep := "peer"
							if other {
								ep = "unknown"
							}
							return replyReceipt(fmt.Sprintf(`{"assignments":[{"endpoint":"%s","accelerator":"T4"}]}`, ep)), nil
						default:
							return web44Preflight(r), nil
						}
					})
					return allocateWithColabClient(ctx, client, "fixture", q)
				}
				svc := web44Service(t, a, "one")
				direct := false
				task, err := svc.StartTask(t.Context(), racer.StartRacerRequest{GPUPriority: []string{"T4"}, RegionCodes: []string{"JP", "US"}, MultiRegionEnabled: true, IncludeDirectRegion: &direct, RegionProbeConcurrency: 2, IntervalSeconds: 5}, "test")
				if err != nil {
					t.Fatal(err)
				}
				time.Sleep(time.Second)
				synctest.Wait()
				got, err := svc.GetTask(t.Context(), task.ID)
				if err != nil {
					t.Fatal(err)
				}
				flagged := false
				for _, ev := range got.Logs {
					if ev.Type == "release_unconfirmed" {
						flagged = true
					}
				}
				if flagged != other || reads.Load() != 1 || a.released.Load() != 1 {
					t.Errorf("误判同批端点，补查 %d，释放 %d，待核对 %v", reads.Load(), a.released.Load(), flagged)
				}
				_, _ = svc.StopTask(t.Context(), task.ID, "fixture")
			})
		})
	}
}

func TestR44ConcurrentWebPeerBillLag(t *testing.T) {
	for _, tc := range []struct {
		name             string
		count            int
		visible, account string
		deferOnly        bool
	}{
		{"清单慢于费率", 1, "", "one", true},
		{"计数慢于清单", 0, "known", "one", true},
		{"计数缺口超过已知端点", 2, "", "one", false},
		{"其他账号的端点", 1, "", "other", false},
		{"另一条外来会话", 0, "foreign", "one", false},
		{"已可见的端点不能重复抵扣", 2, "known", "one", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checks, closed, post := 0, 0, 0
			req := web44Request(false, &closed)
			req.AccountID = "one"
			req.WebRound = &racer.WebRound{}
			req.WebRound.Assigned(tc.account, "known")
			cli := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					post++
					return web44Reply(502), nil
				}
				switch r.URL.Path {
				case "/tun/m/ccu-info":
					return replyReceipt(fmt.Sprintf(`{"currentBalance":100,"assignmentsCount":%d,"consumptionRateHourly":%d}`, tc.count, tc.count*2)), nil
				case "/tun/m/assignments":
					checks++
					if tc.visible == "" {
						return replyReceipt(`{"assignments":[]}`), nil
					}
					return replyReceipt(fmt.Sprintf(`{"assignments":[{"endpoint":"%s","accelerator":"T4"}]}`, tc.visible)), nil
				default:
					if post > 0 {
						return web44Reply(404), nil
					}
					return web44Preflight(r), nil
				}
			})
			card, err := allocateWithColabClient(t.Context(), cli, "fixture", req)
			if err == nil || card != nil || errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) == tc.deferOnly || checks != 1 || closed != 0 || post != 1 {
				t.Errorf("同批回执归因异常，补查 %d，待核对 %t，意外闭合 %d，实际申请 %d", checks, errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed), closed, post)
			}
		})
	}
}

func TestR44PeerLagPreservesThreeChecks(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var attempts, posted atomic.Int32
		a := &web44Allocator{}
		t0 := time.Now()
		a.allocate = func(ctx context.Context, q racer.AllocateRequest) (*racer.AllocateResult, error) {
			if attempts.Add(1) > 1 {
				if time.Since(t0) < 90*time.Second {
					t.Error("未完成三次复核就再次派发")
				}
				return &racer.AllocateResult{AccountID: q.AccountID, Mode: "live", ColabEndpoint: "win", GPUType: "T4-16GB", VerifiedVRAMGB: 16}, nil
			}
			q.WebRound.Assigned(q.AccountID, "peer")
			client := receiptClient(t, false, func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost {
					posted.Add(1)
					return web44Reply(502), nil
				}
				switch r.URL.Path {
				case "/tun/m/ccu-info":
					return replyReceipt(`{"currentBalance":100,"assignmentsCount":1,"consumptionRateHourly":2}`), nil
				case "/tun/m/assignments":
					return replyReceipt(`{"assignments":[]}`), nil
				default:
					if posted.Load() > 0 {
						return web44Reply(404), nil
					}
					return web44Preflight(r), nil
				}
			})
			return allocateWithColabClient(ctx, client, "fixture", q)
		}
		svc := web44Service(t, a, "one")
		ctx, cancel := context.WithTimeout(t.Context(), 150*time.Second)
		defer cancel()
		task, err := svc.StartTask(ctx, racer.StartRacerRequest{GPUPriority: []string{"T4"}, IntervalSeconds: 1, ExecuteSync: true}, "test")
		if err != nil || task.Status != "succeeded" || posted.Load() != 1 || attempts.Load() != 2 || a.released.Load() != 0 {
			t.Fatalf("未安全恢复，申请 %d，POST %d，释放 %d，状态 %s", attempts.Load(), posted.Load(), a.released.Load(), task.Status)
		}
		for _, ev := range task.Logs {
			if ev.Type == "release_unconfirmed" || ev.Type == "review_alert" || ev.Type == "account_isolated" {
				t.Errorf("已知端点滞后被误报待退卡或隔离 %s", ev.Type)
			}
		}
	})
}
