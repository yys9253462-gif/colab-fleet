// 本文件验证第 4 轮 SSE 下线 ?token= 查询参数防长效令牌落日志，并清零 racer A 档剩余 0% 函数。
package racer

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestR4SSEQueryTokenRemovedAndZeroCovHelpers(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	MountSSE(env.router, env.svc, env.authSvc)

	// 1. 下线 ?token= 查询参数：仅传 ?token=<valid> 必须返回 401，防止长效令牌落入反代访问日志。
	reqQ := httptest.NewRequest(http.MethodGet, "/api/racer/stream?token="+env.token, nil)
	recQ := httptest.NewRecorder()
	env.router.ServeHTTP(recQ, reqQ)
	if recQ.Code != http.StatusUnauthorized {
		t.Fatalf("SSE 必须拒绝 ?token= 查询参数鉴权，预期 401 实际 %d", recQ.Code)
	}

	// 2. 覆盖 (*RateLimitError).Error 有自定义消息与默认兜底两条分支。
	e1 := &RateLimitError{Message: "上游 429 冷却中"}
	if e1.Error() != "上游 429 冷却中" {
		t.Fatalf("自定义 RateLimitError.Error 异常: %q", e1.Error())
	}
	e2 := &RateLimitError{}
	if !strings.Contains(e2.Error(), "限流") {
		t.Fatalf("空消息 RateLimitError.Error 兜底异常: %q", e2.Error())
	}

	// 3. 覆盖 (defaultSimulationAllocator).Release。
	var simAlloc defaultSimulationAllocator
	ok, err := simAlloc.Release(context.Background(), ReleaseRequest{RuntimeID: "sim-r4"})
	if err != nil || !ok {
		t.Fatalf("defaultSimulationAllocator.Release 预期 true,nil 实际 ok=%v err=%v", ok, err)
	}
}
