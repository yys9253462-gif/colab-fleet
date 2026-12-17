package app

import (
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
)

// TestS55M1003PublicOperationStateRecheckAndBoundedConvergence 验证 S55-P1-12（M10-03/M11-02）：
// 1）公开接口 GetAssignment 首次 404 后必须接入 cli.PublicOperationState 三态判定；
// 2）操作 Succeeded 时当轮立即二次复查 GetAssignment：若命中则当轮认领，若二次仍 404 则仅在有界一致性窗口内
//
//	置 Uncertain=true，超窗后且清单亦未见时允许结合稳定空读收敛，消除已删实例永久死锁隔离；
//
// 3）历史后台操作过期返回标准 NOT_FOUND 404 仅在超窗、清单未见且二次 GetAssignment 仍 404 时允许收敛，
//
//	窗口内或非标网关 404 必须继续保守报错。
func TestS55M1003PublicOperationStateRecheckAndBoundedConvergence(t *testing.T) {
	const (
		runtimeID = "nexus-s55-m1003"
		opName    = "operations/op-s55-m1003"
	)
	notFoundJSON := func() *http.Response {
		resp := replyReceipt(`{"error":{"code":404,"status":"NOT_FOUND","message":"not found"}}`)
		resp.StatusCode = http.StatusNotFound
		return resp
	}
	runtimeOKJSON := func() *http.Response {
		return replyReceipt(`{"name":"runtimes/` + runtimeID + `","runtimeSpec":{"variant":"VARIANT_GPU","accelerator":"G4"},"connectionInfo":{"url":"https://example.invalid","token":"fixture","expireTime":"2099-01-01T00:00:00Z"}}`)
	}

	t.Run("操作已成功且同轮二次GetAssignment查回实例时立即认领", func(t *testing.T) {
		getCalls := 0
		cli := receiptClient(t, true, func(r *http.Request) (*http.Response, error) {
			switch r.URL.Path {
			case "/v1beta/runtimes":
				return replyReceipt(`{"runtimes":[]}`), nil
			case "/v1beta/runtimes/" + runtimeID:
				getCalls++
				if getCalls == 1 {
					return notFoundJSON(), nil
				}
				return runtimeOKJSON(), nil
			case "/v1/" + opName:
				return replyReceipt(`{"name":"` + opName + `","done":true}`), nil
			default:
				return nil, errors.New("未预期的请求路径：" + r.URL.Path)
			}
		})
		claim := racer.ReviewClaim{
			Kind: "public", Endpoint: runtimeID, Operation: opName,
			Accelerator: "G4", Region: "JP", ObservedAt: time.Now().UTC().Add(-10 * time.Second),
		}
		q := racer.ReviewRequest{
			Mode: "live", AccountID: "acc-m1003",
			Claims:   []racer.ReviewClaim{claim},
			Baseline: &racer.ReviewSnapshot{Kind: "public"},
		}
		snap := racer.ReviewSnapshot{Kind: "public"}
		if err := reviewWeb(t.Context(), cli, "fixture-tok", q, &snap); err != nil {
			t.Fatalf("复核不应报错：%v", err)
		}
		if getCalls != 2 {
			t.Fatalf("PublicOperationStatusSucceeded 时必须当轮立即二次复查 GetAssignment，实际调用 %d 次", getCalls)
		}
		if len(snap.Owned) != 1 || snap.Owned[0].ColabEndpoint != runtimeID || snap.Uncertain {
			t.Fatalf("二次复查查回实例后必须当轮认领且不再标记 Uncertain，实际 owned=%d uncertain=%v", len(snap.Owned), snap.Uncertain)
		}
	})

	t.Run("操作已成功且二次仍404在一致性窗口内保持Uncertain超窗后允许收敛", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			age           time.Duration
			wantUncertain bool
		}{
			{"窗口内1分钟保持Uncertain防止误放行", 1 * time.Minute, true},
			{"无ObservedAt旧格式保守保持Uncertain", 0, true},
			{"超窗10分钟且二次404允许收敛防永久死锁", 10 * time.Minute, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				getCalls := 0
				cli := receiptClient(t, true, func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/v1beta/runtimes":
						return replyReceipt(`{"runtimes":[]}`), nil
					case "/v1beta/runtimes/" + runtimeID:
						getCalls++
						return notFoundJSON(), nil
					case "/v1/" + opName:
						return replyReceipt(`{"name":"` + opName + `","done":true}`), nil
					default:
						return nil, errors.New("未预期的请求路径：" + r.URL.Path)
					}
				})
				var observed time.Time
				if tc.age > 0 {
					observed = time.Now().UTC().Add(-tc.age)
				}
				claim := racer.ReviewClaim{
					Kind: "public", Endpoint: runtimeID, Operation: opName,
					Accelerator: "G4", Region: "JP", ObservedAt: observed,
				}
				q := racer.ReviewRequest{
					Mode: "live", AccountID: "acc-m1003",
					Claims:   []racer.ReviewClaim{claim},
					Baseline: &racer.ReviewSnapshot{Kind: "public"},
				}
				snap := racer.ReviewSnapshot{Kind: "public"}
				if err := reviewWeb(t.Context(), cli, "fixture-tok", q, &snap); err != nil {
					t.Fatalf("复核不应报错：%v", err)
				}
				if getCalls != 2 {
					t.Fatalf("操作成功且首次404时应执行二次 GetAssignment，实际调用 %d 次", getCalls)
				}
				if snap.Uncertain != tc.wantUncertain || len(snap.Owned) != 0 {
					t.Fatalf("场景[%s] 期望 uncertain=%v owned=0，实际 uncertain=%v owned=%d", tc.name, tc.wantUncertain, snap.Uncertain, len(snap.Owned))
				}
			})
		}
	})

	t.Run("历史操作过期返回标准NOT_FOUND仅在超窗且二次404时收敛", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			age     time.Duration
			opReply func() *http.Response
			wantErr bool
		}{
			{"窗口内操作404仍保守报错", 1 * time.Minute, notFoundJSON, true},
			{"超窗标准NOT_FOUND操作404允许收敛", 10 * time.Minute, notFoundJSON, false},
			{
				"超窗非结构化HTML网关404不得误收敛",
				10 * time.Minute,
				func() *http.Response {
					resp := replyReceipt(`<html><body>404 Not Found</body></html>`)
					resp.StatusCode = http.StatusNotFound
					return resp
				},
				true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				getCalls := 0
				cli := receiptClient(t, true, func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/v1beta/runtimes":
						return replyReceipt(`{"runtimes":[]}`), nil
					case "/v1beta/runtimes/" + runtimeID:
						getCalls++
						return notFoundJSON(), nil
					case "/v1/" + opName:
						return tc.opReply(), nil
					default:
						return nil, errors.New("未预期的请求路径：" + r.URL.Path)
					}
				})
				claim := racer.ReviewClaim{
					Kind: "public", Endpoint: runtimeID, Operation: opName,
					Accelerator: "G4", Region: "JP", ObservedAt: time.Now().UTC().Add(-tc.age),
				}
				q := racer.ReviewRequest{
					Mode: "live", AccountID: "acc-m1003",
					Claims:   []racer.ReviewClaim{claim},
					Baseline: &racer.ReviewSnapshot{Kind: "public"},
				}
				snap := racer.ReviewSnapshot{Kind: "public"}
				err := reviewWeb(t.Context(), cli, "fixture-tok", q, &snap)
				if (err != nil) != tc.wantErr {
					t.Fatalf("场景[%s] 期望报错=%v，实际 err=%v", tc.name, tc.wantErr, err)
				}
				if !tc.wantErr && (snap.Uncertain || getCalls != 2) {
					t.Fatalf("超窗标准LRO过期收敛应确认二次GetAssignment404且Uncertain=false，实际 getCalls=%d uncertain=%v", getCalls, snap.Uncertain)
				}
			})
		}
	})

	t.Run("操作排队中置Uncertain且操作明确失败直接放行均不多余二次查", func(t *testing.T) {
		for _, tc := range []struct {
			name          string
			opBody        string
			wantUncertain bool
		}{
			{"排队中", `{"name":"` + opName + `","done":false}`, true},
			{"明确失败", `{"name":"` + opName + `","done":true,"error":{"code":8,"message":"RESOURCE_EXHAUSTED"}}`, false},
		} {
			t.Run(tc.name, func(t *testing.T) {
				getCalls := 0
				cli := receiptClient(t, true, func(r *http.Request) (*http.Response, error) {
					switch r.URL.Path {
					case "/v1beta/runtimes":
						return replyReceipt(`{"runtimes":[]}`), nil
					case "/v1beta/runtimes/" + runtimeID:
						getCalls++
						return notFoundJSON(), nil
					case "/v1/" + opName:
						return replyReceipt(tc.opBody), nil
					default:
						return nil, errors.New("未预期的请求路径：" + r.URL.Path)
					}
				})
				claim := racer.ReviewClaim{
					Kind: "public", Endpoint: runtimeID, Operation: opName,
					Accelerator: "G4", Region: "JP", ObservedAt: time.Now().UTC().Add(-10 * time.Minute),
				}
				q := racer.ReviewRequest{
					Mode: "live", AccountID: "acc-m1003",
					Claims:   []racer.ReviewClaim{claim},
					Baseline: &racer.ReviewSnapshot{Kind: "public"},
				}
				snap := racer.ReviewSnapshot{Kind: "public"}
				if err := reviewWeb(t.Context(), cli, "fixture-tok", q, &snap); err != nil {
					t.Fatalf("复核不应报错：%v", err)
				}
				if getCalls != 1 || snap.Uncertain != tc.wantUncertain {
					t.Fatalf("场景[%s] 期望 getCalls=1 uncertain=%v，实际 getCalls=%d uncertain=%v", tc.name, tc.wantUncertain, getCalls, snap.Uncertain)
				}
			})
		}
	})
}
