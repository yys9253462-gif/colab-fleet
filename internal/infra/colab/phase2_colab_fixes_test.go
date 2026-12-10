// 本文件验证阶段二原生 Colab 命令行与隧道加固：默认代理注入与非法值拦截、握手诊断末行脱敏透传以及 HasAliveTunnel 只读检测。
package colab

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestPhase2CLIProfileDefaultProxyAndHandshakeDiagnostics(t *testing.T) {
	tmp := t.TempDir()
	fakeBin := filepath.Join(tmp, "colab-fake")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\n"), 0700); err != nil {
		t.Fatalf("创建假可执行文件失败: %v", err)
	}
	homeDir := filepath.Join(tmp, "profile")
	if err := os.MkdirAll(homeDir, 0700); err != nil {
		t.Fatalf("创建配置目录失败: %v", err)
	}

	profile, err := NewCLIProfile(fakeBin, homeDir)
	if err != nil {
		t.Fatalf("初始化 CLIProfile 失败: %v", err)
	}

	// 1. 合法代理地址注入至子进程环境变量
	proxyAddr := "http://user:FAKE-PASS-TEST-ONLY@198.51.100.10:8080"
	profile.SetDefaultProxy(proxyAddr)
	cmd := profile.command(context.Background(), "whoami")
	if !slices.Contains(cmd.Env, "HTTPS_PROXY="+proxyAddr) || !slices.Contains(cmd.Env, "HTTP_PROXY="+proxyAddr) {
		t.Fatalf("SetDefaultProxy 未正确注入子进程代理环境: env=%v", cmd.Env)
	}

	// 2. 反向验证：非法协议或含换行空白的代理字符串必须被静默忽略，不覆盖已有配置
	profile.SetDefaultProxy("ftp://198.51.100.10:21")
	profile.SetDefaultProxy("http://198.51.100.10:8080\nEVIL=1")
	if profile.defaultProxy != proxyAddr {
		t.Fatalf("非法代理字符串不应覆盖合法默认代理，实际=%q", profile.defaultProxy)
	}

	// 3. 单次多区域代理桥显式传入时应优先于 defaultProxy（不重复注入 defaultProxy）
	cmdOverride := profile.commandWithEnv(context.Background(), []string{"HTTPS_PROXY=http://127.0.0.1:19999"}, "whoami")
	if slices.Contains(cmdOverride.Env, "HTTPS_PROXY="+proxyAddr) {
		t.Fatal("单次多区域代理覆盖时不应混入账号默认代理")
	}

	// 4. 隧道握手诊断透传脱敏末行真实错误（同时剥除敏感令牌）
	diag := &cliDiagnostic{}
	_, _ = diag.Write([]byte("Traceback (most recent call last):\n"))
	_, _ = diag.Write([]byte("ConnectionError: proxy 407 Bearer FAKE-SECRET-TOKEN-9999 failed\n"))
	hErr := diag.handshakeError()
	if hErr == nil || !strings.Contains(hErr.Error(), "proxy 407") {
		t.Fatalf("握手诊断未透传末行真实错因: %v", hErr)
	}
	if strings.Contains(hErr.Error(), "FAKE-SECRET-TOKEN-9999") {
		t.Fatalf("握手诊断未脱敏敏感令牌: %v", hErr)
	}

	// 5. HasAliveTunnel 对空管理器或未知节点安全返回 false
	tm := NewTunnelManager()
	if tm.HasAliveTunnel("node-not-found") {
		t.Fatal("未知节点 HasAliveTunnel 必须返回 false")
	}

	// 6. 第 1 轮内存止漏验证：大量节点触发 InvalidateNode 或 acquireNodeLock 释放后，nodeLocks 必须自动回收归 0。
	for i := 0; i < 30; i++ {
		id := "node-leak-" + string(rune('a'+(i%26))) + string(rune('0'+(i/26)))
		tm.InvalidateNode(id)
	}
	if got := tm.NodeLockCount(); got != 0 {
		t.Fatalf("离线/释放节点的 nodeLocks 未自动清理存在内存慢漏，期望 0 实际 %d", got)
	}
}
