package pool

import (
	"context"
	"encoding/json"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// TestS65P1042WinnerNoticesSortedByInstantNotTextOrder 验证 P1-042（S64-A16-02）：
// 同自然秒内混存整秒 Z 与变长纳秒 .5Z / .55Z 时，未定位胜卡告警必须按真实 UTC 瞬间排序与核销，
// 确认较早告警 aud-old（0.50s）绝不能因文本字典序倒置连坐关闭较晚告警 aud-new（0.55s）。
func TestS65P1042WinnerNoticesSortedByInstantNotTextOrder(t *testing.T) {
	ctx := t.Context()
	e := newPoolTestEnv(t)
	now := time.Date(2026, 12, 19, 10, 5, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })

	meta := `{"account_id":"acc-1","account_alias":"主号1","endpoint":"m-s-ep1","gpu_type":"G4","mode":"live"}`
	for _, row := range []struct {
		id, at string
	}{
		{"aud-whole", "2026-12-19T10:00:00Z"},
		{"aud-old", "2026-12-19T10:00:00.5Z"},
		{"aud-new", "2026-12-19T10:00:00.55Z"},
	} {
		if _, err := e.store.SQL.ExecContext(ctx, `
			INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			VALUES (?, 'racer', 'racer.winner_unlocated', 'acc-1', 'warning', '未定位测试告警', ?, ?)`,
			row.id, meta, row.at,
		); err != nil {
			t.Fatal(err)
		}
	}

	// 1) 去重展示必须优先展示最新告警 aud-new，而非字典序靠前的 aud-whole / aud-old。
	winners, err := e.svc.unlocatedWinners(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(winners) != 1 || winners[0].NoticeID != "aud-new" {
		t.Fatalf("未定位告警未按真实时间倒序展示最新项：got=%+v want=aud-new", winners)
	}

	// 2) 仅确认 aud-old（0.50s）：应关闭 aud-old 与更早的 aud-whole（0.00s），绝不能连坐关闭更新的 aud-new（0.55s）。
	if err := e.svc.acknowledgeWinner(ctx, "aud-old"); err != nil {
		t.Fatalf("acknowledgeWinner(aud-old) 失败：%v", err)
	}
	var ackNew, ackOld, ackWhole int
	_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-aud-new'`).Scan(&ackNew)
	_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-aud-old'`).Scan(&ackOld)
	_ = e.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_logs WHERE id = 'wack-aud-whole'`).Scan(&ackWhole)
	if ackNew != 0 {
		t.Fatalf("确认旧告警 aud-old（0.50s）因文本序倒置连坐误关了新告警 aud-new（0.55s）：wack-aud-new=%d", ackNew)
	}
	if ackOld != 1 || ackWhole != 1 {
		t.Fatalf("确认 aud-old 后应关闭自身及更早告警 aud-whole：ackOld=%d ackWhole=%d", ackOld, ackWhole)
	}
}

// TestS65P2036KeepAliveDoesNotAdvanceGPUSampleRevisionFence 验证 P2-036（S64-A16-03）：
// 普通保活心跳不得推进部署探活栅栏列 gpu_sample_revision，避免并发保活误杀在途模型部署状态跃迁；
// 同时节点重置/停服推进 gpu_sample_revision 后，迟到的旧心跳显卡读数仍必须被拒绝。
func TestS65P2036KeepAliveDoesNotAdvanceGPUSampleRevisionFence(t *testing.T) {
	ctx := t.Context()
	e := newPoolTestEnv(t)
	created := "2026-12-19T10:00:00Z"
	seedAccountAndColabNode(t, e.store, "acc-ka", "node-ka", 100, 12.0, created, "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET gpu_revision=5, gpu_sample_revision=5 WHERE id='node-ka'`); err != nil {
		t.Fatal(err)
	}

	// T0：模拟部署实时探活（recipes/telemetry.go）领票 ticket.seq = 6。
	var ticketSeq int64
	if err := e.store.SQL.QueryRowContext(ctx, `UPDATE pool_nodes SET gpu_revision=gpu_revision+1 WHERE id='node-ka' RETURNING gpu_revision`).Scan(&ticketSeq); err != nil {
		t.Fatal(err)
	}
	if ticketSeq != 6 {
		t.Fatalf("预期探活票据为 6，实际 %d", ticketSeq)
	}

	// T1-T2：并发保活心跳携带完整显卡遥测完成落库。
	temp := 52.0
	e.op.keepAliveResult = KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB: 96, VRAMUsedGB: 36, GPUUtilPercent: 45, GPUTemperatureC: &temp,
			DiskTotalGB: 200, DiskUsedGB: 40,
		},
	}
	hb, err := e.svc.HeartbeatNode(ctx, "node-ka", "test")
	if err != nil || !hb.OK || hb.VRAMUsedGB != 36 {
		t.Fatalf("保活心跳应成功并回写显存：hb=%+v err=%v", hb, err)
	}

	// T3：模拟部署探活 persistProbeTransition 校验 gpu_sample_revision < 6 AND gpu_revision >= 6。
	res, err := e.store.SQL.ExecContext(ctx, `
		UPDATE pool_nodes
		SET gpu_sample_revision = CASE WHEN gpu_sample_revision < 5 THEN 5 ELSE gpu_sample_revision END
		WHERE id = 'node-ka' AND mode = 'live' AND status IN ('running', 'warm')
		  AND created_at = ? AND gpu_sample_revision < ? AND gpu_revision >= ?`,
		created, ticketSeq, ticketSeq,
	)
	if err != nil {
		t.Fatal(err)
	}
	affected, _ := res.RowsAffected()
	if affected != 1 {
		t.Fatalf("普通保活心跳推进了 gpu_sample_revision 栅栏，误杀在途部署状态跃迁：affected=%d", affected)
	}

	// 反向栅栏校验：保活探测在途时若节点发生重置/停服并推进 gpu_sample_revision > gpuBaseline，
	// 迟到的旧心跳显存读数不得覆写新状态。
	var lateTemp = 68.0
	e.svc.operator = &s65KeepAliveHookOperator{
		base: e.op,
		onPing: func() {
			_, _ = e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET gpu_revision = 8, gpu_sample_revision = 8, vram_used_gb = 0, gpu_util_percent = 0 WHERE id = 'node-ka'`)
		},
	}
	e.op.keepAliveResult = KeepAliveResult{
		Alive: true,
		Telemetry: &TelemetrySnapshot{
			VRAMTotalGB: 96, VRAMUsedGB: 77, GPUUtilPercent: 88, GPUTemperatureC: &lateTemp,
			DiskTotalGB: 200, DiskUsedGB: 40,
		},
	}
	hbLate, err := e.svc.HeartbeatNode(ctx, "node-ka", "test")
	if err != nil || !hbLate.OK {
		t.Fatalf("保活心跳本身应返回存活：hb=%+v err=%v", hbLate, err)
	}
	var gotVRAM float64
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT vram_used_gb FROM pool_nodes WHERE id = 'node-ka'`).Scan(&gotVRAM); err != nil {
		t.Fatal(err)
	}
	if gotVRAM != 0 {
		t.Fatalf("节点重置推进 gpu_sample_revision 后，迟到心跳显存覆写了已清零显存：got=%.2f want=0", gotVRAM)
	}
}

type s65KeepAliveHookOperator struct {
	base   *fakePoolOperator
	onPing func()
}

func (h *s65KeepAliveHookOperator) ReleaseRuntime(ctx context.Context, req ReleaseRuntimeRequest) (bool, error) {
	return h.base.ReleaseRuntime(ctx, req)
}

func (h *s65KeepAliveHookOperator) PingKeepAlive(ctx context.Context, req KeepAliveRequest) (KeepAliveResult, error) {
	if h.onPing != nil {
		h.onPing()
	}
	return h.base.PingKeepAlive(ctx, req)
}

func (h *s65KeepAliveHookOperator) ScanRemoteAssignments(ctx context.Context, accountID string) ([]RemoteAssignment, error) {
	return h.base.ScanRemoteAssignments(ctx, accountID)
}

// TestS65P2037AdoptClampsFutureCreatedAtAndReleasedPeerCleansAccount 验证 P2-037（S64-A16-04）：
// 1) 游离纳管遇到超前当前时钟的未来开卡时间（如 +30s）必须截断至不晚于当前时刻，防止与账单上界及副卡清理冲突；
// 2) RemoveReleasedPeerInTxWithIDs 传入含首尾空白的 account 时应使用清洗后的 cleanAccount 重算燃速。
func TestS65P2037AdoptClampsFutureCreatedAtAndReleasedPeerCleansAccount(t *testing.T) {
	ctx := t.Context()
	e := newPoolTestEnv(t)
	now := time.Date(2026, 12, 19, 17, 26, 24, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return now })
	seedAccountAndColabNode(t, e.store, "acc-adopt", "node-existing", 100, 12.0, now.Add(-time.Hour).Format(time.RFC3339), "")

	futureCreated := now.Add(30 * time.Second).Format(time.RFC3339)
	// 同时把已有主卡 m-s-node-existing 列入远端清单，避免游离扫描将其判离线停机，从而实测副卡清理后燃速从 24.35 回落至 12.0。
	e.op.orphans["acc-adopt"] = []RemoteAssignment{
		{
			ColabEndpoint:  "m-s-node-existing",
			CLISessionName: "sess-node-existing",
			GPUType:        "G4-Blackwell-96GB",
			VRAMTotalGB:    96,
			CUPerHour:      12.0,
			CreatedAt:      now.Add(-time.Hour).Format(time.RFC3339),
		},
		{
			ColabEndpoint:  "gpu-g4-s-future30",
			CLISessionName: "sess-future30",
			GPUType:        "G4-Blackwell-96GB",
			VRAMTotalGB:    96,
			CUPerHour:      12.35,
			CreatedAt:      futureCreated,
		},
	}
	out, err := e.svc.ScanAccountsForUntracked(ctx, []string{"acc-adopt"}, "test")
	if err != nil || out.OrphansFound != 1 {
		t.Fatalf("游离纳管失败：out=%+v err=%v", out, err)
	}
	var gotCreated, gotRTStart string
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT created_at, COALESCE(runtime_started_at, '') FROM pool_nodes WHERE colab_endpoint = 'gpu-g4-s-future30'`).Scan(&gotCreated, &gotRTStart); err != nil {
		t.Fatal(err)
	}
	parsedCreated, ok := parseISOUTC(gotCreated)
	if !ok || parsedCreated.After(now) {
		t.Fatalf("游离纳管将未来开卡时间写入 pool_nodes.created_at：got=%s now=%s", gotCreated, now.Format(time.RFC3339))
	}
	if gotRTStart != "" {
		if parsedRT, okRT := parseISOUTC(gotRTStart); !okRT || parsedRT.After(now) {
			t.Fatalf("游离纳管将未来开卡时间写入 runtime_started_at：got=%s now=%s", gotRTStart, now.Format(time.RFC3339))
		}
	}
	var burnBefore float64
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id = 'acc-adopt'`).Scan(&burnBefore); err != nil {
		t.Fatal(err)
	}
	if burnBefore != 24.35 {
		t.Fatalf("纳管双卡后账号燃速应为 24.35，实际=%.2f", burnBefore)
	}

	// 验证 RemoveReleasedPeerInTxWithIDs 对带首尾空白的 account 参数使用 cleanAccount 重算燃速。
	tx, err := e.store.SQL.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	ids, err := RemoveReleasedPeerInTxWithIDs(ctx, tx, " acc-adopt ", "gpu-g4-s-future30", "sess-future30", now.Add(-time.Minute))
	if err != nil {
		_ = tx.Rollback()
		t.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatal(err)
	}
	if len(ids) != 1 {
		t.Fatalf("应清理截断后的刚纳管副卡，实际删除=%v", ids)
	}
	var burnRate float64
	if err := e.store.SQL.QueryRowContext(ctx, `SELECT burn_rate_per_hour FROM accounts WHERE id = 'acc-adopt'`).Scan(&burnRate); err != nil {
		t.Fatal(err)
	}
	if burnRate != 12.0 {
		t.Fatalf("带空白 account 清理副卡后未正确重算账号燃速：got=%.2f want=12.00", burnRate)
	}
}

// TestS65P2038RemoteObservationReschedulesOnRowChanged 验证 P2-038（S64-A16-06）：
// 远端只读观测缓存因保活心跳或修改备注导致 rowChanged=true 时，下次列表读取必须立刻重排探测，而非干等 3 分钟。
func TestS65P2038RemoteObservationReschedulesOnRowChanged(t *testing.T) {
	ctx := t.Context()
	e := newPoolTestEnv(t)
	curNow := time.Date(2026, 12, 19, 12, 0, 0, 0, time.UTC)
	e.svc.SetNowFunc(func() time.Time { return curNow })

	const id = "node-adopt-remote-s65"
	seedAccountAndColabNode(t, e.store, "owner", id, 100, 12.35, curNow.Add(-time.Minute).Format(time.RFC3339), "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET cli_session_name=NULL, updated_at=? WHERE id=?`, curNow.Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}

	var calls atomic.Int32
	e.svc.SetRemoteNodeProbe(ctx, func(_ context.Context, _ RemoteNodeTarget) (RemoteNodeObservation, error) {
		calls.Add(1)
		return RemoteNodeObservation{Models: []string{"Qwen/Qwen3-8B"}, EstimatedAt: curNow.Add(-10 * time.Minute)}, nil
	})

	waitProbeCount := func(want int32) {
		t.Helper()
		deadline := time.Now().Add(2 * time.Second)
		for time.Now().Before(deadline) {
			nodes, _, err := e.svc.ListNodes(ctx, "", "")
			if err != nil {
				t.Fatal(err)
			}
			if calls.Load() >= want && len(nodes) == 1 && len(nodes[0].RemoteModels) == 1 && nodes[0].RemoteObservedAt != nil {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("等待远端只读观测第 %d 次完成超时，当前 calls=%d", want, calls.Load())
	}

	waitProbeCount(1)

	// 5 秒后修改节点备注推进 updated_at（远小于 3 分钟 remoteRefresh），10 秒时应立刻触发重排探测并恢复展示。
	curNow = curNow.Add(5 * time.Second)
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET note='人工备注', updated_at=? WHERE id=?`, curNow.Format(time.RFC3339), id); err != nil {
		t.Fatal(err)
	}
	curNow = curNow.Add(5 * time.Second)
	waitProbeCount(2)
}

// TestS65WebZeroCUT4FieldExposedInNodeOut 验证前端协同项（#2491 / S64-A36-02）：
// NodeOut 及 /api/pool/nodes 正确下发 zero_cu_t4 布尔字段，便于前端准确区分 0 CU 免费 T4 与待核对费率卡。
func TestS65WebZeroCUT4FieldExposedInNodeOut(t *testing.T) {
	ctx := t.Context()
	e := newPoolTestEnv(t)
	now := "2026-12-19T12:00:00Z"
	seedAccountAndColabNode(t, e.store, "acc-z", "node-free-z", 0, 0, now, "")
	if _, err := e.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET zero_cu_t4=1, gpu_type='T4-16GB', cu_per_hour=0 WHERE id='node-free-z'`); err != nil {
		t.Fatal(err)
	}
	resp := e.doJSON(t, http.MethodGet, "/api/pool/nodes", nil, true)
	if resp.Code != http.StatusOK {
		t.Fatalf("GET /api/pool/nodes 失败：%d %s", resp.Code, resp.Body.String())
	}
	var payload struct {
		Items []struct {
			ID       string `json:"id"`
			ZeroCUT4 bool   `json:"zero_cu_t4"`
		} `json:"items"`
	}
	if err := json.Unmarshal(resp.Body.Bytes(), &payload); err != nil {
		t.Fatal(err)
	}
	if len(payload.Items) != 1 || !payload.Items[0].ZeroCUT4 {
		t.Fatalf("接口未正确下发 zero_cu_t4=true：got=%+v body=%s", payload.Items, resp.Body.String())
	}
}
