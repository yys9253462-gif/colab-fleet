// 包 proxies 的区域优选拨号器调度与内部仓储查询辅助（供抢卡引擎与测活共用）。
package proxies

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

// RegionDialer 封装按区域选中的出口拨号能力，可直接将 DialContext 注入 http.Transport。
type RegionDialer struct {
	Dialer      *proxycore.Dialer
	DialContext func(ctx context.Context, network, addr string) (net.Conn, error)
	NodeID      string
	NodeName    string
	Protocol    string
	RegionCode  string
	RegionLabel string
	RegionFlag  string
	LatencyMs   *int
	IsDirect    bool
	// Generation 记录本拨号器登记时对应的节点失效代数，供上层对比 Service.DialerGeneration 识别过期句柄。
	Generation uint64

	onClose   func()
	closeOnce sync.Once
}

// IsClosed 返回底层代理拨号器是否已关闭；本机直连拨号器恒返回 false。
func (r *RegionDialer) IsClosed() bool {
	if r == nil {
		return true
	}
	if r.IsDirect {
		return false
	}
	return r.Dialer == nil || r.Dialer.IsClosed()
}

// Close 幂等释放底层原生内嵌代理实例；本机直连时为空操作。
func (r *RegionDialer) Close() error {
	if r == nil || r.Dialer == nil {
		return nil
	}
	r.closeOnce.Do(func() {
		if r.onClose != nil {
			r.onClose()
		}
	})
	return r.Dialer.Close()
}

// PickRegionDialer 按指定国家/地区代码挑选最优可用代理节点并构造原生拨号器，供抢卡引擎直接调用。
// 传入 "DIRECT" 时返回本机直连拨号器；传入空字符串时优先从 Colab 推荐地区挑选最优节点。
func (s *Service) PickRegionDialer(ctx context.Context, regionCode string) (*RegionDialer, error) {
	rc := strings.ToUpper(strings.TrimSpace(regionCode))
	if rc == "DIRECT" {
		// 与 DialNodeByID 对齐，使用受云元数据与重绑定防线保护的安全直连拨号器。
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

	where := `n.enabled = 1 AND COALESCE(s.enabled, 1) = 1 AND (n.last_test_ok IS NULL OR n.last_test_ok = 1)`
	args := []any{}
	if rc != "" {
		where += ` AND UPPER(n.region_code) = ?`
		args = append(args, rc)
	}

	query := fmt.Sprintf(`
		SELECT n.id, n.name, n.protocol, n.region_code, n.region_label, n.region_flag,
		       n.config_encrypted, n.latency_ms
		FROM proxy_nodes n
		LEFT JOIN proxy_subscriptions s ON n.subscription_id = s.id
		WHERE %s
		ORDER BY
			n.colab_recommended DESC,
			CASE WHEN n.last_test_ok = 1 THEN 0 ELSE 1 END ASC,
			COALESCE(n.latency_ms, 999999) ASC,
			n.id ASC
	`, where)

	// 走主写库强一致选节点，消除主从延迟导致选出刚停用或漏选刚同步节点。
	rows, err := s.store.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("检索区域可用代理节点失败: %w", err)
	}
	defer rows.Close()

	type candidate struct {
		id, name, protocol, regionCode, regionLabel, regionFlag, cfgEnc string
		latency                                                         sql.NullInt64
	}
	var cands []candidate
	for rows.Next() {
		var c candidate
		if scanErr := rows.Scan(&c.id, &c.name, &c.protocol, &c.regionCode, &c.regionLabel, &c.regionFlag, &c.cfgEnc, &c.latency); scanErr != nil {
			return nil, scanErr
		}
		cands = append(cands, c)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(cands) == 0 {
		if rc != "" {
			return nil, fmt.Errorf("%w（地区：%s）", ErrNoAvailableNode, rc)
		}
		return nil, ErrNoAvailableNode
	}

	const singleCandidateInitTimeout = 5 * time.Second
	var (
		lastErr error
		lastCfg proxycore.NodeConfig
	)
	for _, c := range cands {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		var nodeCfg proxycore.NodeConfig
		if decErr := s.vault.DecryptJSON(c.cfgEnc, &nodeCfg); decErr != nil {
			lastErr = errors.New("节点配置解密失败")
			lastCfg = proxycore.NodeConfig{}
			continue
		}
		initCtx, cancelInit := context.WithTimeout(ctx, singleCandidateInitTimeout)
		dialer, dErr := proxycore.NewDialer(initCtx, nodeCfg, s.cfg.dialerOpts...)
		cancelInit()
		if dErr != nil {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			lastErr = dErr
			lastCfg = nodeCfg
			continue
		}
		var latPtr *int
		if c.latency.Valid {
			v := int(c.latency.Int64)
			latPtr = &v
		}
		rd, err := s.trackCurrentDialer(ctx, &RegionDialer{
			Dialer:      dialer,
			DialContext: dialer.DialContext,
			NodeID:      c.id,
			NodeName:    c.name,
			Protocol:    c.protocol,
			RegionCode:  strings.ToUpper(strings.TrimSpace(c.regionCode)),
			RegionLabel: c.regionLabel,
			RegionFlag:  c.regionFlag,
			LatencyMs:   latPtr,
			IsDirect:    false,
		}, c.cfgEnc)
		if err == nil {
			return rd, nil
		}
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		lastErr = err
		lastCfg = nodeCfg
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	if lastErr != nil {
		return nil, fmt.Errorf("%w：%s", ErrNoAvailableNode, proxycore.ScrubSecrets(lastErr.Error(), lastCfg))
	}
	return nil, ErrNoAvailableNode
}

// ---------- 内部仓储与测活辅助 ----------

type subStat struct {
	nodes   int
	regions map[string]struct{}
	healthy int
}

func addNodeStat(stats map[string]*subStat, subID, region string, healthy bool) {
	st := stats[subID]
	if st == nil {
		st = &subStat{regions: make(map[string]struct{})}
		stats[subID] = st
	}
	st.nodes++
	st.regions[region] = struct{}{}
	if healthy {
		st.healthy++
	}
}

type probeTarget struct {
	id         string
	name       string
	protocol   string
	regionCode string
	cfgEnc     string
}

type singleProbeOutcome struct {
	item            NodeProbeItem
	disableNode     bool
	cancelled       bool
	sanitizedErrMsg string
	cfgEnc          string
	startedAt       string
	probeEpoch      uint64
}

func (s *Service) probeSingleNode(ctx context.Context, target probeTarget, timeout time.Duration) singleProbeOutcome {
	var res singleProbeOutcome
	res.item = NodeProbeItem{
		NodeID:     target.id,
		NodeName:   target.name,
		RegionCode: target.regionCode,
	}

	var nodeCfg proxycore.NodeConfig
	if err := s.vault.DecryptJSON(target.cfgEnc, &nodeCfg); err != nil {
		msg := "节点配置解密失败，请重新同步或删除该节点"
		res.item.Error = &msg
		res.sanitizedErrMsg = msg
		return res
	}
	if strings.EqualFold(nodeCfg.Protocol, "vless") && proxycore.IsUnsupportedVLESSEncryption(nodeCfg.Encryption) {
		msg := proxycore.ErrUnsupportedVLESSEncryption.Error() + "，已自动停用"
		res.item.Error = &msg
		res.sanitizedErrMsg = msg
		res.disableNode = true
		return res
	}

	// 将拨号器初始化（含 DNS SSRF 复核）与 HTTP 探活整体约束在单节点 timeout 预算内，严防拨号卡死拖垮批量测活。
	probeCtx, cancelProbe := context.WithTimeout(ctx, timeout)
	defer cancelProbe()

	dialer, err := proxycore.NewDialer(probeCtx, nodeCfg, s.cfg.dialerOpts...)
	if err != nil {
		if ctx.Err() != nil {
			msg := "测活任务已取消"
			res.item.Error = &msg
			res.sanitizedErrMsg = msg
			res.cancelled = true
			return res
		}
		msg := formatProxyProbeErrorCN(proxycore.ScrubSecrets(err.Error(), nodeCfg))
		res.item.Error = &msg
		res.sanitizedErrMsg = msg
		return res
	}
	defer func() { _ = dialer.Close() }()

	latMs, statusCode, location, probeErr := dialer.ProbeHTTPWithLocation(probeCtx, s.cfg.testTargetURL, timeout)
	if probeErr != nil {
		if ctx.Err() != nil {
			msg := "测活任务已取消"
			res.item.Error = &msg
			res.sanitizedErrMsg = msg
			res.cancelled = true
			return res
		}
		msg := formatProxyProbeErrorCN(proxycore.ScrubSecrets(probeErr.Error(), nodeCfg))
		res.item.Error = &msg
		res.sanitizedErrMsg = msg
		return res
	}
	res.item.LatencyMs = &latMs
	switch statusCode {
	case 200, 204, 304:
		res.item.OK = true
		return res
	case 301, 302, 307, 308:
		if reason := validateProbeRedirect(s.cfg.testTargetURL, location, statusCode); reason != "" {
			res.item.Error = &reason
			res.sanitizedErrMsg = reason
			return res
		}
		res.item.OK = true
		return res
	case 403:
		msg := "目标出口访问目标服务被地区受限拒绝（HTTP 403）"
		res.item.Error = &msg
		res.sanitizedErrMsg = msg
		return res
	default:
		msg := fmt.Sprintf("探测连通性返回异常状态码 HTTP %d", statusCode)
		res.item.Error = &msg
		res.sanitizedErrMsg = msg
		return res
	}
}

// validateProbeRedirect 审查测活 301/302/307/308 重定向目标：
// 拦截谷歌 /sorry 人机风控页与将谷歌目标劫持至非谷歌站点的中间人跳转，放行正常同源或受信任谷歌子域重定向。
func validateProbeRedirect(targetURL, location string, statusCode int) string {
	loc := strings.TrimSpace(location)
	if loc == "" {
		return ""
	}
	baseURL, baseErr := url.Parse(strings.TrimSpace(targetURL))
	locURL, locErr := url.Parse(loc)
	if locErr != nil {
		return fmt.Sprintf("探测重定向地址格式异常（HTTP %d）", statusCode)
	}
	resolved := locURL
	if baseErr == nil && baseURL != nil {
		resolved = baseURL.ResolveReference(locURL)
	}
	lowerPath := strings.ToLower(resolved.Path)
	if strings.HasPrefix(lowerPath, "/sorry") || strings.Contains(lowerPath, "/sorry/") {
		return fmt.Sprintf("目标出口触发谷歌人机风控拦截（HTTP %d 跳转 /sorry）", statusCode)
	}
	if baseErr == nil && baseURL != nil && isGoogleProbeHost(baseURL.Hostname()) {
		destHost := resolved.Hostname()
		if destHost != "" && !isGoogleProbeHost(destHost) {
			return fmt.Sprintf("探测请求被重定向至非谷歌目标站点（HTTP %d 疑似劫持或登录拦截）", statusCode)
		}
	}
	return ""
}

func isGoogleProbeHost(host string) bool {
	clean := strings.TrimRight(strings.ToLower(strings.Trim(strings.TrimSpace(host), "[]")), ".")
	for _, suf := range []string{"google.com", "googleapis.com", "googleusercontent.com", "gstatic.com", "colab.dev", "google.dev"} {
		if clean == suf || strings.HasSuffix(clean, "."+suf) {
			return true
		}
	}
	return false
}

func (s *Service) loadProbeTargets(ctx context.Context, nodeIDs, regionCodes []string) ([]probeTarget, error) {
	wantIDs := make(map[string]struct{}, len(nodeIDs))
	for _, id := range nodeIDs {
		if t := strings.TrimSpace(id); t != "" {
			wantIDs[t] = struct{}{}
		}
	}
	wantRegions := make(map[string]struct{}, len(regionCodes))
	for _, rc := range regionCodes {
		if t := strings.ToUpper(strings.TrimSpace(rc)); t != "" {
			wantRegions[t] = struct{}{}
		}
	}

	// 调用方显式指定 node_ids 时允许对已停用节点进行定向测活；仅全池/按地区批量测活时默认跳过已停用节点。
	query := `
		SELECT n.id, n.name, n.protocol, n.region_code, n.config_encrypted
		FROM proxy_nodes n
		LEFT JOIN proxy_subscriptions s ON n.subscription_id = s.id
		WHERE n.enabled = 1 AND COALESCE(s.enabled, 1) = 1
		ORDER BY n.region_code ASC, n.id ASC
	`
	if len(wantIDs) > 0 {
		query = `
			SELECT n.id, n.name, n.protocol, n.region_code, n.config_encrypted
			FROM proxy_nodes n
			ORDER BY n.region_code ASC, n.id ASC
		`
	}

	rows, err := s.store.SQL.QueryContext(ctx, query)
	if err != nil {
		return nil, fmt.Errorf("查询待测活代理节点失败: %w", err)
	}
	defer rows.Close()

	var targets []probeTarget
	for rows.Next() {
		var t probeTarget
		if err := rows.Scan(&t.id, &t.name, &t.protocol, &t.regionCode, &t.cfgEnc); err != nil {
			return nil, err
		}
		if len(wantIDs) > 0 {
			if _, ok := wantIDs[t.id]; !ok {
				continue
			}
		}
		if len(wantRegions) > 0 {
			if _, ok := wantRegions[strings.ToUpper(t.regionCode)]; !ok {
				continue
			}
		}
		targets = append(targets, t)
	}
	return targets, rows.Err()
}

func formatProxyProbeErrorCN(raw string) string {
	clean := proxycore.SanitizeError(raw, 200)
	lower := strings.ToLower(clean)
	switch {
	case strings.Contains(lower, "context deadline exceeded") || strings.Contains(lower, "i/o timeout") || strings.Contains(lower, "client.timeout"):
		return "连接代理节点或访问谷歌测活超时（请检查线路是否在线）"
	case strings.Contains(lower, "connection refused"):
		return "代理服务器端口拒绝连接（节点可能已下线或端口失效）"
	case strings.Contains(lower, "connection reset") || strings.Contains(lower, "broken pipe") || strings.Contains(lower, "unexpected eof") || lower == "eof":
		return "连接被远端重置或中途断开（协议认证失败或线路被拦截）"
	case strings.Contains(lower, "tls") || strings.Contains(lower, "x509:") || strings.Contains(lower, "certificate"):
		return "安全传输握手失败（证书校验未通过或 SNI 配置异常）"
	case strings.Contains(lower, "no such host") || strings.Contains(lower, "lookup "):
		return "代理节点域名解析失败（请检查 DNS 或同步最新订阅）"
	case strings.Contains(lower, "authentication") || strings.Contains(lower, "invalid user") || strings.Contains(lower, "bad password"):
		return "代理节点鉴权失败（密码或令牌可能已失效，请重新同步订阅）"
	default:
		return clean
	}
}

func (s *Service) loadSubscriptionStats(ctx context.Context) (map[string]*subStat, error) {
	return s.loadSubscriptionStatsFrom(ctx, s.store.Reader())
}

func (s *Service) loadSubscriptionStatsFrom(ctx context.Context, reader subscriptionReader) (map[string]*subStat, error) {
	rows, err := reader.QueryContext(ctx, `SELECT subscription_id, region_code, enabled, last_test_ok FROM proxy_nodes`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	stats := make(map[string]*subStat)
	for rows.Next() {
		var subID, rc string
		var enabledInt int
		var ok sql.NullInt64
		if err := rows.Scan(&subID, &rc, &enabledInt, &ok); err != nil {
			return nil, err
		}
		addNodeStat(stats, subID, rc, enabledInt == 1 && ok.Valid && ok.Int64 == 1)
	}
	return stats, rows.Err()
}

func (s *Service) subscriptionSyncFailure(ctx context.Context, subID, rawErr, nowISO string, revision int64) error {
	message := proxycore.SanitizeError(rawErr, 220)
	result, err := s.store.SQL.ExecContext(ctx,
		`UPDATE proxy_subscriptions SET last_error = ?, updated_at = ? WHERE id = ? AND sync_revision = ?`,
		message, nowISO, subID, revision,
	)
	if err != nil {
		return fmt.Errorf("保存订阅同步错误失败: %w", err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if changed == 0 {
		return errSyncSuperseded
	}
	return fmt.Errorf("%w：%s", ErrInvalidInput, message)
}

func (s *Service) getSubscriptionByID(ctx context.Context, subID string) (*SubscriptionOut, error) {
	return s.getSubscriptionByIDFrom(ctx, s.store.Reader(), subID)
}

func (s *Service) getSubscriptionByIDFrom(ctx context.Context, reader subscriptionReader, subID string) (*SubscriptionOut, error) {
	statMap, err := s.loadSubscriptionStatsFrom(ctx, reader)
	if err != nil {
		return nil, err
	}
	subs, err := s.listSubscriptionDetails(ctx, reader, statMap)
	if err != nil {
		return nil, err
	}
	for i := range subs {
		if subs[i].ID == subID {
			return &subs[i], nil
		}
	}
	return nil, fmt.Errorf("%w：指定的代理订阅源不存在", ErrNotFound)
}

// 先锁订阅再锁节点，与订阅刷新保持相同顺序；同一订阅的地区数需跨节点串行更新。
func (s *Service) nodeForMutation(ctx context.Context, tx *sql.Tx, nodeID string) (*NodeOut, error) {
	query := `
		SELECT id, subscription_id, name, protocol, region_code, region_label,
		       region_flag, colab_recommended, server, port, enabled,
		       latency_ms, last_test_ok, last_tested_at, last_error, created_at, updated_at
		FROM proxy_nodes WHERE id = ?
	`
	if s.store.Dialect == db.DialectPostgres {
		var parent string
		err := tx.QueryRowContext(ctx, `SELECT id FROM proxy_subscriptions WHERE id =
			(SELECT subscription_id FROM proxy_nodes WHERE id=?) FOR UPDATE`, nodeID).Scan(&parent)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return nil, err
		}
		query += " FOR UPDATE"
	}
	item, err := scanNodeOut(tx.QueryRowContext(ctx, query, nodeID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("%w：指定的代理节点不存在", ErrNotFound)
	}
	if err != nil {
		return nil, err
	}
	return &item, nil
}

type rowScanner interface {
	Scan(dest ...any) error
}

func scanNodeOut(sc rowScanner) (NodeOut, error) {
	var (
		n                    NodeOut
		serverRaw            string
		recInt, enabledInt   int
		latNull, okNull      sql.NullInt64
		testedNull, errNull  sql.NullString
		createdAt, updatedAt string
	)
	if err := sc.Scan(
		&n.ID, &n.SubscriptionID, &n.Name, &n.Protocol, &n.RegionCode, &n.RegionLabel,
		&n.RegionFlag, &recInt, &serverRaw, &n.Port, &enabledInt,
		&latNull, &okNull, &testedNull, &errNull, &createdAt, &updatedAt,
	); err != nil {
		return NodeOut{}, err
	}
	n.ColabRecommended = recInt == 1
	n.serverRaw = strings.TrimSpace(serverRaw)
	n.ServerMasked = proxycore.MaskServer(serverRaw)
	n.Enabled = enabledInt == 1
	n.CreatedAt = createdAt
	n.UpdatedAt = updatedAt
	if latNull.Valid {
		v := int(latNull.Int64)
		n.LatencyMs = &v
	}
	if okNull.Valid {
		v := okNull.Int64 == 1
		n.LastTestOK = &v
	}
	if testedNull.Valid && testedNull.String != "" {
		v := testedNull.String
		n.LastTestedAt = &v
	}
	if errNull.Valid && strings.TrimSpace(errNull.String) != "" {
		v := proxycore.SanitizeError(errNull.String, 220)
		n.LastError = &v
	}
	return n, nil
}

func nodeIdentityKey(proto, server string, port int, name string) string {
	return fmt.Sprintf("%s|%s|%d|%s", strings.ToLower(strings.TrimSpace(proto)), strings.ToLower(strings.TrimSpace(server)), port, strings.TrimSpace(name))
}

func nodeEndpointKey(proto, server string, port int) string {
	return fmt.Sprintf("%s|%s|%d", strings.ToLower(strings.TrimSpace(proto)), strings.ToLower(strings.TrimSpace(server)), port)
}

// nodeConfigFingerprint 对节点规范化配置生成确定性哈希，用于粘贴订阅去重区分"同地址同名换凭据"。
func nodeConfigFingerprint(cfg proxycore.NodeConfig) string {
	raw, err := json.Marshal(cfg)
	if err != nil {
		return ""
	}
	var norm map[string]any
	if json.Unmarshal(raw, &norm) == nil {
		if canonical, mErr := json.Marshal(norm); mErr == nil {
			raw = canonical
		}
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// nodeDedupKey 使用 JSON 数组编码拼接节点身份与配置哈希，彻底消除 '|' 或 '\n' 分隔符碰撞。
func nodeDedupKey(proto, server string, port int, name, cfgHash string) string {
	b, _ := json.Marshal([]any{
		strings.ToLower(strings.TrimSpace(proto)),
		strings.ToLower(strings.TrimSpace(server)),
		port,
		strings.TrimSpace(name),
		cfgHash,
	})
	return string(b)
}

func computeNormalizedNodesFingerprint(nodes []proxycore.NormalizedNode) string {
	keys := make([]string, 0, len(nodes))
	for _, n := range nodes {
		keys = append(keys, nodeDedupKey(n.Protocol, n.Server, n.Port, n.Name, nodeConfigFingerprint(n.Config)))
	}
	return computeNodeKeysFingerprint(keys)
}

func computeNodeKeysFingerprint(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	cp := append([]string(nil), keys...)
	sort.Strings(cp)
	encoded, _ := json.Marshal(cp)
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:])
}

func maxPositive(v, fallback int) int {
	if v > 0 {
		return v
	}
	return fallback
}

// 确保 core.UTCNowISO 导入在全文件一致。
var _ = core.UTCNowISO
