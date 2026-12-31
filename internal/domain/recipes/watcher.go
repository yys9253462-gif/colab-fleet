// 包 recipes 的启动态部署后台自动巡检器、环境变量解析、目标日志定位与节点显存负载加载辅助逻辑。
package recipes

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const (
	defaultStartingWatcherInterval    = 15 * time.Second
	startingWatcherMaxNodeConcurrency = 4
)

// StartStartingWatcher 启动轻量后台定时巡检协程，默认每 15 秒扫描处于 starting/loading/downloading 的部署，
// 驱动其根据真实远端探针自动翻转至 running 或 failed，监听 ctx.Done() 优雅退出。
func (s *Service) StartStartingWatcher(ctx context.Context, interval ...time.Duration) {
	go s.RunStartingWatcher(ctx, interval...)
}

// RunStartingWatcher 阻塞运行，供应用登记后台任务并在关库前等待退出。
func (s *Service) RunStartingWatcher(ctx context.Context, interval ...time.Duration) {
	tick := defaultStartingWatcherInterval
	if len(interval) > 0 && interval[0] > 0 {
		tick = interval[0]
	}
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
}

// startingDeploymentsQuerySQL 不带 ORDER BY / LIMIT，确保 SQLite 与 PostgreSQL 精准命中
// idx_recipe_deployments_mode_status(mode, status) 定位全部启动态部署（含 deploying），
// 在 Go 内存按最久未探测优先排序并按节点分桶有界并发探活，彻底消除超 20 条永久饿死与单慢节点拖垮全局的问题。
const startingDeploymentsQuerySQL = `
SELECT id, node_id, created_at FROM recipe_deployments
WHERE mode = ? AND status IN ('deploying', 'starting', 'loading', 'downloading')`

type startingDeploymentCandidate struct {
	id         string
	nodeID     string
	createdAt  string
	lastProbed time.Time
}

// ProbeStartingDeploymentsOnce 单轮巡检当前模式下处于部署中/启动中/下载中/加载中的全部部署，返回实际探测数量。
// 巡检开头先收编控制面崩溃遗留的预登记意图，随后按节点分桶有界并发探活，同一节点串行避免 SSH 通道拥堵。
func (s *Service) ProbeStartingDeploymentsOnce(ctx context.Context) int {
	if s.store == nil || s.store.Reader() == nil || s.executor == nil {
		return 0
	}
	mode := s.currentMode(ctx)
	if mode != string(core.ModeLive) {
		return 0
	}
	if s.nodeLocks != nil {
		release, acquired, lockErr := bus.TryLockRenewing(ctx, s.nodeLocks, "recipes:starting_watcher", 30*time.Second, 15*time.Minute)
		if lockErr != nil || !acquired {
			return 0
		}
		defer release()
	}

	// 优先收编可能因控制面重启遗留的预登记部署意图。
	s.RecoverDeployingIntents(ctx)

	rows, err := s.store.Reader().QueryContext(ctx, startingDeploymentsQuerySQL, mode)
	if err != nil {
		return 0
	}
	var candidates []startingDeploymentCandidate
	for rows.Next() {
		var id, nodeID, createdAt string
		if scanErr := rows.Scan(&id, &nodeID, &createdAt); scanErr == nil && strings.TrimSpace(id) != "" {
			candidates = append(candidates, startingDeploymentCandidate{
				id:        strings.TrimSpace(id),
				nodeID:    strings.TrimSpace(nodeID),
				createdAt: createdAt,
			})
		}
	}
	_ = rows.Close()
	if len(candidates) == 0 {
		return 0
	}

	s.probeMu.Lock()
	for i := range candidates {
		if s.watcherLastProbed != nil {
			candidates[i].lastProbed = s.watcherLastProbed[candidates[i].id]
		}
	}
	s.probeMu.Unlock()

	// 按最久未探测优先（零值最先），同序时按 created_at DESC, id DESC 排序，消除永久饿死。
	slices.SortFunc(candidates, func(a, b startingDeploymentCandidate) int {
		if !a.lastProbed.Equal(b.lastProbed) {
			if a.lastProbed.Before(b.lastProbed) {
				return -1
			}
			return 1
		}
		if a.createdAt != b.createdAt {
			if a.createdAt > b.createdAt {
				return -1
			}
			return 1
		}
		return strings.Compare(b.id, a.id)
	})

	// 按 node_id 分桶，保持桶内按公平优先级串行，跨节点有界并发探活。
	buckets := make(map[string][]startingDeploymentCandidate)
	nodeOrder := make([]string, 0)
	for _, cand := range candidates {
		if _, exists := buckets[cand.nodeID]; !exists {
			nodeOrder = append(nodeOrder, cand.nodeID)
		}
		buckets[cand.nodeID] = append(buckets[cand.nodeID], cand)
	}

	workers := startingWatcherMaxNodeConcurrency
	if len(nodeOrder) < workers {
		workers = len(nodeOrder)
	}
	if workers < 1 {
		workers = 1
	}

	jobs := make(chan []startingDeploymentCandidate, len(nodeOrder))
	for _, nid := range nodeOrder {
		jobs <- buckets[nid]
	}
	close(jobs)

	var probed atomic.Int64
	var wg sync.WaitGroup
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for list := range jobs {
				for _, cand := range list {
					if ctx.Err() != nil {
						return
					}
					if res, pErr := s.GetDeploymentLiveStatus(ctx, cand.id); pErr == nil {
						probed.Add(1)
						s.probeMu.Lock()
						if s.watcherLastProbed == nil {
							s.watcherLastProbed = make(map[string]time.Time)
						}
						if res.Ready || res.Stage == "failed" || res.Stage == "stopped" {
							delete(s.watcherLastProbed, cand.id)
						} else {
							s.watcherLastProbed[cand.id] = s.nowUTC()
						}
						s.probeMu.Unlock()
					}
				}
			}
		}()
	}
	wg.Wait()
	return int(probed.Load())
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

// resolveHFEnv 按「当次显式传入 > 系统加密设置 > 宿主机环境变量」优先级解析 HuggingFace 镜像地址与访问令牌。
func (s *Service) resolveHFEnv(ctx context.Context, overrideToken string) (hfEndpoint, hfToken string) {
	hfEndpoint, envToken := resolveHFEnvFromOS()
	if tok := strings.TrimSpace(overrideToken); tok != "" {
		return hfEndpoint, tok
	}
	if s.store != nil && s.vault != nil {
		var raw string
		if err := s.store.Reader().QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'hf_token_encrypted'`).Scan(&raw); err == nil {
			var enc string
			if json.Unmarshal([]byte(raw), &enc) == nil && strings.TrimSpace(enc) != "" {
				if plain, decErr := s.vault.Decrypt(enc); decErr == nil && strings.TrimSpace(plain) != "" {
					return hfEndpoint, strings.TrimSpace(plain)
				}
			}
		}
	}
	return hfEndpoint, envToken
}

// saveEncryptedHFToken 将用户确认保存的 HuggingFace 令牌经主密钥加密后写入系统设置表（绝不明文落库）。
func (s *Service) saveEncryptedHFToken(ctx context.Context, rawToken string) error {
	clean, err := runtimes.SanitizeShellValue(rawToken, "hf_token")
	if err != nil {
		return fmt.Errorf("%w: %v", ErrBadRequest, err)
	}
	if clean == "" {
		return nil
	}
	if s.vault == nil {
		return fmt.Errorf("%w: 加密保险箱未就绪，无法保存 HuggingFace 令牌", ErrConflict)
	}
	enc, err := s.vault.Encrypt(clean)
	if err != nil {
		return fmt.Errorf("加密保存 HuggingFace 令牌失败: %w", err)
	}
	valJSON, err := json.Marshal(enc)
	if err != nil {
		return err
	}
	nowISO := s.nowISO()
	return db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(ctx, `
INSERT INTO system_settings (key, value_json, updated_at) VALUES ('hf_token_encrypted', ?, ?)
ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json, updated_at = excluded.updated_at`,
			string(valJSON), nowISO)
		return execErr
	})
}

// expectedLogFileForDeployment 根据部署所使用的引擎类型与端口推导唯一对应的远端日志文件名（由探针在当前用户私有 0700 目录解析），严防串读旧部署日志。
func expectedLogFileForDeployment(dep RecipeDeploymentOut, port int) string {
	switch strings.ToLower(strings.TrimSpace(dep.EngineType)) {
	case "custom":
		return fmt.Sprintf("nexus_custom_%d.log", port)
	case string(catalog.EngineVLLM):
		return fmt.Sprintf("nexus_vllm_%d.log", port)
	case string(catalog.EngineLlamaServer), "gguf", "llama.cpp":
		return fmt.Sprintf("nexus_gguf_%d.log", port)
	case string(catalog.EngineStrata):
		return fmt.Sprintf("nexus_strata_%d.log", port)
	case string(catalog.EngineBasalt):
		return fmt.Sprintf("nexus_basalt_%d.log", port)
	case string(catalog.EngineDiffusersImage), string(catalog.EngineDiffusersVideo),
		string(catalog.EngineTTSServer), string(catalog.EngineAudioServer):
		return fmt.Sprintf("nexus_mm_%d.log", port)
	default:
		if dep.TuningProtocol == string(catalog.ProtocolAudioTranscriptions) {
			return fmt.Sprintf("nexus_custom_%d.log", port)
		}
		if dep.TuningProtocol != "" && dep.TuningProtocol != string(catalog.ProtocolChat) {
			return fmt.Sprintf("nexus_mm_%d.log", port)
		}
		return fmt.Sprintf("nexus_vllm_%d.log", port)
	}
}
