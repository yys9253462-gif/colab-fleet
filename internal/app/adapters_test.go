// 本文件验证 app 层核心适配器：显卡优先级展开、四模态与同卡多部署精确端口解析（BUG-V2-08）、多备胎懒建连（BUG-V2-01）及自有 SSH 隧道执行/转发/温度同步（BUG-V2-05 & OPS-P1-01）。
package app

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
	"golang.org/x/crypto/ssh"
)

func TestIncompleteLiveRuntimeNeverConfirmsProviderRelease(t *testing.T) {
	ctx := context.Background()
	bridge := &colabRuntimeBridge{}
	for _, req := range []pool.ReleaseRuntimeRequest{
		{Mode: "live", AccountID: "test-account"},
		{Mode: "live", ColabEndpoint: "test-runtime"},
	} {
		if verified, err := bridge.ReleaseRuntime(ctx, req); verified || err == nil {
			t.Errorf("missing provider identifiers: verified=%v err=%v", verified, err)
		}
		probe, _ := bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{Mode: req.Mode, AccountID: req.AccountID, ColabEndpoint: req.ColabEndpoint})
		if probe.SessionGone || probe.Alive || probe.ErrorMessage == "" {
			t.Errorf("inconclusive probe reported as a provider outcome: %+v", probe)
		}
	}
}

func TestExpandAcceleratorPriority(t *testing.T) {
	cases := []struct {
		name  string
		input []string
		want  []string
	}{
		{
			name:  "单档 G4 黑威尔去重",
			input: []string{"G4-Blackwell-96GB", "G4"},
			want:  []string{"G4"},
		},
		{
			name:  "多档优先级顺延与旧混合写法拆解",
			input: []string{"A100/H100-80GB", "G4-Blackwell-96GB", "A100-40GB", "L4-24GB"},
			want:  []string{"H100", "A100", "G4", "L4"},
		},
		{
			name:  "空优先级默认兜底 G4",
			input: nil,
			want:  []string{"G4"},
		},
	}
	for _, tc := range cases {
		got := racer.AcceleratorPriority(tc.input)
		if !reflect.DeepEqual(got, tc.want) {
			t.Fatalf("用例「%s」不匹配：got=%v want=%v", tc.name, got, tc.want)
		}
	}
}

func TestResolveDeploymentRemotePortAndMultiDeployIsolation(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "app_port_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	bridge := newColabRuntimeBridge(store, nil, nil, nil)
	now := core.UTCNowISO()

	// 1. 空库场景验证四模态精确兜底端口（BUG-V2-08）
	fallbackCases := []struct {
		proto string
		want  int
	}{
		{"openai-image", 8188},
		{"openai-video", 8200},
		{"openai-audio", 8090},
		{"openai-chat", 8000},
		{"", 8000},
	}
	for _, tc := range fallbackCases {
		if got := bridge.resolveDeploymentRemotePort(ctx, "", "node-empty", "https://proxy.example.test", tc.proto); got != tc.want {
			t.Fatalf("协议 %q 兜底端口期望 %d，实际 %d", tc.proto, tc.want, got)
		}
	}

	// 2. 同卡挂两个同协议不同端口部署（验证 service_port 兼容与按 deploymentID/#dep= 精准隔离）
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, gateway_protocol, params_json, logs_json, mode, created_at)
		VALUES
		  ('dep-chat-a', 'qwen', '对话A', 'node-multi', '主力卡', 'running', 'openai-chat', '{"service_port":9101}', '[]', 'live', ?),
		  ('dep-chat-b', 'deepseek', '对话B', 'node-multi', '主力卡', 'loading', 'openai-chat', '{"port":9202}', '[]', 'live', ?)`,
		now, now)
	if err != nil {
		t.Fatalf("写入双部署测试数据失败: %v", err)
	}

	if got := bridge.resolveDeploymentRemotePort(ctx, "dep-chat-a", "node-multi", "", "openai-chat"); got != 9101 {
		t.Fatalf("dep-chat-a 期望解析 service_port=9101，实际 %d", got)
	}
	if got := bridge.resolveDeploymentRemotePort(ctx, "dep-chat-b", "node-multi", "", "openai-chat"); got != 9202 {
		t.Fatalf("dep-chat-b 期望解析 port=9202，实际 %d", got)
	}
	if hint := extractDeploymentHint("https://proxy.example.test/#dep=dep-chat-a"); hint != "dep-chat-a" {
		t.Fatalf("#dep 片段提示提取失败: %q", hint)
	}
	if hint := extractDeploymentHint("https://proxy.example.test/?deployment_id=dep-chat-b"); hint != "dep-chat-b" {
		t.Fatalf("deployment_id 查询参数提取失败: %q", hint)
	}
}

func TestProxyRegionAdapterLazyMultiSlot(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "app_proxy_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-APP-PROXY-MASTER-TEST-ONLY")
	now := core.UTCNowISO()
	subEnc, _ := vault.Encrypt("https://sub.example.test/fake")
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO proxy_subscriptions (id, name, source_type, url_encrypted, enabled, created_at, updated_at)
		VALUES ('sub-app-1', '测试订阅', 'url', ?, 1, ?, ?)`, subEnc, now, now)
	if err != nil {
		t.Fatalf("写入测试订阅失败: %v", err)
	}
	cfgEnc, _ := vault.EncryptJSON(proxycore.NodeConfig{Protocol: "socks", Server: "203.0.113.20", Port: 1080})
	for _, row := range []struct {
		id  string
		lat int
	}{{"pn-a", 45}, {"pn-b", 120}} {
		_, err = store.SQL.ExecContext(ctx, `
			INSERT INTO proxy_nodes (id, subscription_id, name, protocol, region_code, region_label, region_flag, colab_recommended, config_encrypted, enabled, latency_ms, last_test_ok, created_at, updated_at)
			VALUES (?, 'sub-app-1', ?, 'socks', 'US', '美国', '🇺🇸', 1, ?, 1, ?, 1, ?, ?)`,
			row.id, "节点-"+row.id, cfgEnc, row.lat, now, now)
		if err != nil {
			t.Fatalf("写入测试代理节点失败: %v", err)
		}
	}

	adapter := &proxyRegionAdapter{svc: proxies.NewService(store, vault)}
	slots, err := adapter.ResolveRegionSlots(ctx, []string{"US"}, false)
	if err != nil || len(slots) != 1 || len(slots[0].Candidates) != 2 {
		t.Fatalf("多备胎槽位解析异常: slots=%+v err=%v", slots, err)
	}
	for _, c := range slots[0].Candidates {
		if c.Dial != nil || c.OpenDialer == nil {
			t.Fatalf("多备胎槽位必须采用按需懒建连（Dial==nil 且 OpenDialer!=nil），实际 %+v", c)
		}
	}
}

func TestColabRuntimeBridgeDirectSSHExecForwardAndKeepAlive(t *testing.T) {
	ctx := context.Background()
	tmp := t.TempDir()
	store, err := db.Open(ctx, filepath.Join(tmp, "app_ssh_test.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	vault := core.NewVaultWithSecret(tmp, "FAKE-APP-SSH-MASTER-TEST-ONLY")
	tunnels := colab.NewTunnelManager()
	t.Cleanup(func() { tunnels.CloseAll() })

	// 1. 起模拟模型 HTTP 服务
	modelSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"status":"ready","backend":"ssh-gpu"}`)
	}))
	defer modelSrv.Close()
	modelPort := modelSrv.Listener.Addr().(*net.TCPAddr).Port

	// 2. 起本机内存 SSH 测试服务端（支持 exec 与 direct-tcpip 转发）
	sshHost, sshPort := startMiniSSHServerForAppTest(t, "gpuops", "FAKE-APP-SSH-PASS-TEST-ONLY", func(cmd string) (string, int) {
		if strings.Contains(cmd, "nvidia-smi") {
			return "24576, 8192, 55, 62\n__NEXUS_DISK__\nFilesystem 1G-blocks Used Avail Use% Mounted on\n/dev/nvme0n1 500G 120G 380G 24% /\n", 0
		}
		return `{"ok":true,"gpu_temperature_c":61.5}`, 0
	})

	// 3. 在数据库写入自有 SSH 节点（凭据加密）与关联推理部署端口
	encPass, err := vault.Encrypt("FAKE-APP-SSH-PASS-TEST-ONLY")
	if err != nil {
		t.Fatalf("加密口令失败: %v", err)
	}
	now := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			endpoint_url, ssh_host, ssh_port, ssh_user, ssh_auth_type, ssh_credential_encrypted,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-ssh-e2e', '自建4090', '', 'ssh', 'RTX-4090', 24, 0,
			500, 0, 0, 0, 'running',
			'ssh://gpuops@127.0.0.1', ?, ?, 'gpuops', 'password', ?,
			'live', 0, ?, ?, ?
		)`, sshHost, sshPort, encPass, now, now, now)
	if err != nil {
		t.Fatalf("写入 SSH 测试节点失败: %v", err)
	}
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO recipe_deployments (id, recipe_id, recipe_name, node_id, node_name, status, gateway_protocol, params_json, logs_json, mode, created_at)
		VALUES ('dep-ssh-1', 'qwen', '自建模型', 'node-ssh-e2e', '自建4090', 'running', 'openai-chat', ?, '[]', 'live', ?)`,
		`{"service_port":`+strconv.Itoa(modelPort)+`}`, now)
	if err != nil {
		t.Fatalf("写入 SSH 部署记录失败: %v", err)
	}

	tunnels.SetAllowLoopbackSSHForTest(true)
	bridge := newColabRuntimeBridge(store, vault, nil, tunnels)
	var mu sync.Mutex
	var gotTemps []float64
	bridge.SetTemperatureSink(func(_ string, tempC float64) {
		mu.Lock()
		gotTemps = append(gotTemps, tempC)
		mu.Unlock()
	})

	// 4. 验证 ExecNodeCommand 经 SSH 执行并触发温度回调
	stdout, stderr, code, err := bridge.ExecNodeCommand(ctx, "node-ssh-e2e", "probe-health", 5*time.Second)
	if err != nil || code != 0 || !strings.Contains(stdout, `"gpu_temperature_c":61.5`) {
		t.Fatalf("SSH ExecNodeCommand 失败: stdout=%q stderr=%q code=%d err=%v", stdout, stderr, code, err)
	}

	// 5. 验证 ResolveEndpoint 经 SSH 建立本机端口转发并真实穿透访问模拟模型
	localBase, err := bridge.ResolveEndpoint(ctx, "node-ssh-e2e", "ssh://gpuops@127.0.0.1", "openai-chat")
	if err != nil || !strings.HasPrefix(localBase, "http://127.0.0.1:") {
		t.Fatalf("SSH ResolveEndpoint 端口转发失败: url=%q err=%v", localBase, err)
	}
	resp, err := http.Get(localBase + "/health")
	if err != nil {
		t.Fatalf("访问 SSH 转发模型地址失败: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), `"ssh-gpu"`) {
		t.Fatalf("转发访问结果异常: status=%d body=%s", resp.StatusCode, string(body))
	}

	// 6. 验证 PingKeepAlive 真实采集 SSH 显卡与磁盘遥测（含温度）
	kaRes, err := bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{NodeID: "node-ssh-e2e", Mode: "live"})
	if err != nil || !kaRes.Alive || kaRes.Telemetry == nil || kaRes.Telemetry.GPUTemperatureC == nil || *kaRes.Telemetry.GPUTemperatureC != 62 {
		t.Fatalf("SSH PingKeepAlive 遥测采集异常: res=%+v err=%v", kaRes, err)
	}
	mu.Lock()
	tempCount := len(gotTemps)
	mu.Unlock()
	if tempCount != 1 {
		t.Fatalf("配方探针应上报一次温度，心跳采样须等回执确认后再发布，实际回调 %d 次", tempCount)
	}
	poolSvc := pool.NewService(store, vault, nil, nil, core.ModeLive, bridge)
	hb, err := poolSvc.HeartbeatNode(ctx, "node-ssh-e2e", "test")
	if err != nil || !hb.OK || hb.GPUTemperatureC == nil || *hb.GPUTemperatureC != 62 {
		t.Fatalf("节点心跳未保存已确认的 SSH 温度：%v", err)
	}

	// 7. 反向验证：篡改 SSH 口令为错误密文后 PingKeepAlive 必须返回 Alive=false 且携带报错信息
	tunnels.InvalidateNode("node-ssh-e2e")
	badEnc, _ := vault.Encrypt("FAKE-BAD-SSH-PASS-TEST-ONLY")
	_, _ = store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET ssh_credential_encrypted = ? WHERE id = 'node-ssh-e2e'`, badEnc)
	badKA, err := bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{NodeID: "node-ssh-e2e", Mode: "live"})
	if err != nil || badKA.Alive || badKA.ErrorMessage == "" {
		t.Fatalf("错误 SSH 口令应返回 Alive=false 及诊断报错，实际 res=%+v err=%v", badKA, err)
	}

	// 8. 演练模式 96GB 节点心跳不覆盖显存总量，且保留既有 18.4GB 模型显存占用（BUG-V2-P3-03）
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (
			id, name, note, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES (
			'node-sim-g4-96', '演练G4', '', 'colab', 'G4-Blackwell-96GB', 96.0, 18.4,
			195.0, 42.0, 12.0, 12.35, 'running',
			'simulation', 0, ?, ?, ?
		)`, now, now, now)
	if err != nil {
		t.Fatalf("写入 96GB 演练节点失败: %v", err)
	}
	simKA, err := bridge.PingKeepAlive(ctx, pool.KeepAliveRequest{NodeID: "node-sim-g4-96", Mode: "simulation"})
	if err != nil || !simKA.Alive || simKA.Telemetry == nil {
		t.Fatalf("演练心跳调用失败: res=%+v err=%v", simKA, err)
	}
	if simKA.Telemetry.VRAMTotalGB != 96 || simKA.Telemetry.DiskTotalGB != 0 {
		t.Fatalf("演练心跳应沿用节点 96GB 显存并保留磁盘总量，实际 vram=%.2f disk=%.2f", simKA.Telemetry.VRAMTotalGB, simKA.Telemetry.DiskTotalGB)
	}
	if simKA.Telemetry.VRAMUsedGB != 18.4 || simKA.Telemetry.VRAMUsedGB > 96.0 {
		t.Fatalf("演练心跳应保留既有模型显存占用且不超总量，实际 %.2f", simKA.Telemetry.VRAMUsedGB)
	}
}

func startMiniSSHServerForAppTest(t *testing.T, expectUser, expectPass string, onExec func(cmd string) (string, int)) (string, int) {
	t.Helper()
	_, hostPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("生成测试主机密钥失败: %v", err)
	}
	hostSigner, err := ssh.NewSignerFromKey(hostPriv)
	if err != nil {
		t.Fatalf("构造主机签名器失败: %v", err)
	}
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == expectUser && string(pass) == expectPass {
				return &ssh.Permissions{}, nil
			}
			return nil, io.EOF
		},
	}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("监听测试 SSH 失败: %v", err)
	}
	t.Cleanup(func() { _ = ln.Close() })

	go func() {
		for {
			rc, aErr := ln.Accept()
			if aErr != nil {
				return
			}
			go func(raw net.Conn) {
				defer raw.Close()
				sc, chans, reqs, sErr := ssh.NewServerConn(raw, cfg)
				if sErr != nil {
					return
				}
				defer sc.Close()
				go ssh.DiscardRequests(reqs)
				for nc := range chans {
					switch nc.ChannelType() {
					case "session":
						ch, creqs, err := nc.Accept()
						if err != nil {
							continue
						}
						go func() {
							defer ch.Close()
							for req := range creqs {
								if req.Type != "exec" {
									continue
								}
								var p struct{ Command string }
								_ = ssh.Unmarshal(req.Payload, &p)
								_ = req.Reply(true, nil)
								out, code := onExec(p.Command)
								_, _ = io.WriteString(ch, out)
								var b [4]byte
								binary.BigEndian.PutUint32(b[:], uint32(code))
								_, _ = ch.SendRequest("exit-status", false, b[:])
								return
							}
						}()
					case "direct-tcpip":
						var p struct {
							DestAddr   string
							DestPort   uint32
							OriginAddr string
							OriginPort uint32
						}
						_ = ssh.Unmarshal(nc.ExtraData(), &p)
						remote, dErr := net.DialTimeout("tcp", net.JoinHostPort(p.DestAddr, strconv.Itoa(int(p.DestPort))), 2*time.Second)
						if dErr != nil {
							_ = nc.Reject(ssh.ConnectionFailed, dErr.Error())
							continue
						}
						ch, creqs, err := nc.Accept()
						if err != nil {
							_ = remote.Close()
							continue
						}
						go ssh.DiscardRequests(creqs)
						go func() {
							defer ch.Close()
							defer remote.Close()
							var wg sync.WaitGroup
							wg.Add(2)
							go func() { defer wg.Done(); _, _ = io.Copy(ch, remote) }()
							go func() { defer wg.Done(); _, _ = io.Copy(remote, ch) }()
							wg.Wait()
						}()
					default:
						_ = nc.Reject(ssh.UnknownChannelType, "不支持")
					}
				}
			}(rc)
		}
	}()
	tcpAddr := ln.Addr().(*net.TCPAddr)
	return tcpAddr.IP.String(), tcpAddr.Port
}
