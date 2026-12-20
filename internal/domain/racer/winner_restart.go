// 已确认的不限轮数胜卡只恢复入池工作，不能为此重新申请一张卡。
package racer

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 只保存身份与已核实规格，连接信息及凭据由恢复时的官方清单提供。
type pendingWinner struct {
	WonAt                     time.Time
	Releasing                 bool `json:",omitempty"`
	AccountID                 string
	Claim                     ReviewClaim
	GPUType                   string
	VRAMGB, DiskGB, CUPerHour float64
}

// 在等待同轮回执前保存，避免停机时只留下「已胜出」的日志却找不到实例。
func (c *continuousRun) pinWinner(w *winnerEntry) error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	card := w.res
	rec := c.record(w.account.id)
	claim := ReviewClaim{Kind: "legacy", PostIntent: true, ObservedAt: c.svc.nowUTC(), Endpoint: card.ColabEndpoint,
		Name: card.CLISessionName, NotebookHash: card.NotebookHash, Region: card.AllocatedRegion}
	if rec.Baseline != nil && rec.Baseline.Kind != "" {
		claim.Kind = rec.Baseline.Kind
	}
	if card.PublicV1Beta {
		claim.Kind = "public"
	} else if card.ManagedCLI {
		claim.Kind = "cli"
	}
	if list := AcceleratorPriority([]string{card.GPUType}); len(list) > 0 {
		claim.Accelerator = list[0]
	}
	for _, x := range rec.Claims {
		if x.Endpoint == claim.Endpoint {
			claim = x
			break
		}
	}
	wonAt := c.svc.nowUTC()
	if c.owned != nil && !c.owned.WonAt.IsZero() {
		wonAt = c.owned.WonAt
	}
	c.owned = &pendingWinner{WonAt: wonAt, AccountID: w.account.id, Claim: claim, GPUType: card.GPUType, VRAMGB: card.VerifiedVRAMGB, DiskGB: card.DiskTotalGB, CUPerHour: card.CUPerHour}
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()

	if err := c.writeCheckpointSnapshot(c.ctx, cp, false); err != nil {
		return err
	}
	c.mu.Lock()
	if snapRev > c.flushedRev {
		c.flushedRev = snapRev
	}
	c.mu.Unlock()
	return nil
}

// 入池事务同时移除这张卡的标记，保留同轮其他仍要核对的回执与任务级全局等待计数。
func (c *continuousRun) afterWinnerCommit(delayedWeb map[string]bool) string {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.owned == nil {
		return ""
	}
	records := make(map[string]*reviewRecord, len(c.records))
	for id, r := range c.records {
		records[id] = r
		priorIsolation, delayed := delayedWeb[id]
		if id == c.owned.AccountID || delayed {
			item := *r
			if id == c.owned.AccountID {
				item.Claims = slices.DeleteFunc(slices.Clone(r.Claims), func(x ReviewClaim) bool { return x.Endpoint == c.owned.Claim.Endpoint })
			}
			if delayed {
				// 仅在胜卡事务提交时去掉补查中断带来的临时隔离，未闭合线索原样保留。
				item.Isolated = priorIsolation
			}
			records[id] = &item
		}
	}
	raw, _ := json.Marshal(reviewCheckpoint{
		Accounts:        records,
		Alerts:          c.alerts,
		VaultBlocked:    c.vaultBlocked,
		PoolRejects:     c.poolRejects,
		StaggerAccounts: c.staggerAccounts,
	})
	return string(raw)
}

// 已核实释放或三次确认消失。写入失败时继续阻止派发，重启后仍可按原端点核对。
func (c *continuousRun) clearWinner() error {
	c.saveMu.Lock()
	defer c.saveMu.Unlock()

	c.mu.Lock()
	old := c.owned
	c.owned = nil
	c.rev++
	snapRev := c.rev
	cp := c.cloneReviewCheckpointLocked()
	c.mu.Unlock()

	if err := c.writeCheckpointSnapshot(c.ctx, cp, false); err != nil {
		c.mu.Lock()
		if c.owned == nil {
			c.owned = old
		}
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

func (p *pendingWinner) card(mode string) *AllocateResult {
	return &AllocateResult{Mode: mode, AccountID: p.AccountID, ColabEndpoint: p.Claim.Endpoint,
		CLISessionName: p.Claim.Name, NotebookHash: p.Claim.NotebookHash, AllocatedRegion: p.Claim.Region,
		PublicV1Beta: p.Claim.Kind == "public", ManagedCLI: p.Claim.Kind == "cli", GPUType: p.GPUType,
		VRAMTotalGB: p.VRAMGB, VerifiedVRAMGB: p.VRAMGB, DiskTotalGB: p.DiskGB, CUPerHour: p.CUPerHour}
}

// 停止或升级只阻止新派发。已知胜卡使用独立的收尾上下文，复核只认原账号的那个端点。
// 第二个结果为 false 表示正在停机或已转交其他执行者，调用方不得代写终态。
func (c *continuousRun) recoverWinner(alert func(string, string)) (*winnerEntry, bool) {
	ctx := c.winnerContext()
	c.mu.Lock()
	p := c.owned
	c.mu.Unlock()
	if p == nil {
		return nil, false
	}
	q := c.request(p.AccountID)
	// 补登记胜卡已持久化最终规格（后续会直接覆写 GPUType/VRAMGB），无需跨洋显存探测。
	q.SkipMeasure = true
	q.MeasureFirst = nil
	// 遗留记录缺基线时只能用官方清单确认消失，不能仅凭同型号认领。
	if q.Baseline != nil && !q.Baseline.Uncertain {
		q.Claims = []ReviewClaim{p.Claim}
	} else {
		q.Claims = nil
	}
	if p.WonAt.IsZero() {
		// v2.2.42 还未记录补登记起点，为其留一次完整的复核窗口。
		c.mu.Lock()
		p.WonAt = c.svc.nowUTC()
		c.rev++
		targetRev := c.rev
		c.mu.Unlock()
		if err := c.flushCheckpoint(ctx, targetRev); err != nil {
			return nil, false
		}
	}
	winnerSince := p.WonAt
	if !p.Claim.ObservedAt.IsZero() && (winnerSince.IsZero() || p.Claim.ObservedAt.Before(winnerSince)) {
		winnerSince = p.Claim.ObservedAt
	}
	missing := 0
	started := time.Now()
	for ctx.Err() == nil {
		if c.recoveryRemaining() <= 0 {
			return nil, c.finishUnlocated("补登记已达 30 分钟上限")
		}
		_, lost, _, err := c.checkWinner(ctx)
		if lost {
			return nil, false
		}
		var alias string
		var stopped bool
		if err == nil {
			err = c.svc.store.Reader().QueryRowContext(ctx, `SELECT alias FROM accounts WHERE id=?`, p.AccountID).Scan(&alias)
			if errors.Is(err, sql.ErrNoRows) {
				return nil, c.finishUnlocated("原账号已删除")
			}
			if err == nil {
				stopped, err = hasCurrentWinnerStoppedInPool(ctx, c.svc.store.Reader(), c.mode, p.AccountID, p.Claim.Endpoint, winnerSince)
			}
			if err == nil && stopped {
				c.released(p.AccountID, p.Claim.Endpoint)
				if c.clearWinner() == nil {
					alert(p.AccountID, errWinnerStopped.Error())
					return nil, true
				}
				err = errWinnerStopped
			}
		}
		var card *AllocateResult
		var absent bool
		if err == nil {
			if c.provider == nil || c.mode == string(core.ModeSimulation) {
				card = p.card(c.mode)
			} else {
				var snap ReviewSnapshot
				probe, cancel := context.WithTimeout(ctx, c.recoveryRemaining())
				snap, err = c.query(probe, q)
				cancel()
				if errors.Is(err, colab.ErrCLIIdentityMismatch) {
					return nil, c.finishUnlocated(changedOwner)
				}
				// 桥接层在账号变化时同时返回新身份和错误，不能等待一条无法再归属的旧线索。
				if q.Baseline != nil && ((q.Baseline.Owner != "" && snap.Owner != "" && snap.Owner != q.Baseline.Owner) || (q.Baseline.Kind != "" && snap.Kind != "" && snap.Kind != q.Baseline.Kind)) {
					return nil, c.finishUnlocated("原账号身份或申请通道已变更")
				}
				if err == nil {
					visible := slices.Contains(snap.Endpoints, p.Claim.Endpoint)
					matching := slices.IndexFunc(snap.Owned, func(v *AllocateResult) bool {
						return v != nil && v.AccountID == p.AccountID && v.ColabEndpoint == p.Claim.Endpoint
					})
					// 只核对本次胜卡。其他会话或未决线索不影响这个端点的消失判定。
					absent = !visible && matching < 0
					if q.Baseline != nil && !q.Baseline.Uncertain && (q.Baseline.Owner == "" || snap.Owner == q.Baseline.Owner) && snap.Kind == q.Baseline.Kind {
						if matching >= 0 {
							item := *snap.Owned[matching]
							item.GPUType, item.VerifiedVRAMGB, item.VRAMTotalGB = p.GPUType, p.VRAMGB, p.VRAMGB
							item.DiskTotalGB, item.CUPerHour = p.DiskGB, p.CUPerHour
							if anonymousCLICard(&item) {
								// 官方 CLI 实例丢失本地会话别名后无法建隧道，严禁以空 cli_session_name 入池；
								// 必须在胜卡互斥锁保护下双查释放并清理胜卡标记，释放失败时保留标记重试。
								if relSetErr := c.setWinnerReleasing(true); relSetErr != nil {
									if errors.Is(relSetErr, context.Canceled) {
										return nil, false
									}
									if !sleepWithCancel(ctx, min(time.Second, c.recoveryRemaining())) {
										break
									}
									continue
								}
								relID := c.svc.trackActiveRelease(c.id, item.AccountID, item.ColabEndpoint, item.AllocatedRegion, true)
								ok, relErr := c.svc.releaseWithGuard(ctx, ReleaseRequest{
									Reviewed:           true,
									AccountID:          item.AccountID,
									RuntimeID:          item.RuntimeID,
									ColabEndpoint:      item.ColabEndpoint,
									EndpointURL:        item.EndpointURL,
									CLISessionName:     "",
									EnforceDoubleCheck: true,
									Mode:               c.mode,
									ManagedCLI:         true,
								})
								c.svc.untrackActiveRelease(relID)
								for {
									if clearErr := c.setWinnerReleasing(false); clearErr == nil {
										break
									} else if errors.Is(clearErr, context.Canceled) || !sleepWithCancel(ctx, time.Second) {
										return nil, false
									}
								}
								if errors.Is(relErr, ErrInPool) {
									return nil, c.finishUnlocated("胜卡恢复时官方 CLI 本地会话名已丢失且该端点已在显卡池中")
								}
								if ok && relErr == nil {
									item.Mode = c.mode
									_ = c.svc.reconcileReleasedPeer(ctx, winnerSince, &item)
									c.finishEndpoint(p.AccountID, p.Claim.Endpoint, true)
									if c.clearWinner() == nil {
										alert(p.AccountID, "恢复胜卡端点 "+p.Claim.Endpoint+" 时官方 CLI 本地会话名已丢失，已拒绝入池并完成双重核对释放。")
										return nil, true
									}
								} else if c.dueAlert("pending-winner") {
									alert(p.AccountID, "恢复胜卡端点 "+p.Claim.Endpoint+" 时官方 CLI 本地会话名已丢失，双查释放尚未确认，将继续重试核对。")
								}
							} else {
								card = &item
							}
						} else if visible && slices.Contains(snap.Registered, p.Claim.Endpoint) {
							card = p.card(c.mode)
						}
					}
				}
			}
		}
		if card != nil {
			return &winnerEntry{account: candidateAccount{id: p.AccountID, alias: alias}, res: card, rechecked: true, checkpointed: true, allocatedAt: winnerSince}, true
		}
		if absent && time.Since(started) >= 30*time.Second {
			missing++
		} else {
			missing = 0
		}
		if missing >= 3 {
			c.released(p.AccountID, p.Claim.Endpoint)
			if c.clearWinner() == nil {
				alert(p.AccountID, "原胜卡端点 "+p.Claim.Endpoint+" 连续三次未出现在官方清单，已结束本次补登记。")
				return nil, true
			}
		}
		if c.dueAlert("pending-winner") {
			alert(p.AccountID, "仍在核对已获得的胜卡端点 "+p.Claim.Endpoint+"，暂不释放或重新申请。请核对显卡池与官方会话。")
		}
		if !sleepWithCancel(ctx, min(30*time.Second, c.recoveryRemaining())) {
			break
		}
	}
	return nil, false
}

// isHistoricVerifiedStoppedRetention 判断 pool_nodes 中一条 status='stopped' 行
// 是否属于严格早于本轮分配/任务起点的 72 小时历史已确认停机留痕（可安全允许端点复用）；
// 若未确认停机（verified_stopped != 1）、缺少有效时间戳、或停机时刻不早于起点，一律保守视为本轮已被释放。
func isHistoricVerifiedStoppedRetention(verifiedStopped int, stoppedAt string, since time.Time) bool {
	if verifiedStopped != 1 || since.IsZero() {
		return false
	}
	ts, ok := core.ParseUTCTimestamp(strings.TrimSpace(stoppedAt))
	if !ok {
		return false
	}
	return ts.Before(since)
}

func hasCurrentWinnerStoppedInPool(ctx context.Context, reader taskHistoryReader, mode, accountID, endpoint string, since time.Time) (bool, error) {
	ep := strings.TrimSpace(endpoint)
	if ep == "" {
		return false, nil
	}
	rows, err := reader.QueryContext(ctx,
		`SELECT COALESCE(status,''), COALESCE(verified_stopped,0), COALESCE(stopped_at,'')
		 FROM pool_nodes
		 WHERE mode=? AND source_type='colab' AND account_id=? AND TRIM(COALESCE(colab_endpoint,''))=?`,
		mode, accountID, ep)
	if err != nil {
		return false, err
	}
	defer rows.Close()
	hasCurrentStopped := false
	for rows.Next() {
		var status string
		var verified int
		var stoppedAt string
		if err := rows.Scan(&status, &verified, &stoppedAt); err != nil {
			return false, err
		}
		if !strings.EqualFold(strings.TrimSpace(status), "stopped") {
			// 与 persistence.go 优先活跃节点口径对齐：存在任意活跃行即说明该端点仍在跑，绝不误判为已停机。
			return false, nil
		}
		if !isHistoricVerifiedStoppedRetention(verified, stoppedAt, since) {
			hasCurrentStopped = true
		}
	}
	if err := rows.Err(); err != nil {
		return false, err
	}
	return hasCurrentStopped, nil
}

// 在获得所有权的同一事务中扣除旧执行者最后活动到此次接管之间的空档。
// 优雅挂起会清空心跳，改用挂起日志。仲裁和匿名归属线索仍按真实时间过期。
func resumeRecoveryWindow(raw, beat string, logs []RacerLogEntry, now time.Time) (string, error) {
	if strings.TrimSpace(raw) == "" {
		return raw, nil
	}
	var cp reviewCheckpoint
	if err := json.Unmarshal([]byte(raw), &cp); err != nil {
		return "", errors.New("原任务核对记录不可用")
	}
	last, _ := core.ParseUTCTimestamp(beat)
	for _, e := range logs {
		for _, rawTS := range []string{e.Timestamp, e.LastTimestamp} {
			if t, ok := core.ParseUTCTimestamp(rawTS); ok && t.After(last) && !t.After(now) {
				last = t
			}
		}
	}
	// 心跳与突然退出间可能有一个心跳周期的误差。临界点重启至少留出一次完整复核和入池的预算。
	shift := func(start time.Time, limit time.Duration) time.Time {
		if start.IsZero() {
			return now
		}
		elapsed := last.Sub(start)
		if last.IsZero() {
			elapsed = now.Sub(start)
		}
		return now.Add(-min(max(elapsed, 0), limit-90*time.Second))
	}
	changed := false
	if p := cp.Owned; p != nil {
		p.WonAt = shift(p.WonAt, winnerRecoveryLimit)
		p.Releasing = false
		changed = true
	}
	for _, r := range cp.Accounts {
		if r == nil {
			continue
		}
		for ep, w := range r.A100Wait {
			w.FirstSeen = shift(w.FirstSeen, 10*time.Minute)
			r.A100Wait[ep] = w
			changed = true
		}
	}
	if !changed {
		return raw, nil
	}
	updated, err := json.Marshal(cp)
	return string(updated), err
}
