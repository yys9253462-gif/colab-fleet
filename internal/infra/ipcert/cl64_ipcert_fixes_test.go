// 本文件为 CL64 IP 证书基础设施增量补修回归测试，覆盖 B09-06、B09-07 与 B09-08。
package ipcert

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCL64B0906CaddyTargetMutexRandomIDsAndNoUnprotectedRoutesDelete(t *testing.T) {
	fc := newFakeCaddy(t, map[string]*fakeCaddyServer{
		"srv0": {Listen: []string{":80"}},
	})
	target := caddyTarget{label: "共享测试 Caddy", httpPort: "80", adminBase: fc.admin.URL}

	// 1. 首次挂载应生成带随机后缀的独立 @id，并持有跨账号目录的共享 Caddy 目标互斥锁。
	cleanup1, err := target.inject(t.Context(), testIP, "tok-cl64-1", "proof-cl64-1")
	if err != nil {
		t.Fatalf("首次挂载失败：%v", err)
	}
	fc.mu.Lock()
	if len(fc.servers["srv0"].Routes) != 1 {
		fc.mu.Unlock()
		t.Fatalf("期望挂入 1 条临时路由，实际 %d", len(fc.servers["srv0"].Routes))
	}
	firstID := fc.servers["srv0"].Routes[0].ID
	fc.mu.Unlock()
	if !strings.HasPrefix(firstID, caddyTempRouteID+"_") || len(firstID) <= len(caddyTempRouteID)+4 {
		t.Fatalf("B09-06 临时路由必须带随机后缀以防固定 @id 冲突，实际 id=%q", firstID)
	}

	// 2. 在未撤回期间，即使绕过单账号目录锁，直接对同一共享 Caddy 并发调用 inject 必须立即被跨目录目标锁互斥拦截。
	if cleanup2, err2 := target.inject(t.Context(), testIP, "tok-cl64-2", "proof-cl64-2"); err2 == nil {
		cleanup2()
		cleanup1()
		t.Fatal("B09-06 并发共享同一 Caddy 目标地址时必须互斥拒绝，防止抹除在途验证路由")
	}

	// 3. 撤回后释放互斥锁且仅删除本次随机 @id，不发出 DELETE .../routes；再次挂载生成全新随机后缀。
	cleanup1()
	cleanup3, err := target.inject(t.Context(), testIP, "tok-cl64-3", "proof-cl64-3")
	if err != nil {
		t.Fatalf("释放互斥锁后重新挂载失败：%v", err)
	}
	fc.mu.Lock()
	secondID := fc.servers["srv0"].Routes[0].ID
	delCalls := append([]string(nil), fc.deleteCalls...)
	fc.mu.Unlock()
	cleanup3()

	if secondID == firstID {
		t.Fatalf("B09-06 两次挂载生成的随机路由标识不得相同：%q", secondID)
	}
	for _, dc := range delCalls {
		if strings.HasSuffix(dc, "/routes") {
			t.Fatalf("B09-06 严禁发出无保护的 DELETE .../routes，实际：%v", delCalls)
		}
	}
}

func TestCL64B0907DiagnoseSkipsNon443RedirectAndOuterTimeout(t *testing.T) {
	// 1. 80 端口跳转到 https://<ip>:8443/ 时不得误探测 443 并给出 443 防火墙报错。
	srv80 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "https://"+testIP+":8443"+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer srv80.Close()

	// 指向一个必然拒绝连接的本地端口充当 httpsAddr，若误探测 443 则必然命中“443 端口拒绝连接”。
	sites := []localSite{{httpAddr: srv80.Listener.Addr().String(), httpsAddr: "127.0.0.1:1"}}
	msg := probePort80Symptom(t.Context(), testIP, sites)
	if strings.Contains(msg, "443 端口") {
		t.Fatalf("B09-07 跳转至非 443 端口(:8443)时不应误测 443，实际诊断：%q", msg)
	}
	if !strings.Contains(msg, ":8443") {
		t.Fatalf("B09-07 诊断文案应体现真实跳转目标 :8443，实际：%q", msg)
	}

	// 2. 跳转至标准 443 但外层上下文已取消时，不得误诊为“443 端口连接或握手超时”或“443 端口拒绝连接”。
	ctx2, cancel2 := context.WithCancel(t.Context())
	srv80Cancel := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cancel2()
		http.Redirect(w, r, "https://"+testIP+r.URL.Path, http.StatusMovedPermanently)
	}))
	defer srv80Cancel.Close()
	msgOuter := probePort80Symptom(ctx2, testIP, []localSite{{httpAddr: srv80Cancel.Listener.Addr().String(), httpsAddr: "127.0.0.1:1"}})
	if strings.Contains(msgOuter, "443 端口连接或握手超时") || strings.Contains(msgOuter, "443 端口拒绝连接") {
		t.Fatalf("B09-07 外层上下文取消或超时时不得误诊 443 端口故障，实际：%q", msgOuter)
	}
}

func TestCL64B0908PublishAccountLeavesSingleHardLink(t *testing.T) {
	dir := t.TempDir()
	if err := os.Chmod(dir, 0700); err != nil {
		t.Fatal(err)
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()

	const stage = "account.stage.tmp"
	f, err := root.OpenFile(stage, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		t.Fatal(err)
	}
	_, _ = f.WriteString("test-key-material")
	_ = f.Close()

	if err := publishAccount(root, stage); err != nil {
		t.Fatalf("publishAccount 失败：%v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, stage)); !os.IsNotExist(err) {
		t.Fatalf("B09-08 publishAccount 完成后暂存名 %s 应已立即摘除，err=%v", stage, err)
	}
	info, err := os.Lstat(filepath.Join(dir, accountFile))
	if err != nil {
		t.Fatalf("读取发布后账号文件失败：%v", err)
	}
	if !privateAccountPath(filepath.Join(dir, accountFile), info) {
		t.Fatalf("B09-08 发布后账号文件必须满足 privateAccountPath（含 Nlink==1）")
	}
}
