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
	name      string
	dial      DialContextFunc
	latencyMs int
}

type cliRecheckReader struct {
	profile  *CLIProfile
	routes   []cliReadRoute
	switches int
}

func compareCLIReadRoute(a, b cliReadRoute) int {
	la, lb := a.latencyMs, b.latencyMs
	if la <= 0 {
		la = 1 << 30
	}
	if lb <= 0 {
		lb = 1 << 30
	}
	if la != lb {
		if la < lb {
			return -1
		}
		return 1
	}
	return strings.Compare(a.name, b.name)
}

// 只借用仍在本批持有租约的出口。代理核对不得切到直连，直连独立核对也不继承默认代理；
// 健康代理优先按已知延迟从低到高排序，避免随机抽中跨洲高延迟出口拖慢三次核清。
func (g *cliAllocationGroup) recheckReader(p *CLIProfile) *cliRecheckReader {
	healthy := slices.Clone(g.healthy)
	pending := slices.Clone(g.pendingRoutes)
	slices.SortFunc(healthy, compareCLIReadRoute)
	slices.SortFunc(pending, compareCLIReadRoute)
	var routes []cliReadRoute
	for _, r := range pending {
		if r.dial != nil {
			routes = append(routes, r)
		}
	}
	if len(routes) == 0 {
		return &cliRecheckReader{profile: p.directRunner(), routes: []cliReadRoute{{}}}
	}
	return &cliRecheckReader{profile: p, routes: append(healthy, routes...)}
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

// wrapCLIProxyBridgeError 在临时代理桥关闭后回读底层拨号或懒握手错误：
// 1）context.Canceled、context.DeadlineExceeded、ErrCLIAllocationTimeout、ErrCLILoginRequired 始终无条件放行；
// 2）明确业务与回复哨兵仅在已向白名单上游转发过字节（forwardedUpstream=true）时放行；
// 3）存在桥错时包装返回 ErrCLIProxyFailed 与脱敏桥错，并在已转发上游后保留原始错误链防吞错。
func wrapCLIProxyBridgeError(bridge *cliProxyBridge, err error) error {
	if bridge == nil || err == nil {
		return err
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) ||
		errors.Is(err, ErrCLIAllocationTimeout) || errors.Is(err, ErrCLILoginRequired) {
		return err
	}
	forwarded := bridge.forwardedUpstream.Load()
	if forwarded {
		if errors.Is(err, ErrAuth) || errors.Is(err, ErrRateLimit) ||
			errors.Is(err, ErrNoCapacity) || errors.Is(err, ErrTooManyAssignments) ||
			errors.Is(err, ErrAcceleratorRejected) || errors.Is(err, ErrGeoRestricted) ||
			errors.Is(err, ErrBillingRestricted) || errors.Is(err, errCLINotStarted) ||
			errors.Is(err, errCLIReply) || errors.Is(err, errCLISessionReply) {
			return err
		}
		var gateway *APIError
		if errors.As(err, &gateway) {
			return err
		}
	}
	if dialErr := bridge.LastDialError(); dialErr != nil {
		if forwarded {
			return fmt.Errorf("%w：%s（原始错误：%w）", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()), err)
		}
		return fmt.Errorf("%w：%s", ErrCLIProxyFailed, RedactSecrets(dialErr.Error()))
	}
	return err
}

func (r *cliRecheckReader) readOne(ctx context.Context, verb string) (string, error) {
	check, done := context.WithTimeout(ctx, cliReadWindow)
	defer done()
	var env []string
	var bridge *cliProxyBridge
	if dial := r.routes[0].dial; dial != nil {
		var err error
		bridge, err = startCLIProxyBridge(dial)
		if err != nil {
			return "", ErrCLIProxyFailed
		}
		env = buildCLIProxyOverrideEnv(bridge.ProxyURL())
	}
	out, err := r.profile.runWithEnv(check, env, verb)
	if bridge != nil {
		_ = bridge.Close()
		err = wrapCLIProxyBridgeError(bridge, err)
	}
	return out, err
}

func (r *cliRecheckReader) runNative(ctx context.Context, fn func(context.Context, DialContextFunc) error) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		check, done := context.WithTimeout(ctx, cliReadWindow)
		err := fn(check, r.routes[0].dial)
		done()
		if err == nil || ctx.Err() != nil || len(r.routes) == 1 || r.switches >= 2 ||
			!(errors.Is(err, ErrCLIProxyFailed) || errors.Is(err, context.DeadlineExceeded)) {
			return err
		}
		// 只重试未取到结果的只读请求，不重新开始整轮，保留先前发现的冲突证据。
		r.switches++
		r.routes = r.routes[1:]
	}
}

func (r *cliRecheckReader) sessions(ctx context.Context) ([]CLIListedSession, error) {
	if r.profile.nativeTransportEnabled() {
		var rows []CLIListedSession
		err := r.runNative(ctx, func(c context.Context, dial DialContextFunc) error {
			var e error
			rows, e = r.profile.nativeSessions(c, dial)
			return e
		})
		if errors.Is(err, errCLIReply) {
			return nil, errCLISessionReply
		}
		return rows, err
	}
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
	if r.profile.nativeTransportEnabled() {
		var id CLIIdentity
		err := r.runNative(ctx, func(c context.Context, dial DialContextFunc) error {
			var e error
			id, e = r.profile.nativeWhoAmI(c, dial)
			return e
		})
		if err != nil {
			return err
		}
		if !strings.EqualFold(id.Email, *owner) {
			return ErrAuth
		}
		return nil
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
		info, err := r.readUsage(ctx)
		if err != nil {
			return nil, false, err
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
