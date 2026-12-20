package ipcert

import (
	"context"
	"encoding/json"
	"io"
	"net/netip"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
)

const (
	dockerInspectFormat = `{"name":{{json .Name}},"pid":{{json .State.Pid}},"ports":{{json .NetworkSettings.Ports}},"networks":{{json .NetworkSettings.Networks}},"mounts":{{json .Mounts}}}`
	maxDockerOutput     = 64 << 10
	maxContainers       = 8
	maxContainerRoots   = 6
)

var containerID = regexp.MustCompile(`^[a-f0-9]{64}$`)

type dockerMetadata struct {
	Name     string
	PID      int
	Ports    map[string][]struct{ HostIP, HostPort string }
	Networks map[string]struct{ Gateway string }
	Mounts   []struct{ Type, Source, Destination string }
}

type dockerContainerInfo struct {
	Name          string
	PID           int
	ContainerPort string
	Gateways      []string
}

func (c dockerContainerInfo) displayName() string {
	name := strings.TrimPrefix(strings.TrimSpace(c.Name), "/")
	if name == "" {
		return "未知容器"
	}
	return name
}

type dockerQuery func(context.Context, ...string) ([]byte, error)

// Docker 纯转发时没有监听进程，直接 bind 成功也不能证明 ACME 请求能到达。
type dockerPublication struct {
	http, https bool
	roots       []string
	httpTargets []dockerContainerInfo
}

// 将配置定位到空的进程目录，不加载用户自己的 Docker 上下文或认证配置。
// 只使用内建只读命令，端口号按宿主机一侧筛选，允许 80 -> 8080 等非同号映射。
func (d *dockerPublication) discoverContainers(ctx context.Context, ip string, run dockerQuery, usable func(string) bool) []string {
	addr, err := netip.ParseAddr(ip)
	if err != nil || !addr.Is4() || !addr.IsGlobalUnicast() || addr.IsPrivate() || ctx.Err() != nil {
		return nil
	}
	parentCtx := ctx
	ctx, cancel := context.WithTimeout(parentCtx, 3*time.Second)
	defer cancel()
	prefix := []string{"--config", "/proc/self", "--host", "unix:///run/docker.sock", "container"}
	list, err := run(ctx, append(prefix, "ls", "--no-trunc", "--format", "{{.ID}} {{.Ports}}")...)
	if err != nil || len(list) > maxDockerOutput || ctx.Err() != nil {
		return nil
	}
	var ids []string
	for line := range strings.SplitSeq(string(list), "\n") {
		id, ports, ok := strings.Cut(strings.TrimSpace(line), " ")
		if !ok || !containerID.MatchString(id) || slices.Contains(ids, id) {
			continue
		}
		for part := range strings.SplitSeq(ports, ",") {
			host, target, mapped := strings.Cut(strings.TrimSpace(part), "->")
			if !mapped || !dockerTCPPort(target) {
				continue
			}
			switch host {
			case "0.0.0.0:80", "[::]:80", ip + ":80":
				d.http = true
				if len(ids) < maxContainers && !slices.Contains(ids, id) {
					ids = append(ids, id)
				}
			case "0.0.0.0:443", "[::]:443", ip + ":443":
				d.https = true
			}
		}
	}
	if len(ids) == 0 {
		return nil
	}
	// 复查端口，避免扫描过程中容器重建或映射变化。禁止读取容器的环境、配置或日志。
	// 若批量 inspect 因某个短命容器刚好退出导致整体报错或截断，且存在多个候选容器时自动降级逐容器容错，
	// 并为降级分支分配独立 6 秒预算（继承外层取消），防止 3 秒总预算吃紧导致漏检其余健康容器。
	args := append(prefix, "inspect", "--format", dockerInspectFormat)
	infos, ok := decodeDockerInspectBatch(ctx, run, args, ids)
	if !ok {
		if len(ids) <= 1 || parentCtx.Err() != nil {
			return nil
		}
		fallbackCtx, fallbackCancel := context.WithTimeout(parentCtx, 6*time.Second)
		defer fallbackCancel()
		for _, singleID := range ids {
			if fallbackCtx.Err() != nil {
				return nil
			}
			single, singleOK := decodeDockerInspectBatch(fallbackCtx, run, args, []string{singleID})
			if singleOK && len(single) == 1 {
				infos = append(infos, single[0])
			}
		}
		if len(infos) == 0 {
			return nil
		}
	}
	var result []string
	for _, info := range infos {
		targetPort := info.httpTargetPort(ip)
		if targetPort == "" {
			continue
		}
		var gateways []string
		for _, netMeta := range info.Networks {
			gw, gwErr := netip.ParseAddr(strings.TrimSpace(netMeta.Gateway))
			if gwErr == nil && gw.Is4() && (gw.IsPrivate() || gw.IsLinkLocalUnicast()) {
				g := gw.String()
				if !slices.Contains(gateways, g) {
					gateways = append(gateways, g)
				}
			}
		}
		slices.Sort(gateways)
		d.httpTargets = append(d.httpTargets, dockerContainerInfo{
			Name:          strings.TrimPrefix(strings.TrimSpace(info.Name), "/"),
			PID:           info.PID,
			ContainerPort: targetPort,
			Gateways:      gateways,
		})
		for _, mount := range info.Mounts {
			if ctx.Err() != nil {
				return nil
			}
			if mount.Type != "bind" {
				continue
			}
			// 容器侧挂载为只读也可验证，文件由宿主机在已核实的目录创建。
			root := mount.Source
			switch mount.Destination {
			case "/usr/share/nginx/html", "/usr/share/caddy", "/usr/local/apache2/htdocs", "/var/www/html", "/var/www/localhost/htdocs", "/www/wwwroot/default", "/srv/www", "/var/www/acme", "/var/www/acme-challenge":
			case "/www/wwwroot":
				root += "/default"
			case "/var/www":
				root += "/html"
			default:
				continue
			}
			if safeBindRoot(root) && !slices.Contains(result, root) && usable(root) {
				result = append(result, root)
				if len(result) == maxContainerRoots {
					return result
				}
			}
		}
	}
	return result
}

func decodeDockerInspectBatch(ctx context.Context, run dockerQuery, baseArgs []string, ids []string) ([]dockerMetadata, bool) {
	if len(ids) == 0 || ctx.Err() != nil {
		return nil, false
	}
	cmdArgs := make([]string, 0, len(baseArgs)+len(ids))
	cmdArgs = append(cmdArgs, baseArgs...)
	cmdArgs = append(cmdArgs, ids...)
	raw, err := run(ctx, cmdArgs...)
	if err != nil || len(raw) > maxDockerOutput || ctx.Err() != nil {
		return nil, false
	}
	infos := make([]dockerMetadata, 0, len(ids))
	dec := json.NewDecoder(strings.NewReader(string(raw)))
	for range ids {
		var info dockerMetadata
		if dec.Decode(&info) != nil {
			return nil, false
		}
		infos = append(infos, info)
	}
	return infos, true
}

func (d dockerMetadata) servesHTTP(ip string) bool {
	return d.httpTargetPort(ip) != ""
}

func (d dockerMetadata) httpTargetPort(ip string) string {
	ports := make([]string, 0, len(d.Ports))
	for port := range d.Ports {
		ports = append(ports, port)
	}
	slices.Sort(ports)
	for _, port := range ports {
		if !dockerTCPPort(port) {
			continue
		}
		for _, b := range d.Ports[port] {
			if b.HostPort == "80" && (b.HostIP == "0.0.0.0" || b.HostIP == "::" || b.HostIP == ip) {
				target, _ := strings.CutSuffix(port, "/tcp")
				return target
			}
		}
	}
	return ""
}

func dockerTCPPort(port string) bool {
	number, ok := strings.CutSuffix(port, "/tcp")
	v, err := strconv.ParseUint(number, 10, 16)
	return ok && err == nil && v > 0
}

// 自动候选比管理员显式输入网站目录更严格，拒绝宽泛根目录和常见私有数据目录。
func safeBindRoot(dir string) bool {
	// 续期服务启用 PrivateTmp，人工签发时也不能选用它看不到的临时挂载目录。
	if strings.HasPrefix(dir, "/tmp/") || strings.HasPrefix(dir, "/var/tmp/") {
		return false
	}
	if !path.IsAbs(dir) || path.Clean(dir) != dir || len(dir) > 4096 || strings.Contains(dir, "\\") || strings.IndexFunc(dir, unicode.IsControl) >= 0 {
		return false
	}
	parts := strings.Split(dir[1:], "/")
	if len(parts) < 2 || len(parts) > 32 || parts[0] == "home" && len(parts) < 3 {
		return false
	}
	for _, part := range parts {
		if strings.HasPrefix(part, ".") {
			return false
		}
		switch strings.ToLower(part) {
		case "etc", "bin", "sbin", "dev", "proc", "sys", "run", "root", "config", "conf", "conf.d", "secrets", "certs", "letsencrypt", "backups", "backup", "database", "logs", "log", "vault", "_data", "colab-nexus-v2", "ssl", "keys", "private", "volumes":
			return false
		}
	}
	switch strings.ToLower(path.Base(dir)) {
	case "data", "lib", "docker", "config.d", "tmp", "cache":
		return false
	}
	return true
}

const (
	maxDockerListScanBytes = 4 << 20 // 流式过滤 container ls 最多扫描 4 MiB，打破大量无关容器撑爆 64 KiB 盲区
	maxDockerListLineBytes = 8 << 10
)

type dockerOutput []byte

func (b *dockerOutput) Write(p []byte) (int, error) {
	if len(p) > maxDockerOutput-len(*b) {
		return 0, io.ErrShortBuffer
	}
	*b = append(*b, p...)
	return len(p), nil
}

// dockerListFilter 对 `docker container ls` 标准输出做流式逐行过滤，
// 仅保留映射了 80 或 443 端口的容器行，彻底消除百余容器宿主机触发 64 KiB 截断失明。
type dockerListFilter struct {
	scanned int
	lineBuf []byte
	matched dockerOutput
	dropRow bool
}

func (f *dockerListFilter) Write(p []byte) (int, error) {
	if f.scanned+len(p) > maxDockerListScanBytes {
		return 0, io.ErrShortBuffer
	}
	f.scanned += len(p)
	for _, b := range p {
		if b == '\n' {
			if err := f.flushLine(); err != nil {
				return 0, err
			}
			continue
		}
		if f.dropRow {
			continue
		}
		if len(f.lineBuf) >= maxDockerListLineBytes {
			f.lineBuf = f.lineBuf[:0]
			f.dropRow = true
			continue
		}
		f.lineBuf = append(f.lineBuf, b)
	}
	return len(p), nil
}

func (f *dockerListFilter) flushLine() error {
	if f.dropRow {
		f.dropRow = false
		f.lineBuf = f.lineBuf[:0]
		return nil
	}
	if len(f.lineBuf) == 0 {
		return nil
	}
	line := string(f.lineBuf)
	f.lineBuf = f.lineBuf[:0]
	if strings.Contains(line, ":80->") || strings.Contains(line, ":443->") {
		if _, err := f.matched.Write([]byte(line + "\n")); err != nil {
			return err
		}
	}
	return nil
}

func (f *dockerListFilter) bytes() ([]byte, error) {
	if err := f.flushLine(); err != nil {
		return nil, err
	}
	return f.matched, nil
}
