package accounts

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// 仅在历史回填和余额增加时读取区间账单。列表与详情只使用已有权益缓存。
type planSample struct {
	at            time.Time
	balance, rate float64
	count         int
}
type planPosting struct {
	at        time.Time
	paid      float64
	uncertain bool
	// 仅用于识别 v2.2.48 的延迟落账，来自带采样时间和实扣额的同步审计。
	auditEnd time.Time
	// reconcile 表示同步对账写入的「停机估算冲回」或「账号余额调整」。它们按清单返回时刻落账，
	// 可能晚于余额采样秒，但反映的是该采样本身。
	reconcile bool
	// ledger 表示该事件来自整秒精度的 ledger_records 账本表，比较采样起止边界时按整秒对齐；
	// 审计事件（如加删批）具备 9 位小数纳秒精度，直接按完整纳秒比较。
	ledger bool
}

func (s *Service) planPostings(ctx context.Context, id string, from, to time.Time) ([]planPosting, error) {
	fromSec := from.UTC().Truncate(time.Second)
	toSec := to.UTC().Truncate(time.Second)
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT created_at,cu_consumed,balance_adjustment_cu,note
 FROM ledger_records WHERE account_id=? AND mode='live' AND created_at>=? AND created_at<?
 AND (balance_adjustment_cu<>0 OR cu_consumed<>0) ORDER BY created_at DESC`,
		id, from.UTC().AddDate(0, 0, -1).Format(time.DateOnly), to.UTC().AddDate(0, 0, 2).Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []planPosting{}
	for rows.Next() {
		var stamp, note string
		var paid, adjust float64
		if err := rows.Scan(&stamp, &paid, &adjust, &note); err != nil {
			return nil, err
		}
		at, ok := parseISOUTC(stamp)
		if !ok || !at.After(fromSec) || at.After(toSec) {
			continue
		}
		// 同步实扣只在两次证据中间出现独立扣款时使用。停机估算、冲回、
		// 原因未明的余额调整及其他账务修正均不当作实际使用量或官方过期。
		clean := adjust == 0 && paid > 0 && strings.HasPrefix(note, LiveBalanceSyncLedgerNotePrefix)
		reconcile := adjust != 0 || strings.HasPrefix(note, settlementOffsetNotePrefix)
		out = append(out, planPosting{at: at, paid: paid, uncertain: !clean, reconcile: reconcile, ledger: true})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// 旧版对账单独记录了采样时刻、同步完成时刻和该次实扣总额。仅当两者之间
// 恰好有同一结算时刻、合计金额完全相符的实扣，才将其归回这一采样，不按秒数猜测。
func previousDebit(from time.Time, events []planPosting) time.Time {
	fromSec := from.UTC().Truncate(time.Second)
	for _, audit := range events {
		if audit.auditEnd.IsZero() || !audit.at.Equal(from) {
			continue
		}
		var at time.Time
		var amount float64
		for _, post := range events {
			if !post.auditEnd.IsZero() || !post.ledger || post.reconcile || !post.at.After(fromSec) || post.at.After(audit.auditEnd) {
				continue
			}
			if post.uncertain || (!at.IsZero() && !post.at.Equal(at)) {
				return time.Time{}
			}
			at = post.at
			amount += post.paid
		}
		if round4(amount) == round4(audit.paid) {
			return at
		}
	}
	return time.Time{}
}

func intervalCost(from, to time.Time, events []planPosting) grantInterval {
	fromSec := from.UTC().Truncate(time.Second)
	toSec := to.UTC().Truncate(time.Second)
	previous := previousDebit(from, events)
	// 起点采样所属那次同步的完成时刻。其间落账的冲回与调整归回起点采样。
	var sameSync time.Time
	for _, audit := range events {
		if !audit.auditEnd.IsZero() && audit.at.Equal(from) && audit.auditEnd.After(sameSync) {
			sameSync = audit.auditEnd
		}
	}
	var r grantInterval
	for _, e := range events {
		if !e.auditEnd.IsZero() {
			continue
		}
		if e.ledger {
			if !e.at.After(fromSec) || e.at.After(toSec) {
				continue
			}
			if e.reconcile && !e.at.After(sameSync) {
				continue
			}
			if e.uncertain {
				r.uncertain = true
				continue
			}
			// 两端的同步实扣已反映在对应余额中，仅累加中间的独立实扣。
			if e.at.Before(toSec) && !e.at.Equal(previous) {
				r.paid += e.paid
			}
			continue
		}
		// 审计类干扰事件（手工加删批）具备完整纳秒精度，按纳秒严格判定先后。
		if !e.at.After(from) || e.at.After(to) {
			continue
		}
		if e.uncertain {
			r.uncertain = true
		}
	}
	return r
}

func (s *Service) planAudit(ctx context.Context, id string, from, to time.Time, history bool) ([]planSample, []planPosting, time.Time, error) {
	kinds := "'account.batch_add','account.batch_deleted','account.batch_expiry_confirmed','account.registered_email_changed','account.reauthorize'"
	// 实时查询同样需要上期的同步回执，以便跨版本核对最后一笔旧流水。
	kinds += ",'account.sync_live'"
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT action,created_at,metadata_json FROM audit_logs
 WHERE resource=? AND status='ok' AND action IN (`+kinds+`) AND created_at>=? AND created_at<?
 ORDER BY created_at DESC LIMIT 280000`, id, from.UTC().AddDate(0, 0, -1).Format(time.DateOnly), to.UTC().AddDate(0, 0, 2).Format(time.DateOnly))
	if err != nil {
		return nil, nil, time.Time{}, err
	}
	defer rows.Close()
	var samples []planSample
	var markers []planPosting
	var boundary time.Time
	for rows.Next() {
		var action, stamp, body string
		if err := rows.Scan(&action, &stamp, &body); err != nil {
			return nil, nil, time.Time{}, err
		}
		at, ok := parseISOUTC(stamp)
		if !ok || at.Before(from) {
			continue
		}
		if action != "account.sync_live" && at.After(to) {
			continue
		}
		switch action {
		case "account.registered_email_changed", "account.reauthorize":
			if at.After(boundary) {
				boundary = at
			}
		case "account.batch_add", "account.batch_deleted", "account.batch_expiry_confirmed":
			markers = append(markers, planPosting{at: at, uncertain: true})
		case "account.sync_live":
			var obs struct {
				Amount      *float64 `json:"current_balance"`
				Unavailable bool     `json:"balance_unavailable"`
				Rate        float64  `json:"consumption_rate_hourly"`
				Count       int      `json:"assignments_count"`
				At          string   `json:"observed_at"`
				Paid        float64  `json:"logged_cu_consumed"`
			}
			if json.Unmarshal([]byte(body), &obs) != nil || obs.Unavailable || obs.Amount == nil || *obs.Amount < 0 {
				continue
			}
			sampleAt := at
			if observed, valid := parseISOUTC(obs.At); valid && !observed.After(at) {
				if observed.Before(from) || observed.After(to) {
					continue
				}
				// 无论本次是否实扣都记录同步边界，供 intervalCost 识别同轮冲回与调整。
				if observed.Before(at) && (history || observed.Equal(from)) {
					markers = append(markers, planPosting{at: observed, paid: obs.Paid, auditEnd: at})
				}
				sampleAt = observed
			} else if at.After(to) {
				continue
			}
			if history {
				samples = append(samples, planSample{sampleAt.UTC(), *obs.Amount, obs.Rate, obs.Count})
			}
		}
	}
	return samples, markers, boundary, rows.Err()
}

// 仅回看最近六个周期。既有缓存中的闲置采样不在常规同步审计内，按时间顺序合并最后一次读数。
func (s *Service) replayPlanHistory(ctx context.Context, id string, c *entitlementCache, now time.Time) error {
	if c.PlanHistory != 0 {
		return nil
	}
	if c.VerifyOwner {
		c.PlanHistory = 1
		return nil
	}
	from := now.UTC().AddDate(0, 0, -190)
	samples, events, boundary, err := s.planAudit(ctx, id, from, now, true)
	if err != nil {
		return err
	}
	slices.SortFunc(samples, func(a, b planSample) int { return a.at.Compare(b.at) })
	latest := boundary
	if len(samples) > 0 && samples[len(samples)-1].at.After(latest) {
		latest = samples[len(samples)-1].at
	}
	old, valid := parseISOUTC(c.IncreaseAt)
	legacy := valid && old.After(latest) && recentObservation(c.IncreaseAt, now, 35*24*time.Hour) && grantPlan(c.IncreaseCU) != ""
	if t, ok := parseISOUTC(c.LastBalanceAt); ok && t.After(boundary) && t.After(from) && !t.After(now) && c.LastReportedBalance != nil && !legacy {
		// 上次历史回放超时时，新审计可能已经晚于缓存中的闲置采样。
		samples = append(samples, planSample{t, *c.LastReportedBalance, c.LastRate, c.LastCount})
		slices.SortFunc(samples, func(a, b planSample) int { return a.at.Compare(b.at) })
	}
	// 先剥离换绑/重授权边界之前（含同纳秒）与窗口之外的样本，既不占 24 窗口额度，
	// 也避免同秒内先旧号采样、后重授权、再新号采样被误判为同秒冲突。
	filtered := samples[:0]
	for _, sample := range samples {
		if !sample.at.After(boundary) || sample.at.Before(from) {
			continue
		}
		filtered = append(filtered, sample)
	}
	samples = filtered
	// 仅读取有正向变动的窗口。即使频繁调整余额，单账号回放也至多查最近 24 个窗口。
	begin := 0
	for i, n := len(samples)-1, 0; i > 0; i-- {
		if samples[i].balance > samples[i-1].balance {
			n++
		}
		if n > 24 {
			begin = i
			break
		}
	}
	samples = samples[begin:]
	var result entitlementCache
	for i := 0; i < len(samples); {
		e := samples[i]
		eSec := e.at.UTC().Truncate(time.Second)
		i++
		conflict := false
		for i < len(samples) && samples[i].at.UTC().Truncate(time.Second).Equal(eSec) {
			if samples[i].balance != e.balance {
				conflict = true
			}
			latestAt := e.at
			if samples[i].at.After(latestAt) {
				latestAt = samples[i].at
			}
			if samples[i].rate > e.rate {
				e = samples[i]
			}
			e.at = latestAt
			i++
		}
		if conflict {
			result.LastReportedBalance = nil
			result.LastBalanceAt = formatSampleUTC(e.at)
			result.ConflictAt = formatISOUTC(eSec)
			continue
		}
		if last := result.LastReportedBalance; last != nil && e.balance > *last {
			prev, _ := parseISOUTC(result.LastBalanceAt)
			if e.at.Sub(prev) <= maxGrantWindow {
				charges, err := s.planPostings(ctx, id, prev, e.at)
				if err != nil {
					return err
				}
				result.pending = intervalCost(prev, e.at, append(charges, events...))
			}
		}
		result.observeBalance(&colab.CCUInfo{CurrentBalance: e.balance, ConsumptionRateHourly: e.rate, AssignmentsCount: e.count}, e.at)
	}
	// 闲置权益补查未写入普通同步审计。仅接续换绑后仍有依据的最后一次实测增额，
	// 不能用旧版的近似天数伪造第二笔，也不跨越无法核对的调整。
	if legacy {
		if t, ok := parseISOUTC(c.LastBalanceAt); ok && !t.Before(old) && !t.After(now) && c.LastReportedBalance != nil {
			prev := old.Add(-maxGrantWindow)
			if latest.After(prev) {
				prev = latest
			}
			charges, err := s.planPostings(ctx, id, prev, old)
			if err != nil {
				return err
			}
			cost := intervalCost(prev, old, append(charges, events...))
			if !cost.uncertain && cost.paid == 0 {
				result.recordGrant(PlanEvidence{ObservedAt: c.IncreaseAt, NetCU: c.IncreaseCU, EstimatedCU: c.IncreaseCU})
			} else {
				result.ConflictAt = c.IncreaseAt
			}
			result.LastReportedBalance, result.LastBalanceAt = c.LastReportedBalance, c.LastBalanceAt
		}
	}
	c.LastReportedBalance, c.LastBalanceAt = result.LastReportedBalance, result.LastBalanceAt
	c.LastRate, c.LastCount = result.LastRate, result.LastCount
	c.RecentGrants, c.ConflictAt = result.RecentGrants, result.ConflictAt
	c.IncreaseAt, c.IncreaseCU, c.IntervalDays = "", 0, 0
	c.PlanHistory = 1
	return nil
}

// 暂存无法核对的那次余额读数。下一次同步可能已经继续扣费，不能把两段
// 用量并成一次估算。连续失败也按采样顺序重试，不保存原始响应。
type deferredBalance struct {
	At      string  `json:"at"`
	Balance float64 `json:"balance"`
	Rate    float64 `json:"rate"`
	Count   int     `json:"count"`
}

func (s *Service) readPlanInterval(ctx context.Context, id string, c *entitlementCache, amount float64, now time.Time) error {
	last, ok := parseISOUTC(c.LastBalanceAt)
	if !ok || c.LastReportedBalance == nil || amount <= *c.LastReportedBalance || !now.After(last) || now.Sub(last) > maxGrantWindow {
		return nil
	}
	_, markers, boundary, err := s.planAudit(ctx, id, last, now, false)
	if err != nil {
		return err
	}
	if boundary.After(last) {
		c.pending.uncertain = true
		return nil
	}
	entries, err := s.planPostings(ctx, id, last, now)
	if err != nil {
		return err
	}
	c.pending = intervalCost(last, now, append(markers, entries...))
	return nil
}

func (s *Service) observeEntitlements(ctx context.Context, id string, c entitlementCache, info *colab.CCUInfo, now time.Time, probe bool) string {
	return s.observeEntitlementsWithQuotaProject(ctx, id, c, info, now, probe, "")
}

func (s *Service) observeEntitlementsWithQuotaProject(ctx context.Context, id string, c entitlementCache, info *colab.CCUInfo, now time.Time, probe bool, quotaProject string) string {
	if info != nil && c.VerifyOwner {
		c.PlanHistory = 1
		c.DeferredBalance = nil
	}
	if info == nil || info.BalanceUnavailable {
		return c.observeWithQuotaProject(info, now, probe, quotaProject)
	}
	deferReading := func() string {
		// 连续异常也不能跨过中间读数合并增额。极端情况下只保留最近 64 条，
		// 用第一条重新建立基线，不对已缺失的区间作推测。
		if len(c.DeferredBalance) >= 64 {
			c.LastReportedBalance = nil
			c.DeferredBalance = c.DeferredBalance[len(c.DeferredBalance)-63:]
		}
		c.DeferredBalance = append(c.DeferredBalance, deferredBalance{formatSampleUTC(now), info.CurrentBalance, info.ConsumptionRateHourly, info.AssignmentsCount})
		// 硬件清单和订阅照常更新，实际余额、对账仍由原同步路径处理。
		onlyRights := *info
		onlyRights.BalanceUnavailable = true
		slog.Warn("套餐证据暂时无法读取，保留原余额采样并在下次同步重试")
		return c.observeWithQuotaProject(&onlyRights, now, probe, quotaProject)
	}
	if c.PlanHistory == 0 {
		read, done := context.WithTimeout(ctx, 3*time.Second)
		err := s.replayPlanHistory(read, id, &c, now)
		done()
		if err != nil {
			return deferReading()
		}
	}
	// 本轮区间补算共享一个预算，避免连续失败后长时间占用账号锁。
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	for len(c.DeferredBalance) > 0 {
		retry := c.DeferredBalance[0]
		at, valid := parseISOUTC(retry.At)
		last, _ := parseISOUTC(c.LastBalanceAt)
		// 历史回放可能已经从同步审计中补齐该笔，不重复追加。
		if valid && at.After(last) && !at.After(now) {
			if err := s.readPlanInterval(ctx, id, &c, retry.Balance, at); err != nil {
				return deferReading()
			}
			c.observeBalance(&colab.CCUInfo{CurrentBalance: retry.Balance, ConsumptionRateHourly: retry.Rate, AssignmentsCount: retry.Count}, at)
		}
		c.DeferredBalance = c.DeferredBalance[1:]
	}
	if err := s.readPlanInterval(ctx, id, &c, info.CurrentBalance, now); err != nil {
		return deferReading()
	}
	return c.observeWithQuotaProject(info, now, probe, quotaProject)
}

// 即使已有硬件快照尚未到刷新时间，升级后也对旧账号回填一次。仅改权益缓存，
// 不写余额、批次、审计或历史流水，遇到并发换绑、同步或其他副本写入则放弃本次回填。
func (s *Service) backfillPlans(ctx context.Context) error {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id,sync_revision,colab_entitlements FROM accounts
 WHERE role IN ('compute','hybrid') AND status='active' AND sync_revision=sync_applied_revision
 AND colab_entitlements NOT LIKE '%"verify_owner":true%'
 AND colab_entitlements NOT LIKE '%"plan_history_version":1%'
 AND (colab_entitlements<>'{}' OR EXISTS(SELECT 1 FROM audit_logs l WHERE l.resource=accounts.id AND l.action='account.sync_live' AND l.status='ok'))
 ORDER BY id LIMIT 64`)
	if err != nil {
		return err
	}
	type prior struct {
		id       string
		revision int64
		raw      string
	}
	var work []prior
	for rows.Next() {
		var p prior
		if err = rows.Scan(&p.id, &p.revision, &p.raw); err != nil {
			rows.Close()
			return err
		}
		work = append(work, p)
	}
	rows.Close()
	if err = rows.Err(); err != nil {
		return err
	}
	var problems error
	for _, p := range work {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		next, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := s.backfillOne(next, p.id, p.revision, p.raw)
		cancel()
		problems = errors.Join(problems, err)
	}
	return problems
}

func (s *Service) backfillOne(ctx context.Context, id string, revision int64, raw string) error {
	c := decodeEntitlements(raw)
	if c.VerifyOwner || c.PlanHistory != 0 {
		return nil
	}
	unlock, err := s.lockAccountSync(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	if err = s.replayPlanHistory(ctx, id, &c, s.now()); err != nil {
		return err
	}
	value, err := json.Marshal(c)
	if err != nil {
		return err
	}
	return db.RunWithRetry(ctx, 3, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		var curRaw, curStatus string
		var curRev, curApplied int64
		q := `SELECT colab_entitlements, sync_revision, sync_applied_revision, status FROM accounts WHERE id=?`
		if s.store.Dialect == db.DialectPostgres {
			q += ` FOR UPDATE`
		}
		if err := tx.QueryRowContext(ctx, q, id).Scan(&curRaw, &curRev, &curApplied, &curStatus); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if curStatus != "active" || curRev != revision || curApplied != revision {
			return nil
		}
		merged, ok := mergeObservedEntitlements(raw, curRaw, string(value), false)
		if !ok {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE accounts SET colab_entitlements=? WHERE id=? AND sync_revision=? AND sync_applied_revision=? AND colab_entitlements=? AND status='active'`, merged, id, revision, revision, curRaw); err != nil {
			return err
		}
		return tx.Commit()
	})
}
