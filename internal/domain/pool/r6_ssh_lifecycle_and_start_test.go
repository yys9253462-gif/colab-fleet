// 本文件验证第 6 轮自有 SSH 节点生命周期全闭环：
// 1）编辑 SSH 参数/凭据同步刷新 endpoint_url 并失效隧道；停用与删除节点均触发隧道防泄漏失效；
// 2）严格拦截云元数据、回环、混淆 IP、命令注入、非法显存及乱码/加密私钥；
// 3）实机模式初检不可达落库 stopped、失联心跳如实返回 alive=false、POST /api/pool/nodes/{id}/start 探活重新启用与幂等。
package pool

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"golang.org/x/crypto/ssh"
)

func TestR6SSHLifecycleTunnelInvalidationSecurityProbeAliveFalseAndStart(t *testing.T) {
	env := newPoolTestEnv(t)
	ctx := context.Background()

	var invMu sync.Mutex
	var invalidated []string
	env.svc.SetOnNodeInvalidated(func(nodeID string) {
		invMu.Lock()
		invalidated = append(invalidated, nodeID)
		invMu.Unlock()
	})
	popInvalidated := func() []string {
		invMu.Lock()
		defer invMu.Unlock()
		cp := make([]string, len(invalidated))
		copy(cp, invalidated)
		invalidated = nil
		return cp
	}

	// 1. 反向拦截：元数据/回环/注入主机与用户名、非法显存、乱码与加密私钥必须全部返回 HTTP 400
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	encBlock, err := ssh.MarshalPrivateKeyWithPassphrase(priv, "", []byte("FAKE-PASS-TEST"))
	if err != nil {
		t.Fatal(err)
	}
	encPEM := string(pem.EncodeToMemory(encBlock))

	badPayloads := []struct {
		label   string
		payload map[string]any
		wantSub string
	}{
		{"云元数据169", map[string]any{"name": "坏机", "gpu_type": "RTX-4090", "vram_total_gb": 24, "ssh_host": "169.254.169.254", "ssh_port": 22, "ssh_user": "root", "ssh_auth_type": "password", "ssh_credential": "FAKE-P"}, "安全拦截"},
		{"本机回环127", map[string]any{"name": "坏机", "gpu_type": "RTX-4090", "vram_total_gb": 24, "ssh_host": "127.0.0.1", "ssh_port": 22, "ssh_user": "root", "ssh_auth_type": "password", "ssh_credential": "FAKE-P"}, "回环"},
		{"混淆回环0x7f", map[string]any{"name": "坏机", "gpu_type": "RTX-4090", "vram_total_gb": 24, "ssh_host": "0x7f000001", "ssh_port": 22, "ssh_user": "root", "ssh_auth_type": "password", "ssh_credential": "FAKE-P"}, "回环"},
		{"主机分号注入", map[string]any{"name": "坏机", "gpu_type": "RTX-4090", "vram_total_gb": 24, "ssh_host": "1.2.3.4;id", "ssh_port": 22, "ssh_user": "root", "ssh_auth_type": "password", "ssh_credential": "FAKE-P"}, "非法"},
		{"用户分号注入", map[string]any{"name": "坏机", "gpu_type": "RTX-4090", "vram_total_gb": 24, "ssh_host": "192.168.1.50", "ssh_port": 22, "ssh_user": "root;whoami", "ssh_auth_type": "password", "ssh_credential": "FAKE-P"}, "非法"},
		{"乱码私钥", map[string]any{"name": "坏机", "gpu_type": "RTX-4090", "vram_total_gb": 24, "ssh_host": "192.168.1.50", "ssh_port": 22, "ssh_user": "root", "ssh_auth_type": "key", "ssh_credential": "not-a-valid-pem-key-at-all"}, "私钥"},
		{"加密私钥", map[string]any{"name": "坏机", "gpu_type": "RTX-4090", "vram_total_gb": 24, "ssh_host": "192.168.1.50", "ssh_port": 22, "ssh_user": "root", "ssh_auth_type": "key", "ssh_credential": encPEM}, "密码短语"},
	}
	for _, tc := range badPayloads {
		rec := env.doJSON(t, http.MethodPost, "/api/pool/ssh-nodes", tc.payload, true)
		if rec.Code != http.StatusBadRequest || !strings.Contains(rec.Body.String(), tc.wantSub) {
			t.Fatalf("用例「%s」应返 400 且含 %q，实际 code=%d body=%s", tc.label, tc.wantSub, rec.Code, rec.Body.String())
		}
	}
	// 服务层直调显存越界校验
	if _, err := env.svc.CreateSSHNode(ctx, CreateSSHNodeRequest{
		Name: "坏显存", GPUType: "RTX-4090", VRAMTotalGB: 0,
		SSHHost: "192.168.1.50", SSHPort: 22, SSHUser: "root", SSHAuthType: "password", SSHCredential: "FAKE-P",
	}, "admin"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("VRAMTotalGB=0 必须被服务层拦截，实际 err=%v", err)
	}

	// 2. 实机初检不可达 → 建档落库 stopped（绝不虚假标绿 running），保存 last_keep_alive_error
	var probeReachable atomic.Bool
	probeReachable.Store(false)
	env.svc.SetSSHReachabilityProbe(func(_ context.Context, _ colab.SSHDirectOptions) error {
		if !probeReachable.Load() {
			return errors.New("dial tcp 192.168.1.60:2222: i/o timeout")
		}
		return nil
	})

	createRec := env.doJSON(t, http.MethodPost, "/api/pool/ssh-nodes", map[string]any{
		"name":           "自建局域网4090",
		"gpu_type":       "RTX-4090",
		"vram_total_gb":  24,
		"ssh_host":       "192.168.1.60",
		"ssh_port":       2222,
		"ssh_user":       "gpuops",
		"ssh_auth_type":  "password",
		"ssh_credential": "FAKE-SSH-PASS-V1-TEST-ONLY",
	}, true)
	if createRec.Code != http.StatusCreated {
		t.Fatalf("合法局域网 SSH 建档失败: %d %s", createRec.Code, createRec.Body.String())
	}
	var created NodeOut
	_ = json.Unmarshal(createRec.Body.Bytes(), &created)
	if created.Status != "stopped" || created.LastKeepAliveError == nil || !strings.Contains(*created.LastKeepAliveError, "timeout") {
		t.Fatalf("实机初检不可达时应落库 stopped 并记录探活错因，实际 status=%q err=%v", created.Status, created.LastKeepAliveError)
	}

	// 3. 不可达时调用 POST /api/pool/nodes/{id}/start 应返 400 清晰中文提示
	startFailRec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/"+created.ID+"/start", nil, true)
	if startFailRec.Code != http.StatusBadRequest || !strings.Contains(startFailRec.Body.String(), "不可连通") {
		t.Fatalf("不可达主机调用 start 应返 400 不可连通，实际 %d %s", startFailRec.Code, startFailRec.Body.String())
	}

	// 4. 恢复连通后再调 POST /api/pool/nodes/{id}/start → 返 200 且恢复 running、清空错误；再次调用幂等 200
	probeReachable.Store(true)
	startOKRec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/"+created.ID+"/start", nil, true)
	if startOKRec.Code != http.StatusOK {
		t.Fatalf("恢复连通后调用 start 失败: %d %s", startOKRec.Code, startOKRec.Body.String())
	}
	var started NodeOut
	_ = json.Unmarshal(startOKRec.Body.Bytes(), &started)
	if started.Status != "running" || started.LastKeepAliveError != nil {
		t.Fatalf("重新启用后应恢复 running 并清空历史错误，实际 %+v", started)
	}
	startIdemRec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/"+created.ID+"/start", nil, true)
	if startIdemRec.Code != http.StatusOK {
		t.Fatalf("已运行节点重复调用 start 应幂等返 200，实际 %d", startIdemRec.Code)
	}

	// 5. 自有 SSH 节点心跳探活失败时必须如实返回 ok=false 且 alive=false（绝不能硬编码 alive=true）
	env.op.keepAliveResult = KeepAliveResult{Alive: false, ErrorMessage: "dial tcp 192.168.1.60:2222: connection refused"}
	hbRec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/"+created.ID+"/heartbeat", nil, true)
	if hbRec.Code != http.StatusOK {
		t.Fatalf("心跳接口失败: %d %s", hbRec.Code, hbRec.Body.String())
	}
	var hb HeartbeatResult
	_ = json.Unmarshal(hbRec.Body.Bytes(), &hb)
	if hb.OK || hb.Alive {
		t.Fatalf("自有 SSH 节点探活失联时必须如实返回 ok=false 且 alive=false，实际 ok=%v alive=%v msg=%q", hb.OK, hb.Alive, hb.Message)
	}

	// 6. 编辑 SSH 主机/端口/用户/凭据必须刷新 endpoint_url 并立即失效旧隧道
	popInvalidated()
	patchRec := env.doJSON(t, http.MethodPatch, "/api/pool/nodes/"+created.ID, map[string]any{
		"ssh_host":       "192.168.1.88",
		"ssh_port":       22022,
		"ssh_user":       "mlops",
		"ssh_credential": "FAKE-SSH-PASS-V2-TEST-ONLY",
	}, true)
	if patchRec.Code != http.StatusOK {
		t.Fatalf("更新 SSH 参数失败: %d %s", patchRec.Code, patchRec.Body.String())
	}
	var updated NodeOut
	_ = json.Unmarshal(patchRec.Body.Bytes(), &updated)
	if updated.EndpointURL == nil || *updated.EndpointURL != "ssh://mlops@192.168.1.88:22022" {
		t.Fatalf("修改 SSH 参数后未同步刷新 endpoint_url，实际 %v", updated.EndpointURL)
	}
	if gotInv := popInvalidated(); len(gotInv) != 1 || gotInv[0] != created.ID {
		t.Fatalf("修改 SSH 凭据/主机后必须立即触发 InvalidateNode，实际 %v", gotInv)
	}

	// 7. 停用自有 SSH 节点必须触发 InvalidateNode，删除节点也必须触发 InvalidateNode
	stopRec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/"+created.ID+"/stop", map[string]any{"reason": "维护"}, true)
	if stopRec.Code != http.StatusOK {
		t.Fatalf("停用自有 SSH 节点失败: %d %s", stopRec.Code, stopRec.Body.String())
	}
	if gotInv := popInvalidated(); len(gotInv) == 0 || gotInv[0] != created.ID {
		t.Fatalf("停用自有 SSH 节点必须触发 InvalidateNode 防隧道泄漏，实际 %v", gotInv)
	}

	delRec := env.doJSON(t, http.MethodDelete, "/api/pool/nodes/"+created.ID, nil, true)
	if delRec.Code != http.StatusOK {
		t.Fatalf("删除自有 SSH 节点失败: %d %s", delRec.Code, delRec.Body.String())
	}
	if gotInv := popInvalidated(); len(gotInv) != 1 || gotInv[0] != created.ID {
		t.Fatalf("删除节点必须触发 InvalidateNode，实际 %v", gotInv)
	}

	// 8. 非 SSH 云端节点调用 start 必须返 HTTP 400
	seedAccountAndColabNode(t, env.store, "acc-r6-colab", "node-r6-colab", 100.0, 2.0, env.svc.nowISO(), "")
	_, _ = env.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET status = 'stopped', verified_stopped = 1 WHERE id = 'node-r6-colab'`)
	colabStartRec := env.doJSON(t, http.MethodPost, "/api/pool/nodes/node-r6-colab/start", nil, true)
	if colabStartRec.Code != http.StatusBadRequest {
		t.Fatalf("云端节点调用 start 应返 400，实际 %d %s", colabStartRec.Code, colabStartRec.Body.String())
	}
}
