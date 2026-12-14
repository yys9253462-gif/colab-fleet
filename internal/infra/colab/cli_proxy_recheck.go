package colab

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// ErrCLIProxyIdle 只描述复核到的账号状态，不代表 Google 返回了无库存回执。
var ErrCLIProxyIdle = fmt.Errorf("%w，连续三次核对未见在线实例或计费", ErrCLIProxyFailed)
var errCLIUsageConflict = errors.New("实例清单和计费状态不一致")
var errCLIUsageUnavailable = errors.New("未取得有效计费状态")

func matchesKnownSessions(rows []CLIListedSession, known map[string]string) bool {
	if len(rows) != len(known) {
		return false
	}
	for _, row := range rows {
		if row.Name == "" || known[row.Endpoint] != row.Name {
			return false
		}
	}
	return true
}

// 仅当首次清单中没有未知实例才复查。复用同一地区的拨号器和批次锁，不新建、不释放、不回退直连。
// 连续核对期间保留任何矛盾证据。后到的精确回执仍交给原有归属检查和胜出流程。
func (p *CLIProfile) checkNoExtraSessions(ctx context.Context, dial DialContextFunc, rows []CLIListedSession, known map[string]string) ([]CLIListedSession, bool, error) {
	owner := p.initialIdentity.Load()
	if owner == nil || *owner == "" {
		return nil, false, ErrAuth
	}
	var env []string
	if dial != nil {
		bridge, err := startCLIProxyBridge(dial)
		if err != nil {
			return nil, false, ErrCLIProxyFailed
		}
		defer bridge.Close()
		env = buildCLIProxyOverrideEnv(bridge.ProxyURL())
	}
	output, err := p.runWithEnv(ctx, env, "whoami")
	if err != nil {
		return nil, false, err
	}
	id, err := parseCLIIdentity(output)
	if err != nil || !strings.EqualFold(id.Email, *owner) {
		return nil, false, ErrAuth
	}
	var conflict error
	for _, pause := range []time.Duration{0, 2 * time.Second, 4 * time.Second} {
		if pause > 0 {
			timer := time.NewTimer(pause)
			select {
			case <-ctx.Done():
				timer.Stop()
				return nil, false, ctx.Err()
			case <-timer.C:
			}
			out, err := p.runWithEnv(ctx, env, "sessions")
			if err != nil {
				return nil, false, err
			}
			rows, err = parseCLISessions(out)
			if err != nil || !matchesKnownSessions(rows, known) {
				return rows, false, err
			}
		}
		out, err := p.runWithEnv(ctx, env, "usage")
		if err != nil {
			return nil, false, errCLIUsageUnavailable
		}
		info, err := parseCLIUsage(out)
		if err != nil {
			return nil, false, errCLIUsageUnavailable
		}
		if _, err = LegacyInventoryEndpoints(info, CLIAssignments(rows)); err != nil {
			conflict = errCLIUsageConflict
		}
	}
	if conflict != nil {
		return nil, false, conflict
	}
	if err := ctx.Err(); err != nil {
		return rows, false, err
	}
	local, err := p.localSessionIndex()
	if err != nil {
		return rows, false, err
	}
	if !onlyKnownLocal(local, known) {
		return rows, false, errCLIUsageConflict
	}
	return rows, true, nil
}

func onlyKnownLocal(local map[string]CLIListedSession, known map[string]string) bool {
	for name, row := range local {
		if name == "" || known[row.Endpoint] != name || (row.Name != "" && row.Name != name) {
			return false
		}
	}
	return true
}
