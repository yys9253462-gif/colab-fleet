package colab

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/mail"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type CLIIdentity struct {
	Email  string
	Scopes []string
}

// Name is empty for a cloud assignment without a session owned by this profile.
type CLIListedSession struct {
	Name            string
	Endpoint        string
	Accelerator     string
	PublicRuntimeID string `json:"-"`
	AllocChannel    string `json:"-"`
}

func (s CLIListedSession) Assignment() ListedAssignment {
	return ListedAssignment{
		CLISessionName:  s.Name,
		PublicRuntimeID: s.PublicRuntimeID,
		AllocChannel:    s.AllocChannel,
		Endpoint:        s.Endpoint,
		Accelerator:     s.Accelerator,
	}
}

func CLIAssignments(sessions []CLIListedSession) []ListedAssignment {
	assignments := make([]ListedAssignment, len(sessions))
	for i, session := range sessions {
		assignments[i] = session.Assignment()
	}
	return assignments
}

var (
	ErrCLILoginRequired    = fmt.Errorf("%w：需要完成命令行登录", ErrAuth)
	ErrCLIProfileBusy      = errors.New("命令行环境正在使用")
	ErrCLIIdentityMismatch = errors.New("CLI 环境当前登录的账号与登记邮箱不同")
)

// TryWhoAmI 只供人工验证，锁忙立即返回，整个进程执行期间持有同一把锁。
func (p *CLIProfile) TryWhoAmI(ctx context.Context) (CLIIdentity, error) {
	lease, ok, err := TryCLIEnvironmentLease(filepath.Join(p.home, ".nexus-operation.lock"))
	if err != nil {
		return CLIIdentity{}, err
	}
	if !ok {
		return CLIIdentity{}, ErrCLIProfileBusy
	}
	defer lease.Close()
	return p.whoAmI(ctx)
}

func (p *CLIProfile) WhoAmI(ctx context.Context) (CLIIdentity, error) {
	unlock, err := p.lock(ctx)
	if err != nil {
		return CLIIdentity{}, err
	}
	defer unlock()
	identity, err := p.whoAmI(ctx)
	if err == nil {
		p.initialIdentity.CompareAndSwap(nil, &identity.Email)
	}
	return identity, err
}

func (p *CLIProfile) whoAmI(ctx context.Context) (CLIIdentity, error) {
	if p.nativeTransportEnabled() {
		return p.nativeWhoAmI(ctx, nil)
	}
	output, err := p.run(ctx, "whoami")
	if err != nil {
		return CLIIdentity{}, err
	}
	return parseCLIIdentity(output)
}

func parseCLIIdentity(output string) (CLIIdentity, error) {
	var result CLIIdentity
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		label, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(label, "email") {
			email := strings.TrimSpace(value)
			addr, err := mail.ParseAddress(email)
			if err != nil || addr.Address != email || result.Email != "" {
				return CLIIdentity{}, errCLIReply
			}
			result.Email = email
			continue
		}
		if ok && (strings.EqualFold(label, "scope") || strings.EqualFold(label, "scopes")) {
			line = value
		}
		for _, field := range strings.FieldsFunc(line, func(r rune) bool { return r == ' ' || r == '\t' || r == ',' }) {
			if field == "openid" || strings.HasPrefix(field, "https://www.googleapis.com/auth/") {
				if !slices.Contains(result.Scopes, field) {
					result.Scopes = append(result.Scopes, field)
				}
			}
		}
	}
	if result.Email == "" {
		return CLIIdentity{}, errCLIReply
	}
	if !slices.Contains(result.Scopes, GoogleColabScope) || !slices.Contains(result.Scopes, "https://www.googleapis.com/auth/userinfo.email") {
		return CLIIdentity{}, ErrAuth
	}
	return result, nil
}

func (p *CLIProfile) Usage(ctx context.Context) (*CCUInfo, error) {
	if p.UsesWebADC() {
		// Upstream 0.8.1 usage still calls /tun/ccu-info under --public-api.
		return &CCUInfo{BalanceUnavailable: true}, nil
	}
	unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return p.usage(ctx)
}

func (p *CLIProfile) usage(ctx context.Context) (*CCUInfo, error) {
	if p.nativeTransportEnabled() {
		return p.nativeUsage(ctx, nil)
	}
	output, err := p.run(ctx, "usage")
	if err != nil {
		return nil, err
	}
	return parseCLIUsage(output)
}

func parseCLIUsage(output string) (*CCUInfo, error) {
	values := make([]string, 0, 3)
	for _, pattern := range []*regexp.Regexp{cliBalance, cliRate, cliCount} {
		matches := pattern.FindAllStringSubmatch(output, 2)
		if len(matches) != 1 {
			return nil, errCLIReply
		}
		values = append(values, matches[0][1])
	}
	balance, e1 := strconv.ParseFloat(values[0], 64)
	rate, e2 := strconv.ParseFloat(values[1], 64)
	count, e3 := strconv.Atoi(values[2])
	if e1 != nil || e2 != nil || e3 != nil {
		return nil, errCLIReply
	}
	return &CCUInfo{CurrentBalance: balance, ConsumptionRateHourly: rate, AssignmentsCount: count}, nil
}

// TryScanInventory 使用同一把账号锁核对身份、清单和用量。抢卡复核占锁时跳过本次扫描，
// 既不把等待锁算作命令超时，也不允许另一条申请在清单和用量之间插队。
func (p *CLIProfile) TryScanInventory(ctx context.Context, email string) ([]CLIListedSession, *CCUInfo, error) {
	rows, _, info, err := p.tryInventory(ctx, email, false)
	return rows, info, err
}

// TryReviewInventory 核对活跃云端会话与本地别名是否冲突，不把消失的旧别名当作云端实例。
func (p *CLIProfile) TryReviewInventory(ctx context.Context, email string) ([]CLIListedSession, *CCUInfo, error) {
	rows, _, info, err := p.tryInventory(ctx, email, true)
	return rows, info, err
}

// TryReviewInventorySnapshot 在单次账号锁内返回云端会话、同时刻本地 sessions.json 快照与用量，
// 供抢卡引擎透传给同轮并发批组复用，省去重复冷启命令行拉快照。
func (p *CLIProfile) TryReviewInventorySnapshot(ctx context.Context, email string) ([]CLIListedSession, map[string]CLIListedSession, *CCUInfo, error) {
	return p.tryInventory(ctx, email, true)
}

func (p *CLIProfile) tryInventory(ctx context.Context, email string, review bool) ([]CLIListedSession, map[string]CLIListedSession, *CCUInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, nil, err
	}
	lease, ok, err := TryCLIEnvironmentLease(filepath.Join(p.home, ".nexus-operation.lock"))
	if err != nil {
		return nil, nil, nil, err
	}
	if !ok {
		return nil, nil, nil, ErrCLIProfileBusy
	}
	defer lease.Close()
	if p.nativeTransportEnabled() {
		return p.nativeTryInventory(ctx, email, review)
	}
	idCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	id, err := p.whoAmI(idCtx)
	cancel()
	if err != nil {
		return nil, nil, nil, err
	}
	if !strings.EqualFold(id.Email, email) {
		return nil, nil, nil, ErrCLIIdentityMismatch
	}
	p.SetVerifiedIdentity(id.Email)
	var local map[string]CLIListedSession
	if review {
		local, err = p.localSessionIndex()
		if err != nil {
			return nil, nil, nil, err
		}
	}
	sessions, err := p.sessions(ctx)
	if err != nil || p.UsesWebADC() {
		return sessions, local, nil, err
	}
	var postLocal map[string]CLIListedSession
	if review {
		postLocal, err = p.localSessionIndex()
		if err != nil {
			return nil, nil, nil, err
		}
	}
	usageCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	info, usageErr := p.usage(usageCtx)
	// 先核对用量实例数一致性再决定是否剪除超 10 分钟死别名，杜绝云端清单瞬时漏项误删在跑活卡。
	pruned, aliasErr := p.checkLocalAliasesWithUsage(ctx, local, sessions, info, usageErr)
	if aliasErr != nil && !errors.Is(aliasErr, ErrAllocationPreflight) {
		return nil, nil, nil, aliasErr
	}
	if review && pruned {
		// 保持返回给预检快照的 postLocal 与磁盘剪除后的 sessions.json 一致，避免紧随其后的批组复用误失效。
		refreshed, rErr := p.localSessionIndex()
		if rErr != nil {
			return nil, nil, nil, rErr
		}
		postLocal = refreshed
	}
	if review && usageErr != nil && !errors.Is(usageErr, ErrAuth) && !errors.Is(usageErr, ErrBillingRestricted) {
		return nil, nil, nil, errors.Join(ErrAllocationPreflight, ErrCLIUsageRead, usageErr)
	}
	// 用量或同批其他会话可能晚于当前清单。新别名仍阻止派发，
	// 但不能丢弃另一条已可核实的精确回执。
	if usageErr == nil && aliasErr != nil {
		return sessions, postLocal, info, aliasErr
	}
	return sessions, postLocal, info, usageErr
}

// checkLocalAliasesReadOnly 仅执行只读冲突与年轻别名检查（不剪除超 10 分钟死别名），
// 供尚未读取用量基线的前置步骤使用，避免在确认云端实例数一致前误删在跑活卡。
func (p *CLIProfile) checkLocalAliasesReadOnly(ctx context.Context, local map[string]CLIListedSession, rows []CLIListedSession) error {
	var recent bool
	for name, item := range local {
		found, err := cliOwner(rows, name, item.Endpoint)
		if err != nil {
			return errCLIUsageConflict
		}
		if found {
			continue
		}
		created, ok := p.SessionCreatedAt(ctx, name, item.Endpoint)
		if !ok || time.Since(created) <= 10*time.Minute {
			recent = true
		}
	}
	if recent {
		return ErrAllocationPreflight
	}
	return nil
}

// checkLocalAliases 保留保守兜底入口：无用量核验时严禁剪除磁盘别名。
func (p *CLIProfile) checkLocalAliases(ctx context.Context, local map[string]CLIListedSession, rows []CLIListedSession) error {
	_, err := p.checkLocalAliasesWithUsage(ctx, local, rows, nil, errCLIUsageUnavailable)
	return err
}

// checkLocalAliasesWithUsage 仅在满足全部安全前提时才在 sessions.json.lock 双锁复读后原子剪除死别名：
// 1）云端用量查询成功且 LegacyInventoryEndpoints 核验实例数/燃速与云端清单完全一致（杜绝瞬时漏项误删活卡）；
// 2）名称与端点均不在官方清单中且历史记录证明创建已超过 10 分钟；
// 3）暂落盘 nexus- 运行时编号在云端存在无名活卡或有计费实例时，必须先经 GET /v1beta/runtimes/{id} 确认结构化 404 才可剪除；
// 4）仅在磁盘原子写回成功后才同步移除内存 local 条目，绝不制造内存与磁盘分叉。
func (p *CLIProfile) checkLocalAliasesWithUsage(
	ctx context.Context,
	local map[string]CLIListedSession,
	rows []CLIListedSession,
	usage *CCUInfo,
	usageErr error,
) (bool, error) {
	var recent bool
	var candidates map[string]string
	for name, item := range local {
		found, err := cliOwner(rows, name, item.Endpoint)
		if err != nil {
			return false, errCLIUsageConflict
		}
		if found {
			continue
		}
		created, ok := p.SessionCreatedAt(ctx, name, item.Endpoint)
		if !ok || time.Since(created) <= 10*time.Minute {
			recent = true
			continue
		}
		if candidates == nil {
			candidates = make(map[string]string)
		}
		candidates[name] = item.Endpoint
	}
	if len(candidates) == 0 {
		if recent {
			return false, ErrAllocationPreflight
		}
		return false, nil
	}

	// 硬前提 1：必须先拿齐用量并确认云端清单与用量计数/燃速完全一致，否则严禁剪除。
	usageConsistent := false
	if usageErr == nil && usage != nil {
		if _, invErr := LegacyInventoryEndpoints(usage, CLIAssignments(rows)); invErr == nil {
			usageConsistent = true
		}
	}
	if !usageConsistent {
		return false, ErrAllocationPreflight
	}

	hasUnnamedLive := false
	for _, r := range rows {
		if r.Name == "" {
			hasUnnamedLive = true
			break
		}
	}

	expired := make(map[string]string, len(candidates))
	for name, ep := range candidates {
		cleanEP := strings.TrimSpace(ep)
		if strings.HasPrefix(cleanEP, "nexus-") {
			// 硬前提 2：暂落盘 nexus- 运行时编号在云端仍有无名活卡或活跃计费实例时，严禁盲删。
			needConfirm404 := hasUnnamedLive || (usage.AssignmentsCount > 0 && p.QuotaProject() != "")
			if needConfirm404 {
				if p.QuotaProject() == "" || !p.nativeTransportEnabled() || !publicResourceSegment.MatchString(cleanEP) {
					recent = true
					continue
				}
				absent, cErr := p.confirmPublicRuntimeAbsentUnlocked(ctx, cleanEP)
				if cErr != nil || !absent {
					recent = true
					continue
				}
			}
		}
		expired[name] = ep
	}

	pruned := false
	if len(expired) > 0 {
		prunedNames := p.pruneNativeExpiredLocalAliases(expired)
		for name := range expired {
			if prunedNames[name] {
				delete(local, name)
				pruned = true
			} else {
				recent = true
			}
		}
	}
	if recent {
		return pruned, ErrAllocationPreflight
	}
	return pruned, nil
}

// sessions may prune stale alias records, so serialize it with state-changing commands across workers.
func (p *CLIProfile) Sessions(ctx context.Context) ([]CLIListedSession, error) {
	unlock, err := p.lock(ctx)
	if err != nil {
		return nil, err
	}
	defer unlock()
	return p.sessions(ctx)
}

func (p *CLIProfile) sessions(ctx context.Context) ([]CLIListedSession, error) {
	return p.sessionsVia(ctx, nil)
}
func (p *CLIProfile) sessionsVia(ctx context.Context, dial DialContextFunc) ([]CLIListedSession, error) {
	if p.nativeTransportEnabled() {
		return p.nativeSessions(ctx, dial)
	}
	var env []string
	var bridge *cliProxyBridge
	if dial != nil {
		var err error
		bridge, err = startCLIProxyBridge(dial)
		if err != nil {
			return nil, fmt.Errorf("%w：清单出口不可用", ErrCLIProxyFailed)
		}
		env = buildCLIProxyOverrideEnv(bridge.ProxyURL())
	}
	output, err := p.runWithEnv(ctx, env, "sessions")
	if bridge != nil {
		_ = bridge.Close()
		err = wrapCLIProxyBridgeError(bridge, err)
	}
	if errors.Is(err, errCLIReply) {
		return nil, errCLISessionReply
	}
	if err != nil {
		return nil, err
	}
	return parseCLISessions(output)
}

// 只解码会话归属和硬件字段，CLI 独占管理会话文件的写入。
func (p *CLIProfile) localSessionIndex() (map[string]CLIListedSession, error) {
	raw, err := os.ReadFile(filepath.Join(p.home, "sessions.json"))
	if errors.Is(err, os.ErrNotExist) || (err == nil && len(raw) == 0) {
		return nil, nil
	}
	var state map[string]CLIListedSession
	if err != nil || json.Unmarshal(raw, &state) != nil {
		return nil, errors.New("无法读取本地 CLI 会话清单")
	}
	return state, nil
}

// localSession 读取官方 CLI 本地会话状态文件中的指定会话（只读，不发起网络请求）。
func (p *CLIProfile) localSession(name string) (*CLIListedSession, bool) {
	state, _ := p.localSessionIndex()
	entry, ok := state[name]
	endpoint := strings.TrimSpace(entry.Endpoint)
	if !ok || endpoint == "" || !cliEndpointValue.MatchString(endpoint) {
		return nil, false
	}
	return &CLIListedSession{Name: name, Endpoint: endpoint, Accelerator: strings.TrimSpace(entry.Accelerator)}, true
}

var cliEndpointValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{2,200}$`)

func parseCLISessions(output string) ([]CLIListedSession, error) {
	output = strings.TrimSpace(strings.ReplaceAll(output, "\r\n", "\n"))
	// 上游 0.8.1 的全局检查会在 sessions 的 stdout 前输出一段或两段公告。
	// 仅跳过以空行收尾、且每行都有官方前缀的完整公告；后续清单仍须逐行通过。
	for strings.HasPrefix(output, "[colab] A new version of Colab CLI is available: ") || strings.HasPrefix(output, "[colab] Notice: ") {
		block, rest, ok := strings.Cut(output, "\n\n")
		if !ok {
			return nil, errCLISessionReply
		}
		for line := range strings.SplitSeq(block, "\n") {
			if !strings.HasPrefix(line, "[colab] ") {
				return nil, errCLISessionReply
			}
		}
		output = strings.TrimLeft(rest, "\n")
	}
	// CLI 0.8.1 清理本地别名时在清单前输出这一行。清单本身仍须完整通过校验。
	if first, rest, ok := strings.Cut(output, "\n"); ok && cliPrunedSessions.MatchString(strings.TrimSuffix(first, "\r")) {
		output = rest
	}
	if output == "[colab] No active sessions found on server." {
		return []CLIListedSession{}, nil
	}
	rows := []CLIListedSession{}
	names, endpoints := map[string]bool{}, map[string]bool{}
	for _, line := range strings.Split(output, "\n") {
		match := cliSessionLine.FindStringSubmatch(strings.TrimSpace(line))
		if match == nil || endpoints[match[2]] {
			return nil, errCLISessionReply
		}
		name := match[1]
		if name == "?" {
			name = ""
		} else if names[name] {
			return nil, errCLISessionReply
		}
		names[name], endpoints[match[2]] = true, true
		rows = append(rows, CLIListedSession{Name: name, Endpoint: match[2], Accelerator: strings.TrimSpace(match[3])})
	}
	return rows, nil
}
