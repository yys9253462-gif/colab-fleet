package app

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// TestS58PublicV1BetaClientUsesRegionDialContext 验证解除多区域代理限制后：
// 1. newColabClientForAccount 对公开异步接口（PublicV1Beta=true）账号不再拒绝传入区域拨号器；
// 2. 传入 dial 时，底层客户端严格通过区域拨号器连接 colaboratory.googleapis.com:443，同时清空账号默认代理避免混用。
func TestS58PublicV1BetaClientUsesRegionDialContext(t *testing.T) {
	ctx := t.Context()
	a := newTestApp(t, core.RoleAll, core.ModeLive)

	// 故意配置一个不可达的账号默认代理，验证传入区域 DialContext 后 opts.ProxyURL 被清空而不走默认代理。
	badDefaultProxy := "http://127.0.0.1:19999"
	acc, err := a.Accounts.CreateAccount(ctx, accounts.AccountCreateInput{
		Alias:    "公开异步多区域测试号",
		Email:    "s58-public@example.invalid",
		Tier:     "pro_plus",
		Role:     "compute",
		ProxyURL: &badDefaultProxy,
		CredentialsJSON: map[string]any{
			"mode":         "live",
			"google_email": "s58-public@example.invalid",
			"colab_api":    "public_v1beta",
			"access_token": "FAKE-S58-ACCESS-TOKEN-TEST-ONLY",
			"expires_at":   time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
		},
	}, "test")
	if err != nil {
		t.Fatalf("创建公开授权测试账号失败：%v", err)
	}
	if _, err := a.Store.SQL.ExecContext(ctx,
		`INSERT INTO google_account_bindings(account_id, mode, email_key, google_subject_hash) VALUES (?, 'live', ?, 'hash-s58-test')`,
		acc.ID, "s58-public@example.invalid",
	); err != nil {
		t.Fatalf("写入公开授权绑定记录失败：%v", err)
	}

	sentinel := errors.New("命中区域代理拨号器桩")
	var dialCalls atomic.Int32
	var dialedAddr atomic.Value
	regionDial := func(_ context.Context, _, addr string) (net.Conn, error) {
		dialCalls.Add(1)
		dialedAddr.Store(addr)
		return nil, sentinel
	}

	cli, tok, err := a.bridge.newColabClientForAccount(ctx, acc.ID, regionDial)
	if err != nil {
		t.Fatalf("公开接口传入多区域拨号器不应再被拦截，实际报错：%v", err)
	}
	if !cli.UsesPublicAPI() {
		t.Fatal("期望构造出公开异步接口客户端（UsesPublicAPI=true）")
	}
	if tok != "FAKE-S58-ACCESS-TOKEN-TEST-ONLY" {
		t.Fatalf("返回访问令牌不符：%q", tok)
	}

	_, callErr := cli.ListAssignments(ctx, tok)
	if callErr == nil || !strings.Contains(callErr.Error(), sentinel.Error()) {
		t.Fatalf("请求未通过区域拨号器发出（可能误走默认代理或直连），实际错误：%v", callErr)
	}
	if dialCalls.Load() != 1 {
		t.Fatalf("期望区域拨号器被精确调用 1 次，实际 %d 次", dialCalls.Load())
	}
	if gotAddr, _ := dialedAddr.Load().(string); gotAddr != "colaboratory.googleapis.com:443" {
		t.Fatalf("公开接口经区域拨号器目标地址应为 colaboratory.googleapis.com:443，实际 %q", gotAddr)
	}
}

// TestS58PublicV1BetaMultiRegionConcurrentAllocate 验证多个区域 DialContext 并发调用公开异步接口
// （/v1beta/runtimespecs → POST /v1beta/runtimes → GET /v1/operations/... → GET /v1beta/runtimes/...）均成功返回 G4 实例。
func TestS58PublicV1BetaMultiRegionConcurrentAllocate(t *testing.T) {
	var mu sync.Mutex
	opPolls := make(map[string]int)

	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer FAKE-S58-MULTI-TOKEN-TEST-ONLY" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		switch {
		case r.URL.Path == "/v1beta/runtimespecs" && r.Method == http.MethodGet:
			_, _ = w.Write([]byte(`{"runtimeSpecs":[{"key":{"variant":"VARIANT_GPU","accelerator":"G4","shape":"SHAPE_STANDARD"},"eligible":true}]}`))
		case r.URL.Path == "/v1beta/runtimes" && r.Method == http.MethodPost:
			rtID := r.URL.Query().Get("runtimeId")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "operations/op-" + rtID,
				"done": false,
			})
		case strings.HasPrefix(r.URL.Path, "/v1/operations/op-") && r.Method == http.MethodGet:
			opName := strings.TrimPrefix(r.URL.Path, "/v1/")
			mu.Lock()
			opPolls[opName]++
			count := opPolls[opName]
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": opName,
				"done": count >= 2,
			})
		case strings.HasPrefix(r.URL.Path, "/v1beta/runtimes/") && r.Method == http.MethodGet:
			name := strings.TrimPrefix(r.URL.Path, "/v1beta/")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": name,
				"runtimeSpec": map[string]string{
					"variant":     "VARIANT_GPU",
					"accelerator": "G4",
					"shape":       "SHAPE_STANDARD",
				},
				"connectionInfo": map[string]string{
					"url":        "https://runtime.example.invalid",
					"token":      "FAKE-S58-PROXY-TOKEN-TEST-ONLY",
					"expireTime": time.Now().UTC().Add(time.Hour).Format(time.RFC3339),
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer provider.Close()

	mockAddr := provider.Listener.Addr().String()
	regions := []struct {
		code  string
		label string
	}{
		{code: "JP", label: "日本"},
		{code: "KR", label: "韩国"},
		{code: "US", label: "美国"},
	}

	var wg sync.WaitGroup
	errCh := make(chan error, len(regions))
	var regionHits sync.Map

	for _, reg := range regions {
		wg.Add(1)
		go func(code, label string) {
			defer wg.Done()
			var hits atomic.Int32
			dialFn := func(ctx context.Context, network, _ string) (net.Conn, error) {
				hits.Add(1)
				return (&net.Dialer{}).DialContext(ctx, network, mockAddr)
			}
			cli, err := colab.NewClient(colab.ClientOptions{
				PublicV1Beta: true,
				BaseURL:      "http://colab-public-region.invalid",
				DialContext:  colab.DialContextFunc(dialFn),
				Timeout:      45 * time.Second,
			})
			if err != nil {
				errCh <- err
				return
			}
			res, err := allocateWithColabClient(t.Context(), cli, "FAKE-S58-MULTI-TOKEN-TEST-ONLY", racer.AllocateRequest{
				AccountID:   "acc-s58-" + code,
				GPUPriority: []string{"G4-Blackwell-96GB"},
				RegionCode:  code,
				RegionLabel: label,
				DialContext: dialFn,
			})
			if err != nil {
				errCh <- err
				return
			}
			if res == nil || !res.PublicV1Beta || res.GPUType != "G4-Blackwell-96GB" || res.AllocatedRegion != label {
				errCh <- errors.New("公开异步多区域分配结果字段不符合预期")
				return
			}
			regionHits.Store(code, hits.Load())
		}(reg.code, reg.label)
	}
	wg.Wait()
	close(errCh)

	for err := range errCh {
		t.Fatalf("多区域并发公开异步分配失败：%v", err)
	}
	for _, reg := range regions {
		v, ok := regionHits.Load(reg.code)
		if !ok || v.(int32) == 0 {
			t.Fatalf("区域 %s 未经由自定义区域拨号器建立连接", reg.code)
		}
	}
}
