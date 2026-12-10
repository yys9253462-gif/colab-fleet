// 本文件验证第 1 轮工作台演练沙箱内存止漏：节点总数按 LRU 封顶（MaxSimFileNodes）且单节点文件数受控（MaxSimFilesPerNode）。
package workbench

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func TestR1SimFilesBoundedByNodeAndEntryLimits(t *testing.T) {
	ctx := context.Background()
	store, err := db.Open(ctx, filepath.Join(t.TempDir(), "wb_sim_cap.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })

	svc := NewService(store, WithDefaultMode(core.ModeSimulation))

	// 1. 创建超过 MaxSimFileNodes（64）个演练节点沙箱，内存常驻节点数不得超过上限。
	for i := 0; i < MaxSimFileNodes+10; i++ {
		svc.ensureSimNodeFS(fmt.Sprintf("sim-node-%03d", i))
	}
	svc.simFilesMu.Lock()
	nodeCnt := len(svc.simFiles)
	_, oldestStillPresent := svc.simFiles["sim-node-000"]
	svc.simFilesMu.Unlock()
	if nodeCnt > MaxSimFileNodes {
		t.Fatalf("simFiles 节点数超上限 %d，实际 %d", MaxSimFileNodes, nodeCnt)
	}
	if oldestStillPresent {
		t.Fatal("最久未访问节点 sim-node-000 应被 LRU 淘汰")
	}

	// 2. 单节点写入超过 MaxSimFilesPerNode（200）个文件必须返回 ErrInvalidInput 拦截。
	nowISO := core.UTCNowISO()
	_, err = store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES ('node-cap-1', '容量护栏卡', 'colab', 'L4-24GB', 24, 'running', 'simulation', ?, ?, ?)`,
		nowISO, nowISO, nowISO)
	if err != nil {
		t.Fatalf("插入节点失败: %v", err)
	}
	fs := svc.ensureSimNodeFS("node-cap-1")
	svc.simFilesMu.Lock()
	for len(fs) < MaxSimFilesPerNode {
		fs[fmt.Sprintf("f_%03d.txt", len(fs))] = &simFileEntry{isDir: false, content: "x", modifiedAt: nowISO}
	}
	svc.simFilesMu.Unlock()

	if _, err := svc.WriteFileContent(ctx, "node-cap-1", RemoteFileWriteInput{Path: "overflow.txt", Content: "boom"}); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("单节点超 %d 条上限写入必须被拦截，实际 err=%v", MaxSimFilesPerNode, err)
	}
	if _, err := svc.MakeDir(ctx, "node-cap-1", "overflow_dir"); !errors.Is(err, ErrInvalidInput) {
		t.Fatalf("单节点超 %d 条上限建目录必须被拦截，实际 err=%v", MaxSimFilesPerNode, err)
	}
}
