package app

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type updateRoundTripper func(*http.Request) (*http.Response, error)

func (f updateRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func updateTestResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}
func updateTestRelease(tag string) string {
	return fmt.Sprintf(`{"tag_name":"%s","name":"更新","body":"第一行\n第二行","published_at":"2026-12-10T19:01:43Z","html_url":"https://example.invalid"}`, tag)
}

func TestPanelCommitBuildComparesWithoutEnablingInstall(t *testing.T) {
	for _, tc := range []struct {
		version, build, comparison string
		releases                   int
	}{
		{"2.2.6+a02b3c7", "2026-12-12", "current", 1},
		{"v2.2.4+abcdef12", "2026-12-12", "available", 2},
		{"2.2.7+" + strings.Repeat("a", 40), "2026-12-12", "ahead", 1},
		{"2.2.6+a02b3c7", "dev", "unknown", 1},
		{"2.2.6-rc.1+a02b3c7", "2026-12-12", "unknown", 1},
		{"2.2+a02b3c7", "2026-12-12", "unknown", 1},
		{"2.2.6+local", "2026-12-12", "unknown", 1},
		{"2.2.6+a02b3c7+extra", "2026-12-12", "unknown", 1},
	} {
		t.Run(tc.version+"/"+tc.build, func(t *testing.T) {
			c := newPanelUpdateChecker(tc.version, tc.build, "")
			c.inspect = func(core.Settings) panelUpdatePlatform { return panelUpdatePlatform{Supported: true} }
			c.enqueue = func(context.Context, core.Settings, *db.Store, string) error {
				t.Fatal("不能用公开包覆盖手动构建")
				return nil
			}
			c.client.Transport = updateRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.URL.String() == panelReleasesAPI+"/latest" {
					return updateTestResponse(200, updateTestRelease("v2.2.6")), nil
				}
				return updateTestResponse(200, "["+updateTestRelease("v2.2.5")+","+updateTestRelease("v2.2.4")+"]"), nil
			})
			if err := c.check(t.Context(), 0); err != nil {
				t.Fatal(err)
			}
			a := &Application{updates: c, Settings: core.Settings{Role: core.RoleAll}}
			got := a.panelUpdateStatus()
			if got.Comparison != tc.comparison || len(got.Releases) != tc.releases {
				t.Errorf("期望 %s、%d 条发行说明，实际 %s、%d 条", tc.comparison, tc.releases, got.Comparison, len(got.Releases))
			}
			if got.InstallSupported {
				t.Fatal("手动构建不应开放自动安装")
			}
			if _, err := a.requestPanelInstall(t.Context(), "v2.2.6"); err == nil {
				t.Fatal("安装请求未被拒绝")
			}
		})
	}
	if officialPanelTag("v2.2.6+a02b3c7") || canonicalPanelVersion("2.2.6+a02b3c7") != "" {
		t.Fatal("带提交号的构建不能作为官方更新包或安装成功凭据")
	}
}

func TestPanelCheckStableReleasesCacheAndOfflineRestart(t *testing.T) {
	dir := t.TempDir()
	c := newPanelUpdateChecker("2.0.9", "2026-01-01", dir)
	var status atomic.Int32
	status.Store(200)
	c.client.Transport = updateRoundTripper(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "" || req.URL.Host != "api.github.com" {
			t.Fatal("发行查询包含非预期的授权头或目的地")
		}
		if status.Load() != 200 {
			return updateTestResponse(int(status.Load()), ""), nil
		}
		if req.URL.String() == panelReleasesAPI+"/latest" {
			return updateTestResponse(200, updateTestRelease("v2.1.0")), nil
		}
		if req.URL.String() != panelReleasesAPI+"?per_page=20" {
			t.Fatalf("发行列表路径 %s", req.URL)
		}
		return updateTestResponse(200, "["+strings.Join([]string{updateTestRelease("v2.1.0"), updateTestRelease("v2.0.10"), updateTestRelease("v2.0.10"), updateTestRelease("v2.0.9"), updateTestRelease("v2.2.0"), updateTestRelease("v2.1.0-rc.1")}, ",")+"]"), nil
	})
	if err := c.check(t.Context(), 0); err != nil {
		t.Fatal(err)
	}
	a := &Application{updates: c, Settings: core.Settings{Role: core.RoleAll}}
	got := a.panelUpdateStatus()
	if got.Latest == nil || got.Latest.URL != panelReleasesURL+"/tag/v2.1.0" || got.Latest.Notes != "第一行\n第二行" || got.Comparison != "available" || len(got.Releases) != 2 || got.Releases[1].Tag != "v2.0.10" {
		t.Fatalf("发行结果不符合预期：%+v", got)
	}
	status.Store(403)
	if err := c.check(t.Context(), 0); err == nil {
		t.Fatal("缺少限流错误")
	}
	got = a.panelUpdateStatus()
	if !strings.Contains(got.CheckError, "限制") || got.Latest == nil || got.Latest.Tag != "v2.1.0" || len(got.Releases) != 2 {
		t.Fatalf("离线时没有保留发行说明：%+v", got)
	}
	a.updates = newPanelUpdateChecker("2.1.0", "2026-01-01", dir)
	got = a.panelUpdateStatus()
	if got.Comparison != "current" || len(got.Releases) != 1 || got.CheckedAt == "" {
		t.Fatal("应用重启或更新后没有复用正确的缓存")
	}
	for _, tc := range []struct{ version, build string }{{"v2.0.9", "dev"}, {"2.0.0-alpha.1", "2026"}, {"v2", "2026"}, {"local", "2026"}} {
		if newPanelUpdateChecker(tc.version, tc.build, "").current != "" {
			t.Fatalf("非正式构建 %q 应避免在线更新", tc.version)
		}
	}
}

func TestPanelCheckConcurrentRequestsShareGitHubRead(t *testing.T) {
	c := newPanelUpdateChecker("2.1.0", "2026", "")
	entered, release := make(chan struct{}), make(chan struct{})
	var calls atomic.Int32
	c.client.Transport = updateRoundTripper(func(*http.Request) (*http.Response, error) {
		if calls.Add(1) == 1 {
			close(entered)
		}
		<-release
		return updateTestResponse(200, updateTestRelease("v2.1.0")), nil
	})
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Go(func() {
			if err := c.check(t.Context(), time.Minute); err != nil {
				t.Error(err)
			}
		})
	}
	<-entered
	close(release)
	wg.Wait()
	if calls.Load() != 1 {
		t.Fatalf("GitHub 收到 %d 次请求", calls.Load())
	}
}

func TestPanelInstallRequiresAdminConfirmedVersionAndIdleTasks(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	c := newPanelUpdateChecker("2.0.9", "2026", "")
	a.updates = c
	c.inspect = func(core.Settings) panelUpdatePlatform { return panelUpdatePlatform{Supported: true, State: "idle"} }
	submitted := 0
	c.enqueue = func(ctx context.Context, _ core.Settings, _ *db.Store, tag string) error {
		submitted++
		c.inspect = func(core.Settings) panelUpdatePlatform {
			return panelUpdatePlatform{Supported: true, State: "queued", Tag: tag}
		}
		return nil
	}
	tag := "v2.0.10"
	c.client.Transport = updateRoundTripper(func(req *http.Request) (*http.Response, error) {
		body := updateTestRelease(tag)
		if req.URL.Path != "/repos/yys9253462-gif/colab-fleet/releases/latest" {
			body = "[" + body + "]"
		}
		return updateTestResponse(200, body), nil
	})
	path := "/api/system/updates"
	for _, req := range []struct {
		method, suffix string
		body           any
	}{{"GET", "", nil}, {"POST", "/check", nil}, {"POST", "/install", map[string]string{"tag": tag}}} {
		if rec := doAppJSON(t, a, req.method, path+req.suffix, "", req.body); rec.Code != 401 {
			t.Fatalf("未登录请求 %s%s 应为 401，实际 %d", req.method, req.suffix, rec.Code)
		}
	}
	setup := doAppJSON(t, a, "POST", "/api/auth/setup", "", map[string]string{"password": "local-update-fixture-2026!"})
	var session struct {
		Token string `json:"access_token"`
	}
	if setup.Code != 200 || json.Unmarshal(setup.Body.Bytes(), &session) != nil || session.Token == "" {
		t.Fatal("测试账号初始化失败")
	}
	install := func(target string, want int) {
		t.Helper()
		r := doAppJSON(t, a, "POST", path+"/install", session.Token, map[string]string{"tag": target})
		if r.Code != want {
			t.Fatalf("安装 %s：HTTP %d，期望 %d，%s", target, r.Code, want, r.Body.String())
		}
	}
	install(tag, 409)
	if r := doAppJSON(t, a, "POST", path+"/check", session.Token, nil); r.Code != 200 {
		t.Fatalf("检查失败：%s", r.Body.String())
	}
	install("v2.0.8", 409)
	exec := func(statement string) {
		t.Helper()
		if _, err := a.Store.SQL.Exec(statement); err != nil {
			t.Fatal(err)
		}
	}
	exec("INSERT INTO racer_tasks(id,name,status,created_at) VALUES('update-race','演练','pending','2026-01-01')")
	install(tag, 409)
	exec("UPDATE racer_tasks SET status='queued' WHERE id='update-race'")
	install(tag, 409)
	exec("UPDATE racer_tasks SET status='cancelled' WHERE id='update-race'")
	exec("INSERT INTO training_jobs(id,name,node_id,status,created_at,updated_at) VALUES('update-train','演练','local','training','2026-01-01','2026-01-01')")
	install(tag, 409)
	exec("UPDATE training_jobs SET status='done' WHERE id='update-train'")
	c.lastAttempt = time.Time{}
	tag = "v2.0.11"
	install("v2.0.10", 409)
	if submitted != 0 {
		t.Fatal("未经确认的版本或活动任务绕过了保护")
	}
	install(tag, 202)
	install(tag, 409)
	if submitted != 1 {
		t.Fatalf("安装应仅提交一次，实际 %d", submitted)
	}
}
