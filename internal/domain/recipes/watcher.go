// 包 recipes 的启动态部署后台自动巡检器、环境变量解析、目标日志定位与节点显存负载加载辅助逻辑。
package recipes

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

const (
	defaultStartingWatcherInterval = 15 * time.Second
	startingWatcherBatchLimit      = 20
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
// idx_recipe_deployments_mode_status(mode, status) 定位少量启动中部署，避免 0044 复合索引
// (mode, created_at DESC, id DESC) 在常态无启动中部署时回表全扫全部历史记录；
// 扫描结果在 Go 内存按 created_at DESC, id DESC 排序并截断前 20 条，并通过只读连接池执行避免抢占 SQLite 单写连接。
const startingDeploymentsQuerySQL = `
SELECT id, created_at FROM recipe_deployments
WHERE mode = ? AND status IN ('starting', 'loading', 'downloading')`

type startingDeploymentCandidate struct {
	id        string
	createdAt string
}

// ProbeStartingDeploymentsOnce 单轮巡检当前模式下处于启动中/下载中/加载中的部署，返回实际探测数量。
// 通过分布式互斥锁防止多 worker 副本并发重复探针轰炸远端节点；扫描查询走只读连接池 s.store.Reader()，先完整读出候选切片并关闭 rows。
func (s *Service) ProbeStartingDeploymentsOnce(ctx context.Context) int {
	if s.store == nil || s.store.Reader() == nil || s.executor == nil {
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

	rows, err := s.store.Reader().QueryContext(ctx, startingDeploymentsQuerySQL, mode)
	if err != nil {
		return 0
	}
	var candidates []startingDeploymentCandidate
	for rows.Next() {
		var id, createdAt string
		if scanErr := rows.Scan(&id, &createdAt); scanErr == nil && strings.TrimSpace(id) != "" {
			candidates = append(candidates, startingDeploymentCandidate{
				id:        strings.TrimSpace(id),
				createdAt: createdAt,
			})
		}
	}
	_ = rows.Close()

	// 在 Go 内存严格按 created_at DESC, id DESC 排序并截断前 20 条，与原 SQL 排序语义完全一致。
	slices.SortFunc(candidates, func(a, b startingDeploymentCandidate) int {
		if a.createdAt != b.createdAt {
			if a.createdAt > b.createdAt {
				return -1
			}
			return 1
		}
		if a.id > b.id {
			return -1
		}
		if a.id < b.id {
			return 1
		}
		return 0
	})
	if len(candidates) > startingWatcherBatchLimit {
		candidates = candidates[:startingWatcherBatchLimit]
	}

	probed := 0
	for _, cand := range candidates {
		if ctx.Err() != nil {
			break
		}
		if _, pErr := s.GetDeploymentLiveStatus(ctx, cand.id); pErr == nil {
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
	case string(catalog.EngineDiffusersImage), string(catalog.EngineDiffusersVideo),
		string(catalog.EngineTTSServer), string(catalog.EngineAudioServer):
		return fmt.Sprintf("nexus_mm_%d.log", port)
	default:
		if dep.TuningProtocol != "" && dep.TuningProtocol != string(catalog.ProtocolChat) {
			return fmt.Sprintf("nexus_mm_%d.log", port)
		}
		return fmt.Sprintf("nexus_vllm_%d.log", port)
	}
}
