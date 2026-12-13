package pool

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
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
	data                RemoteNodeObservation
}

type remoteNodeCache struct {
	lifetime  context.Context
	probe     func(context.Context, RemoteNodeTarget) (RemoteNodeObservation, error)
	slots     chan struct{}
	mu        sync.Mutex
	records   map[remoteNodeKey]*remoteRecord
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
		n.AccountID == nil || n.ColabEndpoint == nil || !(strings.HasPrefix(n.ID, "node-colab-") || strings.HasPrefix(n.ID, "node-adopt-") || strings.HasPrefix(n.ID, "node-orphan-")) {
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
	if schedule && (rec == nil || !rec.running && now.Sub(rec.attempted) >= remoteRefresh) {
		if rec != nil || len(c.records) < maxRemoteRecords {
			select {
			case c.slots <- struct{}{}:
				if rec == nil {
					rec = &remoteRecord{}
					c.records[k] = rec
				}
				rec.running = true
				rec.attempted = now
				go s.refreshObservation(c, k, rec)
			default:
				// 本轮没有可用名额时不记失败，留给下次列表刷新。
			}
		}
	}
	if rec == nil || rec.observed.IsZero() || now.Before(rec.observed) || now.Sub(rec.observed) >= remoteTTL {
		c.mu.Unlock()
		return
	}
	data, at := rec.data, rec.observed
	c.mu.Unlock()
	applyRemoteObservation(n, data, at)
}

func (s *Service) refreshObservation(c *remoteNodeCache, k remoteNodeKey, rec *remoteRecord) {
	ctx, cancel := context.WithTimeout(c.lifetime, 30*time.Second)
	defer cancel()
	data, err := c.probe(ctx, k.RemoteNodeTarget)
	if err == nil {
		data = cleanRemoteObservation(data)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	<-c.slots
	rec.running = false
	if err != nil || ctx.Err() != nil {
		rec.data = RemoteNodeObservation{}
		rec.observed = time.Time{}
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
		if last, ok := parseISOUTC(n.LastHeartbeatAt); ok && last.After(observed) && (n.vramUsedObserved || n.gpuUtilObserved) {
			return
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
