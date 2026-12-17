// 包 gateway 的全局配置、调用计量统计、请求流水与试验场任务历史持久化实现。
package gateway

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// GetConfig 读取全局网关路由与超时配置（带 15 秒并发安全微缓存，缺失时自动返回默认 300s 超时配置）。
func (s *Service) GetConfig(ctx context.Context) (GatewayConfig, error) {
	now := time.Now()
	s.cfgMu.RLock()
	if !s.cachedCfgAt.IsZero() && now.Sub(s.cachedCfgAt) < defaultConfigCacheTTL {
		cfg := s.cachedCfg
		s.cfgMu.RUnlock()
		return cfg, nil
	}
	s.cfgMu.RUnlock()

	cfg := GatewayConfig{
		RoutingStrategy:               DefaultRoutingStrategy,
		CircuitBreakerThreshold:       3,
		CircuitBreakerCooldownSeconds: 60,
		MaxRetries:                    2,
		TimeoutSeconds:                DefaultTimeoutSeconds,
		VideoMinTimeoutSeconds:        MinVideoTimeoutSeconds,
		UpdatedAt:                     core.UTCNowISO(),
	}
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT routing_strategy, circuit_breaker_threshold, circuit_breaker_cooldown_seconds,
		        max_retries, timeout_seconds, updated_at
		 FROM gateway_config WHERE id = 1`,
	).Scan(
		&cfg.RoutingStrategy, &cfg.CircuitBreakerThreshold,
		&cfg.CircuitBreakerCooldownSeconds, &cfg.MaxRetries,
		&cfg.TimeoutSeconds, &cfg.UpdatedAt,
	)
	if errors.Is(err, sql.ErrNoRows) {
		s.storeConfigCache(cfg, now)
		return cfg, nil
	}
	if err != nil {
		return cfg, fmt.Errorf("读取网关配置失败: %w", err)
	}
	if norm, ok := core.NormalizeRoutingStrategy(cfg.RoutingStrategy); ok {
		cfg.RoutingStrategy = norm
	} else {
		cfg.RoutingStrategy = DefaultRoutingStrategy
	}
	if cfg.TimeoutSeconds <= 0 {
		cfg.TimeoutSeconds = DefaultTimeoutSeconds
	}
	cfg.VideoMinTimeoutSeconds = max(MinVideoTimeoutSeconds, cfg.TimeoutSeconds)
	s.storeConfigCache(cfg, now)
	return cfg, nil
}

func (s *Service) storeConfigCache(cfg GatewayConfig, at time.Time) {
	s.cfgMu.Lock()
	s.cachedCfg = cfg
	s.cachedCfgAt = at
	s.cfgMu.Unlock()
}

// InvalidateConfigCache 主动清除内存中的网关配置缓存，强制下次读取回源数据库。
func (s *Service) InvalidateConfigCache() {
	s.cfgMu.Lock()
	s.cachedCfgAt = time.Time{}
	s.cfgMu.Unlock()
}

// UpdateConfig 校验并持久化网关路由策略、熔断阈值与超时秒数（平滑兼容一代遗留策略 health_first 等）。
func (s *Service) UpdateConfig(ctx context.Context, patch GatewayConfigPatchInput) (GatewayConfig, error) {
	cfg, err := s.GetConfig(ctx)
	if err != nil {
		return cfg, err
	}
	if patch.RoutingStrategy != nil {
		norm, ok := core.NormalizeRoutingStrategy(*patch.RoutingStrategy)
		if !ok {
			return cfg, fmt.Errorf("%w: 不支持的路由策略「%s」", ErrInvalidConfig, strings.TrimSpace(*patch.RoutingStrategy))
		}
		cfg.RoutingStrategy = norm
	}
	if patch.CircuitBreakerThreshold != nil {
		if *patch.CircuitBreakerThreshold < 1 || *patch.CircuitBreakerThreshold > 50 {
			return cfg, fmt.Errorf("%w: 熔断阈值需在 1~50 之间", ErrInvalidConfig)
		}
		cfg.CircuitBreakerThreshold = *patch.CircuitBreakerThreshold
	}
	if patch.CircuitBreakerCooldownSeconds != nil {
		if *patch.CircuitBreakerCooldownSeconds < 5 || *patch.CircuitBreakerCooldownSeconds > 3600 {
			return cfg, fmt.Errorf("%w: 熔断冷却秒数需在 5~3600 之间", ErrInvalidConfig)
		}
		cfg.CircuitBreakerCooldownSeconds = *patch.CircuitBreakerCooldownSeconds
	}
	if patch.MaxRetries != nil {
		if *patch.MaxRetries < 0 || *patch.MaxRetries > 10 {
			return cfg, fmt.Errorf("%w: 最大重试次数需在 0~10 之间", ErrInvalidConfig)
		}
		cfg.MaxRetries = *patch.MaxRetries
	}
	if patch.TimeoutSeconds != nil {
		if *patch.TimeoutSeconds < 5 || *patch.TimeoutSeconds > MaxTimeoutSeconds {
			return cfg, fmt.Errorf("%w: 超时秒数需在 5~%d 之间", ErrInvalidConfig, MaxTimeoutSeconds)
		}
		cfg.TimeoutSeconds = *patch.TimeoutSeconds
	}
	cfg.VideoMinTimeoutSeconds = max(MinVideoTimeoutSeconds, cfg.TimeoutSeconds)
	cfg.UpdatedAt = core.UTCNowISO()

	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(
			ctx,
			`INSERT INTO gateway_config (
				id, routing_strategy, circuit_breaker_threshold,
				circuit_breaker_cooldown_seconds, max_retries, timeout_seconds, updated_at
			) VALUES (1, ?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO UPDATE SET
				routing_strategy = excluded.routing_strategy,
				circuit_breaker_threshold = excluded.circuit_breaker_threshold,
				circuit_breaker_cooldown_seconds = excluded.circuit_breaker_cooldown_seconds,
				max_retries = excluded.max_retries,
				timeout_seconds = excluded.timeout_seconds,
				updated_at = excluded.updated_at`,
			cfg.RoutingStrategy, cfg.CircuitBreakerThreshold,
			cfg.CircuitBreakerCooldownSeconds, cfg.MaxRetries,
			cfg.TimeoutSeconds, cfg.UpdatedAt,
		)
		return execErr
	})
	if err != nil {
		return cfg, fmt.Errorf("保存网关配置失败: %w", err)
	}
	s.storeConfigCache(cfg, time.Now())
	s.callbackMu.RLock()
	onUpdated := s.onConfigUpdated
	s.callbackMu.RUnlock()
	if onUpdated != nil {
		onUpdated()
	}
	return cfg, nil
}

// LogRequest 记录单次统一网关调用计量与状态日志。
// 启用异步批写队列时，入队阶段纯内存零数据库查询（缺失 Mode 留待后台刷盘协程经只读连接统一补齐），彻底杜绝主写锁争用。
func (s *Service) LogRequest(ctx context.Context, entry GatewayRequestLog) {
	if s.store == nil || s.store.SQL == nil {
		return
	}
	if entry.ID == "" {
		entry.ID = "gwr-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	if entry.CreatedAt == "" {
		entry.CreatedAt = core.UTCNowISO()
	}
	entry = sanitizeRequestLogEntry(entry)
	// 异步队列不携带请求上下文，入队前保存鉴权时的绑定模式，避免批写时读到切换后的模式。
	if binding, ok := ctx.Value(fixedBindingContextKey{}).(fixedBinding); ok && entry.Mode == "" {
		entry.Mode = binding.mode
	}
	if entry.StatusCode != 200 || (entry.Mode != "" && entry.Mode != string(core.ModeLive)) {
		entry.timings = nativeTimings{}
	}
	if s.logWriter != nil && s.logWriter.enqueue(entry) {
		return
	}
	logCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	if entry.Mode == "" {
		entry.Mode = string(s.RuntimeMode(logCtx))
	}
	if entry.StatusCode != 200 || entry.Mode != string(core.ModeLive) {
		entry.timings = nativeTimings{}
	}
	if err := db.RunWithRetry(logCtx, 3, func() error {
		_, execErr := s.store.SQL.ExecContext(logCtx, insertRequestLogSQL, entry.insertArgs()...)
		return execErr
	}); err != nil {
		s.recordDroppedRequestLogs(1)
		slog.Warn("同步写入网关计量日志失败已丢弃", "log_id", entry.ID, "protocol", entry.Protocol, "error", RedactSecretText(err.Error()))
	}
}

// GetUsageStats 按当前运行模式与时间窗口聚合网关调用计量统计。
func (s *Service) GetUsageStats(ctx context.Context, windowHours int) (GatewayUsageStats, error) {
	if windowHours <= 0 {
		windowHours = 24
	}
	if windowHours > 720 {
		windowHours = 720
	}
	mode := string(s.RuntimeMode(ctx))
	cutoff := time.Now().UTC().Add(-time.Duration(windowHours) * time.Hour).Format("2006-01-02T15:04:05Z")

	stats := GatewayUsageStats{
		Mode:               mode,
		WindowHours:        windowHours,
		ProtocolCounts:     make(map[string]int64),
		OpenCircuitNodeIDs: s.OpenCircuitNodes(),
	}
	var avgLatency sql.NullFloat64
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT COUNT(1),
		        COALESCE(SUM(CASE WHEN status_code >= 200 AND status_code < 400 THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(CASE WHEN status_code = 429 THEN 1 ELSE 0 END), 0),
		        COALESCE(SUM(prompt_tokens), 0),
		        COALESCE(SUM(completion_tokens), 0),
		        AVG(latency_ms)
		 FROM gateway_requests WHERE mode = ? AND created_at >= ?`,
		mode, cutoff,
	).Scan(
		&stats.TotalRequests, &stats.SuccessRequests, &stats.ErrorRequests,
		&stats.RateLimitedRequests, &stats.TotalPromptTokens,
		&stats.TotalCompletionTokens, &avgLatency,
	)
	if err != nil {
		return stats, fmt.Errorf("聚合网关统计指标失败: %w", err)
	}
	if avgLatency.Valid {
		stats.AvgLatencyMS = float64(int(avgLatency.Float64*10+0.5)) / 10
	}

	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT protocol, COUNT(1) FROM gateway_requests WHERE mode = ? AND created_at >= ? GROUP BY protocol`,
		mode, cutoff,
	)
	if err != nil {
		return stats, err
	}
	defer rows.Close()
	for rows.Next() {
		var proto string
		var cnt int64
		if scanErr := rows.Scan(&proto, &cnt); scanErr != nil {
			return stats, scanErr
		}
		stats.ProtocolCounts[proto] = cnt
	}
	return stats, rows.Err()
}

// ListRequests 按当前模式分页查询最近网关请求流水（兼容旧签名）。
func (s *Service) ListRequests(ctx context.Context, limit int) ([]GatewayRequestLog, error) {
	items, _, err := s.ListRequestsFiltered(ctx, GatewayRequestQuery{Limit: limit})
	return items, err
}

// ListRequestsFiltered 支持按模型、协议、状态分组、密钥编号与时间窗口多维筛选分页查询请求流水。
func (s *Service) ListRequestsFiltered(ctx context.Context, q GatewayRequestQuery) ([]GatewayRequestLog, int, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > 100000 {
		offset = 100000
	}

	mode := string(s.RuntimeMode(ctx))
	where := []string{`mode = ?`}
	args := []any{mode}

	if m := strings.TrimSpace(q.Model); m != "" {
		where = append(where, `LOWER(model) LIKE ? ESCAPE '\'`)
		args = append(args, "%"+escapeSQLLikePattern(strings.ToLower(m))+"%")
	}
	if p := strings.TrimSpace(q.Protocol); p != "" && !strings.EqualFold(p, "all") {
		// 写入时已统一小写，这里直接等值比较才能命中 (mode, protocol, created_at) 索引。
		where = append(where, `protocol = ?`)
		args = append(args, strings.ToLower(p))
	}
	if k := strings.TrimSpace(q.KeyID); k != "" {
		where = append(where, `key_id = ?`)
		args = append(args, k)
	}
	if q.Hours > 0 {
		hours := min(q.Hours, 24*90)
		since := time.Now().UTC().Add(-time.Duration(hours) * time.Hour).Format("2006-01-02T15:04:05Z")
		where = append(where, `created_at >= ?`)
		args = append(args, since)
	}
	switch strings.ToLower(strings.TrimSpace(q.StatusGroup)) {
	case "2xx":
		where = append(where, `status_code >= 200 AND status_code < 300`)
	case "429":
		where = append(where, `status_code = 429`)
	case "4xx":
		where = append(where, `status_code >= 400 AND status_code < 500`)
	case "5xx":
		where = append(where, `status_code >= 500`)
	case "error":
		where = append(where, `status_code >= 400`)
	}

	whereSQL := strings.Join(where, " AND ")
	var totalMatched int
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM gateway_requests WHERE `+whereSQL, args...).Scan(&totalMatched); err != nil {
		return nil, 0, err
	}

	listArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT id, protocol, model, COALESCE(node_id, ''), COALESCE(key_id, ''), routing_strategy,
		        status_code, prompt_tokens, completion_tokens, latency_ms, mode, COALESCE(error_message, ''), created_at
		 FROM gateway_requests WHERE `+whereSQL+` ORDER BY created_at DESC LIMIT ? OFFSET ?`,
		listArgs...,
	)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	items := make([]GatewayRequestLog, 0)
	for rows.Next() {
		var r GatewayRequestLog
		if scanErr := rows.Scan(
			&r.ID, &r.Protocol, &r.Model, &r.NodeID, &r.KeyID, &r.RoutingStrategy,
			&r.StatusCode, &r.PromptTokens, &r.CompletionTokens, &r.LatencyMS,
			&r.Mode, &r.ErrorMessage, &r.CreatedAt,
		); scanErr != nil {
			return nil, 0, scanErr
		}
		items = append(items, r)
	}
	return items, totalMatched, rows.Err()
}

// PruneRequests 按天数清理当前运行模式下超期的网关调用流水记录。
// 在短写事务内通过 core.ReadRuntimeMode 严格读取生效模式，读库出错立即中止，严禁静默回退默认生产模式跨模式误删。
func (s *Service) PruneRequests(ctx context.Context, olderThanDays int) (int, error) {
	if olderThanDays < 1 || olderThanDays > 3650 {
		return 0, fmt.Errorf("%w: older_than_days 必须在 1~3650 天之间", ErrInvalidRequest)
	}
	cutoff := time.Now().UTC().Add(-time.Duration(olderThanDays) * 24 * time.Hour).Format("2006-01-02T15:04:05Z")
	var deleted int64
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		mode, err := core.ReadRuntimeMode(ctx, tx, s.defaultMode)
		if err != nil {
			return fmt.Errorf("读取清理流水的运行模式失败: %w", err)
		}
		res, execErr := tx.ExecContext(ctx, `DELETE FROM gateway_requests WHERE mode = ? AND created_at < ?`, string(mode), cutoff)
		if execErr != nil {
			return execErr
		}
		affected, err := res.RowsAffected()
		if err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		deleted = affected
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("清理网关历史流水失败: %w", err)
	}
	return int(deleted), nil
}

// GetModelMetrics 按模型与协议聚合指定时间窗口内的调用量、成功率、平均耗时与词元消耗。
func (s *Service) GetModelMetrics(ctx context.Context, hours, limit int) ([]GatewayModelMetric, error) {
	if hours <= 0 {
		hours = 24
	}
	if hours > 24*30 {
		hours = 24 * 30
	}
	if limit <= 0 {
		limit = 20
	}
	if limit > 100 {
		limit = 100
	}
	mode := string(s.RuntimeMode(ctx))
	since := time.Now().UTC().Add(-time.Duration(hours) * time.Hour).Format("2006-01-02T15:04:05Z")
	rows, err := s.store.Reader().QueryContext(ctx, `
SELECT model, protocol,
       COUNT(*) AS total_cnt,
       COALESCE(SUM(CASE WHEN status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END), 0) AS ok_cnt,
       COALESCE(SUM(CASE WHEN status_code >= 400 THEN 1 ELSE 0 END), 0) AS err_cnt,
       COALESCE(AVG(latency_ms), 0) AS avg_lat,
       COALESCE(SUM(prompt_tokens), 0) AS sum_pt,
       COALESCE(SUM(completion_tokens), 0) AS sum_ct
FROM gateway_requests
WHERE mode = ? AND created_at >= ?
GROUP BY model, protocol
ORDER BY total_cnt DESC, model ASC
LIMIT ?`, mode, since, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	items := make([]GatewayModelMetric, 0)
	for rows.Next() {
		var m GatewayModelMetric
		if scanErr := rows.Scan(&m.Model, &m.Protocol, &m.TotalRequests, &m.SuccessRequests, &m.ErrorRequests, &m.AvgLatencyMS, &m.PromptTokens, &m.CompletionTokens); scanErr != nil {
			return nil, scanErr
		}
		if m.TotalRequests > 0 {
			m.SuccessRate = float64(int(float64(m.SuccessRequests)*10000.0/float64(m.TotalRequests)+0.5)) / 100.0
		}
		m.AvgLatencyMS = float64(int(m.AvgLatencyMS*10.0+0.5)) / 10.0
		items = append(items, m)
	}
	return items, rows.Err()
}

// GetStatusBreakdown 统计指定时间窗口内网关请求响应状态码分布（2xx / 429 / 4xx / 5xx / other）。
func (s *Service) GetStatusBreakdown(ctx context.Context, hours int) (GatewayStatusBreakdown, error) {
	if hours <= 0 {
		hours = 24
	}
	if hours > 24*30 {
		hours = 24 * 30
	}
	mode := string(s.RuntimeMode(ctx))
	since := time.Now().UTC().Add(-time.Duration(hours) * time.Hour).Format("2006-01-02T15:04:05Z")
	out := GatewayStatusBreakdown{
		Mode:        mode,
		WindowHours: hours,
	}
	err := s.store.Reader().QueryRowContext(ctx, `
SELECT COUNT(*),
       COALESCE(SUM(CASE WHEN status_code >= 200 AND status_code < 300 THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status_code = 429 THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status_code >= 400 AND status_code < 500 AND status_code != 429 THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status_code >= 500 THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status_code < 200 OR (status_code >= 300 AND status_code < 400) THEN 1 ELSE 0 END), 0)
FROM gateway_requests
WHERE mode = ? AND created_at >= ?`, mode, since).Scan(
		&out.TotalRequests, &out.Status2xx, &out.Status429, &out.Status4xx, &out.Status5xx, &out.StatusOther,
	)
	return out, err
}

// ListPlaygroundTasks 按当前运行模式查询试验场多模态测试历史记录（默认裁剪 >4096B 的 data: URI 提速列表 20 倍）。
func (s *Service) ListPlaygroundTasks(ctx context.Context, taskType string, limit int, includeArtifacts ...bool) ([]PlaygroundTask, error) {
	keepFull := len(includeArtifacts) > 0 && includeArtifacts[0]
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	reader := s.store.Reader()
	mode, err := core.ReadRuntimeMode(ctx, reader, s.defaultMode)
	if err != nil {
		return nil, fmt.Errorf("读取试验场归档运行模式失败: %w", err)
	}
	query := `SELECT id, task_type, model, prompt, params_json, status, output_text,
	                 artifact_meta_json, COALESCE(node_id, ''), mode, created_at
	          FROM playground_tasks WHERE mode = ?`
	args := []any{string(mode)}
	if cleanType := strings.ToLower(strings.TrimSpace(taskType)); cleanType != "" && cleanType != "all" {
		query += ` AND task_type = ?`
		args = append(args, cleanType)
	}
	query += ` ORDER BY created_at DESC LIMIT ?`
	args = append(args, limit)

	rows, err := reader.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]PlaygroundTask, 0)
	for rows.Next() {
		var t PlaygroundTask
		var paramsJSON, metaJSON string
		if scanErr := rows.Scan(
			&t.ID, &t.TaskType, &t.Model, &t.Prompt, &paramsJSON, &t.Status,
			&t.OutputText, &metaJSON, &t.NodeID, &t.Mode, &t.CreatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		t.Params = map[string]any{}
		t.ArtifactMeta = map[string]any{}
		_ = json.Unmarshal([]byte(paramsJSON), &t.Params)
		_ = json.Unmarshal([]byte(metaJSON), &t.ArtifactMeta)
		// 历史迁移数据可能存有字面量 'null'，json.Unmarshal 会将已初始化映射置为 nil，反序列化后须再次兜底。
		if t.Params == nil {
			t.Params = map[string]any{}
		}
		if t.ArtifactMeta == nil {
			t.ArtifactMeta = map[string]any{}
		}
		if !keepFull {
			trimPlaygroundTaskArtifacts(&t)
		}
		items = append(items, t)
	}
	return items, rows.Err()
}

func trimPlaygroundTaskArtifacts(t *PlaygroundTask) {
	if t.ArtifactMeta == nil {
		t.ArtifactMeta = map[string]any{}
	}
	trimmedAny := false
	if isLargeDataURI(t.OutputText) {
		origBytes := len(t.OutputText)
		t.OutputText = fmt.Sprintf("[已省略 %d 字节内联媒体数据，传 include_artifacts=true 获取完整体]", origBytes)
		t.ArtifactMeta["output_original_bytes"] = origBytes
		trimmedAny = true
	}
	if trimmedMeta, changed := trimLargeDataURIsInValue(t.ArtifactMeta); changed {
		if m, ok := trimmedMeta.(map[string]any); ok {
			t.ArtifactMeta = m
		}
		trimmedAny = true
	}
	if trimmedAny {
		t.ArtifactMeta["artifact_truncated"] = true
	}
}

func isLargeDataURI(s string) bool {
	return len(s) > PlaygroundArtifactTrimBytes && strings.HasPrefix(strings.TrimSpace(s), "data:")
}

func trimLargeDataURIsInValue(v any) (any, bool) {
	switch x := v.(type) {
	case string:
		if isLargeDataURI(x) {
			return fmt.Sprintf("[已省略 %d 字节内联媒体数据]", len(x)), true
		}
		return x, false
	case map[string]any:
		changed := false
		out := make(map[string]any, len(x))
		for k, val := range x {
			nv, ch := trimLargeDataURIsInValue(val)
			if ch {
				changed = true
			}
			out[k] = nv
		}
		return out, changed
	case []any:
		changed := false
		out := make([]any, len(x))
		for i, item := range x {
			nv, ch := trimLargeDataURIsInValue(item)
			if ch {
				changed = true
			}
			out[i] = nv
		}
		return out, changed
	default:
		return v, false
	}
}

// CreatePlaygroundTask 持久化一条试验场测试历史产物。
func (s *Service) CreatePlaygroundTask(ctx context.Context, in PlaygroundTaskCreateInput) (PlaygroundTask, error) {
	taskType := strings.ToLower(strings.TrimSpace(in.TaskType))
	if taskType == "" {
		taskType = "chat"
	}
	model := strings.TrimSpace(in.Model)
	prompt := strings.TrimSpace(in.Prompt)
	if model == "" || prompt == "" {
		return PlaygroundTask{}, fmt.Errorf("%w: 模型名称与提示词均不能为空", ErrInvalidRequest)
	}
	status := strings.TrimSpace(in.Status)
	if status == "" {
		status = "completed"
	}
	params := in.Params
	if params == nil {
		params = map[string]any{}
	}
	meta := in.ArtifactMeta
	if meta == nil {
		meta = map[string]any{}
	}
	paramsBytes, _ := json.Marshal(params)
	metaBytes, _ := json.Marshal(meta)

	task := PlaygroundTask{
		ID:           "pg-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		TaskType:     taskType,
		Model:        model,
		Prompt:       prompt,
		Params:       params,
		Status:       status,
		OutputText:   in.OutputText,
		ArtifactMeta: meta,
		NodeID:       strings.TrimSpace(in.NodeID),
		CreatedAt:    core.UTCNowISO(),
	}
	err := db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		mode, err := core.ReadRuntimeMode(ctx, tx, s.defaultMode)
		if err != nil {
			return fmt.Errorf("读取试验场归档运行模式失败: %w", err)
		}
		task.Mode = string(mode)
		_, execErr := tx.ExecContext(
			ctx,
			`INSERT INTO playground_tasks (
				id, task_type, model, prompt, params_json, status,
				output_text, artifact_meta_json, node_id, mode, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULLIF(?, ''), ?, ?)`,
			task.ID, task.TaskType, task.Model, task.Prompt, string(paramsBytes),
			task.Status, task.OutputText, string(metaBytes), task.NodeID,
			task.Mode, task.CreatedAt,
		)
		if execErr != nil {
			return execErr
		}
		return tx.Commit()
	})
	if err != nil {
		return PlaygroundTask{}, fmt.Errorf("保存试验场任务历史失败: %w", err)
	}
	return task, nil
}

// DeletePlaygroundTask 删除指定试验场历史记录。
func (s *Service) DeletePlaygroundTask(ctx context.Context, id string) error {
	cleanID := strings.TrimSpace(id)
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM playground_tasks WHERE id = ?`, cleanID)
		if execErr != nil {
			return execErr
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil {
		return err
	}
	if affected == 0 {
		return ErrPlaygroundNotFound
	}
	return nil
}
