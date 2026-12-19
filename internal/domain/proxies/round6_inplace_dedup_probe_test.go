// 包 proxies 第 6 轮专项单元测试：覆盖事务原位更新、粘贴去重与覆盖接口、4MiB 上限、显式测停用节点、改名同步地区与空地区选路排序。
package proxies_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// TestR6InPlaceUpdatePreservesIDDisabledAndMetrics 验证远端同步与粘贴覆盖均原位更新，保留 ID、停用状态与测活历史并删幽灵节点。
func TestR6InPlaceUpdatePreservesIDDisabledAndMetrics(t *testing.T) {
	// 1. 远端链接型订阅：首次 2 个节点（US-Keep + JP-Drop），停用 US-Keep 并写入历史测活数据
	version := 1
	subSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if version == 1 {
			_, _ = fmt.Fprint(w, "http://93.184.216.34:8080#US-Keep\nhttp://93.184.216.35:8080#JP-Drop\n")
			return
		}
		// 第二版：US-Keep 改名但同协议+主机+端口唯一（触发端点兜底复用），删除 JP-Drop，新增 SG-New
		_, _ = fmt.Fprint(w, "http://93.184.216.34:8080#US-Renamed-Keep\nhttp://93.184.216.36:8080#SG-New\n")
	}))
	defer subSrv.Close()

	env := setupTestEnv(
		t,
		proxies.WithFetchOptions(proxycore.FetchOptions{AllowPrivateForTest: true}),
	)

	recCreate := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name": "远端原位更新测试",
		"url":  subSrv.URL + "/sub",
	}, true)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("创建远端订阅失败：%d %s", recCreate.Code, recCreate.Body.String())
	}
	var created proxies.CreateSubscriptionResult
	_ = json.Unmarshal(recCreate.Body.Bytes(), &created)

	nodesBefore, err := env.proxySvc.ListNodes(context.Background(), proxies.NodeFilter{SubscriptionID: created.Subscription.ID})
	if err != nil || len(nodesBefore) != 2 {
		t.Fatalf("查询初始节点失败：err=%v len=%d", err, len(nodesBefore))
	}
	var keepNode proxies.NodeOut
	for _, n := range nodesBefore {
		if n.Name == "US-Keep" {
			keepNode = n
		}
	}
	if keepNode.ID == "" {
		t.Fatalf("未找到初始节点 US-Keep")
	}

	// 将 US-Keep 设为停用（enabled=0）并写入特征延迟/测活历史/创建时间
	origCreatedAt := "2026-01-01T00:00:00Z"
	origTestedAt := "2026-06-01T12:00:00Z"
	if _, err := env.store.SQL.Exec(`
		UPDATE proxy_nodes
		SET enabled = 0, latency_ms = 123, last_test_ok = 1, last_tested_at = ?, last_error = '历史保留标记', created_at = ?
		WHERE id = ?
	`, origTestedAt, origCreatedAt, keepNode.ID); err != nil {
		t.Fatalf("预设节点停用与历史指标失败：%v", err)
	}

	// 远端链接型订阅禁止调用 PUT /content 覆盖正文，必须严返 400
	recReject := env.doJSON(t, http.MethodPut, "/api/proxies/subscriptions/"+created.Subscription.ID+"/content", map[string]any{
		"content": "http://93.184.216.34:8080#US-Keep\n",
	}, true)
	if recReject.Code != http.StatusBadRequest {
		t.Fatalf("远端链接型订阅调用 PUT /content 必须返 400，实际=%d body=%s", recReject.Code, recReject.Body.String())
	}

	// 触发远程同步：必须原位复用 keepNode.ID、保持 enabled=0 及历史指标，并删除已下线的 JP-Drop
	version = 2
	recSync := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions/"+created.Subscription.ID+"/sync", nil, true)
	if recSync.Code != http.StatusOK {
		t.Fatalf("远端同步失败：%d %s", recSync.Code, recSync.Body.String())
	}

	nodesAfter, err := env.proxySvc.ListNodes(context.Background(), proxies.NodeFilter{SubscriptionID: created.Subscription.ID})
	if err != nil || len(nodesAfter) != 2 {
		t.Fatalf("同步后应保留 2 个节点（含新节点、已删幽灵节点），实际 err=%v len=%d", err, len(nodesAfter))
	}
	var foundKept, foundNew bool
	for _, n := range nodesAfter {
		if n.Name == "JP-Drop" {
			t.Fatalf("已下线幽灵节点 JP-Drop 未被差量删除")
		}
		if n.Name == "US-Renamed-Keep" {
			foundKept = true
			if n.ID != keepNode.ID {
				t.Fatalf("原位更新应保留原节点 ID %q，实际被重建为 %q", keepNode.ID, n.ID)
			}
			if n.Enabled {
				t.Fatalf("原位更新后用户手动停用的 enabled=0 被错误冲回启用")
			}
			if n.LatencyMs == nil || *n.LatencyMs != 123 || n.LastTestOK == nil || !*n.LastTestOK || n.LastTestedAt == nil || *n.LastTestedAt != origTestedAt || n.LastError == nil || *n.LastError != "历史保留标记" {
				t.Fatalf("原位更新后节点测活历史指标丢失：%+v", n)
			}
			var gotCreatedAt string
			_ = env.store.SQL.QueryRow(`SELECT created_at FROM proxy_nodes WHERE id = ?`, n.ID).Scan(&gotCreatedAt)
			if gotCreatedAt != origCreatedAt {
				t.Fatalf("原位更新应保留原始 created_at=%q，实际=%q", origCreatedAt, gotCreatedAt)
			}
		}
		if n.Name == "SG-New" {
			foundNew = true
		}
	}
	if !foundKept || !foundNew {
		t.Fatalf("同步后节点集合异常：foundKept=%v foundNew=%v nodes=%+v", foundKept, foundNew, nodesAfter)
	}

	// 2. 粘贴型订阅：测试 PUT /api/proxies/subscriptions/{id}/content 原位覆盖正文同样保留 ID 与 enabled=0
	recPaste := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name":        "手动粘贴测试",
		"raw_content": "http://93.184.216.40:8080#US-Paste-1\nhttp://93.184.216.41:8080#DE-Paste-Old\n",
	}, true)
	if recPaste.Code != http.StatusCreated {
		t.Fatalf("创建粘贴订阅失败：%d %s", recPaste.Code, recPaste.Body.String())
	}
	var pasteCreated proxies.CreateSubscriptionResult
	_ = json.Unmarshal(recPaste.Body.Bytes(), &pasteCreated)

	pasteNodes, _ := env.proxySvc.ListNodes(context.Background(), proxies.NodeFilter{SubscriptionID: pasteCreated.Subscription.ID})
	var pasteKeepID string
	for _, n := range pasteNodes {
		if n.Name == "US-Paste-1" {
			pasteKeepID = n.ID
		}
	}
	_, _ = env.store.SQL.Exec(`UPDATE proxy_nodes SET enabled = 0, latency_ms = 88 WHERE id = ?`, pasteKeepID)

	recPut := env.doJSON(t, http.MethodPut, "/api/proxies/subscriptions/"+pasteCreated.Subscription.ID+"/content", map[string]any{
		"content": "http://93.184.216.40:8080#US-Paste-1\nhttp://93.184.216.42:8080#TW-Paste-New\n",
	}, true)
	if recPut.Code != http.StatusOK {
		t.Fatalf("粘贴型订阅覆盖正文 PUT /content 失败：%d %s", recPut.Code, recPut.Body.String())
	}

	afterPut, _ := env.proxySvc.ListNodes(context.Background(), proxies.NodeFilter{SubscriptionID: pasteCreated.Subscription.ID})
	if len(afterPut) != 2 {
		t.Fatalf("粘贴覆盖后应有 2 个节点，实际=%d", len(afterPut))
	}
	for _, n := range afterPut {
		if n.Name == "DE-Paste-Old" {
			t.Fatalf("粘贴覆盖后已移除的旧节点 DE-Paste-Old 仍残留")
		}
		if n.Name == "US-Paste-1" {
			if n.ID != pasteKeepID || n.Enabled || n.LatencyMs == nil || *n.LatencyMs != 88 {
				t.Fatalf("粘贴覆盖未原位保留节点状态：id=%s(want %s) enabled=%v lat=%v", n.ID, pasteKeepID, n.Enabled, n.LatencyMs)
			}
		}
	}
}

// TestR6PasteDeduplicationAnd4MiBLimit 验证粘贴导入相同节点清单返 409、超 4 MiB 正文返 400。
func TestR6PasteDeduplicationAnd4MiBLimit(t *testing.T) {
	env := setupTestEnv(t)

	// 第一次粘贴导入应成功
	contentA := "http://93.184.216.50:8080#US-Dedup-1\nhttp://93.184.216.51:8080#JP-Dedup-2\n"
	rec1 := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name":        "粘贴清单甲",
		"raw_content": contentA,
	}, true)
	if rec1.Code != http.StatusCreated {
		t.Fatalf("首次粘贴导入应返回 201，实际=%d body=%s", rec1.Code, rec1.Body.String())
	}

	// 第二次调换两行顺序再次粘贴（规范化后节点集合完全一致）必须严返 409 中文提示
	contentReordered := "http://93.184.216.51:8080#JP-Dedup-2\nhttp://93.184.216.50:8080#US-Dedup-1\n"
	recDup := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name":        "粘贴清单乙",
		"raw_content": contentReordered,
	}, true)
	if recDup.Code != http.StatusConflict || !strings.Contains(recDup.Body.String(), "更新正文覆盖") {
		t.Fatalf("重复粘贴相同节点清单必须返回 409 并提示更新正文覆盖，实际=%d body=%s", recDup.Code, recDup.Body.String())
	}

	// 超过 4 MiB 的粘贴正文必须被清晰拦截返回 400（且未被 Huma 过早 413 截断）
	oversize := "http://93.184.216.52:8080#US-Big\n" + strings.Repeat("A", proxycore.MaxSubscriptionBytes+1024)
	recBig := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name":        "超大正文测试",
		"raw_content": oversize,
	}, true)
	if recBig.Code != http.StatusBadRequest || (!strings.Contains(recBig.Body.String(), "4 MB") && !strings.Contains(recBig.Body.String(), "4 MiB")) {
		t.Fatalf("超过 4 MiB 粘贴正文应返 400 并说明上限，实际=%d body=%s", recBig.Code, recBig.Body.String())
	}
}

// TestR6ExplicitProbeDisabledNodeAndCancelPreservesResults 验证显式指定停用节点可测活、且外层取消不丢已完成测活结果。
func TestR6ExplicitProbeDisabledNodeAndCancelPreservesResults(t *testing.T) {
	targetSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("OK"))
	}))
	defer targetSrv.Close()

	proxyAddr, closeProxy := startLocalHTTPProxy(t)
	defer closeProxy()
	pHost, pPortStr, _ := net.SplitHostPort(proxyAddr)
	pPort, _ := strconv.Atoi(pPortStr)

	env := setupTestEnv(
		t,
		proxies.WithTestTargetURL(targetSrv.URL),
		proxies.WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)

	nowISO := core.UTCNowISO()
	subID := "psub-r6-probe"
	_, _ = env.store.SQL.Exec(`
		INSERT INTO proxy_subscriptions (id, name, enabled, node_count, region_count, created_at, updated_at)
		VALUES (?, '测活专项订阅', 1, 2, 1, ?, ?)
	`, subID, nowISO, nowISO)

	liveEnc, _ := env.vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	disabledNodeID := "pnode-r6-disabled-live"
	_, _ = env.store.SQL.Exec(`
		INSERT INTO proxy_nodes (
			id, subscription_id, name, protocol, region_code, region_label,
			region_flag, colab_recommended, server, port, config_encrypted,
			enabled, created_at, updated_at
		) VALUES (?, ?, 'US-Disabled-Live', 'http', 'US', '美国', '🇺🇸', 1, ?, ?, ?, 0, ?, ?)
	`, disabledNodeID, subID, pHost, pPort, liveEnc, nowISO, nowISO)

	// 1. 默认全池测活必须跳过已停用节点
	resAll, err := env.proxySvc.TestNodes(context.Background(), proxies.TestNodesInput{TimeoutSeconds: 5}, "admin")
	if err != nil {
		t.Fatalf("默认全池测活报错：%v", err)
	}
	if resAll.Tested != 0 {
		t.Fatalf("默认全池测活应跳过已停用节点（tested=0），实际 tested=%d", resAll.Tested)
	}

	// 2. 显式传入 node_ids 时，必须允许对已停用节点测活并落库延迟，同时不改变其 enabled=0
	resExplicit, err := env.proxySvc.TestNodes(context.Background(), proxies.TestNodesInput{
		NodeIDs:        []string{disabledNodeID},
		TimeoutSeconds: 5,
	}, "admin")
	if err != nil {
		t.Fatalf("显式指定停用节点测活报错：%v", err)
	}
	if resExplicit.Tested != 1 || resExplicit.Healthy != 1 || resExplicit.Failed != 0 {
		t.Fatalf("显式测活已停用可用节点期望 1/1 成功，实际=%+v", resExplicit)
	}
	var enabledAfter, okAfter int
	_ = env.store.SQL.QueryRow(`SELECT enabled, last_test_ok FROM proxy_nodes WHERE id = ?`, disabledNodeID).Scan(&enabledAfter, &okAfter)
	if enabledAfter != 0 || okAfter != 1 {
		t.Fatalf("显式测活后应保持 enabled=0 且写入 last_test_ok=1，实际 enabled=%d ok=%d", enabledAfter, okAfter)
	}

	// 3. 验证外层 ctx 取消时，已测完节点仍能通过独立 saveCtx 落库，且尚未开跑的取消节点不覆写原有测活历史
	cancelCtx, cancel := context.WithCancel(context.Background())
	// 启动一个在首个请求完成后立刻取消外层上下文的目标服
	firstDone := make(chan struct{})
	slowTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-firstDone:
			// 第二个请求挂起等待取消
			select {
			case <-r.Context().Done():
			case <-time.After(3 * time.Second):
			}
		default:
			close(firstDone)
			w.WriteHeader(http.StatusOK)
			go func() {
				time.Sleep(80 * time.Millisecond)
				cancel()
			}()
		}
	}))
	defer slowTarget.Close()

	envCancel := setupTestEnv(
		t,
		proxies.WithTestTargetURL(slowTarget.URL),
		proxies.WithTestConcurrency(1), // 串行执行：节点 1 跑完后立刻取消 ctx，节点 2 被取消不覆写原历史
		proxies.WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)
	_, _ = envCancel.store.SQL.Exec(`
		INSERT INTO proxy_subscriptions (id, name, enabled, node_count, region_count, created_at, updated_at)
		VALUES ('psub-cancel', '取消保留测试', 1, 2, 1, ?, ?)
	`, nowISO, nowISO)
	liveEnc2, _ := envCancel.vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	oldTS := "2026-01-01T00:00:00Z"
	_, _ = envCancel.store.SQL.Exec(`
		INSERT INTO proxy_nodes (
			id, subscription_id, name, protocol, region_code, region_label,
			region_flag, colab_recommended, server, port, config_encrypted,
			enabled, latency_ms, last_test_ok, last_tested_at, last_error, created_at, updated_at
		) VALUES
			('pnode-c1', 'psub-cancel', 'US-Fast-1', 'http', 'US', '美国', '🇺🇸', 1, ?, ?, ?, 1, 77, 1, ?, '', ?, ?),
			('pnode-c2', 'psub-cancel', 'US-Slow-2', 'http', 'US', '美国', '🇺🇸', 1, ?, ?, ?, 1, 77, 1, ?, '', ?, ?)
	`, pHost, pPort, liveEnc2, oldTS, nowISO, nowISO,
		pHost, pPort, liveEnc2, oldTS, nowISO, nowISO)

	resCancel, err := envCancel.proxySvc.TestNodes(cancelCtx, proxies.TestNodesInput{
		NodeIDs:        []string{"pnode-c1", "pnode-c2"},
		TimeoutSeconds: 5,
	}, "admin")
	if err != nil {
		t.Fatalf("外层取消后保存已测活结果不应失败：%v", err)
	}
	if resCancel.Healthy != 1 || resCancel.Cancelled != 1 || resCancel.Failed != 0 {
		t.Fatalf("并发=1 且首个完成后取消应得到 1 成功 0 失败 1 取消，实际=%+v", resCancel)
	}
	var doneID, cancelledID string
	for _, it := range resCancel.Results {
		if it.OK {
			doneID = it.NodeID
		} else {
			cancelledID = it.NodeID
		}
	}
	var doneTS, cancelTS string
	var cancelLat int
	_ = envCancel.store.SQL.QueryRow(`SELECT last_tested_at FROM proxy_nodes WHERE id = ?`, doneID).Scan(&doneTS)
	_ = envCancel.store.SQL.QueryRow(`SELECT last_tested_at, COALESCE(latency_ms, -1) FROM proxy_nodes WHERE id = ?`, cancelledID).Scan(&cancelTS, &cancelLat)
	if doneTS == oldTS || doneTS == "" {
		t.Fatalf("先完成节点 %s 的新测活结果未在外层取消后安全落库：last_tested_at=%q", doneID, doneTS)
	}
	if cancelTS != oldTS || cancelLat != 77 {
		t.Fatalf("被取消节点 %s 不应覆写原有历史（期望 ts=%q lat=77），实际 ts=%q lat=%d", cancelledID, oldTS, cancelTS, cancelLat)
	}
}

// TestR6RenameSyncsRegionAndEmptyRegionPrefersRecommended 验证改名同步地区四字段与订阅统计，且空地区选路严格优先推荐地区。
func TestR6RenameSyncsRegionAndEmptyRegionPrefersRecommended(t *testing.T) {
	proxyAddr, closeProxy := startLocalHTTPProxy(t)
	defer closeProxy()
	pHost, pPortStr, _ := net.SplitHostPort(proxyAddr)
	pPort, _ := strconv.Atoi(pPortStr)

	env := setupTestEnv(
		t,
		proxies.WithDialerOptions(proxycore.WithAllowPrivateServerForTest(), proxycore.WithAllowPrivateTargetForTest()),
	)

	// 1. 导入 2 个同属美国节点的订阅，再将其中一个重命名为“香港-HK01”，验证地区四字段与订阅 region_count 同步更新为 2
	recCreate := env.doJSON(t, http.MethodPost, "/api/proxies/subscriptions", map[string]any{
		"name":        "改名同步地区测试",
		"raw_content": "http://93.184.216.60:8080#US-Node-A\nhttp://93.184.216.61:8080#US-Node-B\n",
	}, true)
	if recCreate.Code != http.StatusCreated {
		t.Fatalf("创建测试订阅失败：%d %s", recCreate.Code, recCreate.Body.String())
	}
	var created proxies.CreateSubscriptionResult
	_ = json.Unmarshal(recCreate.Body.Bytes(), &created)
	if created.Subscription.RegionCount != 1 {
		t.Fatalf("初始订阅应仅有 1 个地区（US），实际=%d", created.Subscription.RegionCount)
	}

	nodes, _ := env.proxySvc.ListNodes(context.Background(), proxies.NodeFilter{SubscriptionID: created.Subscription.ID})
	targetID := nodes[0].ID

	recPatch := env.doJSON(t, http.MethodPatch, "/api/proxies/nodes/"+targetID, map[string]any{
		"name": "香港-HK01",
	}, true)
	if recPatch.Code != http.StatusOK {
		t.Fatalf("重命名节点失败：%d %s", recPatch.Code, recPatch.Body.String())
	}
	var updated proxies.NodeOut
	_ = json.Unmarshal(recPatch.Body.Bytes(), &updated)
	if updated.RegionCode != "HK" || updated.RegionLabel != "香港" || updated.ColabRecommended {
		t.Fatalf("改名后地区四字段未同步刷新：%+v", updated)
	}
	subs, _ := env.proxySvc.ListSubscriptions(context.Background())
	if len(subs) != 1 || subs[0].RegionCount != 2 {
		t.Fatalf("改名后所属订阅 region_count 应刷新为 2，实际=%+v", subs)
	}

	// 2. 空地区 PickRegionDialer(ctx, "") 排序：已测通的受限区 HK 节点 vs 未测活的推荐区 US 节点 -> 必须严格优先选中 US 推荐节点
	nowISO := core.UTCNowISO()
	liveEnc, _ := env.vault.EncryptJSON(proxycore.NodeConfig{Protocol: "http", Server: pHost, Port: pPort})
	// 停用前面两个占位公网节点，插入两个指向本地真实代理的节点做空地区选路对比
	_, _ = env.store.SQL.Exec(`UPDATE proxy_nodes SET enabled = 0`)
	_, _ = env.store.SQL.Exec(`
		INSERT INTO proxy_nodes (
			id, subscription_id, name, protocol, region_code, region_label,
			region_flag, colab_recommended, server, port, config_encrypted,
			enabled, latency_ms, last_test_ok, created_at, updated_at
		) VALUES
			('pnode-hk-tested-fast', ?, 'HK01-Tested', 'http', 'HK', '香港', '🇭🇰', 0, ?, ?, ?, 1, 15, 1, ?, ?),
			('pnode-us-untested', ?, 'US01-Untested', 'http', 'US', '美国', '🇺🇸', 1, ?, ?, ?, 1, NULL, NULL, ?, ?)
	`, created.Subscription.ID, pHost, pPort, liveEnc, nowISO, nowISO,
		created.Subscription.ID, pHost, pPort, liveEnc, nowISO, nowISO)

	picked, err := env.proxySvc.PickRegionDialer(context.Background(), "")
	if err != nil {
		t.Fatalf("空地区选路失败：%v", err)
	}
	defer func() { _ = picked.Close() }()
	if picked.NodeID != "pnode-us-untested" || picked.RegionCode != "US" {
		t.Fatalf("空地区选路必须严格优先推荐地区（US），不应被已测通受限区（HK）抢先：实际=%+v", picked)
	}
}
