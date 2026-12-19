package racer

import (
	"context"
	"encoding/json"
	"errors"
	"log"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 池对账可能比 CLI 清单慢。只有显式选中的账号才能核对占用，不能改变池或账本。
type cliVacancyCheck struct {
	svc      *Service
	provider ReviewProvider
	run      *continuousRun
	verified map[string][]poolIdentity
	failed   map[string]string
}
type poolIdentity struct{ id, endpoint, updated, owner string }

const changedOwner = "账号换绑后旧邮箱可能仍有计费实例"
const inventoryUnreadable = "官方清单或用量读取失败，请稍后重试"

var (
	// errVacancyChangedOwner 表示持卡原生 CLI 账号运行期检测到身份已换绑，需直接隔离暂停并告警。
	errVacancyChangedOwner = errors.New(changedOwner)
	// errVacancyOccupied 表示持卡原生 CLI 账号运行期云端仍存在活跃实例或消费，需冷却退避等待空置。
	errVacancyOccupied = errors.New("显卡池占用状态发生变化，暂缓本次申请")
)

func (s *Service) cliVacancyCheck(mode string, req StartRacerRequest, run *continuousRun) *cliVacancyCheck {
	provider, ok := s.allocator.(ReviewProvider)
	if !ok || mode != "live" || req.ZeroCUT4 || req.MaxAttempts != 0 || len(req.AccountIDs) == 0 {
		return nil
	}
	return &cliVacancyCheck{
		svc:      s,
		provider: provider,
		run:      run,
		verified: make(map[string][]poolIdentity),
		failed:   make(map[string]string),
	}
}
func (s *Service) warnVacancyOwner(ctx context.Context, id string) {
	detail := changedOwner + "，请使用旧账号在 Colab 管理会话中核对。"
	if s.bus != nil {
		raw, _ := json.Marshal(map[string]string{"type": "unlocated_assignment", "account_id": id, "message": detail})
		if err := s.bus.Publish(ctx, pool.TopicPoolEvents, raw); err != nil {
			log.Printf("[星穹二代] 账号 %s 换绑告警广播失败，将写入持久化审计：%s", id, SanitizeErrorText(err.Error(), 160))
		}
	}
	if s.store != nil && s.store.SQL != nil {
		writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		metaRaw, _ := json.Marshal(map[string]string{"account_id": id, "reason": "vacancy_owner_changed"})
		if _, err := s.store.SQL.ExecContext(writeCtx,
			`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
			 VALUES (?, 'system', 'racer.vacancy_owner_changed', ?, 'warning', ?, ?, ?)`,
			"aud-"+uuid.NewString()[:12], id, detail, string(metaRaw), s.nowUTC().Format(time.RFC3339Nano)); err != nil {
			log.Printf("[星穹二代] 账号 %s 换绑告警写入审计失败：%s", id, SanitizeErrorText(err.Error(), 160))
		}
	}
}

func (v *cliVacancyCheck) verify(ctx context.Context, reader taskHistoryReader, account string) (string, string) {
	// 新登记或刚收到心跳的节点可能尚未在 Google 两侧可见。
	rows, err := reader.QueryContext(ctx, `SELECT n.id,TRIM(COALESCE(n.colab_endpoint,'')),n.updated_at,n.created_at,COALESCE(n.last_heartbeat_at,''),n.account_owner_hash,a.email
 FROM pool_nodes n JOIN accounts a ON a.id=n.account_id WHERE n.account_id=? AND n.mode='live' AND n.source_type='colab' AND n.status IN ('running','warm','orphan') ORDER BY n.id`, account)
	if err != nil {
		return "", inventoryUnreadable
	}
	defer rows.Close()
	var current []poolIdentity
	now := time.Now().UTC()
	if v.svc != nil {
		now = v.svc.nowUTC()
	} else if v.run != nil && v.run.svc != nil {
		now = v.run.svc.nowUTC()
	}
	cutoffTime := now.Add(-90 * time.Second)
	cutoffISO := cutoffTime.Format(time.RFC3339)
	isRecent := func(raw string) bool {
		raw = strings.TrimSpace(raw)
		if raw == "" {
			return false
		}
		if ts, ok := core.ParseUTCTimestamp(raw); ok {
			return !ts.Before(cutoffTime)
		}
		return raw >= cutoffISO
	}
	var owner string
	for rows.Next() {
		var row poolIdentity
		var created, heartbeat, email string
		if err := rows.Scan(&row.id, &row.endpoint, &row.updated, &created, &heartbeat, &row.owner, &email); err != nil || row.endpoint == "" || strings.TrimSpace(email) == "" {
			return "", inventoryUnreadable
		}
		owner = core.HashToken(strings.ToLower(strings.TrimSpace(email)))
		if row.owner != "" && row.owner != owner {
			return "", changedOwner
		}
		if isRecent(created) || isRecent(heartbeat) {
			return "", "节点在 90 秒内刚创建或收到过心跳，请稍后再核对"
		}
		current = append(current, row)
	}
	if rows.Err() != nil || len(current) == 0 {
		return "", inventoryUnreadable
	}
	// 老版本只有原任务可能留下入池时的指纹，不能用当前登录身份倒推原归属。
	for i := range current {
		row := &current[i]
		if row.owner == "" {
			var raw string
			var cp reviewCheckpoint
			if reader.QueryRowContext(ctx, `SELECT review_json FROM racer_tasks WHERE winner_node_id=? AND winner_account_id=? AND mode='live' AND status='succeeded' ORDER BY finished_at DESC LIMIT 1`, row.id, account).Scan(&raw) != nil || json.Unmarshal([]byte(raw), &cp) != nil || cp.Accounts[account] == nil || cp.Accounts[account].Baseline == nil || cp.Accounts[account].Baseline.Owner == "" {
				return "", "旧节点缺少原账号身份依据，请先同步账号并核对官方会话"
			}
			row.owner = cp.Accounts[account].Baseline.Owner
			if row.owner != owner {
				return "", changedOwner
			}
		}
	}
	if v.run != nil {
		// 运行期统一由本轮 prepare 取云端快照，复用同一套计费隔离、告警和退避。
		v.verified[account] = current
		return owner, ""
	}
	if v.provider == nil { // 入锁与准入事务内不得调用上游，只复用锁外预检得到的精确拒绝理由或相同节点证据。
		if reason, failed := v.failed[account]; failed {
			return "", reason
		}
		if !slices.Equal(v.verified[account], current) {
			return "", "显卡池记录已变化，请重新核对"
		}
		return owner, ""
	}
	probe, cancel := context.WithTimeout(ctx, 25*time.Second)
	defer cancel()
	snap, err := v.provider.ReviewAllocation(probe, ReviewRequest{AccountID: account, Mode: "live"})
	var failReason string
	switch {
	case errors.Is(err, colab.ErrCLIIdentityMismatch) || snap.Owner != "" && snap.Owner != owner:
		failReason = changedOwner
	case errors.Is(inventoryError(snap, err), colab.ErrUnlocatedCount):
		failReason = "官方报告的实例数超过清单，请核对未定位实例"
	case errors.Is(inventoryError(snap, err), colab.ErrUnlocatedRate):
		failReason = "清单为空但仍有消费，请到 Colab 核对计费"
	case err != nil || snap.Kind != "cli" || snap.Owner == "":
		failReason = inventoryUnreadable
	case len(snap.Owned) != 0 || len(snap.Endpoints) != 0:
		failReason = "云端仍有实例，请先在显卡池或 Colab 核对"
	case snap.Rate > 0:
		failReason = "云端仍有消费，请到 Colab 核对计费"
	case snap.Uncertain || snap.Rate != 0:
		failReason = inventoryUnreadable
	}
	if failReason != "" {
		v.failed[account] = failReason
		return "", failReason
	}
	for _, row := range current {
		if !slices.Contains(snap.Registered, row.endpoint) {
			v.failed[account] = "显卡池记录已变化，请重新核对"
			return "", "显卡池记录已变化，请重新核对"
		}
	}
	v.verified[account] = current
	return owner, ""
}

// vacancyPrepareIdentityError 将运行期准备阶段收到的 CLI 身份不匹配错误转为专属换绑隔离错误，
// 并按账号级换绑告警限频向显卡池事件总线广播未定位计费实例风险提示。
func vacancyPrepareIdentityError(ctx context.Context, c *continuousRun, id string, err error) error {
	if !errors.Is(err, colab.ErrCLIIdentityMismatch) {
		return nil
	}
	if c != nil && c.svc != nil && c.dueAlert("owner:"+id) {
		c.svc.warnVacancyOwner(ctx, id)
	}
	return errVacancyChangedOwner
}

func (a candidateAccount) vacantSnapshot(b *ReviewSnapshot) bool {
	if b == nil || b.Kind != "cli" || a.vacancyOwner == "" || b.Owner != a.vacancyOwner ||
		b.Uncertain || len(b.Owned) != 0 || len(b.Endpoints) != 0 || b.Rate != 0 {
		return false
	}
	for _, row := range a.vacancyRows {
		if !slices.Contains(b.Registered, row.endpoint) {
			return false
		}
	}
	return true
}
