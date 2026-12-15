package racer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// ErrInPool 表示显卡池已接管该实例，未向云端发起停机。
var ErrInPool = errors.New("该实例已由显卡池纳管，未停止")

func cannotIdentify(card *AllocateResult) bool {
	return strings.TrimSpace(card.GPUType) == "" || (card.GPUType == "A100" && card.VerifiedVRAMGB <= 0)
}

// 仅持久化判断申请归属所需的线索。实例连接参数、令牌和原始响应不得写进任务。
type reviewRecord struct {
	ManualEndpoint string            `json:",omitempty"`
	Inventory      inventoryFailures `json:",omitzero"`
	ReleasedAt     time.Time         `json:",omitzero"`
	Baseline       *ReviewSnapshot
	Claims         []ReviewClaim
	Isolated       bool
	Until          time.Time
	Unknown        int
	Hardware       map[string]hardwareFailure `json:",omitempty"`
	A100Wait       map[string]measurementWait `json:",omitempty"`
	Deferred       []string                   `json:",omitempty"`
	Measuring      map[string]bool            `json:",omitempty"`
}

type reviewOutcome struct {
	stable    int
	gate      error
	inventory inventoryFailures
	id        string
	cards     []*AllocateResult
	bound     []ReviewClaim
	uncertain bool
	clear     bool
	covered   []ReviewClaim
	reason    string
}

// 只有派发器修改调度状态。不同出口的申请线索在发出创建请求前串行写入，跨进程接管时仍然可核对。
type continuousRun struct {
	svc             *Service
	id, mode, owner string
	ctx             context.Context
	stop            context.CancelFunc
	wg              sync.WaitGroup
	provider        ReviewProvider
	mu              sync.Mutex
	records         map[string]*reviewRecord
	checking        map[string]bool
	events          chan reviewOutcome
	ready           []reviewOutcome
	alerts          map[string]time.Time
	lastWait        string
	backoff         time.Duration
	restored        bool
	owned           *pendingWinner
}

func newContinuousRun(ctx context.Context, s *Service, id, mode, owner string) *continuousRun {
	child, stop := context.WithCancel(ctx)
	p, _ := s.allocator.(ReviewProvider)
	return &continuousRun{svc: s, id: id, mode: mode, owner: owner, ctx: child, stop: stop, provider: p,
		records: make(map[string]*reviewRecord), checking: make(map[string]bool), events: make(chan reviewOutcome, 16), alerts: make(map[string]time.Time)}
}
func (c *continuousRun) close() { c.stop(); c.wg.Wait() }
func (c *continuousRun) record(id string) *reviewRecord {
	r := c.records[id]
	if r == nil {
		r = &reviewRecord{}
		c.records[id] = r
	}
	return r
}

type reviewCheckpoint struct {
	Owned    *pendingWinner `json:",omitempty"`
	Accounts map[string]*reviewRecord
	Alerts   map[string]time.Time
}

func (c *continuousRun) saveLocked(ctx context.Context) error {
	return c.writeCheckpoint(ctx, false)
}

func (c *continuousRun) writeCheckpoint(ctx context.Context, beforeCreate bool) error {
	// 升级请求与创建许可由同一行上的条件写入串行化，仍允许已发出申请回写准确端点。
	guard := ""
	if beforeCreate {
		guard = " AND suspend_requested=0 AND status IN " + ActiveTaskStatusesSQL
	} else {
		guard = " AND (status IN " + ActiveTaskStatusesSQL + " OR status='cancelled')"
		ctx = context.WithoutCancel(ctx)
	}
	raw, err := json.Marshal(reviewCheckpoint{Owned: c.owned, Accounts: c.records, Alerts: c.alerts})
	if err != nil {
		return err
	}
	child, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return db.RunWithRetry(child, 6, func() error {
		res, err := c.svc.store.SQL.ExecContext(child, `UPDATE racer_tasks SET review_json=? WHERE id=? AND owner_id=? AND finished_at IS NULL`+guard, string(raw), c.id, c.owner)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
			if beforeCreate {
				return colab.ErrAllocationSuspended
			}
			return context.Canceled
		}
		return err
	})
}

func (c *continuousRun) restore(req StartRacerRequest) error {
	if c.restored {
		return nil
	}
	if req.ResumeFrom != nil {
		var raw string
		ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), 4*time.Second)
		defer cancel()
		if err := c.svc.store.Reader().QueryRowContext(ctx, "SELECT review_json FROM racer_tasks WHERE id=? AND owner_id=?", c.id, c.owner).Scan(&raw); err != nil {
			return err
		}
		var restored reviewCheckpoint
		if err := json.Unmarshal([]byte(raw), &restored); err != nil {
			return errors.New("原任务核对记录不可用")
		}
		c.owned = restored.Owned
		if restored.Accounts != nil {
			c.records = restored.Accounts
		}
		if restored.Alerts != nil {
			c.alerts = restored.Alerts
		}
		// 未发出申请的账号不关联未决实例。下次真正具备派发资格时只取一次新的基线。
		for id, rec := range c.records {
			if rec == nil {
				delete(c.records, id)
				continue
			}
			rec.Claims = slices.DeleteFunc(rec.Claims, func(claim ReviewClaim) bool { return claim.Resolved })
			rec.Isolated = rec.ManualEndpoint != "" || len(rec.Claims) > 0 || rec.Inventory.isolated()
			if !rec.Isolated && (c.owned == nil || c.owned.AccountID != id) {
				rec.Baseline = nil
				rec.Measuring = nil
				rec.Deferred = nil
				rec.A100Wait = nil
			}
		}
	}
	c.restored = true
	return nil
}

func sameReviewClaim(a, b ReviewClaim) bool {
	if a.Kind != b.Kind {
		return false
	}
	switch a.Kind {
	case "cli":
		return a.Name != "" && a.Name == b.Name
	case "legacy":
		if a.NotebookHash != "" && b.NotebookHash != "" {
			return a.NotebookHash == b.NotebookHash
		}
	}
	return a.Endpoint != "" && a.Endpoint == b.Endpoint
}

// hasClaim 判断这是已登记线索的更新（同一次申请补写端点或闭合），还是一次新的创建。
func (c *continuousRun) hasClaim(id string, x ReviewClaim) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[id]
	return r != nil && slices.ContainsFunc(r.Claims, func(other ReviewClaim) bool { return sameReviewClaim(other, x) })
}

func (c *continuousRun) claim(id string, x ReviewClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	i := slices.IndexFunc(r.Claims, func(other ReviewClaim) bool { return sameReviewClaim(other, x) })
	prior := slices.Clone(r.Claims)
	if i >= 0 {
		x.ObservedAt = r.Claims[i].ObservedAt
		if x.ExitID == "" {
			x.ExitID = r.Claims[i].ExitID
		}
		x.PostIntent = x.PostIntent || r.Claims[i].PostIntent
	} else if x.ObservedAt.IsZero() {
		x.ObservedAt = c.svc.nowUTC()
	}
	if x.Resolved {
		if i < 0 {
			return nil
		}
		r.Claims = slices.Delete(r.Claims, i, i+1)
	} else if i >= 0 {
		if x.Endpoint == "" {
			x.Endpoint = r.Claims[i].Endpoint
		}
		if x.Operation == "" {
			x.Operation = r.Claims[i].Operation
		}
		r.Claims[i] = x
	} else {
		if r.Isolated || len(r.Claims) >= 512 {
			return fmt.Errorf("%w，暂缓同账号后续申请", colab.ErrRuntimeCleanupUnconfirmed)
		}
		r.Claims = append(r.Claims, x)
	}
	if err := c.writeCheckpoint(c.ctx, i < 0); err != nil {
		r.Claims = prior
		if i < 0 {
			if errors.Is(err, colab.ErrAllocationSuspended) || errors.Is(err, context.Canceled) {
				return colab.ErrAllocationSuspended
			}
			return colab.ErrAllocationClaimBusy
		}
		return fmt.Errorf("%w，申请已发出，补充回执暂未保存", colab.ErrRuntimeCleanupUnconfirmed)
	}
	return nil
}

func (c *continuousRun) query(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
	if c.provider == nil {
		if c.mode == "simulation" {
			return ReviewSnapshot{Kind: "simulation"}, nil
		}
		return ReviewSnapshot{}, errors.New("尚未挂载云端核对服务")
	}
	check, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	snap, err := c.provider.ReviewAllocation(check, q)
	if err == nil && q.manualEndpoint != "" && c.manualResolved(check, q.AccountID, q.manualEndpoint, snap) {
		// 原胜卡已由显卡池纳管，或管理员已核对并关闭提示：不再阻止该账号恢复，按常规三次稳定读数解除隔离。
		// 管理员确认后，这张仍在运行的卡按已知资源计入，不再当作本任务的未归属新增。
		if !slices.Contains(snap.Registered, q.manualEndpoint) {
			snap.Registered = append(slices.Clone(snap.Registered), q.manualEndpoint)
		}
		c.clearManual(q.AccountID, q.manualEndpoint)
		q.manualEndpoint = ""
	}
	if err == nil && q.manualEndpoint != "" {
		if slices.Contains(snap.Endpoints, q.manualEndpoint) {
			snap.Uncertain = true
		}
		for _, card := range snap.Owned {
			if card != nil && card.ColabEndpoint == q.manualEndpoint {
				return ReviewSnapshot{}, errors.New("原胜卡仍待人工核对")
			}
		}
	}
	return snap, err
}

// manualResolved 判断转人工的原胜卡是否已有结论：显卡池已登记该端点，或管理员已在显卡池关闭对应的未定位提示。
func (c *continuousRun) manualResolved(ctx context.Context, accountID, endpoint string, snap ReviewSnapshot) bool {
	if slices.Contains(snap.Registered, endpoint) {
		return true
	}
	acc, _ := json.Marshal(accountID)
	ep, _ := json.Marshal(endpoint)
	var n int
	err := c.svc.store.Reader().QueryRowContext(ctx, `SELECT COUNT(1) FROM audit_logs u
		WHERE u.action='racer.winner_unlocated' AND u.resource=?
		  AND u.metadata_json LIKE ? AND u.metadata_json LIKE ?
		  AND EXISTS (SELECT 1 FROM audit_logs r WHERE r.id = 'wack-' || u.id)`,
		c.id, `%"account_id":`+string(acc)+`%`, `%"endpoint":`+string(ep)+`%`).Scan(&n)
	return err == nil && n > 0
}

func (c *continuousRun) clearManual(accountID, endpoint string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(accountID)
	if r.ManualEndpoint != endpoint {
		return
	}
	r.ManualEndpoint = ""
	if err := c.saveLocked(c.ctx); err != nil {
		// 保存失败时下一次复核会再次判定，不影响安全性。
		log.Printf("[抢卡] 任务 %s 解除人工核对标记暂未保存", c.id)
	}
}

func matchesBaseline(s ReviewSnapshot, base *ReviewSnapshot) bool {
	if s.Uncertain || len(s.Owned) != 0 || s.Rate < 0 || math.IsInf(s.Rate, 0) || math.IsNaN(s.Rate) {
		return false
	}
	if base == nil {
		return len(s.Endpoints) == 0 && s.Rate == 0
	}
	if base.Uncertain || (base.Owner != "" && s.Owner != base.Owner) || base.Kind != s.Kind {
		return false
	}
	// 基线内会话可能被用户或保活策略关闭。只核对新增端点的归属。
	// 费率可以变化，但空清单仍有消费不能判稳。连续三次还需清单与费率彼此一致。
	if len(s.Endpoints) == 0 && s.Rate != 0 {
		return false
	}
	for _, ep := range s.Endpoints {
		if ep == "" || (!slices.Contains(base.Endpoints, ep) && !slices.Contains(s.Registered, ep)) {
			return false
		}
	}
	return true
}
func (c *continuousRun) request(id string) ReviewRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	return ReviewRequest{manualEndpoint: r.ManualEndpoint, MeasureFirst: slices.Clone(r.Deferred), AccountID: id, Mode: c.mode, Baseline: r.Baseline, Claims: slices.Clone(r.Claims)}
}

// 同一账号的并发出口通过 OnceValue 共享本轮快照，跨轮只保留未闭合申请的原始基线。
func (c *continuousRun) prepare(ctx context.Context, id string) error {
	if c.provider == nil {
		return nil
	}
	q := c.request(id)
	if len(q.Claims) == 0 {
		q.Baseline = nil
	}
	snapshot, err := c.query(ctx, q)
	if len(q.Claims) == 0 {
		if problem := inventoryError(snapshot, err); problem != nil {
			return problem
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if gate := WebAccountError(err); gate != nil {
			return gate
		}
		if len(q.Claims) == 0 {
			return colab.ErrAllocationPreflight
		}
		return fmt.Errorf("%w，申请前暂时无法核对实例与计费", colab.ErrRuntimeCleanupUnconfirmed)
	}
	// 首次观测只描述已有资源，允许非空，但不能把无法核实的变化并入已有基线。
	if snapshot.Uncertain || len(snapshot.Owned) > 0 || snapshot.Rate < 0 || math.IsNaN(snapshot.Rate) || math.IsInf(snapshot.Rate, 0) ||
		(len(snapshot.Endpoints) == 0 && snapshot.Rate > 0) || (len(q.Claims) > 0 && !matchesBaseline(snapshot, q.Baseline)) {
		if len(q.Claims) == 0 {
			return colab.ErrAllocationPreflight
		}
		return fmt.Errorf("%w，申请前云端实例与基线不一致", colab.ErrRuntimeCleanupUnconfirmed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	if len(r.Claims) == 0 {
		r.Baseline = &snapshot
	}
	return nil
}

func (c *continuousRun) isolate(id string, until time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	r.Isolated = true
	if until.After(r.Until) {
		r.Until = until
	}
	if err := c.saveLocked(c.ctx); err != nil {
		log.Printf("[抢卡] 任务 %s 暂未能写入隔离状态，继续保留原申请线索", c.id)
	}
}
func (c *continuousRun) blocked(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[id]
	return r != nil && (r.Isolated || r.Until.After(c.svc.nowUTC()))
}
func (c *continuousRun) dueAlert(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.svc.nowUTC()
	if prev, ok := c.alerts[key]; ok && now.Sub(prev) < time.Hour {
		return false
	}
	c.alerts[key] = now
	// 数据库不可用时仍发送第一次提醒；后续检查点会带上本次限频时间。
	if key != "db" {
		if err := c.saveLocked(c.ctx); err != nil && c.ctx.Err() == nil {
			log.Printf("[抢卡] 任务 %s 告警时间暂未保存", c.id)
		}
	}
	return true
}
func (c *continuousRun) pause(key string) time.Duration {
	if key != c.lastWait {
		c.backoff = 2 * time.Second
		c.lastWait = key
	} else {
		c.backoff = min(2*c.backoff, 5*time.Minute)
	}
	return c.backoff
}
func (c *continuousRun) wait(delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-c.ctx.Done():
		return false
	case event := <-c.events:
		c.ready = append(c.ready, event)
		return true
	case <-timer.C:
		return true
	}
}

// 核对与其他账号的申请独立进行。只有三个连续相符的读数才能消除未分配疑虑。
func (c *continuousRun) startReviews() {
	for id, r := range c.records {
		if r.ManualEndpoint == "" && r.Inventory.Kind != "" && len(r.Claims) == 0 && !c.checking[id] {
			if !r.Until.After(c.svc.nowUTC()) {
				r.Isolated = false
				r.Until = time.Time{}
			}
			continue
		}
		if !r.Isolated || c.checking[id] || (len(r.Hardware) == 0 && r.Until.After(c.svc.nowUTC())) {
			continue
		}
		c.checking[id] = true
		q := c.request(id)
		c.wg.Go(func() { c.review(q) })
	}
}
func (c *continuousRun) review(q ReviewRequest) {
	stable := 0
	var failures inventoryFailures
	var prior ReviewSnapshot
	// 隔离时刻不算有效读数。首次在 30 秒后读，三次稳定至少跨过 90 秒。
	if !sleepWithCancel(c.ctx, 30*time.Second) {
		return
	}
	for c.ctx.Err() == nil {
		started := time.Now()
		snap, err := c.query(c.ctx, q)
		c.mu.Lock()
		releasedAt := c.record(q.AccountID).ReleasedAt
		c.mu.Unlock()
		failures.observe(inventoryIssue(inventoryError(snap, err)), releasedAt, c.svc.nowUTC())
		out := reviewOutcome{id: q.AccountID, reason: "暂未取得一致的云端实例与计费记录", inventory: failures}
		delay := failures.delay() - time.Since(started)
		if gate := WebAccountError(err); gate != nil {
			out.gate = gate
			delay = 10 * time.Minute
			if limit, ok := gate.(*RateLimitError); ok {
				delay = time.Duration(limit.CooldownSeconds) * time.Second
			}
		}
		if err == nil {
			out.cards = snap.Owned
			out.bound = snap.BoundClaims
			out.uncertain = snap.Uncertain
			if matchesBaseline(snap, q.Baseline) {
				// 即使新增端点都已纳管，三次连续读数之间也必须相同。
				if stable > 0 && (!slices.Equal(prior.Endpoints, snap.Endpoints) || math.Abs(prior.Rate-snap.Rate) >= 1e-6 || prior.Owner != snap.Owner || prior.Kind != snap.Kind) {
					stable = 0
				}
				prior = snap
				stable++
				out.stable = stable
				out.reason = fmt.Sprintf("清单与计费已连续 %d/3 次符合申请前基线", stable)
				out.clear = stable == 3
				if out.clear {
					out.covered = q.Claims
				}
			} else {
				stable = 0
			}
		} else {
			stable = 0
		}
		select {
		case <-c.ctx.Done():
			return
		case c.events <- out:
		}
		if out.clear || len(out.cards) > 0 {
			return
		}
		if !sleepWithCancel(c.ctx, max(time.Second, delay)) {
			return
		}
	}
}
func (c *continuousRun) collect() []reviewOutcome {
	list := c.ready
	c.ready = nil
	for {
		select {
		case item := <-c.events:
			list = append(list, item)
		default:
			return list
		}
	}
}

func (c *continuousRun) checkStatus() (bool, error) {
	var status, owner string
	var lease int64
	if err := c.svc.store.Reader().QueryRowContext(c.ctx, "SELECT status,owner_id,suspend_requested FROM racer_tasks WHERE id=?", c.id).Scan(&status, &owner, &lease); err != nil {
		return false, err
	}
	return status == "cancelled" || owner != c.owner || lease > 0, nil
}
func (c *continuousRun) released(id, ep string) {
	c.finishEndpoint(id, ep, false)
}

// 已被显卡池纳管或清单里消失的端点只清理线索，不得为未核实的退卡开启宽限期。
func (c *continuousRun) finishEndpoint(id, ep string, confirmed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	if confirmed {
		r.ReleasedAt = c.svc.nowUTC()
		if r.Inventory.Kind == countConflict || r.Inventory.Kind == rateConflict {
			r.Inventory = inventoryFailures{Kind: releaseGrace}
		}
	}
	delete(r.Measuring, ep)
	delete(r.A100Wait, ep)
	r.Deferred = slices.DeleteFunc(r.Deferred, func(k string) bool { return k == ep })
	prior := len(r.Claims)
	r.Claims = slices.DeleteFunc(r.Claims, func(x ReviewClaim) bool { return x.Endpoint == ep && ep != "" })
	if (confirmed || len(r.Claims) != prior) && c.saveLocked(c.ctx) != nil {
		r.Isolated = true
	}
}
func (c *continuousRun) accountLabel(id string) string {
	var label string
	if err := c.svc.store.Reader().QueryRowContext(c.ctx, "SELECT alias FROM accounts WHERE id=?", id).Scan(&label); err != nil || strings.TrimSpace(label) == "" {
		return "待核对账号"
	}
	return label
}

func (c *continuousRun) pending() bool {
	for _, r := range c.records {
		if r.Isolated {
			return true
		}
	}
	return false
}
func (c *continuousRun) limitDelay(d time.Duration) time.Duration {
	now := c.svc.nowUTC()
	for _, r := range c.records {
		if delta := r.Until.Sub(now); delta > 0 && delta < d {
			d = delta
		}
	}
	return d
}
func (c *continuousRun) cooldown(id string, d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	if until := c.svc.nowUTC().Add(d); until.After(r.Until) {
		r.Until = until
	}
	if c.saveLocked(c.ctx) != nil {
		c.record(id).Isolated = true
	}
}
func (c *continuousRun) rememberEndpoint(card *AllocateResult) {
	x := ReviewClaim{Kind: "legacy", Endpoint: card.ColabEndpoint, Name: card.CLISessionName, NotebookHash: card.NotebookHash, Region: card.AllocatedRegion}
	if card.PublicV1Beta {
		x.Kind = "public"
	} else if card.ManagedCLI {
		x.Kind = "cli"
	}
	if list := AcceleratorPriority([]string{card.GPUType}); len(list) > 0 {
		x.Accelerator = list[0]
	}
	_ = c.claim(card.AccountID, x)
}

// 查询错误不等于被接管。未能确认事务结果时保留胜卡，交由原执行者重试。
func (c *continuousRun) checkWinner(ctx context.Context) (node string, ownerLost, stopped bool, err error) {
	var status, owner string
	var finished bool
	probe, done := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
	defer done()
	err = c.svc.store.Reader().QueryRowContext(probe, "SELECT status,owner_id,COALESCE(winner_node_id,''),finished_at IS NOT NULL FROM racer_tasks WHERE id=?", c.id).Scan(&status, &owner, &node, &finished)
	if err != nil {
		return "", false, false, err
	}
	if owner != c.owner {
		return "", true, false, nil
	}
	if status == "succeeded" {
		return node, true, false, nil
	}
	return "", finished, status == "cancelled", nil
}

func nextProxyRetry(slots []RegionExitSlot, breaker *proxyCircuitBreaker, now time.Time) time.Duration {
	var soon time.Duration
	for _, slot := range slots {
		for _, candidate := range slot.Candidates {
			d := max(breaker.entries[candidate.NodeID].until.Sub(now), breaker.hardware[candidate.NodeID].until.Sub(now))
			if d > 0 && (soon == 0 || d < soon) {
				soon = d
			}
		}
	}
	return soon
}

// 再次核对的匿名实例必须先绑定到原线索，防止重启后重复消耗同档归属名额。
func (c *continuousRun) bind(item reviewOutcome) bool {
	for _, x := range item.bound {
		if err := c.claim(item.id, x); err != nil {
			return false
		}
	}
	return true
}

// 另一账号抢先胜出时，收齐已有的复核结果，补查同轮刚被隔离、尚未来得及启动轮询的账号。
// 每个账号只读一次，未知结果保留原始待核对告警，不据此盲目结束任何实例。
func (c *continuousRun) finishReviews(parent context.Context, delayedWeb map[string]bool) []reviewOutcome {
	c.stop()
	c.wg.Wait()
	c.ctx, c.stop = context.WithCancel(parent)
	clear(c.checking)
	items := c.collect()
	got := map[string]bool{}
	for _, it := range items {
		if len(it.cards) > 0 || it.clear {
			got[it.id] = true
		}
	}
	if c.provider == nil {
		return items
	}
	ctx, cancel := context.WithTimeout(c.svc.shutdownContext(), 55*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	limit := make(chan struct{}, 4)
	for id, r := range c.records {
		if _, skip := delayedWeb[id]; skip {
			continue
		}
		if !r.Isolated || got[id] || len(r.Claims) == 0 {
			continue
		}
		q := c.request(id)
		wg.Go(func() {
			select {
			case limit <- struct{}{}:
				defer func() { <-limit }()
			case <-ctx.Done():
				return
			}
			snap, err := c.query(ctx, q)
			if err == nil && len(snap.Owned) > 0 {
				mu.Lock()
				items = append(items, reviewOutcome{id: q.AccountID, cards: snap.Owned, bound: snap.BoundClaims, uncertain: snap.Uncertain})
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	return items
}

// recheckDelayed 在胜卡入池后，对首胜时被中断补查的账号按原线索再读一次。
// 冷却中的账号不读，避免再次触发限流；未找到实例的账号交由调用方告警。
func (c *continuousRun) recheckDelayed(delayed map[string]bool) (found []reviewOutcome, left []string) {
	ids := slices.Sorted(maps.Keys(delayed))
	for _, id := range ids {
		c.mu.Lock()
		r := c.records[id]
		cooling := r != nil && r.Until.After(c.svc.nowUTC())
		hasClaims := r != nil && len(r.Claims) > 0
		c.mu.Unlock()
		if !hasClaims {
			continue
		}
		if cooling || c.provider == nil {
			left = append(left, id)
			continue
		}
		ctx, cancel := context.WithTimeout(c.svc.shutdownContext(), 25*time.Second)
		snap, err := c.query(ctx, c.request(id))
		cancel()
		if err == nil && len(snap.Owned) > 0 {
			found = append(found, reviewOutcome{id: id, cards: snap.Owned, bound: snap.BoundClaims, uncertain: snap.Uncertain})
			continue
		}
		left = append(left, id)
	}
	return found, left
}

func hardwareBackoff(n int) time.Duration {
	return min(30*time.Minute, 30*time.Second<<min(6, max(0, n-1)))
}

// 只结束本次复核所看到的那一批。若有较新的回执，必须留在原记录中继续核对。
func (c *continuousRun) closeReview(item reviewOutcome) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(item.id)
	original := *r
	r.Claims = slices.DeleteFunc(slices.Clone(r.Claims), func(x ReviewClaim) bool {
		return slices.Contains(item.covered, x)
	})
	r.Isolated = len(r.Claims) > 0
	if !r.Isolated {
		r.Baseline = nil
		r.ManualEndpoint = ""
		r.Measuring = nil
		r.Deferred = nil
		r.A100Wait = nil
	}
	if err := c.saveLocked(c.ctx); err != nil {
		*r = original
		return false
	}
	return !r.Isolated
}

// 复核与实际退卡之间账号同步可能已经纳管端点。读库失败不能视作端点空闲。
func (c *continuousRun) registered(ctx context.Context, card *AllocateResult) (bool, error) {
	probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	var held bool
	err := c.svc.store.Reader().QueryRowContext(probe, `SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE account_id=? AND colab_endpoint=? AND mode=? AND source_type='colab' AND status!='stopped')`, card.AccountID, card.ColabEndpoint, c.mode).Scan(&held)
	return held, err
}
