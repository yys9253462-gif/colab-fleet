package proxies

import (
	"context"
	"strings"
	"sync"
)

// liveDialerRegistry 登记正在被抢卡任务使用的节点拨号器，节点被删除或停用时立即关闭，
// 否则独立的内嵌代理实例会一直转发到任务结束，违背管理员"停用即生效"的预期。
type liveDialerRegistry struct {
	mu   sync.Mutex
	byID map[string]map[*RegionDialer]struct{}
}

func (s *Service) liveDialers() *liveDialerRegistry {
	s.liveOnce.Do(func() {
		s.live = &liveDialerRegistry{byID: make(map[string]map[*RegionDialer]struct{})}
	})
	return s.live
}

// trackDialer 登记新建的节点拨号器；关闭时自动注销。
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
	set := reg.byID[rd.NodeID]
	if set == nil {
		set = make(map[*RegionDialer]struct{})
		reg.byID[rd.NodeID] = set
	}
	set[rd] = struct{}{}
	reg.mu.Unlock()
	return rd
}

// 先登记，后复核快照。复核之前发生的变更由查库兜底，之后的变更由关闭通知接管。
func (s *Service) trackCurrentDialer(ctx context.Context, rd *RegionDialer, snapshot string) (*RegionDialer, error) {
	s.trackDialer(rd)
	var valid bool
	err := s.store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM proxy_nodes n LEFT JOIN proxy_subscriptions s ON s.id=n.subscription_id
		WHERE n.id=? AND n.enabled=1 AND COALESCE(s.enabled,1)=1 AND n.config_encrypted=?)`, rd.NodeID, snapshot).Scan(&valid)
	if err != nil || !valid {
		_ = rd.Close()
		if err != nil {
			return nil, err
		}
		return nil, ErrNoAvailableNode
	}
	return rd, nil
}

// closeLiveDialers 关闭指定节点上全部在用拨号器，返回关闭个数。
func (s *Service) closeLiveDialers(nodeIDs ...string) int {
	reg := s.liveDialers()
	var victims []*RegionDialer
	reg.mu.Lock()
	for _, id := range nodeIDs {
		for rd := range reg.byID[strings.TrimSpace(id)] {
			victims = append(victims, rd)
		}
	}
	reg.mu.Unlock()
	for _, rd := range victims {
		_ = rd.Close()
	}
	return len(victims)
}

// LiveDialerCountForTest 返回指定节点当前登记的在用拨号器数量。
func (s *Service) LiveDialerCountForTest(nodeID string) int {
	reg := s.liveDialers()
	reg.mu.Lock()
	defer reg.mu.Unlock()
	return len(reg.byID[nodeID])
}

// nodeIDsWhere 在变更前查出受影响的节点编号，供变更后关闭其在用拨号器。
func (s *Service) nodeIDsWhere(ctx context.Context, where string, args ...any) []string {
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT id FROM proxy_nodes WHERE `+where, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var id string
		if rows.Scan(&id) == nil {
			ids = append(ids, id)
		}
	}
	return ids
}
