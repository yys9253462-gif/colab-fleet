package racer

import (
	"context"
	"database/sql"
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

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// ErrInPool 表示显卡池已接管该实例，未向云端发起停机。
var ErrInPool = errors.New("该实例已由显卡池纳管，未停止")

var (
	// errRestoreOwnerLost 表示待恢复任务已被删除、被其他副本接管或已落盘终态，应立即退出并释放本地占位。
	errRestoreOwnerLost = errors.New("恢复任务已失权或已结束")
	// errRestoreCorrupt 表示原任务的 review_json 损坏无法解析，继续重试无意义。
	errRestoreCorrupt = errors.New("原任务核对记录损坏")
)

func cannotIdentify(card *AllocateResult) bool {
	if anonymousCLICard(card) {
		return false
	}
	return strings.TrimSpace(card.GPUType) == "" || (card.GPUType == "A100" && card.VerifiedVRAMGB <= 0)
}

// 仅持久化判断申请归属所需的线索。实例连接参数、令牌和原始响应不得写进任务。
type reviewRecord struct {
	ManualEndpoint   string            `json:",omitempty"`
	Inventory        inventoryFailures `json:",omitzero"`
	ReleasedAt       time.Time         `json:",omitzero"`
	Baseline         *ReviewSnapshot
	Claims           []ReviewClaim
	Isolated         bool
	PostCreateReview bool `json:",omitempty"` // 已发起创建或退卡后尚待三次基线复核，严禁误判为纯预检库存隔离
	Until            time.Time
	AccessGate       string `json:",omitempty"`
	Unknown          int
	Hardware         map[string]hardwareFailure `json:",omitempty"`
	A100Wait         map[string]measurementWait `json:",omitempty"`
	Deferred         []string                   `json:",omitempty"`
	Measuring        map[string]bool            `json:",omitempty"`
}

type reviewOutcome struct {
	stable      int
	gate        error
	inventory   inventoryFailures
	id          string
	cards       []*AllocateResult
	bound       []ReviewClaim
	uncertain   bool
	usageLagged bool
	clear       bool
	covered     []ReviewClaim
	reason      string
	expected    int // 停止收尾时该账号未闭合线索数，释放的端点数不足时不得闭合全部线索。
}

// 只有派发器修改调度状态。不同出口的申请线索在发出创建请求前串行写入，跨进程接管时仍然可核对。
type continuousRun struct {
	svc             *Service
	id, mode, owner string
	ctx             context.Context
	stop            context.CancelFunc
	winnerCtx       context.Context
	winnerCancel    context.CancelFunc
	winnerEntry     *winnerCancelEntry
	wg              sync.WaitGroup
	provider        ReviewProvider
	saveMu          sync.Mutex // 串行化检查点落盘；全局锁偏序严格为 saveMu -> mu，绝不在持有 mu 时获取 saveMu 或执行数据库 IO
	mu              sync.Mutex
	rev             uint64
	flushedRev      uint64
	records         map[string]*reviewRecord
	checking        map[string]bool
	events          chan reviewOutcome
	ready           []reviewOutcome
	alerts          map[string]time.Time
	lastWait        string
	backoff         time.Duration
	restored        bool
	owned           *pendingWinner
	vaultBlocked    bool
	poolRejects     int
	staggerAccounts bool
	vacancyBackoff  map[string]time.Duration
	permissionDue   map[string]time.Time
	permissionReady chan struct{}
}

func newContinuousRun(ctx context.Context, s *Service, id, mode, owner string) *continuousRun {
	child, stop := context.WithCancel(ctx)
	winnerCtx, winnerCancel := context.WithCancel(s.shutdownContext())
	winnerEntry := s.registerWinnerCancel(id, winnerCancel)
	p, _ := s.allocator.(ReviewProvider)
	return &continuousRun{svc: s, id: id, mode: mode, owner: owner, ctx: child, stop: stop,
		winnerCtx: winnerCtx, winnerCancel: winnerCancel, winnerEntry: winnerEntry, provider: p,
		records: make(map[string]*reviewRecord), checking: make(map[string]bool),
		events: make(chan reviewOutcome, 16), alerts: make(map[string]time.Time),
		vacancyBackoff: make(map[string]time.Duration),
		permissionDue:  make(map[string]time.Time), permissionReady: make(chan struct{}, 1)}
}

func (c *continuousRun) nextVacancyBackoff(id string) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.vacancyBackoff == nil {
		c.vacancyBackoff = make(map[string]time.Duration)
	}
	d := c.vacancyBackoff[id]
	if d < 30*time.Second {
		d = 30 * time.Second
	} else {
		d = min(2*d, 5*time.Minute)
	}
	c.vacancyBackoff[id] = d
	return d
}

func (c *continuousRun) resetVacancyBackoff(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.vacancyBackoff, id)
}

// clearCommittedWinnerClaim 在胜卡入池事务提交成功后，同步剔除内存中的该胜卡线索与待登记标记，
// 防止随后执行 recheckDelayed 时把已入池胜卡的旧线索重新送交云端核对。
func (c *continuousRun) clearCommittedWinnerClaim(accountID, endpoint string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.owned = nil
	if r := c.records[accountID]; r != nil && endpoint != "" {
		r.Claims = slices.DeleteFunc(r.Claims, func(x ReviewClaim) bool { return x.Endpoint == endpoint })
	}
}

func (c *continuousRun) winnerContext() context.Context {
	if c != nil && c.winnerCtx != nil {
		return c.winnerCtx
	}
	return c.svc.shutdownContext()
}

func (c *continuousRun) close() {
	c.stop()
	if c.winnerCancel != nil {
		c.winnerCancel()
	}
	if c.svc != nil && c.winnerEntry != nil {
		c.svc.unregisterWinnerCancel(c.id, c.winnerEntry)
	}
	c.wg.Wait()
}
func (c *continuousRun) record(id string) *reviewRecord {
	r := c.records[id]
	if r == nil {
		r = &reviewRecord{}
		c.records[id] = r
	}
	return r
}

type reviewCheckpoint struct {
	Owned           *pendingWinner `json:",omitempty"`
	Accounts        map[string]*reviewRecord
	Alerts          map[string]time.Time
	VaultBlocked    bool `json:",omitempty"`
	PoolRejects     int  `json:",omitempty"`
	StaggerAccounts bool `json:",omitempty"`
}

func (c *continuousRun) isVaultBlocked() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vaultBlocked
}

func (c *continuousRun) setVaultBlocked(blocked bool) {
	c.mu.Lock()
	if c.vaultBlocked == blocked {
		c.mu.Unlock()
		return
	}
	c.vaultBlocked = blocked
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if err := c.flushCheckpoint(c.ctx, targetRev); err != nil {
		log.Printf("[抢卡] 任务 %s 保险箱故障等待状态暂未落盘：%s", c.id, SanitizeErrorText(err.Error(), 160))
	}
}

func (c *continuousRun) recordPoolReject() int {
	c.mu.Lock()
	c.poolRejects++
	n := c.poolRejects
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if err := c.flushCheckpoint(c.ctx, targetRev); err != nil {
		log.Printf("[抢卡] 任务 %s 入池拒绝计数暂未落盘：%s", c.id, SanitizeErrorText(err.Error(), 160))
	}
	return n
}

func (c *continuousRun) resetPoolRejects() {
	c.mu.Lock()
	if c.poolRejects == 0 {
		c.mu.Unlock()
		return
	}
	c.poolRejects = 0
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if err := c.flushCheckpoint(c.ctx, targetRev); err != nil {
		log.Printf("[抢卡] 任务 %s 重置入池拒绝计数暂未落盘：%s", c.id, SanitizeErrorText(err.Error(), 160))
	}
}

func cloneReviewSnapshot(src *ReviewSnapshot) *ReviewSnapshot {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Endpoints = slices.Clone(src.Endpoints)
	cp.Registered = slices.Clone(src.Registered)
	cp.BoundClaims = slices.Clone(src.BoundClaims)
	cp.Owned = slices.Clone(src.Owned)
	return &cp
}

func cloneReviewRecord(src *reviewRecord) *reviewRecord {
	if src == nil {
		return nil
	}
	cp := *src
	cp.Baseline = cloneReviewSnapshot(src.Baseline)
	cp.Claims = slices.Clone(src.Claims)
	cp.Hardware = maps.Clone(src.Hardware)
	cp.A100Wait = maps.Clone(src.A100Wait)
	cp.Deferred = slices.Clone(src.Deferred)
	cp.Measuring = maps.Clone(src.Measuring)
	return &cp
}

// cloneReviewCheckpointLocked 在持有 c.mu 时深拷贝检查点快照，供释放 c.mu 后执行 JSON 编码与数据库落盘。
func (c *continuousRun) cloneReviewCheckpointLocked() reviewCheckpoint {
	var owned *pendingWinner
	if c.owned != nil {
		ow := *c.owned
		owned = &ow
	}
	accounts := make(map[string]*reviewRecord, len(c.records))
	for id, rec := range c.records {
		accounts[id] = cloneReviewRecord(rec)
	}
	return reviewCheckpoint{
		Owned:           owned,
		Accounts:        accounts,
		Alerts:          maps.Clone(c.alerts),
		VaultBlocked:    c.vaultBlocked,
		PoolRejects:     c.poolRejects,
		StaggerAccounts: c.staggerAccounts,
	}
}

// saveLocked 保留既有调用约定，在无锁或测试构造场景下按 saveMu -> mu 顺序抓取深拷贝快照并在锁外完成落盘。
func (c *continuousRun) saveLocked(ctx context.Context) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	c.mu.Lock()
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()
	if err := c.writeCheckpointSnapshot(ctx, cp, false); err != nil {
		return err
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
	return nil
}

// flushCheckpoint 在不持有 c.mu 的情况下按 saveMu -> mu 顺序合并落盘，已由更新的写操作覆盖时直接跳过冗余 IO。
func (c *continuousRun) flushCheckpoint(ctx context.Context, targetRev uint64) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()
	c.mu.Lock()
	if targetRev > 0 && c.flushedRev >= targetRev {
		c.mu.Unlock()
		return nil
	}
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()
	if err := c.writeCheckpointSnapshot(ctx, cp, false); err != nil {
		return err
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
	return nil
}

var (
	// checkpointWriteBeforeCreateTimeout 创建前线索落盘超时（须快速响应避免持锁阻塞派发）。
	checkpointWriteBeforeCreateTimeout = 4 * time.Second
	// checkpointWritePostCreateTimeout 已发出云端创建后的回写与闭合超时（放宽并增加退避重试，避免单机单写库抖动误隔离）。
	checkpointWritePostCreateTimeout = 10 * time.Second
)

func (c *continuousRun) writeCheckpointSnapshot(ctx context.Context, cp reviewCheckpoint, beforeCreate bool) error {
	// 升级请求与创建许可由同一行上的条件写入串行化，仍允许已发出申请回写准确端点。
	guard := ""
	timeout := checkpointWriteBeforeCreateTimeout
	retries := 6
	if beforeCreate {
		guard = " AND suspend_requested=0 AND status IN " + ActiveTaskStatusesSQL
	} else {
		guard = " AND (status IN " + ActiveTaskStatusesSQL + " OR status='cancelled')"
		ctx = context.WithoutCancel(ctx)
		timeout = checkpointWritePostCreateTimeout
		retries = 12
	}
	if timeout <= 0 {
		timeout = 4 * time.Second
	}
	raw, err := json.Marshal(cp)
	if err != nil {
		return err
	}
	child, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	return db.RunWithRetry(child, retries, func() error {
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
		readRow := func(reader taskHistoryReader) (raw, owner string, finished bool, err error) {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), 4*time.Second)
			defer cancel()
			err = reader.QueryRowContext(ctx, "SELECT review_json, owner_id, finished_at IS NOT NULL FROM racer_tasks WHERE id=?", c.id).Scan(&raw, &owner, &finished)
			return
		}
		raw, owner, finished, err := readRow(c.svc.store.Reader())
		if errors.Is(err, sql.ErrNoRows) || (err == nil && (owner != c.owner || finished)) {
			// 主从读写分离下可能存在短暂延迟，用主写库复核一次再确认是否真正失权或已结束。
			if c.svc.store.SQL != nil && c.svc.store.SQL != c.svc.store.Reader() {
				raw, owner, finished, err = readRow(c.svc.store.SQL)
			}
			if errors.Is(err, sql.ErrNoRows) || (err == nil && (owner != c.owner || finished)) {
				return errRestoreOwnerLost
			}
		}
		if err != nil {
			return err
		}
		var restored reviewCheckpoint
		if strings.TrimSpace(raw) != "" {
			if err := json.Unmarshal([]byte(raw), &restored); err != nil {
				return fmt.Errorf("%w: %v", errRestoreCorrupt, err)
			}
		}
		c.mu.Lock()
		now := c.svc.nowUTC()
		c.owned = restored.Owned
		c.vaultBlocked = restored.VaultBlocked
		c.poolRejects = restored.PoolRejects
		c.staggerAccounts = c.staggerAccounts || restored.StaggerAccounts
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
			hasNonWinnerClaim := slices.ContainsFunc(rec.Claims, func(claim ReviewClaim) bool {
				return c.owned == nil || id != c.owned.AccountID || claim.Endpoint == "" || claim.Endpoint != c.owned.Claim.Endpoint
			})
			isOwnedWinnerOnly := c.owned != nil && id == c.owned.AccountID && !hasNonWinnerClaim && rec.ManualEndpoint == ""
			keepPostCreate := !isOwnedWinnerOnly && hasPostCreateIsolationAt(rec, now)
			rec.Isolated = rec.ManualEndpoint != "" || hasNonWinnerClaim || rec.Inventory.isolated() || keepPostCreate
			if keepPostCreate {
				rec.PostCreateReview = true
			}
			if !rec.Isolated && (c.owned == nil || c.owned.AccountID != id) {
				rec.Baseline = nil
				rec.Measuring = nil
				rec.Deferred = nil
				rec.A100Wait = nil
			}
		}
		c.mu.Unlock()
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
		if a.Name != "" && b.Name != "" {
			return a.Name == b.Name
		}
	case "legacy":
		if a.NotebookHash != "" && b.NotebookHash != "" {
			return a.NotebookHash == b.NotebookHash
		}
	}
	return a.Endpoint != "" && a.Endpoint == b.Endpoint
}

func (c *continuousRun) claim(id string, x ReviewClaim) error {
	return c.claimForRound(id, x, false)
}

// claimForRound 按 saveMu -> mu 锁序串行完成同轮阻断/账号隔离判定、线索查重与内存更新，
// 随后释放 c.mu 在锁外落盘，避免数据库写事务阻塞并发只读状态查询；写库失败时精确回滚本次变更。
// - 纯闭合操作（x.Resolved == true）先在 c.mu 内推进版本并释放，再在 saveMu 竞争期间自动合并同批闭合项为单次落盘，大幅降低单写库放大；
// - 增量补写云端追踪键（Endpoint/Operation）写库失败时，严禁回滚擦除内存追踪键，立即置账号隔离供后续复核精确追踪；
// - 尚未发出新申请遇到隔离时返回 ErrAccountRechecking，避免将未发出的同伴申请误报为待核对回执。
func (c *continuousRun) claimForRound(id string, x ReviewClaim, roundBlocked bool) error {
	if x.Resolved {
		c.mu.Lock()
		r := c.record(id)
		i := slices.IndexFunc(r.Claims, func(other ReviewClaim) bool { return sameReviewClaim(other, x) })
		if i < 0 {
			c.mu.Unlock()
			return nil
		}
		prevClaim := r.Claims[i]
		priorPostCreate := r.PostCreateReview
		r.Claims = slices.Delete(r.Claims, i, i+1)
		if !r.Isolated && openClaimCount(r.Claims) == 0 && strings.TrimSpace(r.ManualEndpoint) == "" {
			r.PostCreateReview = false
		}
		c.rev++
		targetRev := c.rev
		c.mu.Unlock()

		c.saveMu.Lock()
		defer c.saveMu.Unlock()
		c.mu.Lock()
		if c.flushedRev >= targetRev {
			c.mu.Unlock()
			return nil
		}
		snapRev := c.rev
		cp := c.cloneReviewCheckpointLocked()
		c.mu.Unlock()

		if err := c.writeCheckpointSnapshot(c.ctx, cp, false); err != nil {
			c.mu.Lock()
			cur := c.record(id)
			if !slices.ContainsFunc(cur.Claims, func(other ReviewClaim) bool { return sameReviewClaim(other, prevClaim) }) {
				cur.Claims = append(cur.Claims, prevClaim)
			}
			if priorPostCreate {
				cur.PostCreateReview = true
			} else if !cur.Isolated && openClaimCount(cur.Claims) == 0 && strings.TrimSpace(cur.ManualEndpoint) == "" {
				cur.PostCreateReview = false
			}
			c.rev++
			c.mu.Unlock()
			return fmt.Errorf("%w，申请已发出，补充回执暂未保存", colab.ErrRuntimeCleanupUnconfirmed)
		}
		c.mu.Lock()
		if snapRev > c.flushedRev {
			c.flushedRev = snapRev
		}
		c.mu.Unlock()
		return nil
	}

	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	r := c.record(id)
	i := slices.IndexFunc(r.Claims, func(other ReviewClaim) bool { return sameReviewClaim(other, x) })
	var prevClaim ReviewClaim
	hadPrev := i >= 0
	if hadPrev {
		prevClaim = r.Claims[i]
	}
	priorPostCreate := r.PostCreateReview
	wasResetBinding := false
	if i >= 0 {
		x.ObservedAt = r.Claims[i].ObservedAt
		if x.ExitID == "" {
			x.ExitID = r.Claims[i].ExitID
		}
		x.PostIntent = x.PostIntent || r.Claims[i].PostIntent
	} else if x.ObservedAt.IsZero() {
		x.ObservedAt = c.svc.nowUTC()
	}
	if i >= 0 {
		if x.ResetBinding {
			wasResetBinding = true
			// 显式清空异步通道降级前绑定的临时 Endpoint 与后台 Operation，保留其余普通增量补写的防空保护。
			x.Endpoint = ""
			x.Operation = ""
			x.ResetBinding = false
		} else {
			if x.Endpoint == "" {
				x.Endpoint = r.Claims[i].Endpoint
			}
			if x.Operation == "" {
				x.Operation = r.Claims[i].Operation
			}
		}
		r.Claims[i] = x
		r.PostCreateReview = true
	} else {
		x.ResetBinding = false
		if roundBlocked || r.Isolated {
			c.mu.Unlock()
			return ErrAccountRechecking
		}
		if len(r.Claims) >= 512 {
			c.mu.Unlock()
			return fmt.Errorf("%w，暂缓同账号后续申请", colab.ErrRuntimeCleanupUnconfirmed)
		}
		r.Claims = append(r.Claims, x)
		r.PostCreateReview = true
	}
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()

	if err := c.writeCheckpointSnapshot(c.ctx, cp, i < 0); err != nil {
		c.mu.Lock()
		cur := c.record(id)
		restorePostCreate := func() {
			if priorPostCreate {
				cur.PostCreateReview = true
				return
			}
			// 严禁在锁外写库窗口被并发 isolate() 置位隔离或补录新线索后，用旧 priorPostCreate=false 反向擦除。
			if !cur.Isolated && openClaimCount(cur.Claims) == 0 && strings.TrimSpace(cur.ManualEndpoint) == "" {
				cur.PostCreateReview = false
			}
		}
		if hadPrev {
			if wasResetBinding {
				if idx := slices.IndexFunc(cur.Claims, func(other ReviewClaim) bool { return sameReviewClaim(other, prevClaim) }); idx >= 0 {
					cur.Claims[idx] = prevClaim
				}
				restorePostCreate()
			} else {
				// 增量补写云端 Endpoint / Operation 写库失败时，严禁回滚擦除内存追踪键；
				// 立即置账号隔离与事后核对标记，阻止同账号继续发起新申请并保留精确追踪线索。
				cur.Isolated = true
				cur.PostCreateReview = true
			}
		} else {
			if idx := slices.IndexFunc(cur.Claims, func(other ReviewClaim) bool { return sameReviewClaim(other, x) }); idx >= 0 {
				cur.Claims = slices.Delete(cur.Claims, idx, idx+1)
			}
			restorePostCreate()
		}
		c.rev++
		c.mu.Unlock()
		if i < 0 {
			if errors.Is(err, colab.ErrAllocationSuspended) || errors.Is(err, context.Canceled) {
				return colab.ErrAllocationSuspended
			}
			return colab.ErrAllocationClaimBusy
		}
		return fmt.Errorf("%w，申请已发出，补充回执暂未保存", colab.ErrRuntimeCleanupUnconfirmed)
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
	return nil
}

// claimPostCreate 用于云端已经实际创建出计费端点后的事后补录（如释卡未确认留痕）：
// 1. 绝不因账号已隔离或同轮阻断而拦截；
// 2. 落盘强制走 beforeCreate=false，允许在升级挂起窗口与停止收尾期写库；
// 3. 若数据库落盘仍彻底失败，内存中绝不回滚该真实存在的计费端点，同时置账号隔离并原样返回错误供调用方兜底审计。
func (c *continuousRun) claimPostCreate(id string, x ReviewClaim) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	r := c.record(id)
	x.ResetBinding = false
	x.Resolved = false
	x.PostIntent = true
	if x.ObservedAt.IsZero() {
		x.ObservedAt = c.svc.nowUTC()
	}
	i := slices.IndexFunc(r.Claims, func(other ReviewClaim) bool {
		return sameReviewClaim(other, x) || (x.Endpoint != "" && other.Endpoint == x.Endpoint)
	})
	if i >= 0 {
		existing := r.Claims[i]
		if !existing.ObservedAt.IsZero() {
			x.ObservedAt = existing.ObservedAt
		}
		if x.Endpoint == "" {
			x.Endpoint = existing.Endpoint
		}
		if x.Name == "" {
			x.Name = existing.Name
		}
		if x.NotebookHash == "" {
			x.NotebookHash = existing.NotebookHash
		}
		if x.Operation == "" {
			x.Operation = existing.Operation
		}
		if x.Region == "" {
			x.Region = existing.Region
		}
		if x.Accelerator == "" {
			x.Accelerator = existing.Accelerator
		}
		if x.ExitID == "" {
			x.ExitID = existing.ExitID
		}
		r.Claims[i] = x
	} else {
		r.Claims = append(r.Claims, x)
	}
	r.PostCreateReview = true
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()

	if err := c.writeCheckpointSnapshot(c.ctx, cp, false); err != nil {
		// 写库失败也严禁从内存擦除真实计费端点，立即隔离账号阻止重复申请。
		c.mu.Lock()
		c.record(id).Isolated = true
		c.mu.Unlock()
		return err
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
	return nil
}

func (c *continuousRun) query(ctx context.Context, q ReviewRequest) (ReviewSnapshot, error) {
	snap, _, err := c.queryWithManualStatus(ctx, q)
	return snap, err
}

func (c *continuousRun) queryWithManualStatus(ctx context.Context, q ReviewRequest) (ReviewSnapshot, bool, error) {
	if c.provider == nil {
		if c.mode == "simulation" {
			return ReviewSnapshot{Kind: "simulation"}, false, nil
		}
		return ReviewSnapshot{}, false, errors.New("尚未挂载云端核对服务")
	}
	check, cancel := context.WithTimeout(ctx, 55*time.Second)
	defer cancel()
	snap, err := c.provider.ReviewAllocation(check, q)
	manualPending := false
	if err == nil && q.manualEndpoint != "" {
		if c.manualResolved(check, q.AccountID, q.manualEndpoint, snap) {
			// 原胜卡已由显卡池纳管，或管理员已核对并关闭提示：不再阻止该账号累积稳定读数，
			// 但严禁在首次命中时提前清空数据库中的 ManualEndpoint，必须待连续三次稳定读数完成由 closeReview 原子清除。
			if !slices.Contains(snap.Registered, q.manualEndpoint) {
				snap.Registered = append(slices.Clone(snap.Registered), q.manualEndpoint)
			}
			q.manualEndpoint = ""
		} else {
			manualPending = true
		}
	}
	if err == nil && q.manualEndpoint != "" {
		if slices.Contains(snap.Endpoints, q.manualEndpoint) {
			snap.Uncertain = true
		}
		for _, card := range snap.Owned {
			if card != nil && card.ColabEndpoint == q.manualEndpoint {
				return ReviewSnapshot{}, true, errors.New("原胜卡仍待人工核对")
			}
		}
	}
	return snap, manualPending, err
}

// manualResolved 判断转人工的原胜卡是否已有结论：显卡池已登记该端点，或管理员已在显卡池关闭对应的未定位提示。
// 通过精确解析 metadata_json 字段比对，杜绝 SQL LIKE 通配符（_ / %）造成的误核销。
func (c *continuousRun) manualResolved(ctx context.Context, accountID, endpoint string, snap ReviewSnapshot) bool {
	if slices.Contains(snap.Registered, endpoint) {
		return true
	}
	rows, err := c.svc.store.Reader().QueryContext(ctx, `SELECT u.metadata_json FROM audit_logs u
		WHERE u.action='racer.winner_unlocated' AND u.resource=?
		  AND EXISTS (SELECT 1 FROM audit_logs r WHERE r.id = 'wack-' || u.id)`, c.id)
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var metaRaw string
		if err := rows.Scan(&metaRaw); err != nil {
			continue
		}
		var meta map[string]string
		if json.Unmarshal([]byte(metaRaw), &meta) != nil {
			continue
		}
		if meta["account_id"] == accountID && meta["endpoint"] == endpoint {
			return true
		}
	}
	return false
}

func (c *continuousRun) clearManual(accountID, endpoint string) {
	c.mu.Lock()
	r := c.record(accountID)
	if r.ManualEndpoint != endpoint {
		c.mu.Unlock()
		return
	}
	r.ManualEndpoint = ""
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if err := c.flushCheckpoint(c.ctx, targetRev); err != nil {
		// 保存失败时下一次复核会再次判定，不影响安全性。
		log.Printf("[抢卡] 任务 %s 解除人工核对标记暂未保存：%s", c.id, SanitizeErrorText(err.Error(), 160))
	}
}

func matchesBaseline(s ReviewSnapshot, base *ReviewSnapshot) bool {
	if s.Uncertain || s.UsageLagged || len(s.Owned) != 0 || s.Rate < 0 || math.IsInf(s.Rate, 0) || math.IsNaN(s.Rate) {
		return false
	}
	if base == nil {
		if len(s.Endpoints) == 0 {
			return s.Rate == 0
		}
		for _, ep := range s.Endpoints {
			if ep == "" || !slices.Contains(s.Registered, ep) {
				return false
			}
		}
		return true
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
	return c.requestLocked(id)
}

func (c *continuousRun) requestLocked(id string) ReviewRequest {
	r := c.record(id)
	return ReviewRequest{manualEndpoint: r.ManualEndpoint, MeasureFirst: slices.Clone(r.Deferred), AccountID: id, Mode: c.mode, Baseline: r.Baseline, Claims: slices.Clone(r.Claims)}
}

func (c *continuousRun) expireCooldowns() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.svc.nowUTC()
	var resumed []string
	for id, rec := range c.records {
		if rec == nil || rec.Until.IsZero() || rec.Until.After(now) {
			continue
		}
		rec.Until = time.Time{}
		rec.AccessGate = ""
		if !rec.Isolated && !rec.Inventory.isolated() {
			resumed = append(resumed, id)
		}
	}
	slices.Sort(resumed)
	return resumed
}

func (c *continuousRun) delayAccount(id string, d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.svc.nowUTC()
	r := c.record(id)
	if !r.Until.After(now) {
		r.AccessGate = ""
	}
	if until := now.Add(d); until.After(r.Until) {
		r.Until = until
	}
}

func (c *continuousRun) clearChecking(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.checking, id)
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
			if changed := vacancyPrepareIdentityError(ctx, c, id, err); changed != nil {
				return changed
			}
			return colab.ErrAllocationPreflight
		}
		return fmt.Errorf("%w，申请前暂时无法核对实例与计费", colab.ErrRuntimeCleanupUnconfirmed)
	}
	// 首次观测只描述已有资源，允许非空，但不能把无法核实或用量滞后的快照并入已有基线。
	if snapshot.Uncertain || snapshot.UsageLagged || len(snapshot.Owned) > 0 || snapshot.Rate < 0 || math.IsNaN(snapshot.Rate) || math.IsInf(snapshot.Rate, 0) ||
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
	r := c.record(id)
	r.Isolated = true
	r.PostCreateReview = true
	if until.After(r.Until) {
		r.Until = until
	}
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if err := c.flushCheckpoint(c.ctx, targetRev); err != nil {
		log.Printf("[抢卡] 任务 %s 暂未能写入隔离状态，继续保留原申请线索：%s", c.id, SanitizeErrorText(err.Error(), 160))
	}
}

func (c *continuousRun) blocked(id string) bool {
	return c.blockReason(id) != ""
}

// hasOpenClaims 判断指定账号当前是否仍有未闭合的申请线索或待人工确认端点。
// 当官方命令行代理中断已连续三次核清且本轮线索已安全闭合时返回 false，
// 允许方案 B（极致提速）跳过冗余二次 94 秒隔离，直接熔断坏节点并由下轮预检兜底。
func (c *continuousRun) hasOpenClaims(id string) bool {
	if c == nil || id == "" {
		return false
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[id]
	if r == nil {
		return false
	}
	if r.ManualEndpoint != "" {
		return true
	}
	for _, claim := range r.Claims {
		if !claim.Resolved {
			return true
		}
	}
	return false
}

func (c *continuousRun) claimObservedAt(id, endpoint string) time.Time {
	if c == nil || id == "" {
		return time.Time{}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[id]
	if r == nil {
		return time.Time{}
	}
	var earliest time.Time
	for _, claim := range r.Claims {
		if claim.ObservedAt.IsZero() {
			continue
		}
		if endpoint != "" && claim.Endpoint == endpoint {
			return claim.ObservedAt
		}
		if earliest.IsZero() || claim.ObservedAt.Before(earliest) {
			earliest = claim.ObservedAt
		}
	}
	return earliest
}

func (c *continuousRun) blockReason(id string) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	r := c.records[id]
	if r == nil {
		return ""
	}
	cooling := r.Until.After(c.svc.nowUTC())
	if !r.Isolated && !cooling {
		return ""
	}
	if cooling {
		switch r.AccessGate {
		case "auth":
			return "需重新授权"
		case "billing":
			return "存在账单限制"
		}
	}
	if r.Inventory.Kind != "" {
		return r.Inventory.message()
	}
	if r.Isolated {
		return "正在核对实例与计费"
	}
	return "正在冷却"
}

func (c *continuousRun) dueAlert(key string) bool {
	c.mu.Lock()
	now := c.svc.nowUTC()
	if prev, ok := c.alerts[key]; ok && now.Sub(prev) < time.Hour {
		c.mu.Unlock()
		return false
	}
	c.alerts[key] = now
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	// 数据库不可用时仍发送第一次提醒；后续检查点会带上本次限频时间。
	if key != "db" {
		if err := c.flushCheckpoint(c.ctx, targetRev); err != nil && c.ctx.Err() == nil {
			log.Printf("[抢卡] 任务 %s 告警时间暂未保存：%s", c.id, SanitizeErrorText(err.Error(), 160))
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
	return c.waitForUpdate(delay, nil)
}

func (c *continuousRun) waitForUpdate(delay time.Duration, refreshed <-chan struct{}) bool {
	if len(c.ready) > 0 {
		return c.ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-c.ctx.Done():
		return false
	case event := <-c.events:
		c.ready = append(c.ready, event)
		return true
	case <-refreshed:
		return true
	case <-timer.C:
		return true
	}
}

// 核对与其他账号的申请独立进行。只有三个连续相符的读数才能消除未分配疑虑。
func (c *continuousRun) startReviews() {
	var toStart []ReviewRequest
	c.mu.Lock()
	now := c.svc.nowUTC()
	for id, r := range c.records {
		r.expireHardware(now)
		if isPurePreflightInventoryIsolated(r) && !c.checking[id] {
			if !r.Until.After(now) {
				r.Isolated = false
				r.Until = time.Time{}
			}
			continue
		}
		if !r.Isolated || c.checking[id] {
			continue
		}
		// 处于 401/402/429 门禁冷却期内一律严守 r.Until；无门禁时仅在存在未过期硬件故障或待复测端点允许提前拉起复核。
		if r.Until.After(now) && (r.AccessGate != "" || (len(r.Hardware) == 0 && len(r.Deferred) == 0)) {
			continue
		}
		c.checking[id] = true
		toStart = append(toStart, c.requestLocked(id))
	}
	c.mu.Unlock()
	for _, q := range toStart {
		req := q
		c.wg.Go(func() { c.review(req) })
	}
}
func (c *continuousRun) review(q ReviewRequest) {
	defer func() {
		if rec := recover(); rec != nil {
			c.clearChecking(q.AccountID)
			log.Printf("[抢卡] 任务 %s 账号 %s 后台复核发生异常已恢复：%v", c.id, q.AccountID, rec)
		}
	}()
	stable := 0
	c.mu.Lock()
	failures := c.record(q.AccountID).Inventory
	c.mu.Unlock()
	var prior ReviewSnapshot
	// 隔离时刻不算有效读数。首次在 30 秒后读，三次稳定至少跨过 90 秒。
	if !sleepWithCancel(c.ctx, 30*time.Second) {
		return
	}
	for c.ctx.Err() == nil {
		// 每轮查询云端前重新刷新最新线索、人工核对端点与基线，确保同账号迟到/补录的端点能被及时认领释放。
		latest := c.request(q.AccountID)
		if !slices.Equal(q.Claims, latest.Claims) || q.manualEndpoint != latest.manualEndpoint {
			stable = 0
		}
		q = latest
		started := time.Now()
		snap, err := c.query(c.ctx, q)
		c.mu.Lock()
		releasedAt := c.record(q.AccountID).ReleasedAt
		c.mu.Unlock()
		gate := WebAccountError(err)
		issue := inventoryIssue(inventoryError(snap, err))
		// 遇到 429/401/402 访问门禁或非库存类临时失败时保留既有持久化库存状态，避免覆写清零既有计费冲突与退避进度。
		if gate == nil && (err == nil || issue != "") {
			failures.observe(issue, releasedAt, c.svc.nowUTC())
		}
		out := reviewOutcome{id: q.AccountID, reason: "暂未取得一致的云端实例与计费记录", inventory: failures}
		delay := failures.delay() - time.Since(started)
		if gate != nil {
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
			out.usageLagged = snap.UsageLagged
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
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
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
	needSave := confirmed || len(r.Claims) != prior
	if needSave {
		if r.Isolated || r.Inventory.Kind == releaseGrace || openClaimCount(r.Claims) > 0 || strings.TrimSpace(r.ManualEndpoint) != "" {
			r.PostCreateReview = true
		} else {
			r.PostCreateReview = false
		}
	}
	if !needSave {
		c.mu.Unlock()
		return
	}
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()

	if err := c.writeCheckpointSnapshot(c.ctx, cp, false); err != nil {
		c.mu.Lock()
		c.record(id).Isolated = true
		c.mu.Unlock()
		return
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
}

// clearSettledIsolation 在已知端点双查确认释放且快照确定无计费冲突后，
// 若检查点中已无剩余未闭合线索、人工待核对端点与库存冲突，且账号确处于隔离态或待核对态（r.Isolated || wasUnconfirmed），
// 则对称清理账号隔离标记并落盘返回 true；非隔离且非待核对的普通账号返回 false，避免误发恢复事件。
func (c *continuousRun) clearSettledIsolation(id string, wasUnconfirmed bool) bool {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	r := c.records[id]
	if r == nil || openClaimCount(r.Claims) > 0 || r.ManualEndpoint != "" || r.Inventory.Kind != "" || r.Until.After(c.svc.nowUTC()) {
		c.mu.Unlock()
		return false
	}
	if !r.Isolated && !wasUnconfirmed {
		c.mu.Unlock()
		return false
	}
	if !r.Isolated {
		c.mu.Unlock()
		return true
	}
	origIsolated := r.Isolated
	origPostCreate := r.PostCreateReview
	origReleasedAt := r.ReleasedAt
	origBaseline := r.Baseline
	origMeasuring := r.Measuring
	origDeferred := r.Deferred
	origA100Wait := r.A100Wait
	r.Isolated = false
	r.PostCreateReview = false
	r.ReleasedAt = time.Time{}
	r.Baseline = nil
	r.Measuring = nil
	r.Deferred = nil
	r.A100Wait = nil
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()

	if err := c.writeCheckpointSnapshot(c.ctx, cp, false); err != nil {
		c.mu.Lock()
		cur := c.record(id)
		cur.Isolated = origIsolated
		cur.PostCreateReview = origPostCreate
		cur.ReleasedAt = origReleasedAt
		cur.Baseline = origBaseline
		cur.Measuring = origMeasuring
		cur.Deferred = origDeferred
		cur.A100Wait = origA100Wait
		c.mu.Unlock()
		return false
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
	return true
}
func (c *continuousRun) accountLabel(id string) string {
	probe, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), 3*time.Second)
	defer cancel()
	var label string
	if err := c.svc.store.Reader().QueryRowContext(probe, "SELECT alias FROM accounts WHERE id=?", id).Scan(&label); err != nil || strings.TrimSpace(label) == "" {
		return "待核对账号"
	}
	return label
}

func (c *continuousRun) pending() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.records {
		if r.Isolated {
			return true
		}
	}
	return false
}
func (c *continuousRun) limitDelay(d time.Duration) time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.svc.nowUTC()
	for _, r := range c.records {
		if delta := r.Until.Sub(now); delta > 0 && delta < d {
			d = delta
		}
	}
	return d
}
func (c *continuousRun) cooldown(id string, d time.Duration) {
	c.cooldownFor(id, d, "")
}

func (c *continuousRun) cooldownFor(id string, d time.Duration, gate string) {
	c.mu.Lock()
	r := c.record(id)
	if until := c.svc.nowUTC().Add(d); until.After(r.Until) {
		r.Until = until
		r.AccessGate = gate
	}
	c.rev++
	targetRev := c.rev
	c.mu.Unlock()
	if c.flushCheckpoint(c.ctx, targetRev) != nil {
		c.mu.Lock()
		c.record(id).Isolated = true
		c.mu.Unlock()
	}
}

func (c *continuousRun) rememberEndpoint(card *AllocateResult) error {
	if card == nil || card.AccountID == "" || (card.ColabEndpoint == "" && card.CLISessionName == "" && card.NotebookHash == "") {
		return nil
	}
	x := ReviewClaim{Kind: "legacy", PostIntent: true, Endpoint: card.ColabEndpoint, Name: card.CLISessionName, NotebookHash: card.NotebookHash, Region: card.AllocatedRegion}
	if card.PublicV1Beta {
		x.Kind = "public"
	} else if card.ManagedCLI {
		x.Kind = "cli"
	}
	if list := AcceleratorPriority([]string{card.GPUType}); len(list) > 0 {
		x.Accelerator = list[0]
	}
	if err := c.claimPostCreate(card.AccountID, x); err != nil {
		log.Printf("[抢卡] 任务 %s 账号 %s 释放未确认计费端点 %s 写入检查点失败（已保留内存线索并落盘兜底审计）：%s",
			c.id, card.AccountID, card.ColabEndpoint, SanitizeErrorText(err.Error(), 160))
		c.svc.writeUnconfirmedClaimFallbackAudit(c.id, c.mode, card.AccountID, x.Endpoint, x.Name, err)
		return err
	}
	return nil
}

// writeUnconfirmedClaimFallbackAudit 在事后登记释放未确认计费端点写任务检查点彻底失败时，
// 尝试向 audit_logs 写入可核销的兜底告警记录，避免进程崩毁后丢失云端可能仍在计费的端点线索。
func (s *Service) writeUnconfirmedClaimFallbackAudit(taskID, mode, accountID, endpoint, sessionName string, cause error) {
	if s == nil || s.store == nil || s.store.SQL == nil || taskID == "" || accountID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(s.shutdownContext()), 4*time.Second)
	defer cancel()
	now := s.nowUTC().Format(time.RFC3339Nano)
	target := endpoint
	if target == "" {
		target = sessionName
	}
	detail := fmt.Sprintf("释放未确认计费端点 %s 回写任务检查点失败（%s），请核对 Colab 会话或显卡池游离卡。", target, SanitizeErrorText(cause.Error(), 120))
	metaObj := map[string]string{
		"account_id": accountID,
		"endpoint":   endpoint,
		"mode":       mode,
		"phase":      "unconfirmed_release_checkpoint_failed",
	}
	if sessionName != "" {
		metaObj["session_name"] = sessionName
	}
	metaRaw, _ := json.Marshal(metaObj)
	_, err := s.store.SQL.ExecContext(ctx,
		`INSERT INTO audit_logs (id,actor,action,resource,status,detail,metadata_json,created_at) VALUES(?, 'system', 'racer.winner_unlocated', ?, 'warning', ?, ?, ?)`,
		"aud-"+uuid.NewString(), taskID, detail, string(metaRaw), now)
	if err != nil {
		log.Printf("[抢卡] 任务 %s 写入释放未确认端点兜底审计失败：%s", taskID, SanitizeErrorText(err.Error(), 160))
	}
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

// mergeOutcomeCardsAndBound 按账号聚合去重多批复核结果中的实例与绑定线索，
// 防止同账号先后两批结果拆分交付时前一批删线索导致后一批 bind 失败并跳过释卡。
func mergeOutcomeCardsAndBound(dst *reviewOutcome, cards []*AllocateResult, bound []ReviewClaim, uncertain bool) {
	if dst == nil {
		return
	}
	dst.uncertain = dst.uncertain || uncertain
	for _, card := range cards {
		if card == nil || card.AccountID != dst.id || card.ColabEndpoint == "" {
			continue
		}
		idx := slices.IndexFunc(dst.cards, func(existing *AllocateResult) bool {
			return existing != nil && existing.ColabEndpoint == card.ColabEndpoint
		})
		if idx >= 0 {
			dst.cards[idx] = card
		} else {
			dst.cards = append(dst.cards, card)
		}
	}
	for _, cl := range bound {
		idx := slices.IndexFunc(dst.bound, func(existing ReviewClaim) bool {
			return sameReviewClaim(existing, cl)
		})
		if idx >= 0 {
			if cl.Endpoint == "" {
				cl.Endpoint = dst.bound[idx].Endpoint
			}
			if cl.Operation == "" {
				cl.Operation = dst.bound[idx].Operation
			}
			if cl.ExitID == "" {
				cl.ExitID = dst.bound[idx].ExitID
			}
			if cl.ObservedAt.IsZero() {
				cl.ObservedAt = dst.bound[idx].ObservedAt
			}
			cl.PostIntent = cl.PostIntent || dst.bound[idx].PostIntent
			dst.bound[idx] = cl
		} else {
			dst.bound = append(dst.bound, cl)
		}
	}
}

func sortedMergedOutcomes(merged map[string]*reviewOutcome) []reviewOutcome {
	if len(merged) == 0 {
		return nil
	}
	ids := slices.Sorted(maps.Keys(merged))
	out := make([]reviewOutcome, 0, len(ids))
	for _, id := range ids {
		if item := merged[id]; item != nil && len(item.cards) > 0 {
			out = append(out, *item)
		}
	}
	return out
}

// 另一账号抢先胜出时，收齐已有的复核结果，补查同轮刚被隔离、尚未来得及启动轮询的账号。
// 每个账号只读一次并按账号聚合去重全部实例与绑定线索；对于仍持有除胜卡外未闭合线索且查询报错、为空、
// 不确定或匹配不足的隔离账号，统一列入 unresolved 返回给调用方触发告警，绝不静默吞掉；
// 第三个返回值 cleared 为在消费队列 it.clear 事件时已通过 closeReview 闭合的账号列表，供引擎核销待核对状态并补发恢复事件。
func (c *continuousRun) finishReviews(parent context.Context, winner *winnerEntry, delayedWeb map[string]bool) ([]reviewOutcome, []string, []string) {
	c.stop()
	c.wg.Wait()
	c.ctx, c.stop = context.WithCancel(parent)
	c.mu.Lock()
	clear(c.checking)
	c.mu.Unlock()
	items := c.collect()
	isWinner := func(id, endpoint string) bool {
		return winner != nil && id == winner.account.id && endpoint != "" && endpoint == winner.res.ColabEndpoint
	}
	// 已收到的结果按线索逐条比对：带卡结果只闭合与卡数相当的线索，清单稳定只闭合当时覆盖的线索。
	type collected struct {
		matched   map[string]bool
		covered   []ReviewClaim
		uncertain bool
	}
	got := map[string]*collected{}
	merged := map[string]*reviewOutcome{}
	var cleared []string
	for _, it := range items {
		g := got[it.id]
		if g == nil {
			g = &collected{matched: map[string]bool{}}
			got[it.id] = g
		}
		if len(it.cards) > 0 {
			accOut := merged[it.id]
			if accOut == nil {
				accOut = &reviewOutcome{id: it.id}
				merged[it.id] = accOut
			}
			mergeOutcomeCardsAndBound(accOut, it.cards, it.bound, it.uncertain)
			accOut.usageLagged = accOut.usageLagged || it.usageLagged
			if it.inventory.Kind != "" {
				accOut.inventory = it.inventory
			}
		}
		for _, card := range it.cards {
			if card == nil || card.AccountID != it.id || card.ColabEndpoint == "" || isWinner(it.id, card.ColabEndpoint) {
				continue
			}
			g.matched[card.ColabEndpoint] = true
		}
		if it.clear {
			// 队列中已三次稳定核清的事件必须立即通过 closeReview 闭合原线索与隔离态并落盘，
			// 避免入池回退重跑或延迟补查中断重启后残留未闭合线索；写库失败时留待后续补查或未决列表兜底。
			if c.closeReview(it) {
				g.covered = append(g.covered, it.covered...)
				if it.id != "" && !slices.Contains(cleared, it.id) {
					cleared = append(cleared, it.id)
				}
			}
		}
		g.uncertain = g.uncertain || it.uncertain || it.inventory.Kind != ""
	}
	slices.Sort(cleared)
	type pendingTarget struct {
		req            ReviewRequest
		openClaims     []ReviewClaim
		expectedClaims int
		known          map[string]bool
	}
	var targets []pendingTarget
	c.mu.Lock()
	for id, r := range c.records {
		if _, skip := delayedWeb[id]; skip {
			continue
		}
		if r == nil || isPurePreflightInventoryIsolated(r) {
			continue
		}
		hasManual := strings.TrimSpace(r.ManualEndpoint) != ""
		if !r.Isolated && !hasManual {
			continue
		}
		g := got[id]
		var openClaims []ReviewClaim
		for _, cl := range r.Claims {
			if cl.Resolved || isWinner(id, cl.Endpoint) {
				continue
			}
			if g != nil && slices.Contains(g.covered, cl) {
				continue
			}
			openClaims = append(openClaims, cl)
		}
		expected := len(openClaims)
		known := map[string]bool{}
		if g != nil {
			if !g.uncertain && expected > 0 && len(g.matched) >= expected && !hasManual {
				continue
			}
			maps.Copy(known, g.matched)
		}
		req := c.requestLocked(id)
		req.SkipMeasure = true
		req.MeasureFirst = nil
		targets = append(targets, pendingTarget{req: req, openClaims: openClaims, expectedClaims: expected, known: known})
	}
	c.mu.Unlock()

	var unresolved []string
	var mu sync.Mutex
	addUnresolved := func(id string) {
		mu.Lock()
		if !slices.Contains(unresolved, id) {
			unresolved = append(unresolved, id)
		}
		mu.Unlock()
	}
	if c.provider == nil {
		if c.mode != "simulation" {
			for _, t := range targets {
				addUnresolved(t.req.AccountID)
			}
		}
		slices.Sort(unresolved)
		return sortedMergedOutcomes(merged), unresolved, cleared
	}
	ctx, cancel := context.WithTimeout(c.svc.shutdownContext(), 55*time.Second)
	defer cancel()
	var wg sync.WaitGroup
	limit := make(chan struct{}, 4)
	for _, target := range targets {
		t := target
		wg.Go(func() {
			defer func() {
				if rec := recover(); rec != nil {
					addUnresolved(t.req.AccountID)
					log.Printf("[抢卡] 任务 %s 账号 %s 胜出收尾补查异常已恢复：%v", c.id, t.req.AccountID, rec)
				}
			}()
			select {
			case limit <- struct{}{}:
				defer func() { <-limit }()
			case <-ctx.Done():
				addUnresolved(t.req.AccountID)
				return
			}
			snap, manualPending, err := c.queryWithManualStatus(ctx, t.req)
			if err != nil {
				addUnresolved(t.req.AccountID)
				return
			}
			// 已收结果中的卡可能已被释放，与本次读数及已被显卡池同步纳管的端点合并后再与未闭合线索数比较。
			matched := maps.Clone(t.known)
			for _, card := range snap.Owned {
				if card == nil || card.AccountID != t.req.AccountID || card.ColabEndpoint == "" {
					continue
				}
				if winner != nil && card.AccountID == winner.account.id && card.ColabEndpoint == winner.res.ColabEndpoint {
					continue
				}
				matched[card.ColabEndpoint] = true
			}
			poolLookupErr := false
			for _, cl := range t.openClaims {
				if ep := strings.TrimSpace(cl.Endpoint); ep != "" && matched[ep] {
					continue
				}
				ep, pooled, pErr := c.svc.findRegisteredPoolEndpointForClaim(ctx, t.req.AccountID, c.mode, cl, snap.Registered, matched)
				if pErr != nil {
					poolLookupErr = true
					continue
				}
				if pooled && ep != "" && !isWinner(t.req.AccountID, ep) {
					matched[ep] = true
				}
			}
			invErr := inventoryError(snap, nil)
			rest := withoutCards(snap, snap.Owned)
			// 仅用非滞后语义核对扣除本任务卡后其余端点是否匹配基线，避免单纯用量延迟在首胜收尾引入误告警；
			// 滞后标记本身通过 accOut.usageLagged 透传给引擎禁止提前解除隔离。
			rest.UsageLagged = false
			extraUncertain := manualPending || poolLookupErr || snap.Uncertain || invErr != nil || !matchesBaseline(rest, t.req.Baseline)
			if len(snap.Owned) > 0 {
				mu.Lock()
				accOut := merged[t.req.AccountID]
				if accOut == nil {
					accOut = &reviewOutcome{id: t.req.AccountID}
					merged[t.req.AccountID] = accOut
				}
				mergeOutcomeCardsAndBound(accOut, snap.Owned, snap.BoundClaims, extraUncertain)
				accOut.usageLagged = accOut.usageLagged || snap.UsageLagged
				if invErr != nil && accOut.inventory.Kind == "" {
					accOut.inventory = inventoryFailures{Kind: inventoryIssue(invErr), Count: 1}
				}
				mu.Unlock()
			}
			if extraUncertain || len(matched) < t.expectedClaims {
				addUnresolved(t.req.AccountID)
			}
		})
	}
	wg.Wait()
	slices.Sort(unresolved)
	return sortedMergedOutcomes(merged), unresolved, cleared
}

// recheckDelayed 在胜卡入池后，对首胜时被中断或回执不完整的账号按原线索再读一次。
// 冷却中的账号不读，避免再次触发限流；即使查到部分实例，只要快照不确定（Uncertain）或剔除胜卡后
// 实际匹配数仍少于未闭合线索数，也必须同时把该账号列入 left 触发重要告警，防止同账号多路漏卡。
func (c *continuousRun) recheckDelayed(delayed map[string]bool, winner *winnerEntry) (found []reviewOutcome, left []string) {
	ids := slices.Sorted(maps.Keys(delayed))
	for _, id := range ids {
		c.mu.Lock()
		r := c.records[id]
		cooling := r != nil && r.Until.After(c.svc.nowUTC())
		var openClaims []ReviewClaim
		if r != nil {
			for _, cl := range r.Claims {
				if cl.Resolved {
					continue
				}
				if winner != nil && id == winner.account.id && cl.Endpoint != "" && cl.Endpoint == winner.res.ColabEndpoint {
					continue
				}
				openClaims = append(openClaims, cl)
			}
		}
		expectedClaims := len(openClaims)
		c.mu.Unlock()
		if expectedClaims == 0 {
			continue
		}
		if cooling || c.provider == nil {
			left = append(left, id)
			continue
		}
		q := c.request(id)
		q.SkipMeasure = true
		q.MeasureFirst = nil
		ctx, cancel := context.WithTimeout(c.svc.shutdownContext(), 25*time.Second)
		snap, err := c.query(ctx, q)
		if err != nil {
			cancel()
			left = append(left, id)
			continue
		}
		matched := map[string]bool{}
		for _, card := range snap.Owned {
			if card == nil || card.AccountID != id || card.ColabEndpoint == "" {
				continue
			}
			if winner != nil && card.AccountID == winner.account.id && card.ColabEndpoint == winner.res.ColabEndpoint {
				continue
			}
			matched[card.ColabEndpoint] = true
		}
		poolLookupErr := false
		for _, cl := range openClaims {
			if ep := strings.TrimSpace(cl.Endpoint); ep != "" && matched[ep] {
				continue
			}
			ep, pooled, pErr := c.svc.findRegisteredPoolEndpointForClaim(ctx, id, c.mode, cl, snap.Registered, matched)
			if pErr != nil {
				poolLookupErr = true
				continue
			}
			if pooled && ep != "" && (winner == nil || id != winner.account.id || ep != winner.res.ColabEndpoint) {
				matched[ep] = true
			}
		}
		cancel()
		if len(snap.Owned) > 0 {
			found = append(found, reviewOutcome{id: id, cards: snap.Owned, bound: snap.BoundClaims, uncertain: snap.Uncertain})
		}
		if len(matched) == 0 || poolLookupErr || snap.Uncertain || inventoryError(snap, nil) != nil || len(matched) < expectedClaims {
			left = append(left, id)
		}
	}
	return found, left
}

// settleOpenReviews 在用户停止任务时，对仍在隔离或留有未闭合线索的账号再自动核对一次。
// 先收下后台复核已排队的结果：带卡结果即使重查失败也要交给调用方释放，已三次稳定的结果直接闭合。
// 清单与费率符合申请前基线就闭合线索并返回 clean；查到本任务的实例返回 found（附未闭合线索数），
// 由调用方绑定、双查释放，并只在释放端点数覆盖全部未闭合线索且其余端点符合基线时闭合。
// 读取失败或结果不确定的账号保持原状，调用方据此保留人工核对提示。
func (c *continuousRun) settleOpenReviews() (clean []string, found []reviewOutcome) {
	if c.provider == nil {
		return nil, nil
	}
	c.stop()
	c.wg.Wait()
	c.ctx, c.stop = context.WithCancel(c.svc.shutdownContext())
	c.mu.Lock()
	clear(c.checking)
	c.mu.Unlock()
	queued := map[string]*reviewOutcome{}
	for _, it := range c.collect() {
		if len(it.cards) > 0 {
			q := queued[it.id]
			if q == nil {
				q = &reviewOutcome{id: it.id}
				queued[it.id] = q
			}
			mergeOutcomeCardsAndBound(q, it.cards, it.bound, it.uncertain)
			continue
		}
		if it.clear && c.closeReview(it) {
			clean = append(clean, it.id)
		}
	}
	c.mu.Lock()
	var ids []string
	for id, r := range c.records {
		if (r != nil && (openClaimCount(r.Claims) > 0 || r.ManualEndpoint != "" || (r.Isolated && !isPurePreflightInventoryIsolated(r)))) || queued[id] != nil {
			ids = append(ids, id)
		}
	}
	c.mu.Unlock()
	slices.Sort(ids)
	for _, id := range ids {
		q := c.request(id)
		q.SkipMeasure = true
		q.MeasureFirst = nil
		item := reviewOutcome{id: id, expected: openClaimCount(q.Claims)}
		if p := queued[id]; p != nil {
			item.cards, item.bound, item.uncertain = p.cards, p.bound, p.uncertain
		}
		ctx, cancel := context.WithTimeout(c.ctx, 25*time.Second)
		snap, manualPending, err := c.queryWithManualStatus(ctx, q)
		if err != nil {
			cancel()
			if len(item.cards) > 0 {
				item.uncertain = true
				found = append(found, item)
			}
			continue
		}
		// 统计已被显卡池同步纳管（位于 snap.Registered 或 pool_nodes 活跃行）的未闭合线索，
		// 避免混合「已入池 + 未入池」双线索账号在停机释放后仍因 item.expected 未扣减已入池项误判残留。
		usedEPs := map[string]bool{}
		for _, card := range item.cards {
			if card != nil && card.ColabEndpoint != "" {
				usedEPs[card.ColabEndpoint] = true
			}
		}
		for _, card := range snap.Owned {
			if card != nil && card.ColabEndpoint != "" {
				usedEPs[card.ColabEndpoint] = true
			}
		}
		registeredMatched := 0
		poolLookupErr := false
		for _, cl := range q.Claims {
			if cl.Resolved {
				continue
			}
			if ep := strings.TrimSpace(cl.Endpoint); ep != "" && usedEPs[ep] {
				continue
			}
			ep, pooled, pErr := c.svc.findRegisteredPoolEndpointForClaim(ctx, id, c.mode, cl, snap.Registered, usedEPs)
			if pErr != nil {
				poolLookupErr = true
				continue
			}
			if pooled && ep != "" {
				usedEPs[ep] = true
				registeredMatched++
			}
		}
		cancel()
		if registeredMatched > 0 {
			item.expected = max(0, item.expected-registeredMatched)
		}
		if len(snap.Owned) == 0 && len(item.cards) == 0 {
			if !manualPending && !poolLookupErr && matchesBaseline(snap, q.Baseline) && c.closeReview(reviewOutcome{id: id, clear: true, covered: q.Claims}) {
				clean = append(clean, id)
			}
			continue
		}
		mergeOutcomeCardsAndBound(&item, snap.Owned, snap.BoundClaims, manualPending || poolLookupErr || snap.Uncertain)
		if !matchesBaseline(withoutCards(snap, item.cards), q.Baseline) {
			item.uncertain = true
		}
		found = append(found, item)
	}
	return clean, found
}

// isPurePreflightInventoryIsolated 判断记录是否仅因申请前预检库存/用量失败被隔离（未发起过待核对创建）。
func isPurePreflightInventoryIsolated(r *reviewRecord) bool {
	if r == nil || !r.Isolated || r.PostCreateReview || r.ManualEndpoint != "" || openClaimCount(r.Claims) > 0 {
		return false
	}
	return r.Inventory.Kind != "" && r.Inventory.Kind != releaseGrace && r.Inventory.isolated()
}

// hasPostCreateIsolation 判断记录是否处于已发起创建或退卡后的未结清隔离态（含显式 PostCreateReview
// 及兼容旧检查点中仍在 3 分钟计费宽限期内的 ReleasedAt 或 releaseGrace 隔离态），
// 严格排除历史过期 ReleasedAt 粘滞与纯预检库存冷却。
func hasPostCreateIsolation(r *reviewRecord) bool {
	return hasPostCreateIsolationAt(r, time.Now().UTC())
}

func hasPostCreateIsolationAt(r *reviewRecord, now time.Time) bool {
	if r == nil || !r.Isolated || isPurePreflightInventoryIsolated(r) {
		return false
	}
	return r.PostCreateReview || r.Inventory.Kind == releaseGrace || (!r.ReleasedAt.IsZero() && now.Before(r.ReleasedAt.Add(billingSettlementDelay)))
}

// openClaimAccounts 返回仍持有未闭合创建线索、未定位胜卡人工端点或仍处创建后隔离态（非纯预检库存冷却）的账号。
// 与停止自动核对门禁及残余判定共用同一口径，覆盖代理中断、网页不完整回执、退卡后计费冲突隔离与升级恢复。
func (c *continuousRun) openClaimAccounts() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	var ids []string
	for id, r := range c.records {
		if r != nil && (openClaimCount(r.Claims) > 0 || r.ManualEndpoint != "" || (r.Isolated && !isPurePreflightInventoryIsolated(r))) {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

func openClaimCount(claims []ReviewClaim) int {
	n := 0
	for _, cl := range claims {
		if !cl.Resolved {
			n++
		}
	}
	return n
}

// withoutCards 去掉本任务已查到的实例，用于核对其余端点是否仍符合申请前基线。
func withoutCards(snap ReviewSnapshot, cards []*AllocateResult) ReviewSnapshot {
	rest := snap
	rest.Owned = nil
	rest.BoundClaims = nil
	rest.Endpoints = slices.DeleteFunc(slices.Clone(snap.Endpoints), func(ep string) bool {
		return slices.ContainsFunc(cards, func(card *AllocateResult) bool { return card != nil && card.ColabEndpoint == ep })
	})
	if len(rest.Endpoints) == 0 {
		// 剩余用量来自刚查到的实例，释放后由下一次同步核对。
		rest.Rate = 0
	}
	return rest
}

func hardwareBackoff(n int) time.Duration {
	return min(30*time.Minute, 30*time.Second<<min(6, max(0, n-1)))
}

// 只结束本次复核所看到的那一批。若有较新的回执，必须留在原记录中继续核对。
func (c *continuousRun) closeReview(item reviewOutcome) bool {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	r := c.record(item.id)
	origClaims := slices.Clone(r.Claims)
	origIsolated := r.Isolated
	origPostCreate := r.PostCreateReview
	origReleasedAt := r.ReleasedAt
	origBaseline := r.Baseline
	origManual := r.ManualEndpoint
	origInventory := r.Inventory
	origMeasuring := r.Measuring
	origDeferred := r.Deferred
	origA100Wait := r.A100Wait
	r.Claims = slices.DeleteFunc(slices.Clone(r.Claims), func(x ReviewClaim) bool {
		return slices.Contains(item.covered, x)
	})
	r.Isolated = len(r.Claims) > 0
	if !r.Isolated {
		r.PostCreateReview = false
		r.ReleasedAt = time.Time{}
		r.Baseline = nil
		r.ManualEndpoint = ""
		r.Inventory = inventoryFailures{}
		r.Measuring = nil
		r.Deferred = nil
		r.A100Wait = nil
	}
	cleared := !r.Isolated
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()

	if err := c.writeCheckpointSnapshot(c.ctx, cp, false); err != nil {
		c.mu.Lock()
		cur := c.record(item.id)
		cur.Claims = origClaims
		cur.Isolated = origIsolated
		cur.PostCreateReview = origPostCreate
		cur.ReleasedAt = origReleasedAt
		cur.Baseline = origBaseline
		cur.ManualEndpoint = origManual
		cur.Inventory = origInventory
		cur.Measuring = origMeasuring
		cur.Deferred = origDeferred
		cur.A100Wait = origA100Wait
		c.mu.Unlock()
		return false
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
	return cleared
}

// 复核与实际退卡之间账号同步可能已经纳管端点。读库失败不能视作端点空闲。
func (c *continuousRun) registered(ctx context.Context, card *AllocateResult) (bool, error) {
	probe, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
	defer cancel()
	var held bool
	err := c.svc.store.Reader().QueryRowContext(probe, `SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE account_id=? AND colab_endpoint=? AND mode=? AND source_type='colab' AND status!='stopped')`, card.AccountID, card.ColabEndpoint, c.mode).Scan(&held)
	return held, err
}
