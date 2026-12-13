package ipcert

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
)

func TestDiscoverContainerStaticBinds(t *testing.T) {
	id := strings.Repeat("a", 64)
	other := strings.Repeat("b", 64)
	got := new(dockerPublication).discoverContainers(t.Context(), testIP, func(ctx context.Context, args ...string) ([]byte, error) {
		if _, ok := ctx.Deadline(); !ok {
			t.Fatal("命令缺少超时")
		}
		prefix := []string{"--config", "/proc/self", "--host", "unix:///run/docker.sock", "container"}
		if len(args) < 6 || !reflect.DeepEqual(args[:5], prefix) {
			t.Fatalf("没有固定本机 Docker 入口：%v", args)
		}
		switch args[5] {
		case "ls":
			if !reflect.DeepEqual(args[6:], []string{"--no-trunc", "--format", "{{.ID}} {{.Ports}}"}) {
				t.Fatalf("列表不应读取其他数据：%v", args)
			}
			return []byte(id + " 443/tcp, 0.0.0.0:80->8080/tcp, [::]:80->8080/tcp\n" +
				other + " 127.0.0.1:80->80/tcp, 0.0.0.0:8080->80/tcp\n" +
				other + " 0.0.0.0:80->80/udp, 93.184.216.36:80->8080/tcp\n" +
				other + " 80/tcp\n" +
				"-H 0.0.0.0:80->80/tcp\n"), nil
		case "inspect":
			if !reflect.DeepEqual(args[6:], []string{"--format", dockerInspectFormat, id}) || strings.Contains(args[7], "Config") || !strings.Contains(args[7], ".NetworkSettings.Ports") || !strings.Contains(args[7], ".Mounts") {
				t.Fatalf("只能核对已发布的指定容器及允许元数据：%v", args)
			}
			return []byte(`{"ports":{"8080/tcp":[{"HostIp":"0.0.0.0","HostPort":"80"}]},"mounts":[
    {"Type":"bind","Source":"/opt/site/html","Destination":"/usr/share/nginx/html","RW":false},
    {"Type":"bind","Source":"/srv/static","Destination":"/usr/share/caddy","RW":true},
    {"Type":"bind","Source":"/www/wwwroot/default","Destination":"/www/wwwroot/default","RW":false},
    {"Type":"bind","Source":"/data/website","Destination":"/config"},
    {"Type":"bind","Source":"/etc","Destination":"/var/www/html"},
    {"Type":"bind","Source":"/root","Destination":"/var/www/html"},
    {"Type":"bind","Source":"/opt/shared/data","Destination":"/var/www/html"},
    {"Type":"volume","Source":"/var/lib/docker/volumes/foo/_data","Destination":"/usr/share/nginx/html"},
    {"Type":"bind","Source":"/srv/ignored","Destination":"/var/www/html/../html"},
    {"Type":"bind","Source":"/srv/links/www","Destination":"/usr/local/apache2/htdocs"}
   ]}`), nil
		default:
			t.Fatalf("不应执行其他命令：%v", args)
		}
		return nil, nil
	}, func(dir string) bool { return dir != "/srv/links/www" })
	if !reflect.DeepEqual(got, []string{"/opt/site/html", "/srv/static", "/www/wwwroot/default"}) {
		t.Fatalf("静态根候选不符：%v", got)
	}
}

func TestDiscoverContainerVerifiesCurrentPort(t *testing.T) {
	id := strings.Repeat("c", 64)
	for _, tc := range []struct {
		name, list, port, addr, protocol string
		ok                               bool
	}{
		{"公网地址", testIP + ":80->8080/tcp", "80", testIP, "tcp", true},
		{"映射已变更", "0.0.0.0:80->80/tcp", "8080", "0.0.0.0", "tcp", false},
		{"回环", "0.0.0.0:80->80/tcp", "80", "127.0.0.1", "tcp", false},
		{"其他公网地址", "0.0.0.0:80->80/tcp", "80", "1.1.1.1", "tcp", false},
		{"仅UDP", "0.0.0.0:80->80/tcp", "80", "0.0.0.0", "udp", false},
		{"无映射", "80/tcp", "80", "0.0.0.0", "tcp", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := new(dockerPublication).discoverContainers(t.Context(), testIP, func(ctx context.Context, args ...string) ([]byte, error) {
				if args[5] == "ls" {
					return []byte(id + " " + tc.list + "\n"), nil
				}
				return []byte(`{"ports":{"8080/` + tc.protocol + `":[{"HostIp":"` + tc.addr + `","HostPort":"` + tc.port + `"}]},"mounts":[{"Type":"bind","Source":"/srv/current/html","Destination":"/var/www/html"}]}`), nil
			}, func(string) bool { return true })
			if (len(got) == 1) != tc.ok {
				t.Fatalf("端口复核不符：%v", got)
			}
		})
	}
}

func TestDiscoverContainerBoundedFailure(t *testing.T) {
	for _, fail := range []string{"cancel", "missing", "bad-json", "oversize", "too-many"} {
		t.Run(fail, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if fail == "cancel" {
				cancel()
			}
			calls := 0
			got := new(dockerPublication).discoverContainers(ctx, testIP, func(ctx context.Context, args ...string) ([]byte, error) {
				calls++
				if fail == "missing" {
					return nil, errors.New("不可用")
				}
				if args[5] == "ls" {
					if fail == "oversize" {
						return make([]byte, 1<<20), nil
					}
					id := strings.Repeat("a", 64)
					return []byte(strings.Repeat(id+" 0.0.0.0:80->80/tcp\n", 50)), nil
				}
				return []byte("{"), nil
			}, func(string) bool { return true })
			if len(got) != 0 || calls > 2 || fail == "cancel" && calls > 0 {
				t.Fatalf("异常时不应发现目录或无限调用，得到 %v、调用 %d 次", got, calls)
			}
		})
	}
}

func TestDiscoverContainerLimitsAndValidation(t *testing.T) {
	var output dockerOutput
	if n, err := output.Write(make([]byte, maxDockerOutput)); err != nil || n != maxDockerOutput {
		t.Fatal("合法大小的输出被拒绝")
	}
	if n, err := output.Write([]byte{1}); err == nil || n != 0 || len(output) != maxDockerOutput {
		t.Fatal("输出超过上限")
	}
	got := new(dockerPublication).discoverContainers(t.Context(), testIP, func(ctx context.Context, args ...string) ([]byte, error) {
		if args[5] == "ls" {
			var b strings.Builder
			for i := 0; i < 30; i++ {
				fmt.Fprintf(&b, "%064x 0.0.0.0:80->80/tcp\n", i)
			}
			return []byte(b.String()), nil
		}
		if len(args) != 8+maxContainers {
			t.Fatalf("最多检查 %d 个容器", maxContainers)
		}
		var b strings.Builder
		for idx := 0; idx < maxContainers; idx++ {
			fmt.Fprintf(&b, `{"ports":{"80/tcp":[{"HostIp":"0.0.0.0","HostPort":"80"}]},"mounts":[{"Type":"bind","Source":"/srv/%d/html","Destination":"/var/www/html"}]}`, idx)
		}
		return []byte(b.String()), nil
	}, func(string) bool { return true })
	if len(got) != maxContainerRoots {
		t.Fatalf("候选数量超限或丢失，实际 %d", len(got))
	}
	for _, dir := range []string{"/", "/var/lib/docker/volumes/test", "/opt/colab-nexus-v2/raw", "/opt/containers/secrets/private", "/srv/ssl/private", "/home/user", "/srv/website/.env", "/tmp/fake\x1b[0m", "/tmp/site", "/var/tmp/site", "/srv/site/../other", "/etc/nginx", "/data/app/config"} {
		if safeBindRoot(dir) {
			t.Errorf("不应自动选择该位置 %q", dir)
		}
	}
}
