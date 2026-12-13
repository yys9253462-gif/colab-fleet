package pool

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// RemoteNodeTarget 只传递核验实例所需的身份，不能据此创建或迁移本地部署。
type RemoteNodeTarget struct {
	NodeID, AccountID, Endpoint, SessionName string
}

// RemoteNodeObservation 中只有明确的开卡回执才能填 StartedAt。机器启动时间只能作为估计。
type RemoteNodeObservation struct {
	Models                 []string
	StartedAt, EstimatedAt time.Time
	Telemetry              *TelemetrySnapshot
}

const (
	remoteRefresh    = 3 * time.Minute
	remoteTTL        = 5 * time.Minute
	maxRemoteRecords = 256
)

type remoteNodeKey struct {
	RemoteNodeTarget
	created string
}

type remoteRecord struct {
	attempted, observed time.Time
	running             bool
	failed              bool
	data                RemoteNodeObservation
}

type remoteNodeCache struct {
	lifetime  context.Context
	probe     func(context.Context, RemoteNodeTarget) (RemoteNodeObservation, error)
	slots     chan struct{}
	mu        sync.Mutex
	records   map[remoteNodeKey]*remoteRecord
	pending   []remoteNodeKey
	wg        sync.WaitGroup
	nextSweep time.Time
}

// SetRemoteNodeProbe 注入只读观测器。异步任务跟随服务生命周期，页面断开不影响后续轮询。
func (s *Service) SetRemoteNodeProbe(lifetime context.Context, probe func(context.Context, RemoteNodeTarget) (RemoteNodeObservation, error)) {
	if lifetime == nil || probe == nil {
		s.remote.Store(nil)
		return
	}
	s.remote.Store(&remoteNodeCache{lifetime: lifetime, probe: probe, slots: make(chan struct{}, 2), records: make(map[remoteNodeKey]*remoteRecord)})
}

// RefreshRemoteNodes 在账号同步提交后调用，只排队，不等待远端。
func (s *Service) RefreshRemoteNodes(ctx context.Context, accountID string) error {
	if s.remote.Load() == nil || strings.TrimSpace(accountID) == "" || s.effectiveMode(ctx) != core.ModeLive {
		return nil
	}
	rows, err := s.store.Reader().QueryContext(ctx, nodeSelectColumns+`
		WHERE n.account_id=? AND n.source_type='colab' AND n.mode='live'
		  AND n.status IN ('running','warm') AND NOT EXISTS (
			SELECT 1 FROM recipe_deployments d WHERE d.node_id=n.id
			  AND d.mode=n.mode AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`))`, accountID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		n, err := s.scanNodeRow(rows)
		if err != nil {
			return err
		}
		s.observeRemoteNode(&n, true)
	}
	return rows.Err()
}

func remoteKey(n *NodeOut) (remoteNodeKey, bool) {
	if !n.remoteEligible || n.SourceType != "colab" || n.Mode != "live" || (n.Status != "running" && n.Status != "warm") ||
		n.AccountID == nil || n.ColabEndpoint == nil || !(strings.HasPrefix(n.ID, "node-colab-") || strings.HasPrefix(n.ID, "node-race-") || strings.HasPrefix(n.ID, "node-adopt-") || strings.HasPrefix(n.ID, "node-orphan-")) {
		return remoteNodeKey{}, false
	}
	target := RemoteNodeTarget{NodeID: n.ID, AccountID: *n.AccountID, Endpoint: *n.ColabEndpoint}
	if n.CLISessionName != nil {
		target.SessionName = *n.CLISessionName
	}
	return remoteNodeKey{target, n.CreatedAt}, true
}

func (s *Service) observeRemoteNode(n *NodeOut, schedule bool) {
	c := s.remote.Load()
	if c == nil || c.lifetime.Err() != nil {
		return
	}
	k, ok := remoteKey(n)
	if !ok {
		return
	}
	now := s.nowUTC()
	c.mu.Lock()
	if !now.Before(c.nextSweep) {
		c.nextSweep = now.Add(time.Minute)
		for key, r := range c.records {
			if !r.running && now.Sub(r.attempted) >= remoteTTL && now.Sub(r.observed) >= remoteTTL {
				delete(c.records, key)
			}
		}
	}
	rec := c.records[k]
	interval := remoteRefresh
	if rec != nil && rec.failed {
		interval = 30 * time.Second
	}
	if schedule && (rec == nil || !rec.running && now.Sub(rec.attempted) >= interval) && !slices.Contains(c.pending, k) &&
		(len(c.pending)+len(c.records) < maxRemoteRecords || rec != nil && len(c.pending) < maxRemoteRecords) {
		c.pending = append(c.pending, k)
		s.dispatchRemoteLocked(c)
		rec = c.records[k]
	}
	if rec == nil || rec.observed.IsZero() || now.Before(rec.observed) || now.Sub(rec.observed) >= remoteTTL {
		c.mu.Unlock()
		return
	}
	data, at := rec.data, rec.observed
	c.mu.Unlock()
	applyRemoteObservation(n, data, at)
}

// 同一节点只排队一次，等待名额不占用协程和实际探测超时预算。
func (s *Service) dispatchRemoteLocked(c *remoteNodeCache) {
	for len(c.pending) > 0 && len(c.slots) < cap(c.slots) && c.lifetime.Err() == nil && s.remote.Load() == c {
		key := c.pending[0]
		c.pending = c.pending[1:]
		rec := c.records[key]
		if rec == nil {
			rec = &remoteRecord{}
			c.records[key] = rec
		}
		c.slots <- struct{}{}
		rec.running = true
		rec.attempted = s.nowUTC()
		c.wg.Go(func() { s.refreshObservation(c, key, rec) })
	}
}

// InvalidateRemoteNode 主动清理指定节点的远端观测缓存与待探测队列，
// 防止节点停机、核对清理、删除或重置显卡后继续回显过期的远端模型与显存观测数据。
func (s *Service) InvalidateRemoteNode(nodeID string) {
	cleanID := strings.TrimSpace(nodeID)
	if s == nil || cleanID == "" {
		return
	}
	c := s.remote.Load()
	if c == nil {
		return
	}
	c.mu.Lock()
	for key := range c.records {
		if key.NodeID == cleanID {
			delete(c.records, key)
		}
	}
	if len(c.pending) > 0 {
		filtered := c.pending[:0]
		for _, key := range c.pending {
			if key.NodeID != cleanID {
				filtered = append(filtered, key)
			}
		}
		clear(c.pending[len(filtered):])
		c.pending = filtered
	}
	c.mu.Unlock()
}

// WaitRemoteNodeProbes 在取消探测生命周期后调用。与最后一次派发互斥，关库前等候写回退出。
func (s *Service) WaitRemoteNodeProbes() {
	if c := s.remote.Swap(nil); c != nil {
		c.mu.Lock()
		c.pending = nil
		c.mu.Unlock()
		c.wg.Wait()
	}
}

func (s *Service) refreshObservation(c *remoteNodeCache, k remoteNodeKey, rec *remoteRecord) {
	ctx, cancel := context.WithTimeout(c.lifetime, 30*time.Second)
	defer cancel()
	data, err := c.probe(ctx, k.RemoteNodeTarget)
	if err == nil {
		data = cleanRemoteObservation(data)
		if started := data.StartedAt; s.store != nil && s.remote.Load() == c && started.Unix() > 0 && !started.After(s.nowUTC()) {
			// 仅明确开卡回执允许持久化。匹配原节点、纳管时刻和别名，防止旧回执回填到重建实例。
			// 持久化独立使用写锁重试且与内存观测解耦，写库瞬时受阻时绝不丢弃刚采集的远端模型与遥测样本。
			if created, ok := parseISOUTC(k.created); ok && !started.After(created.Add(time.Minute)) {
				stamp := started.UTC().Format(time.RFC3339)
				_ = db.RunWithRetry(ctx, 3, func() error {
					_, execErr := s.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET runtime_started_at=? WHERE id=? AND account_id=? AND colab_endpoint=? AND created_at=?
						AND COALESCE(cli_session_name,'')=? AND runtime_started_at IS NULL AND source_type='colab' AND mode='live' AND status IN ('running','warm')
						AND NOT EXISTS(SELECT 1 FROM pool_nodes old WHERE old.source_type='colab' AND old.mode='live' AND old.account_id=? AND old.colab_endpoint=?
						AND old.status='stopped' AND old.verified_stopped=1 AND old.updated_at>=?)`, stamp, k.NodeID, k.AccountID, k.Endpoint, k.created, k.SessionName, k.AccountID, k.Endpoint, stamp)
					return execErr
				})
			}
		}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	defer s.dispatchRemoteLocked(c)
	<-c.slots
	rec.running = false
	if c.records[k] != rec {
		// 探测在途期间该节点缓存已被主动失效，丢弃旧快照避免覆盖重置后的最新视图。
		return
	}
	rec.failed = err != nil || ctx.Err() != nil
	if rec.failed {
		// 未过期的最后成功样本仍按原时间展示，不因失败延长有效期。
		return
	}
	rec.observed = s.nowUTC()
	rec.data = data
}

func cleanRemoteObservation(raw RemoteNodeObservation) RemoteNodeObservation {
	out := RemoteNodeObservation{StartedAt: raw.StartedAt, EstimatedAt: raw.EstimatedAt}
	for _, m := range raw.Models[:min(128, len(raw.Models))] {
		m = strings.TrimSpace(m)
		if m == "" || len(m) > 256 || strings.ContainsFunc(m, unicode.IsControl) || SanitizeLogError(m, 0) != m || slices.Contains(out.Models, m) {
			continue
		}
		out.Models = append(out.Models, m)
		if len(out.Models) == 64 {
			break
		}
	}
	t := raw.Telemetry
	if t != nil && t.VRAMTotalGB > 0 && t.VRAMTotalGB <= 4096 && t.VRAMUsedGB >= 0 && t.VRAMUsedGB <= t.VRAMTotalGB && t.GPUUtilPercent >= 0 && t.GPUUtilPercent <= 100 {
		v := *t
		v.GPUTemperatureC = nil
		if t.GPUTemperatureC != nil && *t.GPUTemperatureC >= 0 && *t.GPUTemperatureC <= 150 {
			temp := *t.GPUTemperatureC
			v.GPUTemperatureC = &temp
		}
		out.Telemetry = &v
	}
	return out
}

func applyRemoteObservation(n *NodeOut, data RemoteNodeObservation, observed time.Time) {
	if n.RuntimeStartedAt == nil {
		created, ok := parseISOUTC(n.CreatedAt)
		usable := func(at time.Time) bool {
			return ok && at.Unix() > 0 && !at.After(created.Add(time.Minute)) && !at.After(observed)
		}
		if usable(data.StartedAt) {
			stamp := data.StartedAt.UTC().Format(time.RFC3339)
			n.RuntimeStartedAt = &stamp
		} else if usable(data.EstimatedAt) {
			stamp := data.EstimatedAt.UTC().Format(time.RFC3339)
			n.RuntimeEstimatedAt = &stamp
		}
	}
	n.RemoteModels = slices.Clone(data.Models)
	if data.Telemetry != nil || len(data.Models) > 0 || n.RuntimeEstimatedAt != nil || !data.StartedAt.IsZero() {
		stamp := observed.UTC().Format(time.RFC3339)
		n.RemoteObservedAt = &stamp
	}
	if t := data.Telemetry; t != nil {
		if n.vramUsedObserved || n.gpuUtilObserved {
			if last, ok := parseISOUTC(n.LastHeartbeatAt); ok && last.After(observed) {
				return
			}
			// 节点重置显卡等操作会回写实测显存并推进 updated_at（未必改 last_heartbeat_at），不得被旧观测缓存覆盖。
			if updated, ok := parseISOUTC(n.UpdatedAt); ok && updated.After(observed) {
				return
			}
		}
		n.VRAMTotalGB = t.VRAMTotalGB
		n.VRAMUsedGB = t.VRAMUsedGB
		n.VRAMPercent = CalcVRAMPercent(t.VRAMUsedGB, t.VRAMTotalGB)
		n.GPUUtilPercent = t.GPUUtilPercent
		if t.GPUTemperatureC != nil {
			temp := *t.GPUTemperatureC
			n.GPUTemperatureC = &temp
		}
	}
}
