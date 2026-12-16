//go:build linux

package ipcert

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestContainerAdminDialerSameAndInvalidPID(t *testing.T) {
	if _, _, ok := containerAdminDialer(0); ok {
		t.Fatal("无效 PID 0 不应通过")
	}
	if _, _, ok := containerAdminDialer(1); ok {
		t.Fatal("PID 1 不应作为容器网络命名空间目标")
	}
	dial, same, ok := containerAdminDialer(os.Getpid())
	if !ok || !same || dial != nil {
		t.Fatalf("当前进程网络命名空间应识别为同命名空间：ok=%v same=%v dial=%v", ok, same, dial != nil)
	}
}

func TestContainerAdminLiveDockerCaddy(t *testing.T) {
	pidRaw := os.Getenv("COLAB_TEST_CADDY_PID")
	httpAddr := os.Getenv("COLAB_TEST_CADDY_HTTP_ADDR")
	if pidRaw == "" || httpAddr == "" {
		t.Skip("未设置 COLAB_TEST_CADDY_PID 与 COLAB_TEST_CADDY_HTTP_ADDR，跳过真容器命名空间联调")
	}
	pid, err := strconv.Atoi(pidRaw)
	if err != nil || pid <= 1 {
		t.Fatalf("无效容器 PID：%q", pidRaw)
	}
	dial, same, ok := containerAdminDialer(pid)
	if !ok || same || dial == nil {
		t.Fatalf("期望拿到跨命名空间容器拨号器：ok=%v same=%v dial=%v", ok, same, dial != nil)
	}
	target := caddyTarget{
		label:     "真实 Docker Caddy 容器",
		httpPort:  "80",
		adminBase: "http://" + caddyAdminAddr,
		dial:      dial,
	}
	readConfig := func() string {
		t.Helper()
		req, _ := http.NewRequestWithContext(t.Context(), http.MethodGet, target.adminURL("/config/"), nil)
		resp, err := target.httpClient(3 * time.Second).Do(req)
		if err != nil {
			t.Fatalf("经 setns 读取容器内 Caddy 配置失败：%v", err)
		}
		defer resp.Body.Close()
		raw, _ := io.ReadAll(resp.Body)
		return string(raw)
	}
	before := readConfig()
	sites := []localSite{{httpAddr: httpAddr}}
	bridge, err := discoverCaddyWithTargets(t.Context(), testIP, []caddyTarget{target}, sites)
	if err != nil {
		t.Fatalf("真容器 Caddy 自动发现与预检失败：%v", err)
	}
	cleanup, err := bridge.present(t.Context(), testIP, "live-docker-tok-123456", "live-docker-proof-xyz")
	if err != nil {
		t.Fatalf("真容器 Caddy 注入正式挑战失败：%v", err)
	}
	if !bridge.site.serves(t.Context(), testIP, "live-docker-tok-123456", "live-docker-proof-xyz") {
		cleanup()
		t.Fatal("经容器 80 映射端口未能读回注入的挑战内容")
	}
	cleanup()
	after := readConfig()
	if before != after {
		t.Fatalf("真容器撤回后配置与原配置不一致：\nbefore=%s\nafter=%s", before, after)
	}
	if _, err := dial(context.Background(), "tcp4", "127.0.0.1:9999"); err == nil {
		t.Fatal("容器拨号器不应允许连接非 Caddy 管理端口")
	}
}

// TestOpenVerifiedNetNSDetectsPIDReuse 验证 P2-2：
// 当目标路径对应的底层文件对象变化（模拟容器重启且 PID 被复用指向新命名空间）时，
// openVerifiedNetNS 必须依据 os.SameFile 立即拒绝切入并返回明确错误。
func TestOpenVerifiedNetNSDetectsPIDReuse(t *testing.T) {
	dir := t.TempDir()
	pathA := filepath.Join(dir, "ns_target")
	pathB := filepath.Join(dir, "ns_reused")
	if err := os.WriteFile(pathA, []byte("ns-a"), 0o600); err != nil {
		t.Fatalf("创建初始命名空间模拟文件失败：%v", err)
	}
	if err := os.WriteFile(pathB, []byte("ns-b"), 0o600); err != nil {
		t.Fatalf("创建复用命名空间模拟文件失败：%v", err)
	}
	expectedInfo, err := os.Stat(pathA)
	if err != nil {
		t.Fatalf("读取初始文件元信息失败：%v", err)
	}

	// 同一文件对象必须校验通过。
	f, err := openVerifiedNetNS(pathA, expectedInfo)
	if err != nil {
		t.Fatalf("同一命名空间对象应校验通过：%v", err)
	}
	_ = f.Close()

	// 替换为不同 inode 文件，模拟进程号复用指向其他命名空间。
	if err := os.Rename(pathB, pathA); err != nil {
		t.Fatalf("替换模拟命名空间路径失败：%v", err)
	}
	f2, err := openVerifiedNetNS(pathA, expectedInfo)
	if err == nil {
		_ = f2.Close()
		t.Fatal("命名空间对象变化后必须拒绝切入，实际却放行")
	}
	if !strings.Contains(err.Error(), "已变化") {
		t.Fatalf("期望返回命名空间身份变化报错，实际：%v", err)
	}
}
