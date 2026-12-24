package racer

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestV2276ContinuousA100DowngradeReclaimsPrematurelyAdoptedNodeAndRetries 端到端复现线上 S1 竞态事故：
// 1）不限轮实机抢 A100-80GB 第 1 轮经原生 CLI + 公开异步通道分到 40G 降级卡；
// 2）在显存实测窗口内，并发协程将同一端点抢先写入 pool_nodes（node-colab-*）；
// 3）降级拦截触发防线二：穿透 ErrInPool、携带 DowngradeReclaim=true 调用云端双查释放、
//    原子删除误纳管的 node-colab-* 节点、推进 accounts.sync_revision，并在第 2 轮成功胜出 A100-80GB！
func TestV2276ContinuousA100DowngradeReclaimsPrematurelyAdoptedNodeAndRetries(t *testing.T) {
	var round atomic.Int32
	var env *racerTestEnv

	alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
		n := round.Add(1)
		if n == 1 {
			// 模拟 10 秒显存实测窗口内，后台同步抢先将该 40G 端点写入 pool_nodes。
			ts := time.Now().UTC().Format(time.RFC3339Nano)
			if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
				(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,mode,last_heartbeat_at,created_at,updated_at)
				VALUES ('node-colab-premature40g','云端实例 A100-40GB（S1）','colab',?,'A100-40GB',40,9.59,'running',0,'m-s-v2276-40g','live',?,?,?)`,
				req.AccountID, ts, ts, ts); err != nil {
				return nil, err
			}
			return &AllocateResult{
				AccountID:       req.AccountID,
				RuntimeID:       "nexus-v2276-40g",
				ColabEndpoint:   "m-s-v2276-40g",
				AllocatedRegion: "美国",
				ManagedCLI:      true,
				PublicV1Beta:    true,
				Mode:            "live",
				GPUType:         "A100-40GB",
				VRAMTotalGB:     39.55,
				VerifiedVRAMGB:  39.55,
			}, nil
		}
		return &AllocateResult{
			AccountID:       req.AccountID,
			RuntimeID:       "nexus-v2276-80g",
			ColabEndpoint:   "m-s-v2276-80g",
			AllocatedRegion: "美国",
			ManagedCLI:      true,
			PublicV1Beta:    true,
			Mode:            "live",
			GPUType:         "A100-80GB",
			VRAMTotalGB:     79.16,
			VerifiedVRAMGB:  79.16,
		}, nil
	}}

	env = newRacerTestEnv(t, alloc, nil)
	var revBefore int64
	if err := env.store.Reader().QueryRow(`SELECT sync_revision FROM accounts WHERE id='acc-r1'`).Scan(&revBefore); err != nil {
		t.Fatal(err)
	}

	task, err := env.svc.StartTask(t.Context(), StartRacerRequest{
		Name:            "v2276 A100-80G 降级竞态回收",
		GPUPriority:     []string{"A100-80GB"},
		MaxAttempts:     0, // 持续竞速（continuous != nil）
		IntervalSeconds: 0.02,
		ExecuteSync:     true,
	}, "admin")
	if err != nil {
		t.Fatalf("启动竞速任务失败：%v", err)
	}
	if task.Status != "succeeded" {
		t.Fatalf("期望第 2 轮成功胜出 A100-80GB，实得状态=%s，日志=%+v", task.Status, task.Logs)
	}
	if task.DowngradeRejections != 1 {
		t.Fatalf("期望累计降级拦截 1 次，实得=%d", task.DowngradeRejections)
	}
	if task.WinnerVRAMGB == nil || *task.WinnerVRAMGB < 79 {
		t.Fatalf("胜卡显存异常：%+v", task.WinnerVRAMGB)
	}

	rels := alloc.releasedSnapshot()
	if len(rels) != 1 {
		t.Fatalf("期望对第 1 轮误纳管 40G 卡发起 1 次云端释放，实得 %d 次", len(rels))
	}
	if !rels[0].DowngradeReclaim || rels[0].RoundStarted.IsZero() || rels[0].ColabEndpoint != "m-s-v2276-40g" {
		t.Fatalf("释放请求缺少 DowngradeReclaim 或 RoundStarted 标记：%+v", rels[0])
	}

	// 误纳管的 40G 节点必须已从 pool_nodes 彻底清除，避免留 40G 卡空烧额度。
	var staleCount int
	if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-premature40g'`).Scan(&staleCount); err != nil {
		t.Fatal(err)
	}
	if staleCount != 0 {
		t.Fatalf("防线二清理未生效：node-colab-premature40g 仍残留在 pool_nodes 中")
	}

	// 账号同步版本号必须递增，阻断在途旧扫描倒灌。
	var revAfter int64
	if err := env.store.Reader().QueryRow(`SELECT sync_revision FROM accounts WHERE id='acc-r1'`).Scan(&revAfter); err != nil {
		t.Fatal(err)
	}
	if revAfter <= revBefore {
		t.Fatalf("降级退卡未推进 sync_revision：前=%d 后=%d", revBefore, revAfter)
	}
	for _, entry := range task.Logs {
		if strings.Contains(entry.Message, ErrInPool.Error()) {
			t.Fatalf("不应再出现 ErrInPool 拦截日志：%s", entry.Message)
		}
	}
}

// TestV2276DowngradeReclaimPreservesProtectedInPoolNode 验证防线二不破坏既有受保护在池卡护栏：
// 若同端点对应的在池节点存在人工锁定（或属于本轮前老卡/活跃部署），引擎仍必须返回 ErrInPool，严禁释放。
func TestV2276DowngradeReclaimPreservesProtectedInPoolNode(t *testing.T) {
	var env *racerTestEnv
	alloc := &scriptedAllocator{fn: func(ctx context.Context, req AllocateRequest) (*AllocateResult, error) {
		ts := time.Now().UTC().Format(time.RFC3339)
		if _, err := env.store.SQL.ExecContext(ctx, `INSERT INTO pool_nodes
			(id,name,source_type,account_id,gpu_type,vram_total_gb,cu_per_hour,status,verified_stopped,colab_endpoint,lock_holder,mode,last_heartbeat_at,created_at,updated_at)
			VALUES ('node-colab-locked40g','已加锁卡','colab',?,'A100-40GB',40,9.59,'running',0,'m-s-v2276-locked','ops-admin','live',?,?,?)`,
			req.AccountID, ts, ts, ts); err != nil {
			return nil, err
		}
		return &AllocateResult{
			AccountID:       req.AccountID,
			RuntimeID:       "nexus-v2276-locked",
			ColabEndpoint:   "m-s-v2276-locked",
			AllocatedRegion: "美国",
			ManagedCLI:      true,
			PublicV1Beta:    true,
			Mode:            "live",
			GPUType:         "A100-40GB",
			VRAMTotalGB:     39.55,
			VerifiedVRAMGB:  39.55,
		}, nil
	}}

	env = newRacerTestEnv(t, alloc, nil)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	// 持续模式下人工加锁的在池卡必须触发 ErrInPool 并阻止云端释放；等待 1 轮后取消任务即可收敛断言。
	go func() {
		for range 80 {
			var cnt int
			_ = env.store.Reader().QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-locked40g'`).Scan(&cnt)
			if cnt == 1 {
				time.Sleep(150 * time.Millisecond)
				cancel()
				return
			}
			time.Sleep(25 * time.Millisecond)
		}
	}()

	_, _ = env.svc.StartTask(ctx, StartRacerRequest{
		Name:            "v2276 加锁卡防误杀验证",
		GPUPriority:     []string{"A100-80GB"},
		MaxAttempts:     0,
		IntervalSeconds: 0.5,
		ExecuteSync:     true,
	}, "admin")

	if rels := alloc.releasedSnapshot(); len(rels) != 0 {
		t.Fatalf("人工加锁在池卡遭到越权释放：rels=%+v", rels)
	}
	var remain int
	if err := env.store.Reader().QueryRow(`SELECT COUNT(*) FROM pool_nodes WHERE id='node-colab-locked40g'`).Scan(&remain); err != nil {
		t.Fatal(err)
	}
	if remain != 1 {
		t.Fatalf("人工加锁在池卡不得被删除，实得行数=%d", remain)
	}
}
