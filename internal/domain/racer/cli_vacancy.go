package racer

import (
	"context"
	"slices"
	"strings"
	"time"
)

// 池对账可能比 CLI 清单慢。只在本次筛选中略过已核实消失的旧行，不修改池或账本。
// 首次准入和事务复查共享证据。每轮重新核实，派发前还要在 CLI 账号锁内比对空基线。
type cliVacancyCheck struct {
	provider ReviewProvider
	blocked  func(string) bool
	verified map[string][]poolIdentity
}

type poolIdentity struct{ id, endpoint, updated string }

func (s *Service) cliVacancyCheck(mode string, req StartRacerRequest, run *continuousRun) *cliVacancyCheck {
	provider, ok := s.allocator.(ReviewProvider)
	if !ok || mode != "live" || req.ZeroCUT4 || req.MaxAttempts != 0 {
		return nil
	}
	check := &cliVacancyCheck{provider: provider, verified: make(map[string][]poolIdentity)}
	if run != nil {
		check.blocked = run.blocked
	}
	return check
}

func (v *cliVacancyCheck) vacant(ctx context.Context, reader taskHistoryReader, account string) bool {
	if v == nil || v.blocked != nil && v.blocked(account) {
		return false
	}
	// 新登记或刚收到心跳的节点可能尚未在 Google 两侧可见。保留完整的 90 秒保护窗口。
	rows, err := reader.QueryContext(ctx, `SELECT id,TRIM(COALESCE(colab_endpoint,'')),updated_at,created_at,COALESCE(last_heartbeat_at,'')
 FROM pool_nodes WHERE account_id=? AND mode='live' AND source_type='colab' AND status IN ('running','warm','orphan') ORDER BY id`, account)
	if err != nil {
		return false
	}
	defer rows.Close()
	var current []poolIdentity
	cutoff := time.Now().UTC().Add(-90 * time.Second).Format(time.RFC3339)
	for rows.Next() {
		var row poolIdentity
		var created, heartbeat string
		if err := rows.Scan(&row.id, &row.endpoint, &row.updated, &created, &heartbeat); err != nil || strings.TrimSpace(row.endpoint) == "" || created >= cutoff || heartbeat >= cutoff {
			return false
		}
		current = append(current, row)
	}
	if rows.Err() != nil || len(current) == 0 {
		return false
	}
	if v.provider == nil { // 准入事务内只复用完全相同的行，不在事务中调用上游。
		return slices.Equal(v.verified[account], current)
	}
	probe, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	snap, err := v.provider.ReviewAllocation(probe, ReviewRequest{AccountID: account, Mode: "live"})
	if err != nil || snap.Kind != "cli" || snap.Owner == "" || snap.Uncertain || len(snap.Owned) != 0 || len(snap.Endpoints) != 0 || snap.Rate != 0 {
		return false
	}
	for _, row := range current {
		if !slices.Contains(snap.Registered, row.endpoint) {
			return false
		}
	}
	v.verified[account] = current
	return true
}
