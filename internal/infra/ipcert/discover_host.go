package ipcert

import (
	"context"
	"io"
	"net/netip"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
)

const (
	hostFileLimit  = 96
	hostFileSize   = 256 << 10
	hostTotalSize  = 4 << 20
	hostEntryLimit = 128
	hostRootLimit  = 12
)

type hostConfig struct {
	dir, name, kind string
}

// 不执行站点程序或 include。只有这些固定的配置目录可以列出候选文件。
var hostConfigs = []hostConfig{
	{"etc/nginx", "nginx.conf", "nginx"},
	{"etc/apache2", "apache2.conf", "apache"},
	{"etc/httpd/conf", "httpd.conf", "apache"},
	{"etc/caddy", "Caddyfile", "caddy"},
	{"www/server/nginx/conf", "nginx.conf", "nginx"},
	{"www/server/apache/conf", "httpd.conf", "apache"},
	{"usr/local/nginx/conf", "nginx.conf", "nginx"},
	{"etc/nginx/sites-enabled", "", "nginx"},
	{"www/server/panel/vhost/nginx", "", "nginx"},
	{"etc/apache2/sites-enabled", "", "apache"},
	{"www/server/panel/vhost/apache", "", "apache"},
	{"etc/nginx/conf.d", "", "nginx"},
	{"etc/httpd/conf.d", "", "apache"},
	{"etc/caddy/conf.d", "", "caddy"},
}

var hostDefaults = []string{
	"/var/www/html", "/www/wwwroot/default", "/usr/share/nginx/html", "/usr/share/caddy",
	"/www/server/nginx/html", "/www/server/apache/htdocs", "/usr/local/nginx/html", "/usr/local/apache2/htdocs",
}

// 这里只提名，必须由调用者实际验证该目录是否服务当前 IP 的挑战路径。
func discoverHostRoots(ctx context.Context, ip string) []string {
	if runtime.GOOS != "linux" || ctx.Err() != nil {
		return nil
	}
	root, err := os.OpenRoot("/")
	if err != nil {
		return nil
	}
	defer root.Close()
	return discoverHostRootsAt(ctx, ip, root)
}

func discoverHostRootsAt(ctx context.Context, ip string, root *os.Root) []string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || ctx.Err() != nil {
		return nil
	}
	ranks := map[string]int{}
	offer := func(dir string, priority int) {
		dir = strings.TrimSuffix(dir, "/")
		if !hostSitePath(dir) {
			return
		}
		if old, ok := ranks[dir]; ok && old <= priority {
			return
		}
		if len(ranks) < 128 {
			ranks[dir] = priority
		}
	}
	files, remaining := hostFileLimit, hostTotalSize
	for _, cfg := range hostConfigs {
		if ctx.Err() != nil {
			return nil
		}
		if files <= 0 || remaining <= 0 {
			break
		}
		bucket := hostDir(root, cfg.dir, true)
		if bucket == nil {
			continue
		}
		for _, name := range configNames(bucket, cfg, ip) {
			if ctx.Err() != nil || files <= 0 || remaining <= 0 {
				break
			}
			files--
			data := readHostConfig(root, bucket, cfg, name, min(hostFileSize, remaining))
			remaining -= len(data)
			if len(data) == 0 || strings.IndexByte(data, 0) >= 0 {
				continue
			}
			switch cfg.kind {
			case "nginx":
				parseHostNginx(data, ip, offer)
			case "apache":
				parseHostApache(data, ip, offer)
			case "caddy":
				parseHostCaddy(data, ip, offer)
			}
		}
		bucket.Close()
	}
	for _, dir := range hostDefaults {
		offer(dir, 10)
	}
	roots := make([]string, 0, len(ranks))
	for r := range ranks {
		roots = append(roots, r)
	}
	slices.SortFunc(roots, func(a, b string) int {
		if n := ranks[a] - ranks[b]; n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	var out []string
	for _, r := range roots {
		if ctx.Err() != nil {
			return nil
		}
		if d := hostDir(root, r[1:], false); d != nil {
			d.Close()
			out = append(out, r)
			if len(out) == hostRootLimit {
				break
			}
		}
	}
	return out
}

// 逐层打开，固定父目录。只有 sites-enabled 的文件允许指向本服务 sites-available 的直接子文件。
func hostDir(root *os.Root, dir string, config bool) *os.Root {
	current := root
	for _, name := range strings.Split(dir, "/") {
		next, err := webDirectory(current, name, false)
		if current != root {
			current.Close()
		}
		if err != nil {
			return nil
		}
		if config {
			info, err := next.Stat(".")
			if err != nil || !trustedHostConfig(info) {
				next.Close()
				return nil
			}
		}
		current = next
	}
	return current
}

var hostFileName = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.,-]*$`)
var excludedConfig = regexp.MustCompile(`(?i)(^|[._-])(env|log|passwd|password|htpasswd|credentials?|secret|token|keys?|crt|cer|pem|pfx|certs?|ssl|bak|old|disabled|backup|swp)([._-]|$)`)

func hostConfigName(cfg hostConfig, name string) bool {
	if !hostFileName.MatchString(name) || excludedConfig.MatchString(name) {
		return false
	}
	return strings.HasSuffix(name, ".conf") || cfg.kind == "caddy" && strings.HasSuffix(name, ".caddy") || cfg.dir == "etc/nginx/sites-enabled"
}

func configNames(dir *os.Root, cfg hostConfig, ip string) []string {
	if cfg.name != "" {
		return []string{cfg.name}
	}
	f, err := dir.Open(".")
	if err != nil {
		return nil
	}
	defer f.Close()
	const maxHostDirScan = 2048
	entries, _ := f.ReadDir(maxHostDirScan)
	var names []string
	for _, e := range entries {
		if !e.IsDir() && hostConfigName(cfg, e.Name()) {
			names = append(names, e.Name())
		}
	}
	priority := func(s string) int {
		if strings.Contains(s, ip) {
			return 0
		}
		if strings.Contains(s, "default") {
			return 1
		}
		return 2
	}
	slices.SortFunc(names, func(a, b string) int {
		if n := priority(a) - priority(b); n != 0 {
			return n
		}
		return strings.Compare(a, b)
	})
	if len(names) > hostEntryLimit {
		names = names[:hostEntryLimit]
	}
	return names
}

func readHostConfig(root, dir *os.Root, cfg hostConfig, name string, limit int) string {
	info, err := dir.Lstat(name)
	if err != nil || !trustedHostConfig(info) {
		return ""
	}
	if info.Mode()&os.ModeSymlink != 0 && strings.HasSuffix(cfg.dir, "/sites-enabled") {
		dest, err := dir.Readlink(name)
		if err != nil {
			return ""
		}
		dest = filepath.ToSlash(dest)
		name = path.Base(dest)
		folder := path.Dir(cfg.dir) + "/sites-available"
		if !hostConfigName(cfg, name) || (dest != "/"+folder+"/"+name && dest != "../sites-available/"+name) {
			return ""
		}
		dir = hostDir(root, folder, true)
		if dir == nil {
			return ""
		}
		defer dir.Close()
		info, err = dir.Lstat(name)
	}
	if err != nil || !info.Mode().IsRegular() || !trustedHostConfig(info) || info.Size() <= 0 || info.Size() > int64(limit) {
		return ""
	}
	f, err := dir.Open(name)
	if err != nil {
		return ""
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) || !trustedHostConfig(opened) {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(f, info.Size()))
	if err != nil || int64(len(data)) != info.Size() {
		return ""
	}
	return string(data)
}

var hostSiteName = regexp.MustCompile(`^/[a-zA-Z0-9_][a-zA-Z0-9_.-]*(/[a-zA-Z0-9_][a-zA-Z0-9_.-]*)+$`)

func hostSitePath(dir string) bool {
	if len(dir) > 512 || !hostSiteName.MatchString(dir) || dir != path.Clean(dir) {
		return false
	}
	if slices.Contains(hostDefaults, dir) {
		return true
	}
	for _, base := range []string{"/var/www/", "/www/wwwroot/", "/srv/www/", "/srv/http/", "/srv/sites/", "/srv/web/"} {
		if strings.HasPrefix(dir, base) {
			return true
		}
	}
	return false
}
