// 包 proxies 的多区域多候选槽位检索与按节点懒建连拨号能力（支撑多区域抢卡备胎热切与零实例泄漏）。
package proxies

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// RegionCandidateMeta 描述某国家槽位内的单个候选代理节点轻量元数据（不提前拉起内嵌 sing-box 实例）。
type RegionCandidateMeta struct {
	NodeID      string
	NodeName    string
	Protocol    string
	RegionCode  string
	RegionLabel string
	RegionFlag  string
	LatencyMs   int
	IsDirect    bool
	SelfLoop    bool
}

// RegionSlotMeta 描述单个国家/地区槽位及其按健康度与延迟排序的多备胎候选节点列表。
type RegionSlotMeta struct {
	RegionCode  string
	RegionLabel string
	RegionFlag  string
	IsDirect    bool
	Candidates  []RegionCandidateMeta
}

// ListRegionCandidates 按请求国家列表返回每个国家下全部可用的多备胎候选元数据（纯只读不启动内核，避免零用泄漏）。
func (s *Service) ListRegionCandidates(ctx context.Context, regionCodes []string, includeDirect bool) ([]RegionSlotMeta, error) {
	wantCodes := make([]string, 0, len(regionCodes))
	wantSet := make(map[string]struct{}, len(regionCodes))
	wantDirect := includeDirect
	for _, raw := range regionCodes {
		c := strings.ToUpper(strings.TrimSpace(raw))
		if c == "" {
			continue
		}
		if c == "DIRECT" {
			// 仅当调用方显式允许直连（includeDirect=true）时才纳入直连槽位，避免 regionCodes 含 DIRECT 绕过禁直连约束（P2-019）。
			if includeDirect {
				wantDirect = true
			}
			continue
		}
		if _, dup := wantSet[c]; !dup {
			wantSet[c] = struct{}{}
			wantCodes = append(wantCodes, c)
		}
	}

	type rawCandidateRow struct {
		meta      RegionCandidateMeta
		rec       bool
		serverRaw string
	}
	var rawRows []rawCandidateRow
	// 强一致读主写库以避开主从复制延迟，同时通过 db.RunWithRetry 吸收 SQLite 写锁繁忙及 PG 死锁/序列化瞬时冲突；
	// 仅在游标内做纯内存行扫描并立即释放主写库连接，严禁在持有游标期间执行 DNS 查询；
	// 最终失败一律向上透传原始错误链（返 nil 切片），绝不吞错伪造空槽位导致上层误拆健康拨号器池。
	err := db.RunWithRetry(ctx, 5, func() error {
		rows, queryErr := s.store.SQL.QueryContext(ctx, `
			SELECT n.id, n.name, n.protocol, n.region_code, n.region_label, n.region_flag,
			       n.colab_recommended, n.latency_ms, n.server
			FROM proxy_nodes n
			LEFT JOIN proxy_subscriptions s ON n.subscription_id = s.id
			WHERE n.enabled = 1
			  AND COALESCE(s.enabled, 1) = 1
			  AND (n.last_test_ok IS NULL OR n.last_test_ok = 1)
			ORDER BY
				CASE WHEN n.last_test_ok = 1 THEN 0 ELSE 1 END ASC,
				n.colab_recommended DESC,
				COALESCE(n.latency_ms, 999999) ASC,
				n.id ASC
		`)
		if queryErr != nil {
			return queryErr
		}
		defer rows.Close()

		var localRows []rawCandidateRow
		for rows.Next() {
			var (
				c         RegionCandidateMeta
				rec       int
				lat       sql.NullInt64
				serverRaw string
			)
			if scanErr := rows.Scan(&c.NodeID, &c.NodeName, &c.Protocol, &c.RegionCode, &c.RegionLabel, &c.RegionFlag, &rec, &lat, &serverRaw); scanErr != nil {
				return scanErr
			}
			rc := strings.ToUpper(strings.TrimSpace(c.RegionCode))
			if rc == "" {
				rc = "UN"
			}
			c.RegionCode = rc
			if len(wantSet) > 0 {
				if _, ok := wantSet[rc]; !ok {
					continue
				}
			}
			if lat.Valid {
				c.LatencyMs = int(lat.Int64)
			}
			localRows = append(localRows, rawCandidateRow{
				meta:      c,
				rec:       rec == 1,
				serverRaw: serverRaw,
			})
		}
		if rowsErr := rows.Err(); rowsErr != nil {
			return rowsErr
		}
		rawRows = localRows
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("检索多区域候选代理槽位失败: %w", err)
	}

	// 数据库连接已完全释放后再单次预取宿主机公网 IP 集合并完成自环标注与按区聚合。
	det := s.detector()
	hostIPs := det.hostPublicIPSet()
	grouped := make(map[string]*RegionSlotMeta)
	recFlag := make(map[string]bool)
	for _, row := range rawRows {
		c := row.meta
		c.SelfLoop = det.isSelfLoopWithHostIPs(row.serverRaw, hostIPs)
		rc := c.RegionCode
		slot, exists := grouped[rc]
		if !exists {
			slot = &RegionSlotMeta{
				RegionCode:  rc,
				RegionLabel: c.RegionLabel,
				RegionFlag:  c.RegionFlag,
				IsDirect:    false,
				Candidates:  make([]RegionCandidateMeta, 0, 4),
			}
			grouped[rc] = slot
			recFlag[rc] = row.rec
		}
		slot.Candidates = append(slot.Candidates, c)
	}

	order := make([]string, 0, len(grouped))
	if len(wantCodes) > 0 {
		for _, c := range wantCodes {
			if _, ok := grouped[c]; ok {
				order = append(order, c)
			}
		}
	} else {
		for rc := range grouped {
			order = append(order, rc)
		}
		sort.Slice(order, func(i, j int) bool {
			ri, rj := recFlag[order[i]], recFlag[order[j]]
			if ri != rj {
				return ri
			}
			li := grouped[order[i]].Candidates[0].LatencyMs
			lj := grouped[order[j]].Candidates[0].LatencyMs
			if li == 0 {
				li = 999999
			}
			if lj == 0 {
				lj = 999999
			}
			if li != lj {
				return li < lj
			}
			return order[i] < order[j]
		})
	}

	slots := make([]RegionSlotMeta, 0, len(order)+1)
	for _, rc := range order {
		slots = append(slots, *grouped[rc])
	}
	if wantDirect {
		slots = append(slots, RegionSlotMeta{
			RegionCode:  "DIRECT",
			RegionLabel: "本机直连",
			RegionFlag:  "🏠",
			IsDirect:    true,
			Candidates: []RegionCandidateMeta{{
				NodeID:      "direct",
				NodeName:    "本机直连出口",
				Protocol:    "direct",
				RegionCode:  "DIRECT",
				RegionLabel: "本机直连",
				RegionFlag:  "🏠",
				IsDirect:    true,
			}},
		})
	}
	return slots, nil
}

// DialNodeByID 按指定代理节点编号按需懒创建单个内嵌 sing-box 拨号器，调用方务必在任务结束时调用 Close() 回收。
func (s *Service) DialNodeByID(ctx context.Context, nodeID string) (*RegionDialer, error) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return nil, ErrNoAvailableNode
	}
	if strings.EqualFold(cleanID, "direct") {
		directDialer := colab.NewServiceDialer(10 * time.Second)
		zero := 0
		return &RegionDialer{
			DialContext: directDialer,
			NodeID:      "direct",
			NodeName:    "本机直连出口",
			Protocol:    "direct",
			RegionCode:  "DIRECT",
			RegionLabel: "本机直连",
			RegionFlag:  "🏠",
			LatencyMs:   &zero,
			IsDirect:    true,
		}, nil
	}

	var (
		name, protocol, rc, rLabel, rFlag, cfgEnc string
		lat                                       sql.NullInt64
	)
	// 与 ListRegionCandidates 保持一致走主写库强一致读取，消除读写分离主从延迟导致新同步节点误报不存在，
	// 同时接入 db.RunWithRetry 防止瞬时锁忙直接中止按节点懒建连。
	err := db.RunWithRetry(ctx, 5, func() error {
		return s.store.SQL.QueryRowContext(ctx, `
			SELECT n.name, n.protocol, n.region_code, n.region_label, n.region_flag, n.config_encrypted, n.latency_ms
			FROM proxy_nodes n
			LEFT JOIN proxy_subscriptions s ON n.subscription_id = s.id
			WHERE n.id = ? AND n.enabled = 1 AND COALESCE(s.enabled, 1) = 1
		`, cleanID).Scan(&name, &protocol, &rc, &rLabel, &rFlag, &cfgEnc, &lat)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w：节点 %s 不存在或已停用", ErrNoAvailableNode, cleanID)
	}
	if err != nil {
		return nil, err
	}

	var nodeCfg proxycore.NodeConfig
	if decErr := s.vault.DecryptJSON(cfgEnc, &nodeCfg); decErr != nil {
		return nil, fmt.Errorf("%w：节点配置解密失败", ErrNoAvailableNode)
	}
	dialer, dErr := proxycore.NewDialer(ctx, nodeCfg, s.cfg.dialerOpts...)
	if dErr != nil {
		return nil, fmt.Errorf("%w：%s", ErrNoAvailableNode, proxycore.ScrubSecrets(dErr.Error(), nodeCfg))
	}
	var latPtr *int
	if lat.Valid {
		v := int(lat.Int64)
		latPtr = &v
	}
	return s.trackCurrentDialer(ctx, &RegionDialer{
		Dialer:      dialer,
		DialContext: dialer.DialContext,
		NodeID:      cleanID,
		NodeName:    name,
		Protocol:    protocol,
		RegionCode:  strings.ToUpper(strings.TrimSpace(rc)),
		RegionLabel: rLabel,
		RegionFlag:  rFlag,
		LatencyMs:   latPtr,
		IsDirect:    false,
	}, cfgEnc)
}
