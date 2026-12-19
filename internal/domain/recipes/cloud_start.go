package recipes

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"
)

// 只传递这张卡的开卡证据，不能用异地发现卡的时间替代。
func (s *Service) cloudStartForDeployment(ctx context.Context, id, mode string) (time.Time, error) {
	if mode != "live" {
		return time.Time{}, nil
	}
	var created, reported string
	err := s.store.Reader().QueryRowContext(ctx, `SELECT created_at, COALESCE(runtime_started_at,'') FROM pool_nodes
 WHERE id=? AND source_type='colab' AND mode=? AND status IN ('running','warm')`, id, mode).Scan(&created, &reported)
	if errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	parseTS := func(raw string) (time.Time, error) {
		if ts, parseErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); parseErr == nil {
			return ts, nil
		}
		return time.Parse(time.RFC3339, strings.TrimSpace(raw))
	}
	found, err := parseTS(created)
	if err != nil {
		return time.Time{}, nil
	}
	started, err := parseTS(reported)
	if err == nil && started.Unix() > 0 && !started.After(found.Add(time.Minute)) && !started.After(s.nowUTC()) {
		return started, nil
	}
	if strings.HasPrefix(id, "node-race-") || strings.HasPrefix(id, "node-adopt-") {
		return found, nil
	}
	return time.Time{}, nil
}
