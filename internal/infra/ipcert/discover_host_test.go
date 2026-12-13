package ipcert

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// 所有绝对路径都锚定到独立的测试根，绝不读取宿主机网站。
func hostFixture(t *testing.T, dirs []string, files map[string]string) *os.Root {
	t.Helper()
	d := t.TempDir()
	for _, dir := range dirs {
		if err := os.MkdirAll(filepath.Join(d, dir), 0755); err != nil {
			t.Fatal(err)
		}
	}
	for name, contents := range files {
		p := filepath.Join(d, name)
		if err := os.MkdirAll(filepath.Dir(p), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(contents), 0600); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(d)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { root.Close() })
	return root
}

const hostTestIP = "203.0.113.27"

func TestDiscoverHostPriority(t *testing.T) {
	root := hostFixture(t, []string{"var/www/html", "var/www/doc", "www/wwwroot/default", "www/wwwroot/main", "www/wwwroot/check", "var/www/unrelated"}, map[string]string{
		"etc/nginx/nginx.conf": `http {
 server {listen 80; server_name other.invalid; root /var/www/unrelated;}
 server {listen 80 default_server; server_name _; root "/var/www/doc"; location /backend { root /var/www/unrelated; }}
 }`,
		"www/server/panel/vhost/nginx/203.0.113.27.conf": `server {
    listen 80;
    server_name example.invalid 203.0.113.27;
    root /www/wwwroot/main/;
    location ^~ /.well-known/acme-challenge/ {root /www/wwwroot/check;}
 }`,
		"www/server/panel/vhost/nginx/0.default.conf": `server { listen 80; server_name _; root /www/wwwroot/default; }`,
	})
	got := discoverHostRootsAt(t.Context(), hostTestIP, root)
	want := []string{"/www/wwwroot/check", "/www/wwwroot/main", "/var/www/doc", "/www/wwwroot/default", "/var/www/html"}
	if !slices.Equal(got, want) {
		t.Fatalf("候选与优先级不符，得到 %v 需要 %v", got, want)
	}
}

func TestDiscoverHostApacheCaddy(t *testing.T) {
	root := hostFixture(t, []string{"var/www/apache", "var/www/caddy", "srv/www/static", "var/www/other"}, map[string]string{
		"www/server/panel/vhost/apache/ip.conf": `<VirtualHost *:80>
 ServerName unrelated.invalid
 ServerAlias 203.0.113.27
 DocumentRoot "/var/www/apache"
 <Directory /var/www/other>
  DocumentRoot /var/www/other
 </Directory>
</VirtualHost>
<VirtualHost *:443>
 DocumentRoot /var/www/other
</VirtualHost>`,
		"etc/apache2/sites-enabled/000-default.conf": `<VirtualHost *:80>
 DocumentRoot /srv/www/static
</VirtualHost>`,
		"etc/caddy/Caddyfile": `http://203.0.113.27 {
  root * /var/www/caddy
  file_server
}
other.invalid {
 root * /var/www/other
}
:80 {
 root * /srv/www/static
 file_server
}`,
	})
	choices := discoverHostRootsAt(t.Context(), hostTestIP, root)
	if len(choices) != 3 || choices[2] != "/srv/www/static" || !slices.Contains(choices, "/var/www/apache") || !slices.Contains(choices, "/var/www/caddy") {
		t.Fatalf("站点筛选错误：%v", choices)
	}
}

func TestDiscoverHostRejectsDynamicAndUnrelated(t *testing.T) {
	root := hostFixture(t, []string{"var/www/wrong", "etc/bad", "var/www", "tmp/site", "home/private", "opt/app/data"}, map[string]string{
		"etc/nginx/conf.d/site.conf": `# server { listen 80; root /var/www/wrong; }
 server{listen 203.0.113.28:80;server_name _;root /var/www/wrong;}
 server{listen 443 ssl;server_name 203.0.113.27;root /var/www/wrong;}
 server{listen 80;server_name other.invalid;root /var/www/wrong;}
 server{listen 80;server_name ~^.*;root /var/www/wrong;}
 server{listen 80;root /var/www/$host;}
 server{listen 80;root /var/www;}
 server{listen 80;root /tmp/site;}
 server{listen 80;root /etc/bad;}
 server{listen 80;root /opt/app/data;}
 server{listen 80;root /home/private;}
 server{listen 80;root /var/www/x/../wrong;}
 server{listen 80;root /var/www/nonexistent;}
 server{listen 80;location /other {root /var/www/wrong;}}
 stream{server{listen 80;root /var/www/wrong;}}`,
		"etc/apache2/sites-enabled/unrelated.conf": "<VirtualHost *:80>\nServerName foo.invalid\nDocumentRoot /var/www/wrong\n</VirtualHost>",
		"etc/caddy/Caddyfile":                      ":443 {\nroot * /var/www/wrong\n}\n:80 {\nroot @private /var/www/wrong\n}\n",
		"etc/nginx/sites-enabled/ignored.env":      "server { listen 80; root /var/www/wrong; }",
		"etc/nginx/conf.d/large.conf":              "server { listen 80; root /var/www/wrong; }" + strings.Repeat(" ", 256<<10),
	})
	if got := discoverHostRootsAt(t.Context(), hostTestIP, root); len(got) > 0 {
		t.Fatalf("不应采用以下目录：%v", got)
	}
}

func TestDiscoverHostEnabledLinkOnly(t *testing.T) {
	root := hostFixture(t, []string{"etc/nginx/sites-enabled", "var/www/ok", "var/www/foreign"}, map[string]string{
		"etc/nginx/sites-available/default": "server { listen 80; root /var/www/ok; }",
		"etc/sites-available/outside":       "server { listen 80; root /var/www/foreign; }",
	})
	if err := os.Symlink(filepath.FromSlash("../sites-available/default"), filepath.Join(root.Name(), "etc/nginx/sites-enabled/default")); err != nil {
		t.Skip("当前平台不支持符号链接")
	}
	if err := os.Symlink(filepath.FromSlash("../../sites-available/outside"), filepath.Join(root.Name(), "etc/nginx/sites-enabled/outside")); err != nil {
		t.Fatal(err)
	}
	if got := discoverHostRootsAt(t.Context(), hostTestIP, root); !slices.Equal(got, []string{"/var/www/ok"}) {
		t.Fatalf("软链接范围错误：%v", got)
	}
}

func TestDiscoverHostDefaultsAndCancel(t *testing.T) {
	root := hostFixture(t, []string{"usr/share/nginx/html", "www/wwwroot/default", "usr/share/caddy", "var/www/html"}, nil)
	if got := discoverHostRootsAt(t.Context(), hostTestIP, root); len(got) != 4 {
		t.Fatalf("默认根目录不符：%v", got)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if len(discoverHostRootsAt(ctx, hostTestIP, root)) != 0 || len(discoverHostRootsAt(t.Context(), "not-an-ip", root)) != 0 {
		t.Fatal("取消或地址无效时不能继续发现")
	}
}

func TestDiscoverHostWritableConfig(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux 网站配置权限")
	}
	const config = "etc/nginx/sites-enabled/default"
	root := hostFixture(t, []string{"var/www/unsafe"}, map[string]string{config: "server { listen 80; root /var/www/unsafe; }"})
	if got := discoverHostRootsAt(t.Context(), hostTestIP, root); len(got) != 1 {
		t.Fatal("测试站点未识别")
	}
	for _, file := range []string{config, "etc/nginx/sites-enabled", "etc/nginx", "etc"} {
		old, err := root.Lstat(file)
		if err != nil {
			t.Fatal(err)
		}
		if err := root.Chmod(file, old.Mode().Perm()|0022); err != nil {
			t.Fatal(err)
		}
		if got := discoverHostRootsAt(t.Context(), hostTestIP, root); len(got) != 0 {
			t.Errorf("采信了可被改写的配置 %s", file)
		}
		if err := root.Chmod(file, old.Mode().Perm()); err != nil {
			t.Fatal(err)
		}
	}
	if err := root.Link(config, "copy"); err != nil {
		t.Fatal(err)
	}
	if got := discoverHostRootsAt(t.Context(), hostTestIP, root); len(got) != 0 {
		t.Fatal("配置硬链接不应读取")
	}
}

func TestDiscoverHostCandidateLimit(t *testing.T) {
	var dirs []string
	files := map[string]string{}
	for i := 0; i < 25; i++ {
		n := strconv.Itoa(i)
		dirs = append(dirs, "var/www/site"+n)
		files["etc/nginx/conf.d/"+n+".conf"] = "server { listen 80; root /var/www/site" + n + "; }"
	}
	files["etc/nginx/conf.d/specific.conf"] = "server { listen 80; server_name 203.0.113.27; root /var/www/site24; }"
	root := hostFixture(t, dirs, files)
	if got := discoverHostRootsAt(t.Context(), hostTestIP, root); len(got) != 12 || got[0] != "/var/www/site24" {
		t.Fatalf("候选上限或优先级错误：%v", got)
	}
}
