package colab

import (
	"context"
	"errors"
	"fmt"
	"slices"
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

type cliReadRoute struct {
	name string
	dial DialContextFunc
}

type cliRecheckReader struct {
	profile  *CLIProfile
	routes   []cliReadRoute
	switches int
}

// 只借用仍在本批持有租约的出口。代理核对不得切到直连，直连独立核对也不继承默认代理。
func (g *cliAllocationGroup) recheckReader(p *CLIProfile) *cliRecheckReader {
	ordered := func(routes []cliReadRoute) {
		slices.SortFunc(routes, func(a, b cliReadRoute) int { return strings.Compare(a.name, b.name) })
	}
	ordered(g.healthy)
	ordered(g.pendingRoutes)
	var routes []cliReadRoute
	for _, r := range g.pendingRoutes {
		if r.dial != nil {
			routes = append(routes, r)
		}
	}
	if len(routes) == 0 {
		return &cliRecheckReader{profile: p.directRunner(), routes: []cliReadRoute{{}}}
	}
	return &cliRecheckReader{profile: p, routes: append(slices.Clone(g.healthy), routes...)}
}

func (r *cliRecheckReader) run(ctx context.Context, verb string) (string, error) {
	for {
		if err := ctx.Err(); err != nil {
			return "", err
		}
		out, err := r.readOne(ctx, verb)
		if err == nil || ctx.Err() != nil || len(r.routes) == 1 || r.switches >= 2 ||
			!(errors.Is(err, ErrCLIProxyFailed) || errors.Is(err, context.DeadlineExceeded)) {
			return out, err
		}
		// 只重试未取到结果的只读命令，不重新开始整轮，保留先前发现的冲突证据。
		r.switches++
		r.routes = r.routes[1:]
	}
}

func (r *cliRecheckReader) readOne(ctx context.Context, verb string) (string, error) {
	check, done := context.WithTimeout(ctx, cliReadWindow)
	defer done()
	var env []string
	if dial := r.routes[0].dial; dial != nil {
		bridge, err := startCLIProxyBridge(dial)
		if err != nil {
			return "", ErrCLIProxyFailed
		}
		defer bridge.Close()
		env = buildCLIProxyOverrideEnv(bridge.ProxyURL())
	}
	return r.profile.runWithEnv(check, env, verb)
}

func (r *cliRecheckReader) sessions(ctx context.Context) ([]CLIListedSession, error) {
	out, err := r.run(ctx, "sessions")
	if errors.Is(err, errCLIReply) {
		return nil, errCLISessionReply
	}
	if err != nil {
		return nil, err
	}
	return parseCLISessions(out)
}

func (r *cliRecheckReader) verifyIdentity(ctx context.Context) error {
	owner := r.profile.initialIdentity.Load()
	if owner == nil || *owner == "" {
		return ErrAuth
	}
	output, err := r.run(ctx, "whoami")
	if err != nil {
		return err
	}
	id, err := parseCLIIdentity(output)
	if err != nil || !strings.EqualFold(id.Email, *owner) {
		return ErrAuth
	}
	return nil
}

// 仅当首次清单中没有未知实例才复查。复用同批授权出口和批次锁，不新建、不释放、不回退直连。
// 连续核对期间保留任何矛盾证据。后到的精确回执仍交给原有归属检查和胜出流程。
func (r *cliRecheckReader) checkNoExtraSessions(ctx context.Context, rows []CLIListedSession, known map[string]string) ([]CLIListedSession, bool, error) {
	if err := r.verifyIdentity(ctx); err != nil {
		return nil, false, err
	}
	var err error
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
			rows, err = r.sessions(ctx)
			if err != nil || !matchesKnownSessions(rows, known) {
				return rows, false, err
			}
		}
		out, err := r.run(ctx, "usage")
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
	local, err := r.profile.localSessionIndex()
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
