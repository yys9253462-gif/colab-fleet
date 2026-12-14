// 本文件实现混合算力池核心领域服务：节点查询与遥测汇总、自有 SSH 显卡节点增删改。
package pool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TopicPoolEvents 算力池状态变化与保活告警广播主题。
const TopicPoolEvents = "pool.events"

// Service 承载混合算力池领域全部业务逻辑。
type Service struct {
	store    *db.Store
	vault    *core.Vault
	bus      bus.EventBus
	distLock bus.DistLock
	mode     core.RuntimeMode
	operator ColabRuntimeOperator
	nowFunc  func() time.Time
	remote   atomic.Pointer[remoteNodeCache]

	onNodeInvalidated       func(nodeID string)
	onNodeDeleted           func(ctx context.Context, node NodeOut)
	hasActiveTraining       func(ctx context.Context, nodeID string) (bool, error)
	sshReachabilityProbe    func(ctx context.Context, opts colab.SSHDirectOptions) error
	allowLoopbackSSHForTest bool
}

// NewService 创建混合算力池领域服务（operator 允许为 nil，未注入时使用内置零依赖默认操作器）。
func NewService(
	store *db.Store,
	vault *core.Vault,
	eventBus bus.EventBus,
	distLock bus.DistLock,
	mode core.RuntimeMode,
	operator ColabRuntimeOperator,
) *Service {
	if mode == "" {
		mode = core.ModeLive
	}
	if operator == nil {
		operator = defaultLocalOperator{}
	}
	return &Service{
		store:    store,
		vault:    vault,
		bus:      eventBus,
		distLock: distLock,
		mode:     mode,
		operator: operator,
		nowFunc:  func() time.Time { return time.Now().UTC() },
	}
}

// SetNowFunc 注入自定义时钟（专供单元测试验证防重扣窗口与保活退避）。
func (s *Service) SetNowFunc(fn func() time.Time) {
	if fn != nil {
		s.nowFunc = fn
	}
}

// SetOnNodeInvalidated 注入节点停用、删除或 SSH 配置变更后的隧道失效回调（如 tunnels.InvalidateNode）。
func (s *Service) SetOnNodeInvalidated(fn func(nodeID string)) {
	s.onNodeInvalidated = fn
}

// SetOnNodeDeleted 注入节点删除成功后的联动清理回调（例如删除自有安全外壳节点后清理主机指纹钉扎）。
func (s *Service) SetOnNodeDeleted(fn func(ctx context.Context, node NodeOut)) {
	s.onNodeDeleted = fn
}

// SetHasActiveTraining 注入节点活跃训练检测回调（例如 training.Service.HasActiveTrainingOnNode），用于防止误停、误删或误认领正在训练的显卡节点。
func (s *Service) SetHasActiveTraining(fn func(ctx context.Context, nodeID string) (bool, error)) {
	s.hasActiveTraining = fn
}

// SetSSHReachabilityProbe 注入自有 SSH 节点短超时连通性初检与重新启用探活回调（如 tunnels.ProbeSSHReachable）。
func (s *Service) SetSSHReachabilityProbe(fn func(ctx context.Context, opts colab.SSHDirectOptions) error) {
	s.sshReachabilityProbe = fn
}

func (s *Service) invalidateNodeTunnel(nodeID string) {
	if s == nil {
		return
	}
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return
	}
	s.InvalidateRemoteNode(cleanID)
	if s.onNodeInvalidated != nil {
		s.onNodeInvalidated(cleanID)
	}
}

func (s *Service) notifyNodeDeleted(ctx context.Context, node NodeOut) {
	if s != nil && s.onNodeDeleted != nil && strings.TrimSpace(node.ID) != "" {
		s.onNodeDeleted(ctx, node)
	}
}

// checkActiveTrainingOnNode 检查指定节点是否存在进行中的训练任务；已注入回调且命中活跃训练或查询失败时返回错误。
func (s *Service) checkActiveTrainingOnNode(ctx context.Context, nodeID string) error {
	if s == nil || s.hasActiveTraining == nil {
		return nil
	}
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return nil
	}
	active, err := s.hasActiveTraining(ctx, cleanID)
	if err != nil {
		return fmt.Errorf("检查节点活跃训练任务失败: %w", err)
	}
	if active {
		return fmt.Errorf("%w: 节点当前正在执行模型训练任务，请先停止训练任务后再操作，或显式强制释放", ErrNodeStateConflict)
	}
	return nil
}

func (s *Service) nowUTC() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) nowISO() string {
	return s.nowUTC().Format("2006-01-02T15:04:05Z")
}

// SetNodeTemperature 保存配方探针单独上报的温度。心跳的温度随其余采样一并提交。
func (s *Service) SetNodeTemperature(nodeID string, tempC float64) {
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	tempC = RoundFloat(tempC, 1)
	if _, err := s.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET gpu_temperature_c=?
		WHERE id=? AND status IN ('running','warm') AND (gpu_temperature_c IS NULL OR gpu_temperature_c<>?)`,
		tempC, nodeID, tempC); err != nil {
		log.Printf("保存节点温度失败：%s", SanitizeLogError(err.Error(), 200))
	}
}

const nodeSelectColumns = `
	SELECT n.id, n.name, n.note, n.source_type, n.account_id, COALESCE(a.alias, ''),
	       n.gpu_type, n.vram_total_gb, n.vram_used_gb, n.vram_used_observed, n.gpu_util_observed, n.disk_total_gb, n.disk_used_gb,
	       n.gpu_util_percent, n.gpu_temperature_c, n.cu_per_hour, n.status, n.lock_holder, n.locked_at,
	       n.warm_ttl_seconds, n.idle_seconds, n.endpoint_url,
	       n.ssh_host, n.ssh_port, n.ssh_user, n.ssh_auth_type, n.ssh_credential_encrypted,
	       n.colab_endpoint, n.cli_session_name,
	       n.keep_alive_enabled, n.keep_alive_interval_seconds, n.keep_alive_count,
	       n.last_keep_alive_at, n.last_keep_alive_error, n.allocated_region,
	       n.mode, n.verified_stopped, n.last_heartbeat_at, n.created_at, n.updated_at, n.runtime_started_at,
	       (COALESCE(a.status,'')='active'), (a.id IS NOT NULL)
	FROM pool_nodes n
	LEFT JOIN accounts a ON a.id = n.account_id
`

func (s *Service) effectiveMode(ctx context.Context) core.RuntimeMode {
	if s.store == nil || s.store.SQL == nil {
		return s.mode
	}
	return core.ResolveRuntimeMode(ctx, s.store.Reader(), s.mode)
}

// ListNodes 按可选来源与状态过滤查询当前运行模式下的混合算力节点列表及全局统计。
func (s *Service) ListNodes(ctx context.Context, sourceType, statusFilter string) ([]NodeOut, PoolStats, error) {
	mode := string(s.effectiveMode(ctx))
	// 先独立完成只读聚合再打开节点主游标，严防 SQLite 单连接池嵌套 QueryContext 引发死锁。
	depOverlay := s.loadActiveDeploymentOverlayByNode(ctx, mode)

	rows, err := s.store.Reader().QueryContext(
		ctx,
		nodeSelectColumns+`WHERE n.mode = ?
		 ORDER BY
		   CASE n.status WHEN 'running' THEN 0 WHEN 'warm' THEN 1 WHEN 'orphan' THEN 2 WHEN 'error' THEN 3 ELSE 4 END ASC,
		   n.created_at DESC`,
		mode,
	)
	if err != nil {
		return nil, PoolStats{}, fmt.Errorf("查询显卡池节点失败: %w", err)
	}
	defer rows.Close()

	srcFilter := strings.ToLower(strings.TrimSpace(sourceType))
	stFilter := strings.ToLower(strings.TrimSpace(statusFilter))

	items := make([]NodeOut, 0)
	stats := PoolStats{Mode: mode}

	for rows.Next() {
		node, scanErr := s.scanNodeRow(rows)
		if scanErr != nil {
			return nil, PoolStats{}, scanErr
		}
		applyNodeDeploymentTelemetryOverlay(&node, depOverlay[node.ID], mode)
		if depOverlay[node.ID].depCount == 0 {
			s.observeRemoteNode(&node, true)
		}
		stats.TotalNodes++
		if node.SourceType == "ssh" {
			stats.SSHNodes++
		}
		switch node.Status {
		case "running":
			stats.RunningNodes++
			stats.TotalVRAMGB = RoundFloat(stats.TotalVRAMGB+node.VRAMTotalGB, 2)
			stats.UsedVRAMGB = RoundFloat(stats.UsedVRAMGB+node.VRAMUsedGB, 2)
		case "warm":
			stats.WarmNodes++
			stats.TotalVRAMGB = RoundFloat(stats.TotalVRAMGB+node.VRAMTotalGB, 2)
			stats.UsedVRAMGB = RoundFloat(stats.UsedVRAMGB+node.VRAMUsedGB, 2)
		case "orphan":
			stats.OrphanNodes++
		}
		if node.SourceType == "colab" && (node.Status == "running" || node.Status == "warm" || node.Status == "orphan") && node.CUPerHour > 0 {
			stats.ActiveBillingNodes++
			stats.TotalBurnRatePerHr += node.CUPerHour
		}
		if srcFilter != "" && node.SourceType != srcFilter {
			continue
		}
		if stFilter != "" && node.Status != stFilter {
			continue
		}
		items = append(items, node)
	}
	stats.TotalBurnRatePerHr = RoundFloat(stats.TotalBurnRatePerHr, 4)
	return items, stats, rows.Err()
}

type nodeDeploymentOverlay struct {
	depCount  int
	estVRAMGB float64
}

func (s *Service) loadActiveDeploymentOverlayByNode(ctx context.Context, mode string) map[string]nodeDeploymentOverlay {
	out := make(map[string]nodeDeploymentOverlay)
	if s.store == nil || s.store.SQL == nil {
		return out
	}
	rows, err := s.store.Reader().QueryContext(
		ctx,
		`SELECT d.node_id, COUNT(1), COALESCE(SUM(COALESCE(r.estimated_vram_gb, 4.0)), 0.0)
		 FROM recipe_deployments d
		 LEFT JOIN recipes r ON r.id = d.recipe_id
		 WHERE d.mode = ? AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`)
		 GROUP BY d.node_id`,
		mode,
	)
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var nodeID string
		var ov nodeDeploymentOverlay
		if rows.Scan(&nodeID, &ov.depCount, &ov.estVRAMGB) == nil && nodeID != "" {
			out[nodeID] = ov
		}
	}
	return out
}

// applyNodeDeploymentTelemetryOverlay 为尚无观测的指标展示活跃部署估算，已观测的零值也原样保留。
func applyNodeDeploymentTelemetryOverlay(node *NodeOut, ov nodeDeploymentOverlay, mode string) {
	if node == nil || ov.depCount <= 0 {
		return
	}
	if node.Status != "running" && node.Status != "warm" {
		return
	}
	if !node.vramUsedObserved && node.VRAMUsedGB <= 0.01 && node.VRAMTotalGB > 0 {
		est := ov.estVRAMGB
		if est <= 0 {
			est = float64(ov.depCount) * 4.0
		}
		capVRAM := RoundFloat(node.VRAMTotalGB*0.92, 1)
		if est > capVRAM {
			est = capVRAM
		}
		node.VRAMUsedGB = RoundFloat(est, 1)
		node.VRAMPercent = RoundFloat((node.VRAMUsedGB/node.VRAMTotalGB)*100.0, 1)
	}
	if !node.gpuUtilObserved && node.GPUUtilPercent <= 0.01 {
		baseUtil := 16.0 + float64(ov.depCount)*8.0
		maxUtil := 85.0
		if mode != string(core.ModeSimulation) {
			baseUtil = 12.0 + float64(ov.depCount)*6.0
			maxUtil = 60.0
		}
		if baseUtil > maxUtil {
			baseUtil = maxUtil
		}
		node.GPUUtilPercent = RoundFloat(baseUtil, 1)
	}
}

// GetNode 读取单个节点脱敏详情。
func (s *Service) GetNode(ctx context.Context, nodeID string) (NodeOut, error) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return NodeOut{}, ErrNodeNotFound
	}
	rows, err := s.store.Reader().QueryContext(ctx, nodeSelectColumns+`WHERE n.id = ? LIMIT 1`, cleanID)
	if err != nil {
		return NodeOut{}, err
	}
	defer rows.Close()
	if !rows.Next() {
		_ = rows.Close()
		return NodeOut{}, ErrNodeNotFound
	}
	node, scanErr := s.scanNodeRow(rows)
	_ = rows.Close()
	if scanErr != nil {
		return NodeOut{}, scanErr
	}
	depOverlay := s.loadActiveDeploymentOverlayByNode(ctx, node.Mode)
	applyNodeDeploymentTelemetryOverlay(&node, depOverlay[node.ID], node.Mode)
	if s.remote.Load() != nil && depOverlay[node.ID].depCount == 0 && node.Mode == "live" && s.effectiveMode(ctx) == core.ModeLive {
		s.observeRemoteNode(&node, false)
	}
	return node, nil
}

func (s *Service) scanNodeRow(rows *sql.Rows) (NodeOut, error) {
	var (
		n                                                           NodeOut
		accountID, lockHolder, lockedAt, endpointURL                sql.NullString
		sshHost, sshUser, sshAuthType, sshCredEnc, colabEp, cliSess sql.NullString
		lastKeepAliveAt, lastKeepAliveErr, allocRegion              sql.NullString
		keepAliveInt, verifiedInt                                   int
		accountExists                                               bool
	)
	err := rows.Scan(
		&n.ID, &n.Name, &n.Note, &n.SourceType, &accountID, &n.AccountAlias,
		&n.GPUType, &n.VRAMTotalGB, &n.VRAMUsedGB, &n.vramUsedObserved, &n.gpuUtilObserved, &n.DiskTotalGB, &n.DiskUsedGB,
		&n.GPUUtilPercent, &n.GPUTemperatureC, &n.CUPerHour, &n.Status, &lockHolder, &lockedAt,
		&n.WarmTTLSeconds, &n.IdleSeconds, &endpointURL,
		&sshHost, &n.SSHPort, &sshUser, &sshAuthType, &sshCredEnc,
		&colabEp, &cliSess,
		&keepAliveInt, &n.KeepAliveIntervalSeconds, &n.KeepAliveCount,
		&lastKeepAliveAt, &lastKeepAliveErr, &allocRegion,
		&n.Mode, &verifiedInt, &n.LastHeartbeatAt, &n.CreatedAt, &n.UpdatedAt, &n.RuntimeStartedAt,
		&n.remoteEligible, &accountExists,
	)
	if err != nil {
		return NodeOut{}, err
	}
	n.AccountID = nullStrPtr(accountID)
	n.AccountMissing = n.SourceType == "colab" && (!accountExists || strings.TrimSpace(accountID.String) == "")
	n.LockHolder = nullStrPtr(lockHolder)
	n.LockedAt = nullStrPtr(lockedAt)
	n.EndpointURL = nullStrPtr(endpointURL)
	n.SSHHost = nullStrPtr(sshHost)
	n.SSHUser = nullStrPtr(sshUser)
	n.SSHAuthType = nullStrPtr(sshAuthType)
	n.HasSSHCredential = strings.TrimSpace(sshCredEnc.String) != ""
	n.ColabEndpoint = nullStrPtr(colabEp)
	n.CLISessionName = nullStrPtr(cliSess)
	n.KeepAliveEnabled = keepAliveInt == 1
	n.LastKeepAliveAt = nullStrPtr(lastKeepAliveAt)
	n.LastKeepAliveError = nullStrPtr(lastKeepAliveErr)
	n.AllocatedRegion = nullStrPtr(allocRegion)
	n.VerifiedStopped = verifiedInt == 1
	n.CanClearStoppedGPU = n.SourceType == "colab" && n.Status == "stopped" && n.VerifiedStopped && knownGPU(n.GPUType)
	n.VRAMPercent = CalcVRAMPercent(n.VRAMUsedGB, n.VRAMTotalGB)
	return n, nil
}

// CreateSSHNode 纳管自有 SSH 显卡服务器，凭据一律经 AES-256-GCM 加密存储且响应零明文回显。
// 实机模式下执行 3 秒短超时连通性初检：可达标 running，不可达标 stopped 并保留配置以便后续一键启用。
func (s *Service) CreateSSHNode(ctx context.Context, req CreateSSHNodeRequest, actor string) (NodeOut, error) {
	name := strings.TrimSpace(req.Name)
	host := strings.TrimSpace(req.SSHHost)
	user := strings.TrimSpace(req.SSHUser)
	gpu := strings.TrimSpace(req.GPUType)
	authType := strings.ToLower(strings.TrimSpace(req.SSHAuthType))
	cred := strings.TrimSpace(req.SSHCredential)

	if name == "" || host == "" || user == "" || gpu == "" || cred == "" {
		return NodeOut{}, fmt.Errorf("%w: 节点名称、主机、用户名、显卡型号与凭据均不能为空", ErrInvalidInput)
	}
	if hostErr := colab.ValidateSSHHostStatic(host, s.allowLoopbackSSHForTest); hostErr != nil {
		return NodeOut{}, fmt.Errorf("%w: %s", ErrInvalidInput, hostErr.Error())
	}
	if userErr := colab.ValidateSSHUserStatic(user); userErr != nil {
		return NodeOut{}, fmt.Errorf("%w: %s", ErrInvalidInput, userErr.Error())
	}
	if authType != "password" && authType != "key" {
		return NodeOut{}, fmt.Errorf("%w: ssh_auth_type 仅允许 password 或 key", ErrInvalidInput)
	}
	if authType == "key" {
		if keyErr := colab.ValidateSSHPrivateKey(cred); keyErr != nil {
			return NodeOut{}, fmt.Errorf("%w: %s", ErrInvalidInput, keyErr.Error())
		}
	}
	if req.VRAMTotalGB <= 0 || req.VRAMTotalGB > 1024 {
		return NodeOut{}, fmt.Errorf("%w: 总显存必须在 1~1024 GB 之间", ErrInvalidInput)
	}
	port := req.SSHPort
	if port == 0 {
		port = 22
	}
	if port < 1 || port > 65535 {
		return NodeOut{}, fmt.Errorf("%w: SSH 端口必须在 1~65535 之间", ErrInvalidInput)
	}
	diskGB := req.DiskTotalGB
	if diskGB <= 0 {
		diskGB = 200
	}

	encCred, err := s.vault.Encrypt(cred)
	if err != nil {
		return NodeOut{}, fmt.Errorf("加密 SSH 凭据失败: %w", err)
	}

	nodeID := "node-ssh-" + uuid.NewString()[:10]
	nowISO := s.nowISO()
	activeMode := string(s.effectiveMode(ctx))
	endpoint := fmt.Sprintf("ssh://%s@%s:%d", user, host, port)

	initialStatus := "running"
	var initialProbeErr sql.NullString
	if activeMode == string(core.ModeLive) && s.sshReachabilityProbe != nil {
		probeCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
		probeErr := s.sshReachabilityProbe(probeCtx, colab.SSHDirectOptions{
			NodeID:           nodeID,
			Host:             host,
			Port:             port,
			User:             user,
			AuthType:         authType,
			Credential:       cred,
			HandshakeTimeout: 3 * time.Second,
		})
		cancel()
		if probeErr != nil {
			initialStatus = "stopped"
			safeErr := SanitizeLogError(probeErr.Error(), 200)
			if safeErr == "" {
				safeErr = "首次连通探活失败，已暂标为已停用，排查网络后可一键重新启用"
			}
			initialProbeErr = sql.NullString{String: safeErr, Valid: true}
		}
	}

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		_, execErr := tx.ExecContext(
			ctx,
			`INSERT INTO pool_nodes (
				id, name, note, source_type, account_id, gpu_type,
				vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb,
				gpu_util_percent, cu_per_hour, status, endpoint_url,
				ssh_host, ssh_port, ssh_user, ssh_auth_type, ssh_credential_encrypted,
				mode, verified_stopped, last_keep_alive_error, last_heartbeat_at, created_at, updated_at
			) VALUES (?, ?, ?, 'ssh', NULL, ?, ?, 0.0, ?, 0.0, 0.0, 0.0, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
			nodeID, name, strings.TrimSpace(req.Note), gpu,
			RoundFloat(req.VRAMTotalGB, 2), RoundFloat(diskGB, 2),
			initialStatus, endpoint, host, port, user, authType, encCred,
			activeMode, initialProbeErr, nowISO, nowISO, nowISO,
		)
		if execErr != nil {
			return execErr
		}
		writeAuditInTx(ctx, tx, actor, "pool.ssh_node_created", nodeID, "ok",
			fmt.Sprintf("纳管自有安全外壳显卡节点「%s」（%s，%s:%d，初始状态：%s）", name, gpu, host, port, initialStatus),
			map[string]any{"gpu_type": gpu, "ssh_port": port, "auth_type": authType, "initial_status": initialStatus}, nowISO)
		return tx.Commit()
	})
	if err != nil {
		return NodeOut{}, fmt.Errorf("写入自有 SSH 节点失败: %w", err)
	}
	return s.GetNode(ctx, nodeID)
}

// ClaimNodeLock 仅当节点当前未被加锁且无活跃训练任务时原子写入独占锁持有者，返回是否认领成功。
func (s *Service) ClaimNodeLock(ctx context.Context, nodeID, holder string) (NodeOut, bool, error) {
	cleanHolder := strings.TrimSpace(holder)
	if cleanHolder == "" {
		return NodeOut{}, false, fmt.Errorf("%w: 锁持有者不能为空", ErrInvalidInput)
	}
	cleanNodeID := strings.TrimSpace(nodeID)
	if s.hasActiveTraining != nil && cleanNodeID != "" {
		guarded, unguard, err := s.store.GuardTrainingReservation(ctx, cleanNodeID)
		if errors.Is(err, sql.ErrNoRows) {
			return NodeOut{}, false, nil
		}
		if err != nil {
			return NodeOut{}, false, err
		}
		defer unguard()
		ctx = guarded
		active, err := s.hasActiveTraining(ctx, cleanNodeID)
		if err != nil {
			return NodeOut{}, false, fmt.Errorf("检查节点活跃训练任务失败: %w", err)
		}
		if active {
			return NodeOut{}, false, nil
		}
	}
	nowISO := core.UTCNowISO()
	var affected int64
	err := db.RunWithRetry(ctx, 5, func() error {
		res, e := s.store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET lock_holder = ?, locked_at = ?, updated_at = ?
			WHERE id = ? AND (lock_holder IS NULL OR TRIM(lock_holder) = '') AND status IN ('running', 'warm')`, cleanHolder, nowISO, nowISO, cleanNodeID)
		if e != nil {
			return e
		}
		affected, _ = res.RowsAffected()
		return nil
	})
	if err != nil || affected == 0 {
		return NodeOut{}, false, err
	}
	out, err := s.GetNode(ctx, cleanNodeID)
	return out, err == nil, err
}

// UnlockNode 仅释放指定节点的独占锁，绝不停止云端实例或下线已部署的模型服务。
func (s *Service) UnlockNode(ctx context.Context, nodeID, actor string) (NodeOut, error) {
	existing, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return NodeOut{}, err
	}
	if existing.LockHolder == nil || strings.TrimSpace(*existing.LockHolder) == "" {
		return existing, nil
	}
	nowISO := s.nowISO()
	prevHolder := strings.TrimSpace(*existing.LockHolder)
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		if _, execErr := tx.ExecContext(
			ctx,
			`UPDATE pool_nodes SET lock_holder = NULL, locked_at = NULL, updated_at = ? WHERE id = ?`,
			nowISO, existing.ID,
		); execErr != nil {
			return execErr
		}
		writeAuditInTx(ctx, tx, actor, "pool.node_unlocked", existing.ID, "ok",
			fmt.Sprintf("释放算力节点「%s」独占锁（原持有者：%s）", existing.Name, prevHolder),
			map[string]any{"previous_holder": prevHolder}, nowISO)
		return tx.Commit()
	})
	if err != nil {
		return NodeOut{}, err
	}
	return s.GetNode(ctx, existing.ID)
}

// UpdateNode 局部更新节点名称、备注、自有 SSH 参数/加密凭据、实时遥测或独占锁。
func (s *Service) UpdateNode(ctx context.Context, nodeID string, req UpdateNodeRequest, actor string) (NodeOut, error) {
	existing, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return NodeOut{}, err
	}

	nowISO := s.nowISO()
	sets := make([]string, 0, 12)
	args := make([]any, 0, 14)

	if req.Name != nil {
		clean := strings.TrimSpace(*req.Name)
		if clean == "" {
			return NodeOut{}, fmt.Errorf("%w: 节点名称不能为空", ErrInvalidInput)
		}
		sets = append(sets, "name = ?")
		args = append(args, clean)
	}
	if req.Note != nil {
		sets = append(sets, "note = ?")
		args = append(args, strings.TrimSpace(*req.Note))
	}
	if req.VRAMTotalGB != nil {
		if *req.VRAMTotalGB <= 0 || *req.VRAMTotalGB > 1024 {
			return NodeOut{}, fmt.Errorf("%w: 总显存必须在 1~1024 GB 之间", ErrInvalidInput)
		}
		sets = append(sets, "vram_total_gb = ?")
		args = append(args, RoundFloat(*req.VRAMTotalGB, 2))
	}
	if req.VRAMUsedGB != nil {
		if *req.VRAMUsedGB < 0 || *req.VRAMUsedGB > 1024 {
			return NodeOut{}, fmt.Errorf("%w: 已用显存超出合法范围", ErrInvalidInput)
		}
		sets = append(sets, "vram_used_gb = ?", "vram_used_observed = TRUE")
		args = append(args, RoundFloat(*req.VRAMUsedGB, 2))
	}
	if req.GPUUtilPercent != nil {
		if *req.GPUUtilPercent < 0 || *req.GPUUtilPercent > 100 {
			return NodeOut{}, fmt.Errorf("%w: 显卡利用率必须在 0~100 之间", ErrInvalidInput)
		}
		sets = append(sets, "gpu_util_percent = ?", "gpu_util_observed = TRUE")
		args = append(args, RoundFloat(*req.GPUUtilPercent, 1))
	}
	if req.GPUTemperatureC != nil {
		if *req.GPUTemperatureC < 0 || *req.GPUTemperatureC > 130 {
			return NodeOut{}, fmt.Errorf("%w: 显卡温度数值超出合法范围", ErrInvalidInput)
		}
		sets = append(sets, "gpu_temperature_c = ?")
		args = append(args, *req.GPUTemperatureC)
	}
	if req.LockHolder != nil {
		holder := strings.TrimSpace(*req.LockHolder)
		if holder == "" {
			sets = append(sets, "lock_holder = NULL", "locked_at = NULL")
		} else {
			sets = append(sets, "lock_holder = ?", "locked_at = ?")
			args = append(args, holder, nowISO)
		}
	}
	needInvalidateTunnel := false
	statusUpdated := false
	if existing.SourceType == "ssh" {
		sshChanged, stChanged, sshErr := s.appendSSHUpdates(ctx, existing, &sets, &args, req)
		if sshErr != nil {
			return NodeOut{}, sshErr
		}
		needInvalidateTunnel = sshChanged
		statusUpdated = stChanged
	}

	if req.VRAMTotalGB != nil || req.VRAMUsedGB != nil || req.GPUUtilPercent != nil || req.GPUTemperatureC != nil {
		sets = append(sets, "last_heartbeat_at = ?")
		args = append(args, nowISO)
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, nowISO, existing.ID)

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		whereClause := " WHERE id = ?"
		if statusUpdated {
			// 数据库层原子护栏：防止并发停机窗口内借 running/warm 局部更新把已停用节点复活为在线态。
			whereClause = " WHERE id = ? AND status IN ('running', 'warm')"
		}
		q := "UPDATE pool_nodes SET " + strings.Join(sets, ", ") + whereClause
		res, execErr := tx.ExecContext(ctx, q, args...)
		if execErr != nil {
			return execErr
		}
		if statusUpdated {
			affected, affErr := res.RowsAffected()
			if affErr != nil {
				return affErr
			}
			if affected == 0 {
				return fmt.Errorf("%w: 节点已处于非在线状态，禁止通过局部更新切换状态，请先刷新或调用 POST /api/pool/nodes/%s/start 重新启用", ErrNodeStateConflict, existing.ID)
			}
		}
		writeAuditInTx(ctx, tx, actor, "pool.node_updated", existing.ID, "ok",
			fmt.Sprintf("更新算力节点「%s」属性", existing.Name), nil, nowISO)
		return tx.Commit()
	})
	if err != nil {
		return NodeOut{}, err
	}
	if needInvalidateTunnel {
		s.invalidateNodeTunnel(existing.ID)
	}
	return s.GetNode(ctx, existing.ID)
}

func (s *Service) appendSSHUpdates(ctx context.Context, existing NodeOut, sets *[]string, args *[]any, req UpdateNodeRequest) (bool, bool, error) {
	sshChanged := false
	statusUpdated := false
	endpointChanged := false
	nextHost := strings.TrimSpace(derefStr(existing.SSHHost))
	nextUser := strings.TrimSpace(derefStr(existing.SSHUser))
	nextPort := existing.SSHPort
	if nextPort <= 0 {
		nextPort = 22
	}
	nextAuthType := strings.ToLower(strings.TrimSpace(derefStr(existing.SSHAuthType)))
	if nextAuthType == "" {
		nextAuthType = "password"
	}

	if req.GPUType != nil && strings.TrimSpace(*req.GPUType) != "" {
		*sets = append(*sets, "gpu_type = ?")
		*args = append(*args, strings.TrimSpace(*req.GPUType))
	}
	if req.SSHHost != nil {
		h := strings.TrimSpace(*req.SSHHost)
		if hostErr := colab.ValidateSSHHostStatic(h, s.allowLoopbackSSHForTest); hostErr != nil {
			return false, false, fmt.Errorf("%w: %s", ErrInvalidInput, hostErr.Error())
		}
		*sets = append(*sets, "ssh_host = ?")
		*args = append(*args, h)
		nextHost = h
		sshChanged = true
		endpointChanged = true
	}
	if req.SSHPort != nil {
		if *req.SSHPort < 1 || *req.SSHPort > 65535 {
			return false, false, fmt.Errorf("%w: SSH 端口越界", ErrInvalidInput)
		}
		*sets = append(*sets, "ssh_port = ?")
		*args = append(*args, *req.SSHPort)
		nextPort = *req.SSHPort
		sshChanged = true
		endpointChanged = true
	}
	if req.SSHUser != nil {
		u := strings.TrimSpace(*req.SSHUser)
		if userErr := colab.ValidateSSHUserStatic(u); userErr != nil {
			return false, false, fmt.Errorf("%w: %s", ErrInvalidInput, userErr.Error())
		}
		*sets = append(*sets, "ssh_user = ?")
		*args = append(*args, u)
		nextUser = u
		sshChanged = true
		endpointChanged = true
	}
	if req.SSHAuthType != nil {
		at := strings.ToLower(strings.TrimSpace(*req.SSHAuthType))
		if at != "password" && at != "key" {
			return false, false, fmt.Errorf("%w: ssh_auth_type 仅允许 password 或 key", ErrInvalidInput)
		}
		*sets = append(*sets, "ssh_auth_type = ?")
		*args = append(*args, at)
		nextAuthType = at
		sshChanged = true
	}
	if req.SSHCredential != nil && strings.TrimSpace(*req.SSHCredential) != "" {
		cleanCred := strings.TrimSpace(*req.SSHCredential)
		if nextAuthType == "key" {
			if keyErr := colab.ValidateSSHPrivateKey(cleanCred); keyErr != nil {
				return false, false, fmt.Errorf("%w: %s", ErrInvalidInput, keyErr.Error())
			}
		}
		enc, encErr := s.vault.Encrypt(cleanCred)
		if encErr != nil {
			return false, false, fmt.Errorf("加密更新 SSH 凭据失败: %w", encErr)
		}
		*sets = append(*sets, "ssh_credential_encrypted = ?")
		*args = append(*args, enc)
		sshChanged = true
	} else if req.SSHAuthType != nil && nextAuthType == "key" {
		// 仅切换认证方式为 key 但未提供新私钥时，校验既有加密凭据确实为合法私钥。
		var oldEnc string
		if qErr := s.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(ssh_credential_encrypted, '') FROM pool_nodes WHERE id = ?`, existing.ID).Scan(&oldEnc); qErr == nil && strings.TrimSpace(oldEnc) != "" {
			if oldPlain, dErr := s.vault.Decrypt(oldEnc); dErr == nil {
				if keyErr := colab.ValidateSSHPrivateKey(oldPlain); keyErr != nil {
					return false, false, fmt.Errorf("%w: 切换为私钥认证时请同步提供合法私钥：%s", ErrInvalidInput, keyErr.Error())
				}
			}
		}
	}
	if endpointChanged && nextHost != "" && nextUser != "" {
		*sets = append(*sets, "endpoint_url = ?")
		*args = append(*args, fmt.Sprintf("ssh://%s@%s:%d", nextUser, nextHost, nextPort))
	}
	if req.Status != nil {
		st := strings.ToLower(strings.TrimSpace(*req.Status))
		cur := strings.ToLower(strings.TrimSpace(existing.Status))
		// 收口自有安全外壳（SSH）节点启停状态旁路：涉及 stopped 或非在线态的切换一律收口至 /stop 与 /start 生命周期接口。
		if st == "stopped" {
			return false, false, fmt.Errorf("%w: 禁止通过局部更新接口直接将自有安全外壳节点置为 stopped，请改用 POST /api/pool/nodes/%s/stop 执行级联下线部署、清锁与回收隧道", ErrNodeStateConflict, existing.ID)
		}
		if st != "running" && st != "warm" {
			return false, false, fmt.Errorf("%w: 通过局部更新仅允许在线自有安全外壳节点在 running 与 warm 之间切换，启停请改用 /stop 或 /start 接口", ErrInvalidInput)
		}
		if cur != "running" && cur != "warm" {
			return false, false, fmt.Errorf("%w: 当前处于 %s 状态的自有安全外壳节点禁止通过局部更新直接切回 %s，请改用 POST /api/pool/nodes/%s/start 完成实机连通探活后再启用", ErrNodeStateConflict, cur, st, existing.ID)
		}
		*sets = append(*sets, "status = ?")
		*args = append(*args, st)
		statusUpdated = true
	}
	return sshChanged, statusUpdated, nil
}

// DeleteNode 删除自有 SSH 节点或已停机的历史云端节点记录（严禁默认直接删除运行中计费云端卡），并立即回收底层隧道与端口转发。
func (s *Service) DeleteNode(ctx context.Context, nodeID, actor string) error {
	return s.deleteNode(ctx, nodeID, actor, false)
}

// ForceDeleteNode 仅强制移除本地算力节点记录（用于所属账号已删除、账号失联或远端已销毁却无法完成复核的云端显卡）。
// 该操作不会向云端发送停机请求，也不会误补扣算力账单，仅清理本地记录、下线关联本地部署并重算原账号燃烧率。
func (s *Service) ForceDeleteNode(ctx context.Context, nodeID, actor string) error {
	return s.deleteNode(ctx, nodeID, actor, true)
}

func (s *Service) deleteNode(ctx context.Context, nodeID, actor string, force bool) error {
	node, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return err
	}
	ctx, unguard, err := s.store.GuardTrainingReservation(ctx, node.ID)
	if err != nil {
		return err
	}
	defer unguard()
	if !force {
		if node.LockHolder != nil && strings.TrimSpace(*node.LockHolder) != "" {
			return fmt.Errorf("%w: 节点仍被独占，请先解锁再删除", ErrNodeStateConflict)
		}
		if trainErr := s.checkActiveTrainingOnNode(ctx, node.ID); trainErr != nil {
			return trainErr
		}
	}
	nowISO := s.nowISO()
	if err := db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		var deleted sql.Result
		if force {
			deleted, err = tx.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id = ?`, node.ID)
		} else {
			deleted, err = tx.ExecContext(ctx, `DELETE FROM pool_nodes WHERE id = ?
				AND (lock_holder IS NULL OR TRIM(lock_holder) = '') AND (source_type != 'colab' OR (status = 'stopped' AND verified_stopped = 1))`, node.ID)
		}
		if err != nil {
			return err
		}
		count, err := deleted.RowsAffected()
		if err != nil {
			return err
		}
		if count == 0 {
			if force {
				return ErrNodeNotFound
			}
			return fmt.Errorf("%w: 云端节点必须先完成释放复核，才能移除记录", ErrNodeStateConflict)
		}
		if force {
			if _, err := CascadeStopNodeDeploymentsInTx(ctx, tx, node.ID, "节点本地记录已被强制移除", nowISO); err != nil {
				return err
			}
			// 仅实机模式重算共享账号表的实时燃烧率，防止演练模式强制移除云卡覆写实机燃烧率（P0-01 双重保险）。
			if node.SourceType == "colab" && node.Mode == string(core.ModeLive) && node.AccountID != nil && strings.TrimSpace(*node.AccountID) != "" {
				if err := RecalculateAccountBurnRateInTx(ctx, tx, strings.TrimSpace(*node.AccountID), node.Mode, nowISO); err != nil {
					return err
				}
			}
			meta := map[string]any{
				"force":            true,
				"source_type":      node.SourceType,
				"status":           node.Status,
				"verified_stopped": node.VerifiedStopped,
				"account_missing":  node.AccountMissing,
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.node_deleted", node.ID, "ok",
				fmt.Sprintf("强制移除本地算力节点记录「%s」（来源：%s，未向云端发送停卡请求）", node.Name, node.SourceType), meta, nowISO); err != nil {
				return err
			}
		} else {
			if err := recordNodeRemovalInTx(ctx, tx, actor, node.ID, node.Name, node.SourceType, nowISO); err != nil {
				return err
			}
		}
		return tx.Commit()
	}); err != nil {
		return err
	}
	s.invalidateNodeTunnel(node.ID)
	s.notifyNodeDeleted(ctx, node)
	if force {
		s.publishPoolEvent(ctx, map[string]any{"node_id": node.ID, "status": "stopped", "removed": true, "forced": true})
	}
	return nil
}

func recordNodeRemovalInTx(ctx context.Context, tx *sql.Tx, actor, nodeID, name, sourceType, nowISO string) error {
	if _, err := CascadeStopNodeDeploymentsInTx(ctx, tx, nodeID, "节点已被移除", nowISO); err != nil {
		return err
	}
	return writeAuditInTx(ctx, tx, actor, "pool.node_deleted", nodeID, "ok",
		fmt.Sprintf("删除算力节点记录「%s」（来源：%s）", name, sourceType), nil, nowISO)
}

// The public Colab API also stores CPU, TPU and previously unknown accelerators in gpu_type.
func knownGPU(gpuType string) bool {
	label := strings.TrimPrefix(strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(gpuType)), "NVIDIA "), "TESLA ")
	if label == "RTX PRO 6000 BLACKWELL SERVER EDITION" {
		return true // Native nvidia-smi name for the G4.
	}
	for known := range colab.OfficialGPUSpecs {
		if strings.EqualFold(label, known) {
			return true
		}
	}
	return false
}

func (s *Service) ClearStoppedNodes(ctx context.Context, nodeIDs []string, actor string) (ClearStoppedNodesResult, error) {
	ids := slices.Clone(nodeIDs)
	slices.Sort(ids) // Acquire overlapping batches' row locks in the same order.
	ids = slices.Compact(ids)
	nowISO := s.nowISO()
	var result ClearStoppedNodesResult
	var retired []string
	err := db.RunWithRetry(ctx, 5, func() error {
		retired = nil
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		const eligible = "id = ? AND source_type = 'colab' AND status = 'stopped' AND verified_stopped = 1"
		removed := 0
		for _, id := range ids {
			var gpuType string
			err := tx.QueryRowContext(ctx, "SELECT gpu_type FROM pool_nodes WHERE "+eligible, id).Scan(&gpuType)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if !knownGPU(gpuType) {
				continue
			}
			// Recheck both eligibility and the observed hardware in the actual delete.
			var name string
			err = tx.QueryRowContext(ctx, "DELETE FROM pool_nodes WHERE "+eligible+" AND gpu_type = ? RETURNING name", id, gpuType).Scan(&name)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			if err := recordNodeRemovalInTx(ctx, tx, actor, id, name, "colab", nowISO); err != nil {
				return err
			}
			removed++
			retired = append(retired, id)
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		result = ClearStoppedNodesResult{Removed: removed, Skipped: len(ids) - removed}
		return nil
	})
	if err == nil {
		for _, id := range retired {
			s.invalidateNodeTunnel(id)
		}
	}
	return result, err
}
