package app

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

var _ racer.ReviewProvider = (*colabRuntimeBridge)(nil)

// ReviewAllocation 只核对证据，释放与入池始终由任务执行者决定。
func (b *colabRuntimeBridge) ReviewAllocation(ctx context.Context, req racer.ReviewRequest) (racer.ReviewSnapshot, error) {
	return b.reviewAllocation(ctx, req, b.measureAllocatedA100)
}

func (b *colabRuntimeBridge) reviewAllocation(parent context.Context, req racer.ReviewRequest, measure func(context.Context, racer.AllocateRequest, *colab.CLIProfile, *racer.AllocateResult)) (racer.ReviewSnapshot, error) {
	parent, finish := context.WithTimeout(parent, 55*time.Second)
	defer finish()
	// 外层 55 秒不变。给确实响应较慢的清单留 40 秒，至少余 15 秒核实队首候选。
	started := time.Now()
	ctx, stop := context.WithTimeout(parent, 40*time.Second)
	defer stop()
	var out racer.ReviewSnapshot
	if req.Mode == string(core.ModeSimulation) {
		out.Kind = "simulation"
		return out, nil
	}
	if req.Mode != string(core.ModeLive) || req.AccountID == "" {
		return out, errors.New("无法确认复核所属账号或模式")
	}
	email, err := b.registeredCLIEmail(ctx, req.AccountID)
	if err != nil {
		return out, err
	}
	out.Owner = core.HashToken(strings.ToLower(strings.TrimSpace(email)))
	profile, err := b.accountCLIUnverifiedFast(ctx, req.AccountID)
	if err != nil {
		return out, err
	}
	var cli *colab.Client
	var token string
	out.Kind = "cli"
	if profile == nil {
		cli, token, err = b.newColabClientForAccount(ctx, req.AccountID, nil)
		if err != nil {
			return out, err
		}
		out.Kind = "legacy"
		if cli.UsesPublicAPI() {
			out.Kind = "public"
		}
	}
	if prev := req.Baseline; prev != nil && ((prev.Owner != "" && prev.Owner != out.Owner) || (prev.Kind != "" && prev.Kind != out.Kind)) {
		return out, errors.New("复核期间账号绑定已变更，请核对云端实例")
	}
	if len(req.Claims) > 0 && (req.Baseline == nil || req.Baseline.Uncertain) {
		// 缺少发起前基线时绝不早退：必须继续查询在池端点、云端具名会话与后台 Operation 精确核对，
		// 仅保留 Uncertain=true 禁止无名启发式认领与空读解除隔离。
		out.Uncertain = true
	}
	for _, c := range req.Claims {
		if !c.Resolved && c.Kind != "" && c.Kind != out.Kind {
			return out, errors.New("账号与原申请通道不匹配")
		}
	}
	// 纳管或游离卡可能在超时和复核之间入池，任何已有节点都不是本次新建卡。
	managed, err := b.reviewPoolEndpoints(ctx, req.AccountID)
	if err != nil {
		return out, err
	}
	out.Registered = managed
	if len(managed) > 0 && req.Baseline != nil {
		prior := *req.Baseline
		prior.Endpoints = append(slices.Clone(prior.Endpoints), managed...)
		req.Baseline = &prior
	}
	if profile != nil {
		preflightUncertain := false
		rows, localSnap, info, err := profile.TryReviewInventorySnapshot(ctx, email)
		if err != nil {
			if errors.Is(err, colab.ErrCLIIdentityMismatch) {
				b.EvictAccountCLICache(req.AccountID)
			}
			if len(req.Claims) == 0 || info == nil || !errors.Is(err, colab.ErrAllocationPreflight) {
				return out, err
			}
			// 同批有尚未可见的本地别名，保留未决线索，仅核实明确同名的会话。
			out.Uncertain = true
			preflightUncertain = true
		}
		priorEndpoints, baseClaimed := buildPublicOpKnownSets(req, &out)
		claimedEndpoints := func() map[string]string {
			claimed := make(map[string]string, len(baseClaimed)+len(out.Owned))
			for ep, tag := range baseClaimed {
				claimed[ep] = tag
			}
			for _, card := range out.Owned {
				if card == nil {
					continue
				}
				if ep := strings.TrimSpace(card.ColabEndpoint); ep != "" {
					tag := strings.TrimSpace(card.CLISessionName)
					if tag == "" {
						tag = "owned"
					}
					claimed[ep] = tag
				}
			}
			return claimed
		}
		checkOp := func(opCtx context.Context, opName, runtimeID string) (colab.PublicOperationStatus, *colab.ListedAssignment, error) {
			return profile.CheckPublicOperationWithKnown(opCtx, opName, runtimeID, priorEndpoints, claimedEndpoints())
		}
		readRuntime := func(opCtx context.Context, runtimeID string) (*colab.ListedAssignment, error) {
			return profile.ReadPublicRuntimeWithKnown(opCtx, runtimeID, priorEndpoints, claimedEndpoints())
		}
		var identityErr error
		if err = reviewCLIWithOpChecker(ctx, req, &out, rows, info, cliPublicOpChecker{
			checkOp:       checkOp,
			readRuntime:   readRuntime,
			confirmAbsent: profile.ConfirmPublicRuntimeAbsent,
			rememberPubID: func(ep, rtID string) {
				if e := b.rememberPublicRuntimeID(ctx, req.AccountID, ep, rtID); e != nil {
					identityErr = errors.Join(identityErr, e)
					out.Uncertain = true
				}
			},
			lookupPubID: func(ep string) string {
				id, e := b.lookupPublicRuntimeIDChecked(ctx, req.AccountID, ep)
				if e != nil {
					identityErr = errors.Join(identityErr, e)
					out.Uncertain = true
				}
				return id
			},
			localSessions:      localSnap,
			preflightUncertain: preflightUncertain,
		}); err != nil {
			return out, err
		}
		if identityErr != nil {
			// Do not expose recovered cards for release using incomplete
			// identity evidence or an unpersisted mapping.
			out.Owned = nil
			return out, identityErr
		}
		if !out.Uncertain && !out.UsageLagged && info != nil && !info.BalanceUnavailable {
			out.VerifiedAt = time.Now().UTC()
			out.VerifiedEmail = email
			out.CLISessions = slices.Clone(rows)
			out.CLILocal = localSnap
			out.CLIInfo = info
		}
	} else if err = reviewWeb(ctx, cli, token, req, &out); err != nil {
		return out, err
	}
	// Persist terminal evidence or a recovered public runtime before the
	// task is allowed to act on the review; a failed write stays uncertain.
	for _, id := range out.ClosedPublicRuntimeIDs {
		if strings.HasPrefix(id, "nexus-") {
			if e := b.setPublicCreateIntent(ctx, req.AccountID, id, false); e != nil {
				out.Uncertain = true
				return out, e
			}
		}
	}
	if profile == nil && cli.UsesPublicAPI() {
		for _, card := range out.Owned {
			if card != nil && strings.HasPrefix(card.ColabEndpoint, "nexus-") {
				if e := b.rememberPublicRuntimeID(ctx, req.AccountID, card.ColabEndpoint, card.ColabEndpoint); e != nil {
					out.Uncertain = true
					out.Owned = nil
					return out, e
				}
			}
		}
		for _, cl := range req.Claims {
			if !cl.Resolved && strings.HasPrefix(cl.Endpoint, "nexus-") && inRegistered(&out, cl.Endpoint) {
				if e := b.rememberPublicRuntimeID(ctx, req.AccountID, cl.Endpoint, cl.Endpoint); e != nil {
					out.Uncertain = true
					return out, e
				}
			}
		}
	}
	// 本地登记仅用于归属保护。派发前的清单必须与云端可见实例一一对应。
	slices.Sort(out.Endpoints)
	out.Endpoints = slices.Compact(out.Endpoints)
	stop()
	// 每张 A100 单独计时。保留原始回执与线索顺序，仅把上轮来不及测的端点提前实测。
	cards := out.Owned
	if len(req.MeasureFirst) > 0 && len(cards) > 1 {
		// 多批卡轮流延期时，必须保留原等待顺序，避免清单末尾的实例始终排不到。
		priority := make(map[string]int, len(req.MeasureFirst))
		for i, endpoint := range req.MeasureFirst {
			priority[endpoint] = len(req.MeasureFirst) - i
		}
		cards = slices.Clone(cards)
		slices.SortStableFunc(cards, func(a, b *racer.AllocateResult) int {
			return priority[b.ColabEndpoint] - priority[a.ColabEndpoint]
		})
	}
	if !req.SkipMeasure {
		measureReviewCards(parent, started, cards, func(probe context.Context, card *racer.AllocateResult) {
			measure(probe, racer.AllocateRequest{AccountID: req.AccountID}, profile, card)
		})
	}
	return out, nil
}

// isAnonymousCLICard 识别复核找回但缺少本地会话名的官方命令行实例：
// 这类实例无法打开隧道测显存，按产品约定直接交由引擎双查释放，绝不延期实测或占用探测预算。
func isAnonymousCLICard(card *racer.AllocateResult) bool {
	return card != nil && card.ManagedCLI && !card.PublicV1Beta && strings.TrimSpace(card.CLISessionName) == ""
}

func measureReviewCards(parent context.Context, started time.Time, cards []*racer.AllocateResult, measure func(context.Context, *racer.AllocateResult)) {
	const budget = 25 * time.Second
	deadline, _ := parent.Deadline()
	// 慢清单后仅队首可尝试使用不足一整份的余量。上一张卡耗尽预算时，后续卡照常延期。
	slow := time.Since(started) >= 30*time.Second
	for _, card := range cards {
		if card == nil || card.GPUType != "A100" || isAnonymousCLICard(card) {
			continue
		}
		remaining := time.Until(deadline)
		short := remaining < budget
		if parent.Err() != nil || short && (!slow || remaining < 5*time.Second) {
			card.MeasurementDeferred = true
			continue
		}
		slow = false
		probe, done := context.WithTimeout(parent, min(budget, remaining))
		measure(probe, card)
		done()
		if short && card.GPUType == "A100" {
			// 缩短后的探测未得到实测值，不能当作完整测量失败。
			card.MeasurementDeferred = true
		}
	}
}

func (b *colabRuntimeBridge) reviewPoolEndpoints(ctx context.Context, id string) ([]string, error) {
	if b.store == nil {
		return nil, errors.New("无法核实当前显卡池归属")
	}
	rows, err := b.store.Reader().QueryContext(ctx, `SELECT DISTINCT TRIM(colab_endpoint) FROM pool_nodes
 WHERE account_id=? AND mode='live' AND source_type='colab' AND status!='stopped' AND TRIM(COALESCE(colab_endpoint,''))<>''`, id)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []string
	for rows.Next() {
		var ep string
		if err := rows.Scan(&ep); err != nil {
			return nil, err
		}
		result = append(result, ep)
	}
	return result, rows.Err()
}

func recoveredCard(req racer.ReviewRequest, c racer.ReviewClaim, item colab.ListedAssignment) *racer.AllocateResult {
	spec := allocationHardwareSpec(item.PublicHardwareSpec())
	info := item.RuntimeProxyInfo
	var expires string
	if info.Token != "" {
		expires = info.ExpiresAt(time.Now().UTC()).Format(time.RFC3339)
	}
	return &racer.AllocateResult{
		Mode: req.Mode, AccountID: req.AccountID, AllocatedRegion: c.Region,
		RuntimeID: "node-race-" + uuid.NewString()[:10], ColabEndpoint: item.Endpoint,
		ManagedCLI: c.Kind == "cli", PublicV1Beta: c.Kind == "public",
		NotebookHash: c.NotebookHash, CLISessionName: item.CLISessionName,
		EndpointURL: info.URL, ProxyURL: info.URL, ProxyToken: info.Token, ProxyTokenExpiresAt: expires,
		GPUType: spec.Label, VRAMTotalGB: spec.VRAMGB, VerifiedVRAMGB: spec.VRAMGB, DiskTotalGB: spec.DiskGB, CUPerHour: spec.CUPerHour,
	}
}

func incompleteListedAssignment(row colab.ListedAssignment) bool {
	return strings.TrimSpace(row.RuntimeProxyInfo.URL) == "" || strings.TrimSpace(row.RuntimeProxyInfo.Token) == "" || strings.TrimSpace(row.Accelerator) == ""
}

// 清单项缺地址或令牌时整组换用笔记本查询结果，地址与令牌必须来自同一回执，不能拼接。
func fillListedAssignment(row, linked colab.ListedAssignment) colab.ListedAssignment {
	if (strings.TrimSpace(row.RuntimeProxyInfo.URL) == "" || strings.TrimSpace(row.RuntimeProxyInfo.Token) == "") && strings.TrimSpace(linked.RuntimeProxyInfo.URL) != "" &&
		(strings.TrimSpace(linked.RuntimeProxyInfo.Token) != "" || strings.TrimSpace(row.RuntimeProxyInfo.URL) == "") {
		row.RuntimeProxyInfo = linked.RuntimeProxyInfo
	}
	if strings.TrimSpace(row.Accelerator) == "" {
		row.Accelerator = linked.Accelerator
	}
	return row
}

func bindRecovered(out *racer.ReviewSnapshot, req racer.ReviewRequest, c racer.ReviewClaim, item colab.ListedAssignment) {
	epKey := strings.ToLower(strings.TrimSpace(item.Endpoint))
	if epKey != "" {
		for _, existing := range out.Owned {
			if existing != nil && strings.ToLower(strings.TrimSpace(existing.ColabEndpoint)) == epKey {
				out.Uncertain = true
				return
			}
		}
	}
	c.Endpoint = item.Endpoint
	out.BoundClaims = append(out.BoundClaims, c)
	out.Owned = append(out.Owned, recoveredCard(req, c, item))
}

func inOriginal(req racer.ReviewRequest, ep string) bool {
	return req.Baseline != nil && slices.Contains(req.Baseline.Endpoints, ep)
}

// inRegistered 判断端点是否已被显卡池正式纳管（位于 out.Registered）；
// 已入池端点绝不可纳入 out.Owned 防止被当作多余同伴卡物理销毁或制造重复池节点。
func inRegistered(out *racer.ReviewSnapshot, ep string) bool {
	if out == nil {
		return false
	}
	clean := strings.TrimSpace(ep)
	if clean == "" {
		return false
	}
	for _, reg := range out.Registered {
		if strings.EqualFold(strings.TrimSpace(reg), clean) {
			return true
		}
	}
	return false
}

func registeredHasPublicRuntimeID(registered []string, pubID string, lookup func(string) string) bool {
	cleanID := strings.TrimSpace(pubID)
	if cleanID == "" || lookup == nil {
		return false
	}
	for _, reg := range registered {
		if ep := strings.TrimSpace(reg); ep != "" && strings.EqualFold(strings.TrimSpace(lookup(ep)), cleanID) {
			return true
		}
	}
	return false
}

func matchCLIRowToClaim(req racer.ReviewRequest, used []bool, row colab.CLIListedSession, lookupPubID func(string) string) int {
	for i, c := range req.Claims {
		if i < len(used) && used[i] {
			continue
		}
		if c.Resolved || c.Kind != "cli" {
			continue
		}
		if c.Endpoint != "" {
			if strings.EqualFold(strings.TrimSpace(c.Endpoint), strings.TrimSpace(row.Endpoint)) && (row.Name == "" || c.Name == "" || row.Name == c.Name) {
				return i
			}
			// 异步公开接口创建中途若线索曾暂记 nexus- 运行时编号，而云端实际返回真实隧道端点，
			// 唯一 UUID 会话名精确命中或旁路映射一致时允许认领。
			if strings.HasPrefix(strings.TrimSpace(c.Endpoint), "nexus-") {
				if row.Name != "" && row.Name == c.Name {
					return i
				}
				if lookupPubID != nil && strings.EqualFold(strings.TrimSpace(lookupPubID(row.Endpoint)), strings.TrimSpace(c.Endpoint)) {
					return i
				}
			}
			continue
		}
		if row.Name != "" && row.Name == c.Name {
			return i
		}
	}
	return -1
}

// buildPublicOpKnownSets 为 CheckPublicOperationWithKnown 构造已知老卡与已占端点集合。
// 当 req.Baseline == nil（缺少发起前基线快照）时必须返回 prior == nil，使下游关闭唯一新卡推断、
// 严格回退到 URL/Token 精确匹配，同时仍把面板已登记端点写入 baseClaimed 以防老卡被误认领。
func buildPublicOpKnownSets(req racer.ReviewRequest, out *racer.ReviewSnapshot) (prior map[string]bool, baseClaimed map[string]string) {
	baseClaimed = make(map[string]string, len(out.Registered))
	if req.Baseline != nil {
		prior = make(map[string]bool, len(req.Baseline.Endpoints)+len(out.Registered))
		for _, ep := range req.Baseline.Endpoints {
			if clean := strings.TrimSpace(ep); clean != "" {
				prior[clean] = true
			}
		}
	}
	for _, ep := range out.Registered {
		if clean := strings.TrimSpace(ep); clean != "" {
			if prior != nil {
				prior[clean] = true
			}
			baseClaimed[clean] = "registered"
		}
	}
	return prior, baseClaimed
}

func recentAnonymousClaim(c racer.ReviewClaim) bool {
	age := time.Since(c.ObservedAt)
	return !c.ObservedAt.IsZero() && age >= 0 && age <= 10*time.Minute
}

// cliUsageLagged 判断官方命令行用量接口的实例计数是否滞后于当前已可见会话清单（S55-P1-05 / M02-04）。
func cliUsageLagged(info *colab.CCUInfo, rowCount int) bool {
	return info != nil && info.AssignmentsCount < rowCount
}

type cliPublicOpChecker struct {
	checkOp            func(ctx context.Context, opName, runtimeID string) (colab.PublicOperationStatus, *colab.ListedAssignment, error)
	readRuntime        func(ctx context.Context, runtimeID string) (*colab.ListedAssignment, error)
	confirmAbsent      func(ctx context.Context, runtimeID string) (bool, error)
	rememberPubID      func(endpoint, runtimeID string)
	lookupPubID        func(endpoint string) string
	localSessions      map[string]colab.CLIListedSession
	preflightUncertain bool
}

func reviewCLI(req racer.ReviewRequest, out *racer.ReviewSnapshot, rows []colab.CLIListedSession, info *colab.CCUInfo) error {
	return reviewCLIWithOpChecker(context.Background(), req, out, rows, info, cliPublicOpChecker{})
}

func reviewCLIWithOpChecker(ctx context.Context, req racer.ReviewRequest, out *racer.ReviewSnapshot, rows []colab.CLIListedSession, info *colab.CCUInfo, checker cliPublicOpChecker) error {
	if info == nil || info.BalanceUnavailable {
		return errors.New("CLI 未返回可核对的用量")
	}
	missingBaseline := len(req.Claims) > 0 && (req.Baseline == nil || req.Baseline.Uncertain)
	lagged := cliUsageLagged(info, len(rows))
	out.UsageLagged = lagged
	// 仅真实发生用量滞后或同批本地别名未就绪预检不确定时才进入 namedOnly（无卡返回 ErrCLIUsageRead）；
	// 纯缺基线但快照健康一致时保持 out.Uncertain=true 并允许返回在池端点与精确核对结果。
	namedOnly := lagged || checker.preflightUncertain || (!missingBaseline && out.Uncertain)
	out.Rate = info.ConsumptionRateHourly
	var unidentified []colab.CLIListedSession
	used := make([]bool, len(req.Claims))
	ownedEndpoints := make(map[string]struct{}, len(rows)+len(req.Claims))
	rowByEndpoint := make(map[string]colab.CLIListedSession, len(rows))
	for _, row := range rows {
		if epKey := strings.ToLower(strings.TrimSpace(row.Endpoint)); epKey != "" {
			rowByEndpoint[epKey] = row
		}
	}
	combinedAssignments := colab.CLIAssignments(rows)
	combinedSeen := make(map[string]struct{}, len(combinedAssignments)+len(req.Claims))
	for _, a := range combinedAssignments {
		if epKey := strings.ToLower(strings.TrimSpace(a.Endpoint)); epKey != "" {
			combinedSeen[epKey] = struct{}{}
		}
	}
	appendCombinedAssignment := func(item colab.ListedAssignment) {
		epKey := strings.ToLower(strings.TrimSpace(item.Endpoint))
		if epKey == "" {
			return
		}
		if _, exists := combinedSeen[epKey]; exists {
			return
		}
		combinedSeen[epKey] = struct{}{}
		combinedAssignments = append(combinedAssignments, item)
	}
	// 先识别已知会话名或确定的端点。明确名称不能被另一个同型号的新实例取代。
	for _, row := range rows {
		out.Endpoints = append(out.Endpoints, row.Endpoint)
		if len(req.Claims) == 0 {
			continue
		}
		// 已提前入池（位于 out.Registered）的实例绝不纳入 out.Owned；若清单命中本任务未消费线索，
		// 须同步标记 used[i]=true 并回填旁路映射，杜绝后续 checkOp 误撞 Baseline 置 Uncertain 死锁或伪造 nexus- 化名销毁在池真卡。
		if inRegistered(out, row.Endpoint) {
			if idx := matchCLIRowToClaim(req, used, row, checker.lookupPubID); idx >= 0 && !used[idx] {
				origEP := strings.TrimSpace(req.Claims[idx].Endpoint)
				if strings.HasPrefix(origEP, "nexus-") && checker.rememberPubID != nil {
					checker.rememberPubID(row.Endpoint, origEP)
				}
				used[idx] = true
			}
			continue
		}
		if inOriginal(req, row.Endpoint) {
			continue
		}
		// 清单领先于用量时，只有准确同名（且已绑定端点时端点也一致）的会话可认领。
		if namedOnly && row.Name == "" {
			out.Uncertain = true
			continue
		}
		i := matchCLIRowToClaim(req, used, row, checker.lookupPubID)
		if i < 0 || used[i] {
			if row.Name == "" {
				unidentified = append(unidentified, row)
			} else {
				out.Uncertain = true
			}
			continue
		}
		// 若线索此前暂记了公开异步运行时编号（nexus-*），在清单经会话名认领到真实隧道端点时，
		// 必须同步回填端点→公开运行时编号映射，确保后续释放与兜底回收不丢失公开运行时身份。
		origEP := strings.TrimSpace(req.Claims[i].Endpoint)
		if strings.HasPrefix(origEP, "nexus-") && checker.rememberPubID != nil {
			checker.rememberPubID(row.Endpoint, origEP)
		}
		used[i] = true
		if epKey := strings.ToLower(strings.TrimSpace(row.Endpoint)); epKey != "" {
			ownedEndpoints[epKey] = struct{}{}
		}
		bindRecovered(out, req, req.Claims[i], row.Assignment())
	}
	// 若存在未认领且仍携带公开异步后台操作标识（Operation）的官方命令行线索，
	// 经 CheckPublicOperation 只读核对三态结果：
	// 明确失败或超窗严格 404 安全收敛；成功且云端存活则立即纳入 Owned 并记录 PublicRuntimeID 防双扣；
	// 排队中、一致性窗口内或查询异常则保持 Uncertain 禁止放行二次申请。
	endpointListed := func(a, b string) bool {
		return (a != "" && slices.Contains(out.Endpoints, a)) || (b != "" && slices.Contains(out.Endpoints, b))
	}
	for i, c := range req.Claims {
		if used[i] || c.Resolved || c.Kind != "cli" {
			continue
		}
		claimEP := strings.TrimSpace(c.Endpoint)
		runtimeID := claimEP
		if runtimeID != "" && !strings.HasPrefix(runtimeID, "nexus-") && checker.lookupPubID != nil {
			if pub := strings.TrimSpace(checker.lookupPubID(runtimeID)); pub != "" {
				runtimeID = pub
			}
		}
		missingOperation := strings.TrimSpace(c.Operation) == ""
		var state colab.PublicOperationStatus
		var item *colab.ListedAssignment
		var opErr error
		if missingOperation {
			// The generated runtime ID was persisted before POST. A lost
			// response cannot be interpreted as a failed create. Only public
			// runtime lookup can recover it; even a direct 404 is not terminal
			// proof of an unknown create still pending on Google's side.
			if !strings.HasPrefix(runtimeID, "nexus-") {
				continue
			}
			if checker.readRuntime == nil {
				out.Uncertain = true
				continue
			}
			item, opErr = checker.readRuntime(ctx, runtimeID)
			if opErr != nil || item == nil {
				out.Uncertain = true
				continue
			}
			state = colab.PublicOperationStatusSucceeded
		} else {
			if checker.checkOp == nil {
				out.Uncertain = true
				continue
			}
			state, item, opErr = checker.checkOp(ctx, c.Operation, runtimeID)
		}
		if opErr != nil {
			if isPublicOperationNotFoundErr(opErr) && !withinPublicOpConsistencyWindow(c, time.Now().UTC()) &&
				runtimeID != "" && !inOriginal(req, runtimeID) && !inOriginal(req, claimEP) && checker.confirmAbsent != nil {
				absent, absErr := checker.confirmAbsent(ctx, runtimeID)
				if absErr == nil && absent && !endpointListed(claimEP, runtimeID) {
					out.ClosedPublicRuntimeIDs = append(out.ClosedPublicRuntimeIDs, runtimeID)
					continue
				}
			}
			out.Uncertain = true
			continue
		}
		switch state {
		case colab.PublicOperationStatusFailed:
			if runtimeID != "" {
				out.ClosedPublicRuntimeIDs = append(out.ClosedPublicRuntimeIDs, runtimeID)
			}
			continue
		case colab.PublicOperationStatusPending:
			out.Uncertain = true
		case colab.PublicOperationStatusSucceeded:
			if item != nil {
				epKey := strings.ToLower(strings.TrimSpace(item.Endpoint))
				if epKey == "" {
					out.Uncertain = true
					continue
				}
				appendCombinedAssignment(*item)
				pubID := strings.TrimSpace(item.PublicRuntimeID)
				if pubID == "" {
					pubID = runtimeID
				}
				// 若该异步卡已被提前纳管入池（位于 out.Registered 或其旁路映射指向同一公开运行时编号），
				// 同步补齐旁路映射并消费线索，绝不纳入 out.Owned 也不因与 Baseline 重叠误置 Uncertain 死锁。
				if inRegistered(out, item.Endpoint) || registeredHasPublicRuntimeID(out.Registered, pubID, checker.lookupPubID) {
					if pubID != "" && checker.rememberPubID != nil {
						checker.rememberPubID(item.Endpoint, pubID)
					}
					if inRegistered(out, item.Endpoint) && !slices.Contains(out.Endpoints, item.Endpoint) {
						out.Endpoints = append(out.Endpoints, item.Endpoint)
					}
					used[i] = true
					continue
				}
				// 反查结果若撞上未纳管的基线老卡，说明存在同名/端点归属模糊，必须置 Uncertain 防止静默漏释双扣。
				if inOriginal(req, item.Endpoint) {
					out.Uncertain = true
					continue
				}
				// 同一端点严禁重复 bindRecovered 或覆写兄弟卡的公开运行时编号映射。
				if _, dup := ownedEndpoints[epKey]; dup {
					out.Uncertain = true
					continue
				}
				if pubID != "" && checker.rememberPubID != nil {
					checker.rememberPubID(item.Endpoint, pubID)
				}
				if !slices.Contains(out.Endpoints, item.Endpoint) {
					out.Endpoints = append(out.Endpoints, item.Endpoint)
				}
				unidentified = slices.DeleteFunc(unidentified, func(row colab.CLIListedSession) bool {
					return strings.EqualFold(strings.TrimSpace(row.Endpoint), strings.TrimSpace(item.Endpoint))
				})
				recoveredItem := *item
				// 公开异步操作响应不携带本地 CLI 会话名：
				// 1）若旧清单已列出该端点，以清单实际会话名为准（清单显式无名时绝不伪造）；
				// 2）若旧清单暂未出现该端点，仅当本地 sessions.json 快照确证存在该会话名且绑定同一真实隧道端点时才允许回填，
				//    否则严格保持空串交由无名卡拦截直接双查释放，绝不把未落盘幽灵会话名放进显卡池。
				if strings.TrimSpace(recoveredItem.CLISessionName) == "" && c.Kind == "cli" {
					if row, inRows := rowByEndpoint[epKey]; inRows {
						if strings.TrimSpace(row.Name) != "" {
							recoveredItem.CLISessionName = strings.TrimSpace(row.Name)
						}
					} else if cname := strings.TrimSpace(c.Name); cname != "" {
						if entry, ok := checker.localSessions[cname]; ok && strings.EqualFold(strings.TrimSpace(entry.Endpoint), strings.TrimSpace(item.Endpoint)) {
							recoveredItem.CLISessionName = cname
						}
					}
				}
				ownedEndpoints[epKey] = struct{}{}
				used[i] = true
				bindRecovered(out, req, c, recoveredItem)
				continue
			}
			// 操作成功但 GET /v1beta/runtimes/{id} 返回结构化 404（或无 runtimeID）：
			// 窗口内或清单仍可见时保持 Uncertain，超窗且结构化 404 时安全收敛防止永久卡死。
			if runtimeID == "" || withinPublicOpConsistencyWindow(c, time.Now().UTC()) || endpointListed(claimEP, runtimeID) {
				out.Uncertain = true
			} else {
				out.ClosedPublicRuntimeIDs = append(out.ClosedPublicRuntimeIDs, runtimeID)
			}
		default:
			out.Uncertain = true
		}
	}
	// 合并 checkOp 找回的异步实例后再校验用量与清单计数一致性（对照 reviewWebWithPeers），
	// 避免 ccu-info 先于 /tun/m/assignments 更新时提前报错阻断 checkOp 止损找回；
	// 合并后仍存在多余未定位计费时，若已找回可止损实例则标记 BillingConflict + Uncertain 继续返回，无卡时按原契约报错。
	combinedLagged := cliUsageLagged(info, len(combinedAssignments))
	if combinedLagged {
		out.UsageLagged = true
		namedOnly = true
	} else {
		if _, err := colab.LegacyInventoryEndpoints(info, combinedAssignments); err != nil {
			out.BillingConflict = colab.UnlocatedBilling(info, len(combinedAssignments))
			if len(out.Owned) == 0 {
				return err
			}
			out.Uncertain = true
		}
	}
	if namedOnly && len(out.Owned) == 0 {
		// 不能用滞后快照放行新申请、按型号推断无名卡，或作为稳定的未分配证据。
		out.Uncertain = true
		return errors.Join(colab.ErrAllocationPreflight, colab.ErrCLIUsageRead)
	}
	if len(unidentified) == 0 {
		return nil
	}
	// 无名端点只能在申请前基线完整、仅有匹配数量的本任务未闭合未占用 CLI 线索时认领。
	remainingCLI := 0
	for i, c := range req.Claims {
		if !used[i] && !c.Resolved && c.Kind == "cli" {
			remainingCLI++
		}
	}
	if req.Baseline == nil || req.Baseline.Uncertain || out.Uncertain || len(unidentified) > remainingCLI {
		out.Uncertain = true
		return nil
	}
	var anonymous []racer.ReviewClaim
	for _, row := range unidentified {
		match := -1
		for i, c := range req.Claims {
			// 只按类型匹配的无名卡没有唯一身份。缺时间、未来时间和过期线索一律不据此认领。
			if !used[i] && !c.Resolved && c.Kind == "cli" && c.Endpoint == "" && c.Name != "" && c.Accelerator != "" && strings.EqualFold(c.Accelerator, row.Accelerator) && recentAnonymousClaim(c) {
				match = i
				break
			}
		}
		if match < 0 {
			out.Uncertain = true
			return nil
		}
		used[match] = true
		anonymous = append(anonymous, req.Claims[match])
	}
	for i, claim := range anonymous {
		bindRecovered(out, req, claim, unidentified[i].Assignment())
	}
	return nil
}

func reviewWeb(ctx context.Context, cli *colab.Client, token string, req racer.ReviewRequest, out *racer.ReviewSnapshot) error {
	return reviewWebWithPeers(ctx, cli, token, req, out, nil)
}

const publicOpConsistencyWindow = 5 * time.Minute

func withinPublicOpConsistencyWindow(claim racer.ReviewClaim, now time.Time) bool {
	if claim.ObservedAt.IsZero() {
		return true
	}
	return now.Sub(claim.ObservedAt) <= publicOpConsistencyWindow
}

// isPublicOperationNotFoundErr 判定公开接口后台操作查询返回谷歌标准结构化 NOT_FOUND 404，
// 优先衔接底层结构化 IsPublicNotFound 契约，并兼容谷歌省略 status 字段仅返回 code=404 + 标准消息的响应，
// 同时拒绝代理网关或反代伪造的非标文本/HTML 404。
func isPublicOperationNotFoundErr(err error) bool {
	if err == nil || errors.Is(err, colab.ErrInvalidAllocationReply) {
		return false
	}
	var apiErr *colab.APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.IsPublicNotFound() {
		return true
	}
	if apiErr.IsUnstructuredBody() || apiErr.StatusCode != http.StatusNotFound {
		return false
	}
	// 仅解析错误消息中上游正文部分（剥离 "谷歌接口 GET /v1/operations/... 返回异常状态码 404：" 前缀），
	// 避免请求路径中的 "operations" 子串干扰非标网关 404 正文判定。
	body := strings.TrimSpace(apiErr.Message)
	if idx := strings.Index(body, "404："); idx >= 0 {
		body = strings.TrimSpace(body[idx+len("404："):])
	} else if idx := strings.Index(body, "404:"); idx >= 0 {
		body = strings.TrimSpace(body[idx+len("404:"):])
	}
	if body == "" {
		return false
	}
	lower := strings.ToLower(body)
	for _, blocked := range []string{"<html", "<!doctype", "<body", "proxy", "nginx", "cloudflare", "gateway", "route"} {
		if strings.Contains(lower, blocked) {
			return false
		}
	}
	if body == "NOT_FOUND" || strings.HasPrefix(body, "NOT_FOUND ") || strings.HasPrefix(body, "NOT_FOUND:") {
		return true
	}
	if strings.Contains(lower, "not found") &&
		(strings.Contains(lower, "operation") || strings.Contains(lower, "runtime") || strings.Contains(lower, "requested entity")) {
		return true
	}
	return false
}

// isIgnorableNotebookLookupErr 判定旧网页笔记本查询的确定性可忽略错误：仅 404（无对应笔记本）与 412（配额已满）可沿用原清单项继续核对。
func isIgnorableNotebookLookupErr(err error) bool {
	var apiErr *colab.APIError
	return errors.Is(err, colab.ErrTooManyAssignments) || (errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound)
}

func reviewWebWithPeers(ctx context.Context, cli *colab.Client, token string, req racer.ReviewRequest, out *racer.ReviewSnapshot, round *racer.WebRound) error {
	var info *colab.CCUInfo
	var err error
	if !cli.UsesPublicAPI() {
		info, err = cli.GetCCUInfo(ctx, token)
		if err != nil {
			return err
		}
	}
	rows, err := cli.ListAssignments(ctx, token)
	if err != nil {
		return err
	}
	if info != nil {
		out.Rate = info.ConsumptionRateHourly
	}
	pending := make(map[string]colab.ListedAssignment)
	seen := make(map[string]bool)
	for _, item := range rows {
		if seen[item.Endpoint] {
			return errors.New("重复的实例端点，暂停复核")
		}
		seen[item.Endpoint] = true
		out.Endpoints = append(out.Endpoints, item.Endpoint)
		if len(req.Claims) > 0 && !inOriginal(req, item.Endpoint) && !inRegistered(out, item.Endpoint) {
			pending[item.Endpoint] = item
		}
	}
	// 先完整收集漏列的端点，不能按线索迭代顺序随便填满一个计费缺口。
	omitted := make(map[string]int)
	linkedRows := make(map[string]colab.ListedAssignment)
	for index, claim := range req.Claims {
		registered := claim.Endpoint != "" && slices.Contains(out.Registered, claim.Endpoint)
		if claim.Resolved || (registered && (cli.UsesPublicAPI() || seen[claim.Endpoint])) {
			continue
		}
		var item *colab.ListedAssignment
		if cli.UsesPublicAPI() {
			if claim.Endpoint == "" || inOriginal(req, claim.Endpoint) {
				out.Uncertain = true
				continue
			}
			item, err = cli.GetAssignment(ctx, token, claim.Endpoint)
			if err != nil {
				return err
			}
			if item == nil {
				if strings.TrimSpace(claim.Operation) == "" {
					// An absent GET cannot prove a create with a missing
					// operation response has finished. Keep the claim open.
					out.Uncertain = true
					continue
				}
				state, e := cli.PublicOperationState(ctx, token, claim.Operation)
				if e != nil {
					// 历史后台操作记录过期返回谷歌标准 NOT_FOUND 404：仅在超出有界最终一致性窗口、
					// 清单未见且二次 GetAssignment 复查仍严格 404 时放行收敛，避免已删实例永久报错死锁。
					if !seen[claim.Endpoint] && !withinPublicOpConsistencyWindow(claim, time.Now().UTC()) && isPublicOperationNotFoundErr(e) {
						recheckItem, recheckErr := cli.GetAssignment(ctx, token, claim.Endpoint)
						if recheckErr != nil {
							return recheckErr
						}
						if recheckItem == nil {
							out.ClosedPublicRuntimeIDs = append(out.ClosedPublicRuntimeIDs, claim.Endpoint)
							continue
						}
						item = recheckItem
					} else {
						return e
					}
				} else {
					switch state {
					case colab.PublicOperationStatusFailed:
						out.ClosedPublicRuntimeIDs = append(out.ClosedPublicRuntimeIDs, claim.Endpoint)
						continue
					case colab.PublicOperationStatusPending:
						out.Uncertain = true
						continue
					case colab.PublicOperationStatusSucceeded:
						// 后台操作已成功但首次 GetAssignment 撞上严格 404：当轮立即二次复查尝试认领或回收。
						recheckItem, recheckErr := cli.GetAssignment(ctx, token, claim.Endpoint)
						if recheckErr != nil {
							return recheckErr
						}
						if recheckItem != nil {
							item = recheckItem
						} else {
							// 二次仍严格 404：清单仍见或尚在有界一致性窗口内时保持 Uncertain，
							// 超窗且清单亦未见时允许结合引擎稳定空读收敛，防止已删实例永久死锁隔离。
							if seen[claim.Endpoint] || withinPublicOpConsistencyWindow(claim, time.Now().UTC()) {
								out.Uncertain = true
							} else {
								out.ClosedPublicRuntimeIDs = append(out.ClosedPublicRuntimeIDs, claim.Endpoint)
							}
							continue
						}
					default:
						out.Uncertain = true
						continue
					}
				}
			}
			if !seen[item.Endpoint] {
				// 运行时按编号已存在，但列表仍未更新。
				seen[item.Endpoint] = true
				out.Endpoints = append(out.Endpoints, item.Endpoint)
				pending[item.Endpoint] = *item
			}
		} else {
			if row, ok := pending[claim.Endpoint]; ok && claim.Endpoint != "" {
				// 端点已写回线索（如上轮延期实测）时清单项可能缺地址、令牌或卡型，按笔记本补齐；
				// 仅在 404 或 412 时沿用原清单项，其余非确定性、鉴权或限流错误必须立即上抛以触发重试或账号门控。
				if claim.NotebookHash != "" && incompleteListedAssignment(row) {
					linked, e := cli.LookupNotebookAssignment(ctx, token, claim.NotebookHash, claim.Accelerator)
					if e != nil {
						if !isIgnorableNotebookLookupErr(e) {
							return e
						}
					} else if linked != nil && linked.Endpoint == claim.Endpoint {
						row = fillListedAssignment(row, *linked)
					}
				}
				item = &row
			} else if claim.NotebookHash != "" {
				linked, e := cli.LookupNotebookAssignment(ctx, token, claim.NotebookHash, claim.Accelerator)
				if e != nil {
					// 404 无对应笔记本，412 只说明配额已满。都要继续核对其他线索、清单和官方计数。
					if isIgnorableNotebookLookupErr(e) {
						continue
					}
					return e
				}
				if linked == nil {
					continue
				}
				if registered {
					// 胜卡可能已被另一轮同步纳管，但在网页清单里漏列。只补可见性，
					// 不再认领，最终还要用官方计数核对所有补列的端点。
					if linked.Endpoint == claim.Endpoint && claim.Endpoint != "" && (claim.PostIntent || strings.TrimSpace(linked.RuntimeProxyInfo.URL) != "") && info != nil && info.AssignmentsCount > len(rows) {
						linkedRows[linked.Endpoint] = *linked
					} else {
						out.Uncertain = true
					}
					continue
				}
				// 同一 nbh 的预检本身也可能返回已存在的实例，不能把它当作已提交创建的凭证。
				if slices.Contains(out.Registered, linked.Endpoint) && (claim.Endpoint == "" || claim.Endpoint == linked.Endpoint) {
					continue
				}
				// v2.2.40 在 POST 前保存线索，但没有 PostIntent 与 ObservedAt 字段。
				// 旧格式的推定提交仍需有效地址。仅显式记录过 POST 且端点完全匹配，
				// 才可以先收回实例，连接地址由后续账号同步补齐。
				submitted := claim.PostIntent || claim.ObservedAt.IsZero()
				exactPost := claim.PostIntent && claim.Endpoint != "" && claim.Endpoint == linked.Endpoint
				if inOriginal(req, linked.Endpoint) || (claim.Endpoint != "" && linked.Endpoint != claim.Endpoint) ||
					(!submitted && claim.Endpoint == "") || (!exactPost && strings.TrimSpace(linked.RuntimeProxyInfo.URL) == "") {
					out.Uncertain = true
					continue
				}
				if row, ok := pending[linked.Endpoint]; ok {
					row = fillListedAssignment(row, *linked)
					item = &row
				} else if !seen[linked.Endpoint] && info != nil && info.AssignmentsCount > len(rows) {
					if _, duplicate := omitted[linked.Endpoint]; duplicate {
						out.Uncertain = true
						continue
					}
					omitted[linked.Endpoint] = index
					linkedRows[linked.Endpoint] = *linked
				} else {
					// nbh 已有回执但清单和计数都尚未更新，不能记作一次稳定空读。
					out.Uncertain = true
				}
			}
		}
		if item == nil {
			continue
		}
		if _, ok := pending[item.Endpoint]; !ok {
			continue
		}
		if cli.UsesPublicAPI() && (item.RuntimeProxyInfo.URL == "" || item.RuntimeProxyInfo.Token == "" || item.RuntimeProxyInfo.TokenExpiresInSeconds <= 0) {
			out.Uncertain = true
			continue
		}
		bindRecovered(out, req, claim, *item)
		delete(pending, item.Endpoint)
	}
	if info != nil {
		for _, item := range linkedRows {
			rows = append(rows, item)
		}
		if _, err := colab.LegacyInventoryEndpoints(info, rows); err != nil {
			if info.BalanceUnavailable || len(linkedRows) > 0 || !round.ExplainsCountLag(req.AccountID, req.Baseline, seen, info.AssignmentsCount) {
				out.BillingConflict = colab.UnlocatedBilling(info, len(rows))
				out.Uncertain = true
			}
		} else {
			for ep, linked := range linkedRows {
				out.Endpoints = append(out.Endpoints, ep)
				if index, owned := omitted[ep]; owned {
					bindRecovered(out, req, req.Claims[index], linked)
				}
			}
		}
	}
	// 补查期间其它出口也能收到回执，判断时再取本轮同账号已确认的端点。
	for ep := range pending {
		if !round.Known(req.AccountID, ep) {
			out.Uncertain = true
			break
		}
	}
	return nil
}
