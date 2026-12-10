// 本文件验证第 2 轮代理订阅重复 URL 防重拦截返回 409 Conflict 且绝不二次发起外部网络拉取。
package proxies

import (
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

func TestR2DuplicateSubscriptionURLReturns409WithoutRefetching(t *testing.T) {
	var hits atomic.Int32
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		_, _ = w.Write([]byte("http://1.2.3.4:8080#JP-节点1\n"))
	}))
	defer subSrv.Close()

	env := newPhase2ProxyEnv(t, WithFetchOptions(proxycore.FetchOptions{
		AllowPrivateForTest: true,
	}))

	// 1. 首次通过远程 URL 导入成功。
	r1 := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name": "测试机场A",
		"url":  subSrv.URL + "/sub/abc",
	})
	if r1.Code != http.StatusCreated && r1.Code != http.StatusOK {
		t.Fatalf("首次导入远程订阅失败: %d %s", r1.Code, r1.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("预期拉取 1 次，实际 %d", hits.Load())
	}

	// 2. 相同 URL（带尾部斜杠与前后空格）再次导入：必须返 409 Conflict 且不触发二次远端拉取！
	r2 := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name": "重复机场A",
		"url":  "  " + subSrv.URL + "/sub/abc/  ",
	})
	if r2.Code != http.StatusConflict {
		t.Fatalf("重复 URL 订阅应返 409 Conflict，实际 %d body=%s", r2.Code, r2.Body.String())
	}
	if hits.Load() != 1 {
		t.Fatalf("被 409 拦截的重复订阅不应再次请求远端，实际拉取 %d 次", hits.Load())
	}
}
