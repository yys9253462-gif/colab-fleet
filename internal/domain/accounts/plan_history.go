package accounts

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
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
}

func (s *Service) planPostings(ctx context.Context, id string, from, to time.Time) ([]planPosting, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT created_at,cu_consumed,balance_adjustment_cu,note
 FROM ledger_records WHERE account_id=? AND mode='live' AND created_at>=? AND created_at<?
 AND (balance_adjustment_cu<>0 OR cu_consumed<>0) ORDER BY created_at DESC LIMIT 24001`,
		id, from.UTC().AddDate(0, 0, -1).Format(time.DateOnly), to.UTC().AddDate(0, 0, 2).Format(time.DateOnly))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []planPosting{}
	n := 0
	for rows.Next() {
		var stamp, note string
		var paid, adjust float64
		if err := rows.Scan(&stamp, &paid, &adjust, &note); err != nil {
			return nil, err
		}
		n++
		if n > 24000 {
			return []planPosting{{at: to, uncertain: true}}, nil
		}
		at, ok := parseISOUTC(stamp)
		if !ok || !at.After(from) || at.After(to) {
			continue
		}
		// 同步实扣只在两次证据中间出现独立扣款时使用。停机估算、冲回、
		// 原因未明的余额调整及其他账务修正均不当作实际使用量或官方过期。
		clean := adjust == 0 && paid > 0 && strings.HasPrefix(note, LiveBalanceSyncLedgerNotePrefix)
		out = append(out, planPosting{at, paid, !clean})
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func intervalCost(from, to time.Time, events []planPosting) grantInterval {
	var r grantInterval
	for _, e := range events {
		if !e.at.After(from) || e.at.After(to) {
			continue
		}
		if e.uncertain {
			r.uncertain = true
			continue
		}
		// 同一轮结算的时间可能早于写审计的时刻，留出边界，不重复加回。
		if to.Sub(e.at) > time.Minute {
			r.paid += e.paid
		}
	}
	return r
}

func (s *Service) planAudit(ctx context.Context, id string, from, to time.Time, history bool) ([]planSample, []planPosting, time.Time, error) {
	kinds := "'account.batch_add','account.batch_deleted','account.registered_email_changed','account.reauthorize'"
	if history {
		kinds += ",'account.sync_live'"
	}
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
		if !ok || at.Before(from) || at.After(to) {
			continue
		}
		switch action {
		case "account.registered_email_changed", "account.reauthorize":
			if at.After(boundary) {
				boundary = at
			}
		case "account.batch_add", "account.batch_deleted":
			markers = append(markers, planPosting{at: at, uncertain: true})
		case "account.sync_live":
			var obs struct {
				Amount      *float64 `json:"current_balance"`
				Unavailable bool     `json:"balance_unavailable"`
				Rate        float64  `json:"consumption_rate_hourly"`
				Count       int      `json:"assignments_count"`
				At          string   `json:"observed_at"`
			}
			if json.Unmarshal([]byte(body), &obs) != nil || obs.Unavailable || obs.Amount == nil || *obs.Amount < 0 {
				continue
			}
			if observed, valid := parseISOUTC(obs.At); valid && !observed.After(at) {
				at = observed
			}
			samples = append(samples, planSample{at.UTC().Truncate(time.Second), *obs.Amount, obs.Rate, obs.Count})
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
	if t, ok := parseISOUTC(c.LastBalanceAt); ok && !t.Before(latest) && t.After(from) && !t.After(now) && c.LastReportedBalance != nil && !legacy {
		samples = append(samples, planSample{t, *c.LastReportedBalance, c.LastRate, c.LastCount})
	}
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
		i++
		conflict := false
		for i < len(samples) && samples[i].at.Equal(e.at) {
			if samples[i].balance != e.balance {
				conflict = true
			}
			if samples[i].rate > e.rate {
				e = samples[i]
			}
			i++
		}
		if !e.at.After(boundary) || e.at.Before(from) {
			continue
		}
		if conflict {
			result.LastReportedBalance = nil
			result.ConflictAt = formatISOUTC(e.at)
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

func (s *Service) observeEntitlements(ctx context.Context, id string, c entitlementCache, info *colab.CCUInfo, now time.Time, probe bool) string {
	if info != nil && c.VerifyOwner {
		c.PlanHistory = 1
	}
	if info != nil && !info.BalanceUnavailable {
		read, done := context.WithTimeout(ctx, 3*time.Second)
		defer done()
		if err := s.replayPlanHistory(read, id, &c, now); err != nil {
			slog.Warn("账号套餐历史暂时不可用，将在下轮重新核对")
			c.pending.uncertain = true
		}
		if last, ok := parseISOUTC(c.LastBalanceAt); ok && c.LastReportedBalance != nil && info.CurrentBalance > *c.LastReportedBalance && now.Sub(last) <= maxGrantWindow {
			_, markers, boundary, err := s.planAudit(read, id, last, now, false)
			entries, e := s.planPostings(read, id, last, now)
			if err != nil || e != nil || boundary.After(last) {
				c.pending.uncertain = true
			} else if !c.pending.uncertain {
				c.pending = intervalCost(last, now, append(markers, entries...))
			}
		}
	}
	return c.observe(info, now, probe)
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
	_, err = s.store.SQL.ExecContext(ctx, `UPDATE accounts SET colab_entitlements=? WHERE id=? AND sync_revision=? AND sync_applied_revision=? AND colab_entitlements=? AND status='active'`, string(value), id, revision, revision, raw)
	return err
}
