package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func seedDualSameModelNodes(t *testing.T, svc *Service, urlA, urlB, modelName string) {
	t.Helper()
	seedS54RecipeDeployment(
		t, svc, "node-g4-a", urlA, "rcp-qwen4", "uncensored", 0,
		`{"engine":"vllm"}`, modelName, "openai-chat", "{}",
	)
	seedS54RecipeDeployment(
		t, svc, "node-g4-b", urlB, "rcp-qwen4", "uncensored", 0,
		`{"engine":"vllm"}`, modelName, "openai-chat", "{}",
	)
}

func TestSmartRoutingInFlightIdempotentAndAffinityKeys(t *testing.T) {
	svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)

	rel := svc.beginNodeInFlight("node-x")
	if got := svc.NodeInFlightCount("node-x"); got != 1 {
		t.Fatalf("期望在途并发为 1，实际 %d", got)
	}
	rel()
	rel()
	rel()
	if got := svc.NodeInFlightCount("node-x"); got != 0 {
		t.Fatalf("幂等释放后在途并发必须严格为 0，实际 %d", got)
	}

	// 亲和键优先级：请求头 > prompt_cache_key > user > 对话前缀指纹
	hdr := http.Header{}
	hdr.Set("X-Session-Id", "sess-alpha-01")
	p1 := map[string]any{
		"prompt_cache_key": "cache-k1",
		"user":             "u-1",
		"messages":         []any{map[string]any{"role": "system", "content": "sys"}, map[string]any{"role": "user", "content": "hi"}},
	}
	kHdr := extractChatAffinityKey(hdr, p1)
	if kHdr == "" || strings.Contains(kHdr, "sess-alpha-01") {
		t.Fatalf("亲和键必须为非空哈希且不得泄露明文，实际 %q", kHdr)
	}
	kCache := extractChatAffinityKey(nil, p1)
	if kCache == kHdr {
		t.Fatalf("请求头亲和键优先级应高于字段 prompt_cache_key")
	}

	// 同前缀多轮对话必须算出相同亲和键（确保后续轮次吃满 KV Prefix Cache）
	convTurn1 := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "你是代码助手"},
			map[string]any{"role": "user", "content": "帮我写一个 Go HTTP 服务"},
		},
	}
	convTurn2 := map[string]any{
		"messages": []any{
			map[string]any{"role": "system", "content": "你是代码助手"},
			map[string]any{"role": "user", "content": "帮我写一个 Go HTTP 服务"},
			map[string]any{"role": "assistant", "content": "好的，这是示例代码……"},
			map[string]any{"role": "user", "content": "再加个健康检查接口"},
		},
	}
	k1 := extractChatAffinityKey(nil, convTurn1)
	k2 := extractChatAffinityKey(nil, convTurn2)
	if k1 == "" || k1 != k2 {
		t.Fatalf("同场对话新增第二轮 user 前缀不应改变亲和键，实际 k1=%q k2=%q", k1, k2)
	}
}

func TestLeastInFlightRoutesAroundBusyNodeAndBalancesIdle(t *testing.T) {
	modelName := "OpenUncensored/Qwen4-35B-A3B-Uncensored"
	firstEntered := make(chan struct{}, 2)
	releaseFirst := make(chan struct{})
	var firstNode atomic.Value
	var blockedFirst atomic.Bool
	var countA, countB atomic.Int32

	makeBackend := func(id string, counter *atomic.Int32) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := counter.Add(1)
			if n == 1 && blockedFirst.CompareAndSwap(false, true) {
				firstNode.Store(id)
				select {
				case firstEntered <- struct{}{}:
				default:
				}
				<-releaseFirst
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":      "chatcmpl-" + id,
				"object":  "chat.completion",
				"created": time.Now().Unix(),
				"model":   modelName,
				"choices": []any{map[string]any{
					"index":         0,
					"finish_reason": "stop",
					"message":       map[string]any{"role": "assistant", "content": "ok-" + id},
				}},
				"usage": map[string]any{"prompt_tokens": 5, "completion_tokens": 2, "total_tokens": 7},
			})
		}))
	}

	upA := makeBackend("node-g4-a", &countA)
	defer upA.Close()
	upB := makeBackend("node-g4-b", &countB)
	defer upB.Close()

	svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
	ctx := t.Context()
	seedDualSameModelNodes(t, svc, upA.URL, upB.URL, modelName)

	strat := "least_inflight"
	saved, err := svc.UpdateConfig(ctx, GatewayConfigPatchInput{RoutingStrategy: &strat})
	if err != nil || saved.RoutingStrategy != "least_inflight" {
		t.Fatalf("保存 least_inflight 策略失败: saved=%+v err=%v", saved, err)
	}

	postChat := func() *httptest.ResponseRecorder {
		body := fmt.Sprintf(`{"model":"%s","messages":[{"role":"user","content":"你好"}]}`, modelName)
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", bytes.NewBufferString(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 发起第 1 个阻塞长请求并等待进入第一张卡
	var wg sync.WaitGroup
	var rec1 *httptest.ResponseRecorder
	done1 := make(chan struct{})
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer close(done1)
		rec1 = postChat()
	}()
	select {
	case <-firstEntered:
	case <-done1:
		t.Fatalf("第 1 个请求未到达上游节点即已返回: HTTP %d body=%s", rec1.Code, rec1.Body.String())
	case <-time.After(5 * time.Second):
		t.Fatal("第 1 个请求未及时到达上游节点")
	}
	busyNode, _ := firstNode.Load().(string)
	if got := svc.NodeInFlightCount(busyNode); got != 1 {
		t.Fatalf("阻塞期间繁忙节点 %s 在途计数应为 1，实际 %d", busyNode, got)
	}

	// 2. 第 2 个请求必须 100% 避开繁忙节点，直接落到空闲节点
	rec2 := postChat()
	if rec2.Code != http.StatusOK {
		t.Fatalf("第 2 个请求应成功返回 200，实际 %d body=%s", rec2.Code, rec2.Body.String())
	}
	idleNode := rec2.Header().Get("X-Nexus-Node-Id")
	if idleNode == "" || idleNode == busyNode {
		t.Fatalf("最少实时并发策略未避开繁忙卡！busy=%s got=%s", busyNode, idleNode)
	}

	close(releaseFirst)
	wg.Wait()
	if rec1.Code != http.StatusOK {
		t.Fatalf("第 1 个请求应成功返回 200，实际 %d", rec1.Code)
	}
	if svc.NodeInFlightCount("node-g4-a") != 0 || svc.NodeInFlightCount("node-g4-b") != 0 {
		t.Fatalf("请求全部结束后在途计数必须归零: A=%d B=%d", svc.NodeInFlightCount("node-g4-a"), svc.NodeInFlightCount("node-g4-b"))
	}

	// 3. 空闲态连续发 6 次请求，应严格 3:3 均匀分摊（轮询打破平局）
	countA.Store(0)
	countB.Store(0)
	for range 6 {
		rec := postChat()
		if rec.Code != http.StatusOK {
			t.Fatalf("空闲轮转请求失败: %d %s", rec.Code, rec.Body.String())
		}
	}
	if countA.Load() != 3 || countB.Load() != 3 {
		t.Fatalf("空闲态并发平局应 3:3 均分，实际 A=%d B=%d", countA.Load(), countB.Load())
	}
}

func TestCacheAwareStickyAndOverflowUnderLoad(t *testing.T) {
	modelName := "OpenUncensored/Qwen4-35B-A3B-Uncensored"
	svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)

	targets := []RouteTarget{
		{NodeID: "node-g4-a", ModelName: modelName},
		{NodeID: "node-g4-b", ModelName: modelName},
	}
	key := extractChatAffinityKey(nil, map[string]any{
		"prompt_cache_key": "agent-codex-session-42",
	})

	// 1. 空闲态连续 5 次必须稳定粘住同一张亲和卡
	first := svc.orderTargetsWithAffinity(targets, "cache_aware", key)[0].NodeID
	other := "node-g4-b"
	if first == other {
		other = "node-g4-a"
	}
	for range 5 {
		got := svc.orderTargetsWithAffinity(targets, "cache_aware", key)[0].NodeID
		if got != first {
			t.Fatalf("空闲态 cache_aware 应稳定粘住亲和卡 %s，实际跳到 %s", first, got)
		}
	}

	// 2. 亲和卡并发差值 = 1（< 2 阈值）时，继续粘住吃满前缀缓存
	r1 := svc.beginNodeInFlight(first)
	if got := svc.orderTargetsWithAffinity(targets, "cache_aware", key)[0].NodeID; got != first {
		t.Fatalf("并发差值=1 未达溢出阈值时应继续粘住亲和卡 %s，实际 %s", first, got)
	}

	// 3. 亲和卡并发差值 = 2（>= 2 阈值）时，必须自动溢出至闲卡
	r2 := svc.beginNodeInFlight(first)
	if got := svc.orderTargetsWithAffinity(targets, "cache_aware", key)[0].NodeID; got != other {
		t.Fatalf("并发差值=2 达溢出阈值时必须自动溢流到闲卡 %s，实际仍打在 %s", other, got)
	}

	r1()
	r2()
	if svc.NodeInFlightCount(first) != 0 || svc.NodeInFlightCount(other) != 0 {
		t.Fatalf("释放后并发计数未归零")
	}

	// 4. 高并发竞态压测（配合 -race 检测）
	var wg sync.WaitGroup
	for i := range 40 {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			ordered := svc.orderTargetsWithAffinity(targets, "cache_aware", fmt.Sprintf("k-%d", idx%5))
			rel := svc.beginNodeInFlight(ordered[0].NodeID)
			time.Sleep(time.Millisecond)
			rel()
		}(i)
	}
	wg.Wait()
	if svc.NodeInFlightCount("node-g4-a") != 0 || svc.NodeInFlightCount("node-g4-b") != 0 {
		t.Fatalf("高并发压测后计数未归零: A=%d B=%d", svc.NodeInFlightCount("node-g4-a"), svc.NodeInFlightCount("node-g4-b"))
	}
}
