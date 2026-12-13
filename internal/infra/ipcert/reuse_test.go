package ipcert

import (
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// 两端口已由外部进程持有。模拟的 80 站点只提供当前根目录，签发器不能修改站点配置。
func TestAutomaticWebrootIssueAndRenew(t *testing.T) {
	// 首次签发由 Nginx 配置发现站点，续期时公网入口已经迁移到 Docker 挂载目录。
	host := hostFixture(t, []string{"srv/www/first", "srv/docker/second"}, map[string]string{
		"etc/nginx/conf.d/site.conf": "server {listen 80 default_server; server_name _; root /srv/www/first;}",
	})
	sites := []string{filepath.Join(host.Name(), "srv/www/first"), filepath.Join(host.Name(), "srv/docker/second")}
	for _, d := range sites {
		if err := os.WriteFile(filepath.Join(d, "index.html"), []byte("现有网站"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	i, ca := mockIssuer(t, "webroot")
	i.opts = Options{Method: "auto"}
	i.listen = func(context.Context, string) (net.Listener, error) { return nil, errors.New("端口已占用") }
	dir := privateDir(t)
	key := testKey(t)
	for round, root := range sites {
		if round == 1 {
			i.listen = func(context.Context, string) (net.Listener, error) {
				t.Error("Docker 已转发 80 和 443，即使本机没有监听进程，也不能占用端口")
				return nil, errors.New("端口已转发")
			}
		}
		fs := http.FileServer(http.Dir(root))
		site := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Host != testIP || r.Method != "GET" {
				http.NotFound(w, r)
				return
			}
			fs.ServeHTTP(w, r)
		}))
		defer site.Close()
		ca.mu.Lock()
		ca.addr = site.Listener.Addr().String()
		ca.mu.Unlock()
		// 注入隔离站点，不读取宿主机候选或访问公网。
		i.containers = func(ctx context.Context, ip string) dockerPublication {
			var docker dockerPublication
			if round == 1 {
				docker.roots = docker.discoverContainers(ctx, ip, func(_ context.Context, args ...string) ([]byte, error) {
					if args[5] == "ls" {
						return []byte(strings.Repeat("a", 64) + " 0.0.0.0:80->8080/tcp, 0.0.0.0:443->443/tcp"), nil
					}
					return []byte(`{"ports":{"8080/tcp":[{"HostIp":"0.0.0.0","HostPort":"80"}]},"mounts":[{"Type":"bind","Source":"/srv/docker/second","Destination":"/usr/share/nginx/html","RW":false}]}`), nil
				}, func(string) bool { return true })
			}
			return docker
		}
		i.discover = func(ctx context.Context, ip string, mounts []string) (*localSite, error) {
			candidates := func(ctx context.Context, ip string) []string {
				roots := append(discoverHostRootsAt(ctx, ip, host), mounts...)
				for j, root := range roots {
					roots[j] = filepath.Join(host.Name(), root)
				}
				return roots
			}
			return matchLocalSite(ctx, ip, []localSite{{httpAddr: site.Listener.Addr().String()}}, candidates)
		}
		chain, err := i.issue(t.Context(), testIP, dir, key)
		if err != nil || len(chain) == 0 {
			t.Fatalf("第 %d 次自动签发失败：%v", round+1, err)
		}
		req, _ := http.NewRequest("GET", site.URL+"/", nil)
		req.Host = testIP
		resp, err := site.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if resp.StatusCode != 200 || string(data) != "现有网站" {
			t.Fatal("已有网站内容或服务被改变")
		}
		for _, d := range sites {
			entries, err := os.ReadDir(d)
			if err != nil || len(entries) != 1 || entries[0].Name() != "index.html" {
				t.Fatal("验证后不应留下目录或文件")
			}
		}
	}
	ca.mu.Lock()
	defer ca.mu.Unlock()
	if ca.orders != 2 || ca.checks != 2 {
		t.Fatal("每次签发应恰好一次下单及验证")
	}
}

func TestReuseRejectsWrongSiteAndChangedRoute(t *testing.T) {
	for _, routeChanges := range []bool{false, true} {
		root, dir := t.TempDir(), privateDir(t)
		fs := http.FileServer(http.Dir(root))
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !routeChanges || filepath.Base(r.URL.Path) == testChallenge {
				// 模拟返回 200 的前端单页应用，或下单后被反代接管的路径。
				_, _ = io.WriteString(w, "首页")
				return
			}
			fs.ServeHTTP(w, r)
		}))
		defer srv.Close()
		i, ca := mockIssuer(t, "webroot")
		i.opts = Options{Method: "reuse"}
		i.listen = func(context.Context, string) (net.Listener, error) {
			t.Fatal("复用模式不应尝试绑定端口")
			return nil, nil
		}
		i.discover = func(ctx context.Context, ip string, _ []string) (*localSite, error) {
			return matchLocalSite(ctx, ip, []localSite{{httpAddr: srv.Listener.Addr().String()}}, func(context.Context, string) []string { return []string{root} })
		}
		if _, err := i.issue(t.Context(), testIP, dir, testKey(t)); err == nil {
			t.Fatal("错误站点不能用于验证")
		}
		ca.mu.Lock()
		registrations, orders, checks := ca.registrations, ca.orders, ca.checks
		ca.mu.Unlock()
		if checks != 0 || routeChanges && orders != 1 || !routeChanges && (orders != 0 || registrations != 0) {
			t.Fatalf("路由变化 %t，注册 %d，下单 %d，验证 %d", routeChanges, registrations, orders, checks)
		}
		if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
			t.Fatal("失败后仍残留验证文件或目录")
		}
	}
}

func TestReuseOnlyFollowsSameIPHTTPS(t *testing.T) {
	const token, proof = "testfile", "testcontent"
	var hits atomic.Int32
	tlsSite := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Host != testIP || r.URL.Path != "/.well-known/acme-challenge/"+token {
			t.Error("回读时改变了主机或路径")
		}
		_, _ = io.WriteString(w, proof)
	}))
	defer tlsSite.Close()
	for _, target := range []string{"https://" + testIP, "https://example.invalid", "https://" + testIP + ":8443", "https://" + testIP + "/other"} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target+r.URL.Path, http.StatusMovedPermanently)
		}))
		site := localSite{httpAddr: s.Listener.Addr().String(), httpsAddr: tlsSite.Listener.Addr().String()}
		ok := site.serves(t.Context(), testIP, token, proof)
		s.Close()
		if ok != (target == "https://"+testIP) || hits.Load() != 1 {
			t.Fatalf("重定向验证结果异常：%s", target)
		}
	}
}

func TestReuseCancellationCleansTemporarySite(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	root := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { cancel() }))
	defer srv.Close()
	_, err := matchLocalSite(ctx, testIP, []localSite{{httpAddr: srv.Listener.Addr().String()}}, func(context.Context, string) []string { return []string{root} })
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("取消未传递：%v", err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Fatal("取消后仍残留验证文件或目录")
	}
}
