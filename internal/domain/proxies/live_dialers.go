package proxies

import (
	"context"
	"strings"
	"sync"
)

// liveDialerRegistry 登记正在被抢卡任务使用的节点拨号器，并按节点与全局维护单调递增的失效代数；
// 当节点凭据更新、停用、删除或收到全量失效广播时立即递增代数并关闭本机在用实例，违背"停用即生效"或复用僵尸拨号器的路径会被即时阻断。
type liveDialerRegistry struct {
	mu     sync.Mutex
	byID   map[string]map[*RegionDialer]struct{}
	gen    map[string]uint64
	allGen uint64
}

func (s *Service) liveDialers() *liveDialerRegistry {
	s.liveOnce.Do(func() {
		s.live = &liveDialerRegistry{
			byID: make(map[string]map[*RegionDialer]struct{}),
			gen:  make(map[string]uint64),
		}
	})
	return s.live
}

// SetOnNodesInvalidated 注册代理节点凭据变更、停用或删除后的失效回调（供上层抢卡拨号器池驱逐缓存与集群跨副本广播）。
func (s *Service) SetOnNodesInvalidated(fn func(nodeIDs []string)) {
	if s == nil {
		return
	}
	s.invalidCbMu.Lock()
	s.onNodesInvalidated = fn
	s.invalidCbMu.Unlock()
}

// DialerGeneration 返回指定代理节点当前的拨号器失效代数（含全局失效代数）；每次凭据更新、停用、删除或全量失效都会严格单调递增。
func (s *Service) DialerGeneration(nodeID string) uint64 {
	id := strings.TrimSpace(nodeID)
	if s == nil || id == "" {
		return 0
	}
	reg := s.liveDialers()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return reg.allGen + reg.gen[id]
}

// InvalidateLocalNodes 仅在本进程内递增节点拨号器代数并关闭其在用拨号器（不再次触发失效回调），
// 供集群控制面收到其他副本的失效广播后执行本机清理，严防广播回环。
func (s *Service) InvalidateLocalNodes(nodeIDs ...string) int {
	if s == nil {
		return 0
	}
	cleanIDs := normalizeInvalidatedNodeIDs(nodeIDs)
	if len(cleanIDs) == 0 {
		return 0
	}
	return s.invalidateLocalNodes(cleanIDs)
}

// InvalidateAllLocalNodes 在本进程内递增全局拨号器失效代数并关闭全部在用节点拨号器（不再次触发失效回调），
// 供集群控制面收到空目标或大批量全量代理失效广播时执行本机全量清理，严防广播回环。
func (s *Service) InvalidateAllLocalNodes() int {
	if s == nil {
		return 0
	}
	reg := s.liveDialers()
	var victims []*RegionDialer
	reg.mu.Lock()
	reg.allGen++
	for _, set := range reg.byID {
		for rd := range set {
			victims = append(victims, rd)
		}
	}
	reg.mu.Unlock()
	for _, rd := range victims {
		_ = rd.Close()
	}
	return len(victims)
}

// trackDialer 登记新建的节点拨号器并绑定当前代数；关闭时自动注销。
func (s *Service) trackDialer(rd *RegionDialer) *RegionDialer {
	if rd == nil || rd.IsDirect || rd.Dialer == nil || rd.NodeID == "" {
		return rd
	}
	reg := s.liveDialers()
	// 先挂好注销回调再登记：登记后即可能被 closeLiveDialers 关闭，回调为空会让表项永远无法注销。
	rd.onClose = func() {
		reg.mu.Lock()
		if cur := reg.byID[rd.NodeID]; cur != nil {
			delete(cur, rd)
			if len(cur) == 0 {
				delete(reg.byID, rd.NodeID)
			}
		}
		reg.mu.Unlock()
	}
	reg.mu.Lock()
	rd.Generation = reg.allGen + reg.gen[rd.NodeID]
	set := reg.byID[rd.NodeID]
	if set == nil {
		set = make(map[*RegionDialer]struct{})
		reg.byID[rd.NodeID] = set
	}
	set[rd] = struct{}{}
	reg.mu.Unlock()
	return rd
}

// 先登记，后强制走主写库复核快照（彻底消除主从只读副本复制延迟导致的停用/换密逃逸）。
// 复核之前发生的变更由查主库兜底，之后的变更由关闭通知接管。
func (s *Service) trackCurrentDialer(ctx context.Context, rd *RegionDialer, snapshot string) (*RegionDialer, error) {
	s.trackDialer(rd)
	var valid bool
	err := s.store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM proxy_nodes n LEFT JOIN proxy_subscriptions s ON s.id=n.subscription_id
		WHERE n.id=? AND n.enabled=1 AND COALESCE(s.enabled,1)=1 AND n.config_encrypted=? AND (?='' OR UPPER(n.region_code)=?))`, rd.NodeID, snapshot, rd.RegionCode, strings.ToUpper(rd.RegionCode)).Scan(&valid)
	if err != nil || !valid || rd.IsClosed() {
		_ = rd.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrNoAvailableNode
	}
	return rd, nil
}

// closeLiveDialers 递增指定节点代数、关闭本机全部在用拨号器，并在锁外触发失效回调通知上层抢卡池与集群广播。
func (s *Service) closeLiveDialers(nodeIDs ...string) int {
	if s == nil {
		return 0
	}
	cleanIDs := normalizeInvalidatedNodeIDs(nodeIDs)
	if len(cleanIDs) == 0 {
		return 0
	}
	closed := s.invalidateLocalNodes(cleanIDs)
	s.invalidCbMu.RLock()
	cb := s.onNodesInvalidated
	s.invalidCbMu.RUnlock()
	if cb != nil {
		cp := make([]string, len(cleanIDs))
		copy(cp, cleanIDs)
		cb(cp)
	}
	return closed
}

func (s *Service) invalidateLocalNodes(cleanIDs []string) int {
	reg := s.liveDialers()
	var victims []*RegionDialer
	reg.mu.Lock()
	for _, id := range cleanIDs {
		reg.gen[id]++
		for rd := range reg.byID[id] {
			victims = append(victims, rd)
		}
	}
	reg.mu.Unlock()
	for _, rd := range victims {
		_ = rd.Close()
	}
	return len(victims)
}

func normalizeInvalidatedNodeIDs(nodeIDs []string) []string {
	if len(nodeIDs) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(nodeIDs))
	out := make([]string, 0, len(nodeIDs))
	for _, raw := range nodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			continue
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	return out
}

const maxTrackedDialerGenerations = 4096

// pruneDeletedDialerGenerations 对已永久删除且无活跃句柄的节点执行代数表有界回收：
// 当表规模超过上限时，将拟淘汰条目的最高代数安全折入全局 allGen 后删除，保证 DialerGeneration 严格单调永不倒退且内存有界。
func (s *Service) pruneDeletedDialerGenerations(nodeIDs ...string) {
	if s == nil || len(nodeIDs) == 0 {
		return
	}
	reg := s.liveDialers()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	if len(reg.gen) <= maxTrackedDialerGenerations {
		return
	}
	var maxEvicted uint64
	evicted := make([]string, 0, len(nodeIDs))
	for _, raw := range nodeIDs {
		id := strings.TrimSpace(raw)
		if id == "" || len(reg.byID[id]) > 0 {
			continue
		}
		if g, ok := reg.gen[id]; ok {
			if g > maxEvicted {
				maxEvicted = g
			}
			evicted = append(evicted, id)
		}
	}
	if len(evicted) == 0 {
		return
	}
	// 将淘汰条目的最大增量并入全局代数并扣减其他保留条目，确保所有节点总代数只增不减。
	reg.allGen += maxEvicted
	for _, id := range evicted {
		delete(reg.gen, id)
	}
	for id, g := range reg.gen {
		if g > maxEvicted {
			reg.gen[id] = g - maxEvicted
		} else {
			delete(reg.gen, id)
		}
	}
}

// LiveDialerCountForTest 返回指定节点当前登记的在用拨号器数量。
func (s *Service) LiveDialerCountForTest(nodeID string) int {
	reg := s.liveDialers()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return len(reg.byID[nodeID])
}
