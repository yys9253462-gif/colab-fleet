package ipcert

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestS54P264CaddyExplicitEmptyRoutesUsesIndex0AndPreservesKey(t *testing.T) {
	cases := []struct {
		name   string
		listen []string
	}{
		{name: "精确公网 IP 监听且含显式空 routes 数组", listen: []string{testIP + ":80"}},
		{name: "通配 80 端口监听且含显式空 routes 数组", listen: []string{":80"}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
				"srv0": {
					Listen:          tc.listen,
					Routes:          []fakeCaddyRoute{},
					keepEmptyRoutes: true,
				},
			})

			target := caddyTarget{label: "测试 Caddy", httpPort: "80", adminBase: fc.admin.URL}
			cleanup, err := target.inject(t.Context(), testIP, "tok-s54-empty-routes", "proof-s54")
			if err != nil {
				t.Fatalf("P2-64 显式空 routes 数组服务挂载临时路由失败（疑似误发 PUT /routes 触发 409）：%v", err)
			}

			fc.mu.Lock()
			gotCount := len(fc.servers["srv0"].Routes)
			fc.mu.Unlock()
			if gotCount != 1 {
				t.Fatalf("期望插入 1 条临时验证路由，实际 %d", gotCount)
			}

			cleanup()

			fc.mu.Lock()
			srv := fc.servers["srv0"]
			rawJSON, _ := json.Marshal(srv)
			delCalls := append([]string(nil), fc.deleteCalls...)
			fc.mu.Unlock()

			// 原配置本来存在 "routes": []，撤回后应保留空数组键而非整段删除 routes 字段。
			if !strings.Contains(string(rawJSON), `"routes":[]`) {
				t.Fatalf("P2-64 撤回后丢失了原有显式空 routes 字段导致配置漂移：json=%s deleteCalls=%v", string(rawJSON), delCalls)
			}
			for _, p := range delCalls {
				if strings.HasSuffix(p, "/routes") {
					t.Fatalf("P2-64 不应删除原本存在的 routes 键：deleteCalls=%v", delCalls)
				}
			}
		})
	}
}
