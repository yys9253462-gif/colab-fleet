package racer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 仅持久化判断申请归属所需的线索。实例连接参数、令牌和原始响应不得写进任务。
type reviewRecord struct {
	Baseline *ReviewSnapshot
	Claims   []ReviewClaim
	Isolated bool
	Until    time.Time
	Unknown  int
}

type reviewOutcome struct {
	id        string
	cards     []*AllocateResult
	bound     []ReviewClaim
	uncertain bool
	clear     bool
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
		guard = " AND suspend_requested=0"
	}
	raw, err := json.Marshal(reviewCheckpoint{Accounts: c.records, Alerts: c.alerts})
	if err != nil {
		return err
	}
	child, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	return db.RunWithRetry(child, 3, func() error {
		res, err := c.svc.store.SQL.ExecContext(child, `UPDATE racer_tasks SET review_json=? WHERE id=? AND owner_id=? AND finished_at IS NULL AND status IN `+ActiveTaskStatusesSQL+guard, string(raw), c.id, c.owner)
		if err != nil {
			return err
		}
		n, err := res.RowsAffected()
		if err == nil && n == 0 {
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
		if err := c.svc.store.Reader().QueryRowContext(c.ctx, "SELECT review_json FROM racer_tasks WHERE id=? AND owner_id=?", c.id, c.owner).Scan(&raw); err != nil {
			return err
		}
		var restored reviewCheckpoint
		if err := json.Unmarshal([]byte(raw), &restored); err != nil {
			return errors.New("原任务核对记录不可用")
		}
		if restored.Accounts != nil {
			c.records = restored.Accounts
		}
		if restored.Alerts != nil {
			c.alerts = restored.Alerts
		}
		ids := req.AccountIDs
		if len(ids) == 0 {
			rows, err := c.svc.store.Reader().QueryContext(c.ctx, "SELECT id FROM accounts WHERE role IN ('compute','hybrid')")
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id string
				if err := rows.Scan(&id); err != nil {
					return err
				}
				ids = append(ids, id)
			}
			if err := rows.Err(); err != nil {
				return err
			}
		}
		for _, id := range ids {
			c.record(id)
		}
		for id := range c.records {
			c.record(id).Isolated = true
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

func (c *continuousRun) claim(id string, x ReviewClaim) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	i := slices.IndexFunc(r.Claims, func(other ReviewClaim) bool { return sameReviewClaim(other, x) })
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
		if i < 0 {
			r.Claims = r.Claims[:len(r.Claims)-1]
		}
		return fmt.Errorf("%w，申请线索保存失败，暂停该账号", colab.ErrRuntimeCleanupUnconfirmed)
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
	check, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	return c.provider.ReviewAllocation(check, q)
}
func emptyReview(s ReviewSnapshot) bool {
	return !s.Uncertain && len(s.Endpoints) == 0 && len(s.Owned) == 0 && s.Rate == 0
}
func (c *continuousRun) request(id string) ReviewRequest {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	return ReviewRequest{AccountID: id, Mode: c.mode, Baseline: r.Baseline, Claims: slices.Clone(r.Claims)}
}

// 每个账号一轮内只准备一次。普通无库存回执不会重复拉取用量；留有超时线索时必须先复核。
func (c *continuousRun) prepare(ctx context.Context, id string) error {
	if c.provider == nil {
		return nil
	}
	q := c.request(id)
	if q.Baseline != nil && len(q.Claims) == 0 {
		return nil
	}
	snapshot, err := c.query(ctx, q)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, colab.ErrAuth) || errors.Is(err, colab.ErrBillingRestricted) {
			return err
		}
		return fmt.Errorf("%w，申请前暂时无法核对实例与计费", colab.ErrRuntimeCleanupUnconfirmed)
	}
	if !emptyReview(snapshot) {
		return fmt.Errorf("%w，申请前发现云端仍有实例或在计费", colab.ErrRuntimeCleanupUnconfirmed)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	if r.Baseline == nil {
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
		if !r.Isolated || c.checking[id] || r.Until.After(c.svc.nowUTC()) {
			continue
		}
		c.checking[id] = true
		q := c.request(id)
		c.wg.Go(func() { c.review(q) })
	}
}
func (c *continuousRun) review(q ReviewRequest) {
	stable := 0
	for c.ctx.Err() == nil {
		started := time.Now()
		snap, err := c.query(c.ctx, q)
		out := reviewOutcome{id: q.AccountID, reason: "暂未取得一致的云端实例与计费记录"}
		if err == nil {
			out.cards = snap.Owned
			out.bound = snap.BoundClaims
			out.uncertain = snap.Uncertain
			if len(out.cards) == 0 && !snap.Uncertain && emptyReview(snap) &&
				(q.Baseline == nil || (slices.Equal(snap.Endpoints, q.Baseline.Endpoints) && math.Abs(snap.Rate-q.Baseline.Rate) < 1e-6 && (q.Baseline.Owner == "" || q.Baseline.Owner == snap.Owner) && q.Baseline.Kind == snap.Kind)) {
				stable++
				out.reason = fmt.Sprintf("清单与计费已连续 %d/3 次符合申请前基线", stable)
				out.clear = stable == 3 || c.mode == "simulation"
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
		if !sleepWithCancel(c.ctx, max(time.Second, 30*time.Second-time.Since(started))) {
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
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	prior := len(r.Claims)
	r.Claims = slices.DeleteFunc(r.Claims, func(x ReviewClaim) bool { return x.Endpoint == ep && ep != "" })
	if len(r.Claims) != prior && c.saveLocked(c.ctx) != nil {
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
	c.record(id).Until = c.svc.nowUTC().Add(d)
	if c.saveLocked(c.ctx) != nil {
		c.record(id).Isolated = true
	}
}
func (c *continuousRun) coolUnknown(id string) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.record(id)
	r.Until = c.svc.nowUTC().Add(30 * time.Second)
	r.Unknown++
	return r.Unknown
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

func (c *continuousRun) checkWinner(ctx context.Context, wait func(string, string, time.Duration) bool) (string, bool) {
	for {
		var status, owner, node string
		probe, done := context.WithTimeout(context.WithoutCancel(ctx), 4*time.Second)
		err := c.svc.store.Reader().QueryRowContext(probe, "SELECT status,owner_id,COALESCE(winner_node_id,'') FROM racer_tasks WHERE id=?", c.id).Scan(&status, &owner, &node)
		done()
		if err == nil {
			if status == "succeeded" {
				return node, true
			}
			return "", owner != c.owner
		}
		if !wait("db", "等待数据库恢复，核实胜卡入池事务", 0) {
			return "", true
		}
	}
}

func nextProxyRetry(slots []RegionExitSlot, breaker *proxyCircuitBreaker, now time.Time) time.Duration {
	var soon time.Duration
	for _, slot := range slots {
		for _, candidate := range slot.Candidates {
			d := breaker.entries[candidate.NodeID].until.Sub(now)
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
func (c *continuousRun) finishReviews(parent context.Context) []reviewOutcome {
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
	ctx, cancel := context.WithTimeout(c.svc.shutdownContext(), 25*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	var mu sync.Mutex
	limit := make(chan struct{}, 4)
	for id, r := range c.records {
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
