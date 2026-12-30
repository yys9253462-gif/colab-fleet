package pool

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// BindNodeOwner 只在真实清单确认或新卡入池时固定原始身份。不能用换绑后的账号覆盖已有证据。
func BindNodeOwner(ctx context.Context, tx *sql.Tx, account, endpoint, email string) error {
	cleanEndpoint := strings.TrimSpace(endpoint)
	if account == "" || cleanEndpoint == "" {
		return nil
	}
	if email == "" {
		if err := tx.QueryRowContext(ctx, "SELECT email FROM accounts WHERE id=?", account).Scan(&email); err != nil {
			return err
		}
	}
	if strings.TrimSpace(email) == "" {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE pool_nodes SET account_owner_hash=? WHERE account_id=? AND TRIM(colab_endpoint)=?
 AND source_type='colab' AND mode='live' AND status IN ('running','warm','orphan') AND account_owner_hash=''`, core.HashToken(strings.ToLower(strings.TrimSpace(email))), account, cleanEndpoint)
	return err
}

type UnlocatedWinner struct {
	NoticeID        string `json:"notice_id" doc:"仅用于确认此条提示的审计编号"`
	Endpoint        string `json:"endpoint" doc:"需到官方会话核对的实例端点或线索说明"`
	CreatedAt       string `json:"created_at" doc:"登记时间"`
	AccountID       string `json:"account_id,omitempty" doc:"所属账号编号"`
	AccountAlias    string `json:"account_alias,omitempty" doc:"所属账号别名（不含邮箱）"`
	EndpointIsLabel bool   `json:"endpoint_is_label,omitempty" doc:"端点文本是否为人类可读线索说明而非真实云端端点"`
	SourceType      string `json:"source_type,omitempty" doc:"告警来源类型"`
	Phase           string `json:"phase,omitempty" doc:"告警产生阶段"`
	Kind            string `json:"kind,omitempty" doc:"账号渠道类型"`
	VerifyStatus    string `json:"verify_status,omitempty" doc:"当前后台自动核对状态（只读透传，保持旧列表契约向后兼容）"`
}

type winnerNotice struct {
	UnlocatedWinner
	Mode           string `json:"mode"`
	Owner          string `json:"owner"`
	ClaimLabel     string `json:"claim_label"`
	Label          string `json:"label"`
	SessionName    string `json:"session_name"`
	CLISessionName string `json:"cli_session_name"`
	Accelerator    string `json:"accelerator"`
	AutoVerifyHint string `json:"auto_verify_hint"`
	TaskID         string `json:"task_id"`
	NodeID         string `json:"node_id"`
	rawEndpoint    string
}

// pendingPublicCreateIntent 表示 colab_public_runtime_links 中尚未闭环的公开异步创建意向记录。
type pendingPublicCreateIntent struct {
	AccountID    string
	AccountAlias string
	Endpoint     string
	RuntimeID    string
	OwnerHash    string
	UpdatedAt    string
}

// pendingPublicCreateIntents 查询待闭环的公开异步创建意向（pending_create=1）；account 为空时返回全量。
func pendingPublicCreateIntents(ctx context.Context, reader noticeReader, account string, limit int) ([]pendingPublicCreateIntent, error) {
	if limit <= 0 {
		limit = 100
	}
	q := `SELECT l.account_id, l.endpoint, l.runtime_id, COALESCE(l.owner_hash,''), l.updated_at, COALESCE(a.alias,'')
		FROM colab_public_runtime_links l
		JOIN accounts a ON a.id = l.account_id
		WHERE l.pending_create = 1`
	var args []any
	if cleanAcc := strings.TrimSpace(account); cleanAcc != "" {
		q += ` AND l.account_id = ?`
		args = append(args, cleanAcc)
	}
	q += ` ORDER BY l.updated_at DESC, l.runtime_id LIMIT ?`
	args = append(args, limit)
	rows, err := reader.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var intents []pendingPublicCreateIntent
	for rows.Next() {
		var item pendingPublicCreateIntent
		if err := rows.Scan(&item.AccountID, &item.Endpoint, &item.RuntimeID, &item.OwnerHash, &item.UpdatedAt, &item.AccountAlias); err != nil {
			return nil, err
		}
		intents = append(intents, item)
	}
	return intents, rows.Err()
}

func (p pendingPublicCreateIntent) asUnlocatedWinner() UnlocatedWinner {
	return UnlocatedWinner{
		NoticeID:     "pci-" + p.RuntimeID,
		Endpoint:     p.RuntimeID,
		CreatedAt:    p.UpdatedAt,
		AccountID:    p.AccountID,
		AccountAlias: p.AccountAlias,
		SourceType:   "public_create_intent",
		Phase:        "unknown_create",
		Kind:         "public",
	}
}

// isRealCloudEndpoint 判断端点是否为可用于云端精确比对的真实端点标识，
// 拒绝空字符串、含空白字符以及非 ASCII 中文占位标签（如「CLI 会话 peer」「未定位的 T4 创建请求」）。
func isRealCloudEndpoint(ep string) bool {
	ep = strings.TrimSpace(ep)
	if len(ep) == 0 || len(ep) > 201 {
		return false
	}
	first := ep[0]
	if !((first >= 'a' && first <= 'z') || (first >= 'A' && first <= 'Z') || (first >= '0' && first <= '9')) {
		return false
	}
	for i := 1; i < len(ep); i++ {
		c := ep[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

func (n winnerNotice) isLabelNotice() bool {
	return n.EndpointIsLabel || !isRealCloudEndpoint(n.rawEndpoint)
}

func (n *winnerNotice) normalizeLabelDisplay() bool {
	n.rawEndpoint = strings.TrimSpace(n.Endpoint)
	if n.rawEndpoint != "" {
		n.Endpoint = n.rawEndpoint
		if !isRealCloudEndpoint(n.rawEndpoint) {
			n.EndpointIsLabel = true
		}
		return true
	}
	claimLabel := strings.TrimSpace(n.ClaimLabel)
	label := strings.TrimSpace(n.Label)
	sess := strings.TrimSpace(n.SessionName)
	if sess == "" {
		sess = strings.TrimSpace(n.CLISessionName)
	}
	accel := strings.TrimSpace(n.Accelerator)
	sourceType := strings.TrimSpace(n.SourceType)
	phase := strings.TrimSpace(n.Phase)
	if !n.EndpointIsLabel && claimLabel == "" && label == "" && sess == "" && accel == "" && sourceType == "" && phase == "" {
		return false
	}
	n.EndpointIsLabel = true
	switch {
	case claimLabel != "":
		n.Endpoint = claimLabel
	case label != "":
		n.Endpoint = label
	case sess != "":
		n.Endpoint = "CLI 会话 " + sess
	case accel != "":
		n.Endpoint = "未定位的 " + accel + " 创建请求"
	default:
		n.Endpoint = "未定位的创建请求"
	}
	return true
}

func noticeStoredAsLabel(ctx context.Context, reader noticeReader, noticeID string) (bool, error) {
	id := strings.TrimSpace(noticeID)
	if id == "" {
		return false, nil
	}
	var raw string
	err := reader.QueryRowContext(ctx, `SELECT COALESCE(metadata_json,'') FROM audit_logs WHERE id=?`, id).Scan(&raw)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var stored winnerNotice
	if json.Unmarshal([]byte(raw), &stored) != nil {
		return false, nil
	}
	stored.rawEndpoint = strings.TrimSpace(stored.Endpoint)
	return stored.isLabelNotice(), nil
}

type noticeReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// escapeSQLLike 对 SQL LIKE 字面量中的反斜杠、百分号与下划线执行转义，配合 ESCAPE '\' 防止通配符误命中。
func escapeSQLLike(raw string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return r.Replace(raw)
}

// 原告警始终保留。按唯一告警编号关联确认记录，后来出现的同端点新告警不受影响。
func pendingWinnerNotices(ctx context.Context, reader noticeReader, mode, account string, now time.Time) ([]winnerNotice, error) {
	const base = `SELECT a.id,a.metadata_json,a.created_at FROM audit_logs a
 WHERE a.action='racer.winner_unlocated' AND a.created_at>=?
 AND NOT EXISTS(SELECT 1 FROM audit_logs r WHERE r.id='wack-' || a.id)
 AND a.metadata_json LIKE ? ESCAPE '\'`
	q := base
	windowStart := now.UTC().Add(-7 * 24 * time.Hour)
	// 用提前 1 天的 10 位日期作 SQL 预筛下界，兼容整秒/纳秒/空格/时区文本并在 Go 层精确过滤 7 天窗口。
	dateFloor := windowStart.Add(-24 * time.Hour).Format("2006-01-02")
	args := []any{dateFloor, `%"mode":"` + escapeSQLLike(mode) + `"%`}
	if account != "" {
		q += ` AND a.metadata_json LIKE ? ESCAPE '\'`
		args = append(args, `%"account_id":"`+escapeSQLLike(account)+`"%`)
	}
	rows, err := reader.QueryContext(ctx, q+" ORDER BY a.created_at DESC,a.id DESC LIMIT 500", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var result []winnerNotice
	for rows.Next() {
		var n winnerNotice
		var raw, id, at string
		if err := rows.Scan(&id, &raw, &at); err != nil {
			return nil, err
		}
		if parsedAt, ok := core.ParseUTCTimestamp(at); ok && parsedAt.Before(windowStart) {
			continue
		}
		if json.Unmarshal([]byte(raw), &n) != nil || n.Mode != mode || n.AccountID == "" || account != "" && n.AccountID != account || !n.normalizeLabelDisplay() {
			continue
		}
		n.NoticeID, n.CreatedAt = id, at
		result = append(result, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// 同自然秒内可能混存整秒（Z）与变长纳秒（.5Z/.55Z），必须按解析后的真实 UTC 瞬间倒序排列，
	// 杜绝 SQLite 文本字典序将较早的 .5Z/Z 排在较晚的 .55Z/.8Z 之前导致去重展示与区间核销倒置。
	slices.SortFunc(result, func(a, b winnerNotice) int {
		atA, okA := core.ParseUTCTimestamp(a.CreatedAt)
		atB, okB := core.ParseUTCTimestamp(b.CreatedAt)
		if okA && okB {
			if c := atB.Compare(atA); c != 0 {
				return c
			}
		} else if c := cmp.Compare(b.CreatedAt, a.CreatedAt); c != 0 {
			return c
		}
		return cmp.Compare(b.NoticeID, a.NoticeID)
	})
	return result, nil
}

func (s *Service) unlocatedWinners(ctx context.Context, nodes []NodeOut) ([]UnlocatedWinner, error) {
	notices, err := pendingWinnerNotices(ctx, s.store.Reader(), string(s.effectiveMode(ctx)), "", s.nowUTC())
	if err != nil {
		return nil, err
	}
	const maxUnlocatedWinners = 100
	out := make([]UnlocatedWinner, 0, min(len(notices), maxUnlocatedWinners))
	seen := map[[2]string]bool{}
	// 公开异步创建意向跨进程重启与 7 天审计窗口持久化保存，绝不因旧清单暂缺而静默丢弃。
	if s.effectiveMode(ctx) == core.ModeLive {
		intents, err := pendingPublicCreateIntents(ctx, s.store.Reader(), "", maxUnlocatedWinners)
		if err != nil {
			return nil, err
		}
		for _, intent := range intents {
			n := intent.asUnlocatedWinner()
			out = append(out, n)
			seen[[2]string{n.AccountID, n.Endpoint}] = true
		}
	}
	for _, n := range notices {
		if len(out) >= maxUnlocatedWinners {
			break
		}
		wantAccount := strings.TrimSpace(n.AccountID)
		wantEndpoint := strings.TrimSpace(n.Endpoint)
		// 占位标签或空端点线索各自代表独立的未定位计费风险，必须按 NoticeID 独立展示，
		// 绝不按展示文案折叠吞没，也不受在用活跃云卡静默过滤。
		if n.isLabelNotice() {
			out = append(out, n.UnlocatedWinner)
			continue
		}
		key := [2]string{wantAccount, wantEndpoint}
		if seen[key] {
			continue
		}
		seen[key] = true
		// 仅对真实云端端点按仍在用活跃云卡过滤，避免 72 小时停机留痕卡或非云端节点吞掉新的未定位胜卡告警。
		if slices.ContainsFunc(nodes, func(node NodeOut) bool {
			if node.SourceType != "colab" {
				return false
			}
			switch node.Status {
			case "running", "warm", "orphan":
			default:
				return false
			}
			return node.AccountID != nil && strings.TrimSpace(*node.AccountID) == wantAccount &&
				node.ColabEndpoint != nil && strings.TrimSpace(*node.ColabEndpoint) == wantEndpoint
		}) {
			continue
		}
		out = append(out, n.UnlocatedWinner)
	}
	return out, nil
}

func acknowledgeNotice(ctx context.Context, tx *sql.Tx, n UnlocatedWinner, actor, reason string, at time.Time) error {
	_, err := tx.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,detail,created_at)
 VALUES(?,?,'pool.winner_reviewed',?,'ok',?,?) ON CONFLICT(id) DO NOTHING`, "wack-"+n.NoticeID, actor, n.NoticeID, reason, at.UTC().Format(time.RFC3339Nano))
	return err
}

func acknowledgeNoticeWithMeta(ctx context.Context, tx *sql.Tx, n UnlocatedWinner, actor, reason string, meta map[string]any, at time.Time) (bool, error) {
	rawMeta := ""
	if len(meta) > 0 {
		if b, err := json.Marshal(meta); err == nil {
			rawMeta = string(b)
		}
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO audit_logs(id,actor,action,resource,status,detail,metadata_json,created_at)
 VALUES(?,?,'pool.winner_reviewed',?,'ok',?,?,?) ON CONFLICT(id) DO NOTHING`,
		"wack-"+n.NoticeID, actor, n.NoticeID, reason, rawMeta, at.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return false, err
	}
	return affected > 0, nil
}

func (s *Service) acknowledgeWinner(ctx context.Context, id string) error {
	return db.RunWithRetry(ctx, 4, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		mode, err := core.ReadRuntimeMode(ctx, tx, s.mode)
		if err != nil {
			return err
		}
		now := s.nowUTC()
		if strings.HasPrefix(id, "pci-") {
			if mode != core.ModeLive {
				return ErrNodeNotFound
			}
			rtID := strings.TrimPrefix(id, "pci-")
			if !strings.HasPrefix(rtID, "nexus-") || !isRealCloudEndpoint(rtID) {
				return ErrNodeNotFound
			}
			// An acknowledgement is an operator's explicit manual review,
			// not a stop request. Don't allow it while requests may still be
			// issuing from an active task.
			var running bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM racer_tasks
                WHERE mode='live' AND status IN ('pending','running'))`).Scan(&running); err != nil {
				return err
			}
			if running {
				return fmt.Errorf("%w: 请先停止抢卡任务并核对公开运行时", ErrNodeStateConflict)
			}
			var accountID string
			err := tx.QueryRowContext(ctx, `SELECT account_id FROM colab_public_runtime_links
                WHERE runtime_id=? AND endpoint=? AND pending_create=1`, rtID, rtID).Scan(&accountID)
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNodeNotFound
			}
			if err != nil {
				return err
			}
			res, err := tx.ExecContext(ctx, `UPDATE colab_public_runtime_links SET pending_create=0,updated_at=?
                WHERE account_id=? AND runtime_id=? AND pending_create=1`, now.Format(time.RFC3339Nano), accountID, rtID)
			if err != nil {
				return err
			}
			n, err := res.RowsAffected()
			if err != nil {
				return err
			}
			if n == 0 {
				return ErrNodeNotFound
			}
			if err := writeAuditInTx(ctx, tx, "admin", "pool.public_create_intent_reviewed", rtID, "ok", "管理员手动核对公开创建回执（未发送停卡请求）", map[string]any{"account_id": accountID, "mode": string(mode)}, now.Format(time.RFC3339Nano)); err != nil {
				return err
			}
			return tx.Commit()
		}
		records, err := pendingWinnerNotices(ctx, tx, string(mode), "", now)
		if err != nil {
			return err
		}
		index := slices.IndexFunc(records, func(n winnerNotice) bool { return n.NoticeID == id })
		if index < 0 {
			return fmt.Errorf("%w，提示已关闭或不存在", ErrNodeNotFound)
		}
		target := records[index]
		// 标签型/空端点告警无真实云端端点映射，必须按单条 NoticeID 独立核销，严禁连坐关闭同账号其余告警。
		if target.isLabelNotice() {
			if err := acknowledgeNotice(ctx, tx, target.UnlocatedWinner, "admin", "管理员已核对并关闭未定位实例提示，未执行停机", now); err != nil {
				return err
			}
			return tx.Commit()
		}
		targetTime, targetHasTime := core.ParseUTCTimestamp(target.CreatedAt)
		for _, n := range records[index:] {
			if !n.isLabelNotice() && n.AccountID == target.AccountID && n.Endpoint == target.Endpoint {
				if nTime, ok := core.ParseUTCTimestamp(n.CreatedAt); targetHasTime && ok && nTime.After(targetTime) {
					continue
				}
				if err := acknowledgeNotice(ctx, tx, n.UnlocatedWinner, "admin", "管理员已核对并关闭未定位实例提示，未执行停机", now); err != nil {
					return err
				}
			}
		}
		return tx.Commit()
	})
}

// loadEmailChangeBoundary 查询账号最近一次成功的登记邮箱换绑审计时刻：
// 不依赖 created_at 原文纯字典序（防止同自然秒内整秒 'Z' 与纳秒 '.' 混排倒序取早），
// 逐条按 UTC 精确时间比较取最大值；若任一换绑记录时间文本异常无法解析，保守回退至 fallback。
func loadEmailChangeBoundary(ctx context.Context, reader noticeReader, account string, fallback time.Time) (time.Time, error) {
	rows, err := reader.QueryContext(ctx, `SELECT created_at FROM audit_logs WHERE action='account.registered_email_changed' AND resource=? AND status='ok'`, account)
	if err != nil {
		return time.Time{}, err
	}
	defer rows.Close()
	var latest time.Time
	hasAny := false
	for rows.Next() {
		var raw string
		if scanErr := rows.Scan(&raw); scanErr != nil {
			return time.Time{}, scanErr
		}
		hasAny = true
		parsed, ok := core.ParseUTCTimestamp(raw)
		if !ok {
			if t, pErr := time.Parse(time.RFC3339Nano, strings.TrimSpace(raw)); pErr == nil {
				parsed = t.UTC()
				ok = true
			}
		}
		if !ok {
			return fallback, nil
		}
		if latest.IsZero() || parsed.After(latest) {
			latest = parsed
		}
	}
	if err := rows.Err(); err != nil {
		return time.Time{}, err
	}
	if !hasAny {
		return time.Time{}, nil
	}
	return latest, nil
}

// noticeHasSubsecondPrecision 判断审计日志中的 created_at 原始文本是否显式携带亚秒精度。
// 无小数点的整秒时间戳（如历史 core.UTCNowISO 产生的 2006-01-02T15:04:05Z）丢失了亚秒部分，
// 实际落库时刻可能落在同自然秒后半段，因此比较时必须按保守整秒边界处理。
func noticeHasSubsecondPrecision(rawCreatedAt string) bool {
	return strings.Contains(rawCreatedAt, ".")
}

// noticeAtOrBeforeCutoff 判断告警创建时间是否确定不晚于截止时刻 cutoff（闭区间语义）：
// - 带亚秒精度的告警按精确纳秒判断 !stamp.After(cutoff)；
// - 整秒历史告警仅在严格早于 cutoff.UTC().Truncate(time.Second) 时放行，避免同自然秒交叉误关在途新告警。
func noticeAtOrBeforeCutoff(rawCreatedAt string, stamp, cutoff time.Time) bool {
	if !noticeHasSubsecondPrecision(rawCreatedAt) {
		return stamp.Before(cutoff.UTC().Truncate(time.Second))
	}
	return !stamp.After(cutoff)
}

// noticeBeforeCutoff 判断告警创建时间是否确定严格早于截止时刻 cutoff（开区间语义）：
// - 带亚秒精度的告警按精确纳秒判断 stamp.Before(cutoff)；
// - 整秒历史告警仅在严格早于 cutoff.UTC().Truncate(time.Second) 时放行。
func noticeBeforeCutoff(rawCreatedAt string, stamp, cutoff time.Time) bool {
	if !noticeHasSubsecondPrecision(rawCreatedAt) {
		return stamp.Before(cutoff.UTC().Truncate(time.Second))
	}
	return stamp.Before(cutoff)
}

// WinnerNoticesForSync 在发起云端请求前冻结本轮可核实的告警。原身份不明的旧告警
// 仅在登记邮箱非空且之后没有发生登记邮箱变更时允许自动关闭。
func WinnerNoticesForSync(ctx context.Context, reader noticeReader, id, email string, started time.Time) ([]UnlocatedWinner, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return nil, nil
	}
	entries, err := pendingWinnerNotices(ctx, reader, "live", id, started)
	if err != nil || len(entries) == 0 {
		return nil, err
	}
	var changed time.Time
	if slices.ContainsFunc(entries, func(n winnerNotice) bool { return !n.isLabelNotice() && n.Owner == "" }) {
		changed, err = loadEmailChangeBoundary(ctx, reader, id, started)
		if err != nil {
			return nil, err
		}
	}
	owner := core.HashToken(strings.ToLower(email))
	var result []UnlocatedWinner
	for _, n := range entries {
		// 占位标签或空端点记录不能按云端真实端点比对，也不得传入公开接口单查或自动关闭。
		if n.isLabelNotice() {
			continue
		}
		stamp, err := time.Parse(time.RFC3339Nano, n.CreatedAt)
		if err != nil || !noticeBeforeCutoff(n.CreatedAt, stamp, started) || n.Owner != "" && n.Owner != owner || n.Owner == "" && !stamp.After(changed) {
			continue
		}
		result = append(result, n.UnlocatedWinner)
	}
	return result, nil
}

// CloseMissingWinnerNotices 只确认本轮请求之前的同身份真实端点告警，不触及查询期间新产生的告警、空邮箱账号或非真实云端端点占位标签。
func CloseMissingWinnerNotices(ctx context.Context, tx *sql.Tx, id, email string, entries []UnlocatedWinner, visible map[string]bool, at time.Time) error {
	email = strings.TrimSpace(email)
	if len(entries) == 0 || email == "" {
		return nil
	}
	var current string
	if err := tx.QueryRowContext(ctx, "SELECT email FROM accounts WHERE id=?", id).Scan(&current); err != nil {
		return err
	}
	current = strings.TrimSpace(current)
	if current == "" || !strings.EqualFold(current, email) {
		return nil
	}
	for _, n := range entries {
		ep := strings.TrimSpace(n.Endpoint)
		if !isRealCloudEndpoint(ep) || visible[ep] {
			continue
		}
		isLabel, err := noticeStoredAsLabel(ctx, tx, n.NoticeID)
		if err != nil {
			return err
		}
		if isLabel {
			continue
		}
		if err := acknowledgeNotice(ctx, tx, n, "system", "账号同步确认端点已不在官方清单，自动关闭提示", at); err != nil {
			return err
		}
	}
	return nil
}

// frozenWinnerNotice 保存扫描入口冻结的单条未定位胜卡告警及其时间戳与归属标记，
// 供写事务内按端点 O(1) 核销而无需在写锁内重复对 audit_logs 执行 LIKE 查询。
type frozenWinnerNotice struct {
	notice    UnlocatedWinner
	hasOwner  bool
	createdAt time.Time
}

// scanWinnerNoticeSnapshot 保存单次账号游离扫描在远端请求前冻结的全部可核销未定位胜卡告警。
type scanWinnerNoticeSnapshot struct {
	forMissing []UnlocatedWinner
	byEndpoint map[string][]frozenWinnerNotice
}

// loadWinnerNoticesForScan 在发起云端扫描前一次性从只读池冻结本账号当前归属的真实端点告警：
// - forMissing 仅含严格早于 observedAt 的条目（与 WinnerNoticesForSync 语义一致），供缺失清单自动关闭；
// - byEndpoint 含不晚于 observedAt 的条目并按端点索引，供入池/复活/在池核验写事务 O(1) 命中核销。
func loadWinnerNoticesForScan(ctx context.Context, reader noticeReader, id, email string, observedAt time.Time) (scanWinnerNoticeSnapshot, error) {
	email = strings.TrimSpace(email)
	if email == "" {
		return scanWinnerNoticeSnapshot{}, nil
	}
	entries, err := pendingWinnerNotices(ctx, reader, string(core.ModeLive), id, observedAt)
	if err != nil || len(entries) == 0 {
		return scanWinnerNoticeSnapshot{}, err
	}
	var changed time.Time
	if slices.ContainsFunc(entries, func(n winnerNotice) bool { return !n.isLabelNotice() && n.Owner == "" }) {
		changed, err = loadEmailChangeBoundary(ctx, reader, id, observedAt)
		if err != nil {
			return scanWinnerNoticeSnapshot{}, err
		}
	}
	owner := core.HashToken(strings.ToLower(email))
	var snap scanWinnerNoticeSnapshot
	for _, n := range entries {
		if n.isLabelNotice() {
			continue
		}
		stamp, err := time.Parse(time.RFC3339Nano, n.CreatedAt)
		if err != nil || !noticeAtOrBeforeCutoff(n.CreatedAt, stamp, observedAt) || n.Owner != "" && n.Owner != owner || n.Owner == "" && !stamp.After(changed) {
			continue
		}
		if noticeBeforeCutoff(n.CreatedAt, stamp, observedAt) {
			snap.forMissing = append(snap.forMissing, n.UnlocatedWinner)
		}
		ep := strings.TrimSpace(n.Endpoint)
		if snap.byEndpoint == nil {
			snap.byEndpoint = make(map[string][]frozenWinnerNotice)
		}
		snap.byEndpoint[ep] = append(snap.byEndpoint[ep], frozenWinnerNotice{
			notice:    n.UnlocatedWinner,
			hasOwner:  n.Owner != "",
			createdAt: stamp,
		})
	}
	return snap, nil
}

// resolveFrozenWinnerNoticesInTx 在已校验当前账号活跃且邮箱未变更的写事务内，
// 核销入口快照命中的冻结未定位告警（无命中时零查库，命中无 owner 历史告警时复核最新换绑边界）。
func resolveFrozenWinnerNoticesInTx(ctx context.Context, tx *sql.Tx, account string, hits []frozenWinnerNotice, reason string, at time.Time) error {
	if len(hits) == 0 {
		return nil
	}
	var changed time.Time
	if slices.ContainsFunc(hits, func(h frozenWinnerNotice) bool { return !h.hasOwner }) {
		var err error
		changed, err = loadEmailChangeBoundary(ctx, tx, strings.TrimSpace(account), at)
		if err != nil {
			return err
		}
	}
	for _, h := range hits {
		if !isRealCloudEndpoint(h.notice.Endpoint) {
			continue
		}
		if !h.hasOwner && !h.createdAt.After(changed) {
			continue
		}
		if err := acknowledgeNotice(ctx, tx, h.notice, "system", reason, at); err != nil {
			return err
		}
	}
	return nil
}

// ResolveWinnerNoticesForEndpoint 在显卡池已定位（纳管、复活或清单确认在池）或已确认停机该端点时，
// 持久关闭同账号同端点、归属当前登记邮箱且不晚于本次核实时刻的未定位胜卡提示。
// 严守与 WinnerNoticesForSync 相同的邮箱归属摘要及换绑时间防线，防止换绑邮箱后误关原邮箱告警。
func ResolveWinnerNoticesForEndpoint(ctx context.Context, tx *sql.Tx, mode, account, endpoint, reason string, at time.Time) error {
	account, endpoint = strings.TrimSpace(account), strings.TrimSpace(endpoint)
	if mode == "" || account == "" || !isRealCloudEndpoint(endpoint) {
		return nil
	}
	var email string
	err := tx.QueryRowContext(ctx, "SELECT email FROM accounts WHERE id=?", account).Scan(&email)
	if err == sql.ErrNoRows {
		return nil
	}
	if err != nil {
		return err
	}
	email = strings.TrimSpace(email)
	if email == "" {
		return nil
	}
	notices, err := pendingWinnerNotices(ctx, tx, mode, account, at)
	if err != nil {
		return err
	}
	var matched []winnerNotice
	needBoundary := false
	for _, n := range notices {
		if n.isLabelNotice() || strings.TrimSpace(n.Endpoint) != endpoint {
			continue
		}
		matched = append(matched, n)
		if n.Owner == "" {
			needBoundary = true
		}
	}
	if len(matched) == 0 {
		return nil
	}
	var changed time.Time
	if needBoundary {
		changed, err = loadEmailChangeBoundary(ctx, tx, account, at)
		if err != nil {
			return err
		}
	}
	owner := core.HashToken(strings.ToLower(email))
	for _, n := range matched {
		stamp, err := time.Parse(time.RFC3339Nano, n.CreatedAt)
		if err != nil || !noticeAtOrBeforeCutoff(n.CreatedAt, stamp, at) || n.Owner != "" && n.Owner != owner || n.Owner == "" && !stamp.After(changed) {
			continue
		}
		if err := acknowledgeNotice(ctx, tx, n.UnlocatedWinner, "system", reason, at); err != nil {
			return err
		}
	}
	return nil
}

// AutoVerifyActor 标识由后端全自动云端核对引擎写入的审计执行者。
const AutoVerifyActor = "system_auto_verify"

// AutoResolveAccountNoticesInTx 在写事务内严格校验账号活跃态、登记邮箱未换绑、owner 归属摘要、
// 换绑时间边界（loadEmailChangeBoundary）与外联前冻结截止时刻（noticeBeforeCutoff），
// 按目标 noticeIDs 集合一次性核销符合条件的历史未定位告警（含标签型告警），绝不连坐关闭外联期间新写告警。
func AutoResolveAccountNoticesInTx(
	ctx context.Context,
	tx *sql.Tx,
	dialect db.Dialect,
	mode, accountID, expectedEmail string,
	noticeIDs []string,
	observedAt time.Time,
	at time.Time,
	reason string,
	baseMeta map[string]any,
	requireNoActiveRace bool,
) (int, error) {
	accountID = strings.TrimSpace(accountID)
	expectedEmail = strings.TrimSpace(expectedEmail)
	if mode == "" || accountID == "" || expectedEmail == "" || len(noticeIDs) == 0 {
		return 0, nil
	}
	accQuery := `SELECT status, email, COALESCE(alias, '') FROM accounts WHERE id = ?`
	if dialect == db.DialectPostgres {
		accQuery += ` FOR UPDATE`
	}
	var curStatus, curEmail, curAlias string
	err := tx.QueryRowContext(ctx, accQuery, accountID).Scan(&curStatus, &curEmail, &curAlias)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	curEmail = strings.TrimSpace(curEmail)
	if curStatus != "active" || curEmail == "" || !strings.EqualFold(curEmail, expectedEmail) {
		return 0, nil
	}
	if requireNoActiveRace && mode == string(core.ModeLive) {
		raceActive, raceErr := AccountHasActiveLiveRaceInTx(ctx, tx, accountID)
		if raceErr != nil {
			return 0, raceErr
		}
		if raceActive {
			return 0, nil
		}
	}
	targetSet := make(map[string]bool, len(noticeIDs))
	for _, id := range noticeIDs {
		if clean := strings.TrimSpace(id); clean != "" {
			targetSet[clean] = true
		}
	}
	if len(targetSet) == 0 {
		return 0, nil
	}
	entries, err := pendingWinnerNotices(ctx, tx, mode, accountID, observedAt)
	if err != nil {
		return 0, err
	}
	var candidates []winnerNotice
	needBoundary := false
	for _, n := range entries {
		if !targetSet[n.NoticeID] {
			continue
		}
		candidates = append(candidates, n)
		if n.Owner == "" {
			needBoundary = true
		}
	}
	if len(candidates) == 0 {
		return 0, nil
	}
	var changed time.Time
	if needBoundary {
		changed, err = loadEmailChangeBoundary(ctx, tx, accountID, observedAt)
		if err != nil {
			return 0, err
		}
	}
	ownerHash := core.HashToken(strings.ToLower(curEmail))
	resolved := 0
	for _, n := range candidates {
		stamp, parseErr := time.Parse(time.RFC3339Nano, n.CreatedAt)
		if parseErr != nil {
			if parsed, ok := core.ParseUTCTimestamp(n.CreatedAt); ok {
				stamp = parsed
			} else {
				continue
			}
		}
		// 严守外联前截止时刻冻结（红线 3）：仅关闭严格早于 observedAt 的历史告警，绝不连坐误关外联期间新写告警。
		if !noticeBeforeCutoff(n.CreatedAt, stamp, observedAt) {
			continue
		}
		// 严守邮箱归属与换绑边界（红线 4）：owner 不匹配或无 owner 且早于等于换绑时刻的旧告警绝不自动关闭。
		if n.Owner != "" && n.Owner != ownerHash {
			continue
		}
		if n.Owner == "" && !stamp.After(changed) {
			continue
		}
		meta := make(map[string]any, len(baseMeta)+6)
		for k, v := range baseMeta {
			meta[k] = v
		}
		meta["mode"] = mode
		meta["account_id"] = accountID
		if curAlias != "" {
			meta["account_alias"] = curAlias
		}
		meta["notice_id"] = n.NoticeID
		meta["verified_at"] = at.UTC().Format(time.RFC3339)
		if n.Endpoint != "" {
			meta["notice_endpoint"] = n.Endpoint
		}
		inserted, ackErr := acknowledgeNoticeWithMeta(ctx, tx, n.UnlocatedWinner, AutoVerifyActor, reason, meta, at)
		if ackErr != nil {
			return resolved, ackErr
		}
		if inserted {
			resolved++
		}
	}
	return resolved, nil
}

// recentAutoVerifiedGroups 读取最近 window（默认 10 分钟）内由全自动核对引擎完成的核销记录，
// 按账号聚合为安心回执分组（进程重启后仍可从库内恢复，无需新建表）。
func recentAutoVerifiedGroups(ctx context.Context, reader noticeReader, mode string, now time.Time, window time.Duration) (map[string]AccountVerificationGroup, error) {
	if window <= 0 {
		window = 10 * time.Minute
	}
	cutoff := now.UTC().Add(-window)
	dateFloor := cutoff.Add(-24 * time.Hour).Format("2006-01-02")
	rows, err := reader.QueryContext(ctx, `SELECT id, action, resource, detail, COALESCE(metadata_json,''), created_at
		FROM audit_logs
		WHERE actor = ?
		  AND action IN ('pool.winner_reviewed', 'pool.public_create_intent_verified')
		  AND created_at >= ?
		ORDER BY created_at DESC, id DESC
		LIMIT 300`, AutoVerifyActor, dateFloor)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	type recMeta struct {
		Mode             string  `json:"mode"`
		AccountID        string  `json:"account_id"`
		AccountAlias     string  `json:"account_alias"`
		NoticeID         string  `json:"notice_id"`
		VerifyOutcome    string  `json:"verify_outcome"`
		VerifiedAt       string  `json:"verified_at"`
		ResolvedEndpoint string  `json:"resolved_endpoint"`
		ResolvedNodeID   string  `json:"resolved_node_id"`
		Summary          string  `json:"summary"`
		CloudActiveCount int     `json:"cloud_active_count"`
		CloudRate        float64 `json:"cloud_rate"`
		AutoAction       string  `json:"auto_action"`
	}
	type agg struct {
		group     AccountVerificationGroup
		latestAt  time.Time
		seenIDs   map[string]bool
		outcomes  map[string]bool
		detailMsg string
	}
	byAccount := make(map[string]*agg)
	for rows.Next() {
		var id, action, resource, detail, rawMeta, createdAt string
		if scanErr := rows.Scan(&id, &action, &resource, &detail, &rawMeta, &createdAt); scanErr != nil {
			return nil, scanErr
		}
		ts, ok := core.ParseUTCTimestamp(createdAt)
		if !ok || ts.Before(cutoff) {
			continue
		}
		var m recMeta
		if strings.TrimSpace(rawMeta) == "" || json.Unmarshal([]byte(rawMeta), &m) != nil {
			continue
		}
		if m.Mode != mode || strings.TrimSpace(m.AccountID) == "" {
			continue
		}
		accID := strings.TrimSpace(m.AccountID)
		outcome := strings.TrimSpace(m.VerifyOutcome)
		switch outcome {
		case VerifyStatusResolvedClear, VerifyStatusResolvedAdopted, VerifyStatusResolvedStopped:
		default:
			outcome = VerifyStatusResolvedClear
		}
		entry := byAccount[accID]
		if entry == nil {
			entry = &agg{
				group: AccountVerificationGroup{
					AccountID:    accID,
					AccountAlias: strings.TrimSpace(m.AccountAlias),
					Status:       outcome,
				},
				latestAt:  ts,
				seenIDs:   make(map[string]bool),
				outcomes:  make(map[string]bool),
				detailMsg: strings.TrimSpace(m.Summary),
			}
			if entry.detailMsg == "" {
				entry.detailMsg = strings.TrimSpace(detail)
			}
			byAccount[accID] = entry
		}
		if ts.After(entry.latestAt) {
			entry.latestAt = ts
			entry.group.Status = outcome
			if strings.TrimSpace(m.Summary) != "" {
				entry.detailMsg = strings.TrimSpace(m.Summary)
			} else if strings.TrimSpace(detail) != "" {
				entry.detailMsg = strings.TrimSpace(detail)
			}
		}
		if entry.group.AccountAlias == "" && strings.TrimSpace(m.AccountAlias) != "" {
			entry.group.AccountAlias = strings.TrimSpace(m.AccountAlias)
		}
		entry.outcomes[outcome] = true
		nid := strings.TrimSpace(m.NoticeID)
		if nid == "" {
			nid = strings.TrimSpace(resource)
		}
		if nid != "" && !entry.seenIDs[nid] {
			entry.seenIDs[nid] = true
			entry.group.NoticeIDs = append(entry.group.NoticeIDs, nid)
			entry.group.NoticeCount++
		}
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	rows.Close()

	// 为缺失别名的历史回执补查账号当前别名。
	aliasMap := make(map[string]string)
	for accID, entry := range byAccount {
		if entry.group.AccountAlias == "" {
			var alias string
			if qErr := reader.QueryRowContext(ctx, `SELECT COALESCE(alias,'') FROM accounts WHERE id=?`, accID).Scan(&alias); qErr == nil {
				aliasMap[accID] = strings.TrimSpace(alias)
			}
		}
	}

	out := make(map[string]AccountVerificationGroup, len(byAccount))
	for accID, entry := range byAccount {
		if entry.group.AccountAlias == "" {
			entry.group.AccountAlias = aliasMap[accID]
		}
		tsISO := entry.latestAt.UTC().Format(time.RFC3339)
		entry.group.LastVerifiedAt = &tsISO
		if entry.detailMsg != "" {
			entry.group.Summary = entry.detailMsg
		} else {
			switch entry.group.Status {
			case VerifyStatusResolvedAdopted:
				entry.group.Summary = "已自动核对：云端实例已定位并纳管入显卡池"
			case VerifyStatusResolvedStopped:
				entry.group.Summary = "已自动核对：已定位冗余计费实例并双查停机止费"
			default:
				entry.group.Summary = "已自动核对：云端无对应运行中实例，确认未扣费"
			}
		}
		out[accID] = entry.group
	}
	return out, nil
}
