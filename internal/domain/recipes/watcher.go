// 包 recipes 的启动态部署后台自动巡检器、环境变量解析、目标日志定位与节点显存负载加载辅助逻辑。
package recipes

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
)

const defaultStartingWatcherInterval = 15 * time.Second

// SetNodeTelemetryCallback 注册可选的单卡实时遥测回调（用于将探针读出的 gpu_temperature_c 同步回传算力池）。
func (s *Service) SetNodeTelemetryCallback(fn func(nodeID string, tempC *float64)) {
	s.OnNodeTelemetry = fn
}

// StartStartingWatcher 启动轻量后台定时巡检协程，默认每 15 秒扫描处于 starting/loading/downloading 的部署，
// 驱动其根据真实远端探针自动翻转至 running 或 failed，监听 ctx.Done() 优雅退出。
func (s *Service) StartStartingWatcher(ctx context.Context, interval ...time.Duration) {
	tick := defaultStartingWatcherInterval
	if len(interval) > 0 && interval[0] > 0 {
		tick = interval[0]
	}
	go func() {
		ticker := time.NewTicker(tick)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				s.ProbeStartingDeploymentsOnce(ctx)
			}
		}
	}()
}

// ProbeStartingDeploymentsOnce 单轮巡检当前模式下处于启动中/下载中/加载中的部署，返回实际探测数量。
// 通过分布式互斥锁防止多 worker 副本并发重复探针轰炸远端节点；严守 SQLite 单连接池防死锁纪律，先完整读出 ID 切片并关闭 rows。
func (s *Service) ProbeStartingDeploymentsOnce(ctx context.Context) int {
	if s.store == nil || s.store.SQL == nil || s.executor == nil {
		return 0
	}
	mode := s.currentMode(ctx)
	if mode != string(core.ModeLive) {
		return 0
	}
	if s.nodeLocks != nil {
		// 单轮最多探测 20 个部署，耗时可远超 30 秒租期，持有期间自动续租（最长 15 分钟）。
		release, acquired, lockErr := bus.TryLockRenewing(ctx, s.nodeLocks, "recipes:starting_watcher", 30*time.Second, 15*time.Minute)
		if lockErr != nil || !acquired {
			return 0
		}
		defer release()
	}

	rows, err := s.store.SQL.QueryContext(ctx, `
SELECT id FROM recipe_deployments
WHERE mode = ? AND status IN ('starting', 'loading', 'downloading')
ORDER BY created_at DESC LIMIT 20`, mode)
	if err != nil {
		return 0
	}
	var ids []string
	for rows.Next() {
		var id string
		if scanErr := rows.Scan(&id); scanErr == nil && strings.TrimSpace(id) != "" {
			ids = append(ids, strings.TrimSpace(id))
		}
	}
	_ = rows.Close()

	probed := 0
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		if _, pErr := s.GetDeploymentLiveStatus(ctx, id); pErr == nil {
			probed++
		}
	}
	return probed
}

// resolveHFEnvFromOS 读取控制面宿主机环境变量中的 HuggingFace 镜像站与访问令牌（用于私有/门控权重拉取）。
func resolveHFEnvFromOS() (hfEndpoint, hfToken string) {
	for _, k := range []string{"HF_ENDPOINT", "COLAB_NEXUS_HF_ENDPOINT"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			hfEndpoint = v
			break
		}
	}
	for _, k := range []string{"HF_TOKEN", "HUGGING_FACE_HUB_TOKEN"} {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			hfToken = v
			break
		}
	}
	return hfEndpoint, hfToken
}

// expectedLogFileForDeployment 根据部署所使用的引擎类型与端口推导唯一对应的远端日志文件，严防串读旧部署日志。
func expectedLogFileForDeployment(dep RecipeDeploymentOut, port int) string {
	switch strings.ToLower(strings.TrimSpace(dep.EngineType)) {
	case "custom":
		return fmt.Sprintf("/tmp/nexus_custom_%d.log", port)
	case string(catalog.EngineVLLM):
		return fmt.Sprintf("/tmp/nexus_vllm_%d.log", port)
	case string(catalog.EngineLlamaServer), "gguf", "llama.cpp":
		return fmt.Sprintf("/tmp/nexus_gguf_%d.log", port)
	case string(catalog.EngineDiffusersImage), string(catalog.EngineDiffusersVideo),
		string(catalog.EngineTTSServer), string(catalog.EngineAudioServer):
		return fmt.Sprintf("/tmp/nexus_mm_%d.log", port)
	default:
		if dep.TuningProtocol != "" && dep.TuningProtocol != string(catalog.ProtocolChat) {
			return fmt.Sprintf("/tmp/nexus_mm_%d.log", port)
		}
		return fmt.Sprintf("/tmp/nexus_vllm_%d.log", port)
	}
}

// loadNodeForReconfigureGuard 查询指定节点总显存/磁盘及除当前部署外的同卡其他活跃部署已占显存，用于原地重载显存防爆校验。
func (s *Service) loadNodeForReconfigureGuard(ctx context.Context, nodeID, mode, excludeDepID string) (candidateNode, error) {
	var n candidateNode
	query := fmt.Sprintf(`
SELECT n.id, n.name, n.gpu_type, n.vram_total_gb, n.disk_total_gb, n.status, n.mode, n.created_at,
       (SELECT COUNT(*) FROM recipe_deployments d
        WHERE d.node_id = n.id AND d.mode = n.mode AND d.id != ?
          AND d.status IN (%s)) AS other_active_count,
       COALESCE((SELECT SUM(COALESCE(r.estimated_vram_gb, 0))
        FROM recipe_deployments d
        LEFT JOIN recipes r ON r.id = d.recipe_id
        WHERE d.node_id = n.id AND d.mode = n.mode AND d.id != ?
          AND d.status IN (%s)), 0) AS other_occupied_vram
FROM pool_nodes n
WHERE n.id = ? AND n.mode = ?`, core.ActiveDeploymentStatusSQLIn, core.ActiveDeploymentStatusSQLIn)

	err := s.store.SQL.QueryRowContext(ctx, query, excludeDepID, excludeDepID, nodeID, mode).Scan(
		&n.ID, &n.Name, &n.GPUType, &n.VRAMTotalGB, &n.DiskTotalGB,
		&n.Status, &n.Mode, &n.CreatedAt, &n.ActiveDepCount, &n.OccupiedVRAMGB,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return candidateNode{}, fmt.Errorf("%w: 原目标算力节点 %s 已不存在或已下线", ErrNotFound, nodeID)
		}
		return candidateNode{}, fmt.Errorf("查询原地重配目标节点失败: %w", err)
	}
	if n.ActiveDepCount > 0 {
		if dynOcc, occErr := s.calcNodeOccupiedVRAMGB(ctx, nodeID, mode, excludeDepID); occErr == nil {
			n.OccupiedVRAMGB = dynOcc
		}
	}
	return n, nil
}
