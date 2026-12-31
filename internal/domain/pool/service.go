// 本文件实现混合算力池核心领域服务：节点查询与遥测汇总、自有 SSH 显卡节点增删改。
package pool

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"math"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// TopicPoolEvents 算力池状态变化与保活告警广播主题。
const TopicPoolEvents = "pool.events"

// Service 承载混合算力池领域全部业务逻辑。
type Service struct {
	store      *db.Store
	vault      *core.Vault
	bus        bus.EventBus
	distLock   bus.DistLock
	mode       core.RuntimeMode
	operator   ColabRuntimeOperator
	nowFunc    func() time.Time
	remote     atomic.Pointer[remoteNodeCache]
	autoVerify *autoVerifyManager

	onNodeInvalidated       func(nodeID string)
	onNodeDeleted           func(ctx context.Context, node NodeOut)
	onSSHHostChanged        func(ctx context.Context, oldNode NodeOut)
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
	svc := &Service{
		store:      store,
		vault:      vault,
		bus:        eventBus,
		distLock:   distLock,
		mode:       mode,
		operator:   operator,
		nowFunc:    func() time.Time { return time.Now().UTC() },
		autoVerify: newAutoVerifyManager(),
	}
	return svc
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

// SetOnSSHHostChanged 注入自有安全外壳节点修改主机地址或端口后的旧地址清理回调（如清理孤立主机指纹）。
func (s *Service) SetOnSSHHostChanged(fn func(ctx context.Context, oldNode NodeOut)) {
	s.onSSHHostChanged = fn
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
	s.InvalidateRemoteNodeLocal(cleanID)
	if s.onNodeInvalidated != nil {
		s.onNodeInvalidated(cleanID)
	}
}

func (s *Service) notifyNodeDeleted(ctx context.Context, node NodeOut) {
	if s != nil && s.onNodeDeleted != nil && strings.TrimSpace(node.ID) != "" {
		s.onNodeDeleted(ctx, node)
	}
}

func (s *Service) notifySSHHostChanged(ctx context.Context, oldNode NodeOut) {
	if s != nil && s.onSSHHostChanged != nil && strings.TrimSpace(oldNode.ID) != "" {
		s.onSSHHostChanged(ctx, oldNode)
	}
}

// 未装配训练服务时仍从主库核验，不能把缺少回调视为没有训练。
func (s *Service) checkActiveTrainingOnNode(ctx context.Context, nodeID string) error {
	if s == nil {
		return ErrNodeNotFound
	}
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return nil
	}
	var active bool
	var err error
	if s.hasActiveTraining != nil {
		active, err = s.hasActiveTraining(ctx, cleanID)
	} else {
		err = s.store.SQL.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM training_jobs WHERE node_id=? AND status IN ('preparing','training','saving') AND finished_at='')`, cleanID).Scan(&active)
	}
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

const nodeSelectColumns = `
	SELECT n.id, n.name, n.note, n.source_type, n.account_id, COALESCE(a.alias, ''),
	       n.gpu_type, n.vram_total_gb, n.vram_used_gb, n.vram_used_observed, n.gpu_util_observed,n.gpu_sample_revision, n.disk_total_gb, n.disk_used_gb,
	       n.ram_total_gb, n.ram_avail_gb, n.ram_observed,
	       n.gpu_util_percent, n.gpu_temperature_c, n.cu_per_hour, COALESCE(n.zero_cu_t4, 0) != 0, n.status, n.lock_holder, n.locked_at,
	       n.warm_ttl_seconds, n.idle_seconds, n.endpoint_url,
	       n.ssh_host, n.ssh_port, n.ssh_user, n.ssh_auth_type, n.ssh_credential_encrypted,
	       n.colab_endpoint, n.cli_session_name,
	       n.keep_alive_enabled, n.keep_alive_interval_seconds, n.keep_alive_count,
	       n.last_keep_alive_at, n.last_keep_alive_error, n.allocated_region,
	       n.mode, n.verified_stopped, n.last_heartbeat_at, n.created_at, n.updated_at, n.runtime_started_at, n.stopped_at,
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
	now := s.nowUTC()
	serverNowISO := now.Format(time.RFC3339)
	// 先独立完成只读聚合再打开节点主游标，严防 SQLite 单连接池嵌套 QueryContext 引发死锁。
	depOverlay := s.loadActiveDeploymentOverlayByNode(ctx, mode)
	runwayOverview, _ := ledger.ComputePoolRunwayOverview(ctx, s.store.Reader(), mode, now)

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
		node.ServerNow = serverNowISO
		if node.SourceType == "colab" && (node.Status == "running" || node.Status == "warm" || node.Status == "orphan" || (node.Status == "stopped" && !node.VerifiedStopped)) &&
			node.CUPerHour > 0 && node.AccountID != nil && *node.AccountID != "" {
			if detail, ok := runwayOverview.AccountDetails[*node.AccountID]; ok && detail.CurrentRunwayHours != nil {
				v := *detail.CurrentRunwayHours
				node.EstimatedRunwayHours = &v
			}
		}
		applyNodeDeploymentTelemetryOverlay(&node, depOverlay[node.ID], mode)
		if depOverlay[node.ID].depCount == 0 && node.SourceType == "colab" && node.Mode == string(core.ModeLive) && (node.Status == "running" || node.Status == "warm") {
			s.observeRemoteNode(&node, true)
		}
		// 72 小时对账留痕的已确认停机云卡单独计入 RetainedStoppedNodes，不污染有效纳管总数 TotalNodes。
		if node.SourceType == "colab" && node.Status == "stopped" && node.VerifiedStopped {
			stats.RetainedStoppedNodes++
		} else {
			stats.TotalNodes++
		}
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
		if node.SourceType == "colab" && (node.Status == "running" || node.Status == "warm" || node.Status == "orphan" || (node.Status == "stopped" && !node.VerifiedStopped)) && node.CUPerHour > 0 {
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

// NodesWithActiveDeployments 返回当前运行模式下承载活跃模型部署的节点集合，供自动领卡优先避开。
func (s *Service) NodesWithActiveDeployments(ctx context.Context) map[string]bool {
	overlay := s.loadActiveDeploymentOverlayByNode(ctx, string(s.effectiveMode(ctx)))
	out := make(map[string]bool, len(overlay))
	for id, ov := range overlay {
		if ov.depCount > 0 {
			out[id] = true
		}
	}
	return out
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
	if rows.Err() != nil {
		return make(map[string]nodeDeploymentOverlay)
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
	node, _, err := s.getNodeSnapshot(ctx, nodeID)
	return node, err
}

// getNodeSnapshot 原子读取单节点脱敏视图与加密安全外壳凭据快照（密文仅限包内比较并交换，不写入对外结构）。
func (s *Service) getNodeSnapshot(ctx context.Context, nodeID string) (NodeOut, string, error) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return NodeOut{}, "", ErrNodeNotFound
	}
	rows, err := s.store.Reader().QueryContext(ctx, nodeSelectColumns+`WHERE n.id = ? LIMIT 1`, cleanID)
	if err != nil {
		return NodeOut{}, "", err
	}
	defer rows.Close()
	if !rows.Next() {
		rowErr := rows.Err()
		_ = rows.Close()
		if rowErr != nil {
			return NodeOut{}, "", rowErr
		}
		return NodeOut{}, "", ErrNodeNotFound
	}
	node, sshCredEnc, scanErr := s.scanNodeRowWithCred(rows)
	_ = rows.Close()
	if scanErr != nil {
		return NodeOut{}, "", scanErr
	}
	depOverlay := s.loadActiveDeploymentOverlayByNode(ctx, node.Mode)
	applyNodeDeploymentTelemetryOverlay(&node, depOverlay[node.ID], node.Mode)
	now := s.nowUTC()
	node.ServerNow = now.Format(time.RFC3339)
	if node.SourceType == "colab" && (node.Status == "running" || node.Status == "warm" || node.Status == "orphan" || (node.Status == "stopped" && !node.VerifiedStopped)) &&
		node.CUPerHour > 0 && node.AccountID != nil && *node.AccountID != "" {
		if runwayOverview, rErr := ledger.ComputePoolRunwayOverview(ctx, s.store.Reader(), node.Mode, now); rErr == nil {
			if detail, ok := runwayOverview.AccountDetails[*node.AccountID]; ok && detail.CurrentRunwayHours != nil {
				v := *detail.CurrentRunwayHours
				node.EstimatedRunwayHours = &v
			}
		}
	}
	if s.remote.Load() != nil && depOverlay[node.ID].depCount == 0 && node.Mode == "live" && s.effectiveMode(ctx) == core.ModeLive {
		s.observeRemoteNode(&node, false)
	}
	return node, sshCredEnc, nil
}

func (s *Service) scanNodeRow(rows *sql.Rows) (NodeOut, error) {
	n, _, err := s.scanNodeRowWithCred(rows)
	return n, err
}

func (s *Service) scanNodeRowWithCred(rows *sql.Rows) (NodeOut, string, error) {
	var (
		n                                                           NodeOut
		accountID, lockHolder, lockedAt, endpointURL                sql.NullString
		sshHost, sshUser, sshAuthType, sshCredEnc, colabEp, cliSess sql.NullString
		lastKeepAliveAt, lastKeepAliveErr, allocRegion, stoppedAt   sql.NullString
		keepAliveInt, verifiedInt                                   int
		accountExists                                               bool
	)
	err := rows.Scan(
		&n.ID, &n.Name, &n.Note, &n.SourceType, &accountID, &n.AccountAlias,
		&n.GPUType, &n.VRAMTotalGB, &n.VRAMUsedGB, &n.vramUsedObserved, &n.gpuUtilObserved, &n.gpuSampleRevision, &n.DiskTotalGB, &n.DiskUsedGB,
		&n.RAMTotalGB, &n.RAMAvailGB, &n.RAMObserved,
		&n.GPUUtilPercent, &n.GPUTemperatureC, &n.CUPerHour, &n.ZeroCUT4, &n.Status, &lockHolder, &lockedAt,
		&n.WarmTTLSeconds, &n.IdleSeconds, &endpointURL,
		&sshHost, &n.SSHPort, &sshUser, &sshAuthType, &sshCredEnc,
		&colabEp, &cliSess,
		&keepAliveInt, &n.KeepAliveIntervalSeconds, &n.KeepAliveCount,
		&lastKeepAliveAt, &lastKeepAliveErr, &allocRegion,
		&n.Mode, &verifiedInt, &n.LastHeartbeatAt, &n.CreatedAt, &n.UpdatedAt, &n.RuntimeStartedAt, &stoppedAt,
		&n.remoteEligible, &accountExists,
	)
	if err != nil {
		return NodeOut{}, "", err
	}
	n.ramTotalStored = n.RAMTotalGB
	// 未完成远端系统内存实测的云端显卡若库内总内存为 0，则按权威规格表展示保守可用内存基线，同时保持 RAMObserved=false。
	if n.SourceType == "colab" && !n.RAMObserved && n.RAMTotalGB <= 0 {
		if usableRAM := colab.UsableRAMForGPU(n.GPUType); usableRAM > 0 {
			n.RAMTotalGB = usableRAM
		}
	}
	n.AccountID = nullStrPtr(accountID)
	n.VerifiedStopped = verifiedInt == 1
	isRetainedStoppedCloud := n.SourceType == "colab" && n.Status == "stopped" && n.VerifiedStopped
	// 72 小时对账留痕的已确认停机云卡在删号后属正常留痕，不得误标为高危无主幽灵卡（E-05）。
	n.AccountMissing = n.SourceType == "colab" && !isRetainedStoppedCloud && (!accountExists || strings.TrimSpace(accountID.String) == "")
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
	n.StoppedAt = nullStrPtr(stoppedAt)
	// 所有已确认停止的云端实例（含 CPU/TPU/新型号显卡）均允许清理，不再按 knownGPU 硬过滤（POOL-09）。
	n.CanClearStoppedGPU = isRetainedStoppedCloud
	n.VRAMPercent = CalcVRAMPercent(n.VRAMUsedGB, n.VRAMTotalGB)
	return n, sshCredEnc.String, nil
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
	if math.IsNaN(req.RAMTotalGB) || math.IsInf(req.RAMTotalGB, 0) || req.RAMTotalGB < 0 || req.RAMTotalGB > 16384 {
		return NodeOut{}, fmt.Errorf("%w: 主机系统总内存必须在 0~16384 GiB 之间", ErrInvalidInput)
	}
	ramTotalGB := RoundFloat(req.RAMTotalGB, 2)

	encCred, err := s.vault.Encrypt(cred)
	if err != nil {
		return NodeOut{}, fmt.Errorf("加密 SSH 凭据失败: %w", err)
	}

	nodeID := "node-ssh-" + uuid.NewString()[:10]
	nowISO := s.nowISO()
	activeMode := string(s.effectiveMode(ctx))
	endpoint := fmt.Sprintf("ssh://%s@%s:%d", user, host, port)

	initialStatus := "running"
	initialStoppedAt := ""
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
			initialStoppedAt = nowISO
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
				ram_total_gb, ram_avail_gb, ram_observed,
				gpu_util_percent, cu_per_hour, status, stopped_at, endpoint_url,
				ssh_host, ssh_port, ssh_user, ssh_auth_type, ssh_credential_encrypted,
				mode, verified_stopped, last_keep_alive_error, last_heartbeat_at, created_at, updated_at
			) VALUES (?, ?, ?, 'ssh', NULL, ?, ?, 0.0, ?, 0.0, ?, 0.0, FALSE, 0.0, 0.0, ?, ?, ?, ?, ?, ?, ?, ?, ?, 0, ?, ?, ?, ?)`,
			nodeID, name, strings.TrimSpace(req.Note), gpu,
			RoundFloat(req.VRAMTotalGB, 2), RoundFloat(diskGB, 2), ramTotalGB,
			initialStatus, initialStoppedAt, endpoint, host, port, user, authType, encCred,
			activeMode, initialProbeErr, nowISO, nowISO, nowISO,
		)
		if execErr != nil {
			return execErr
		}
		if err := writeAuditInTx(ctx, tx, actor, "pool.ssh_node_created", nodeID, "ok",
			fmt.Sprintf("纳管自有安全外壳显卡节点「%s」（%s，%s:%d，初始状态：%s）", name, gpu, host, port, initialStatus),
			map[string]any{"gpu_type": gpu, "ssh_port": port, "auth_type": authType, "initial_status": initialStatus}, nowISO); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return NodeOut{}, fmt.Errorf("写入自有 SSH 节点失败: %w", err)
	}
	return s.GetNode(ctx, nodeID)
}

// claimTrainingGuardTokenPrefix 标识由 ClaimNodeLock 登记的短时认领保护令牌前缀：
// 对 training.reserveNode（查全表 COUNT）同样生效以阻断并发开训，但 ClaimNodeLock 自身写事务仅被非认领型维护保护（停机/删卡/重置）阻断，
// 避免多智能体并发认领同一空闲卡时互相误判为外部维护而双双落败。
const claimTrainingGuardTokenPrefix = "claim:"

// guardClaimTrainingReservation 在 ClaimNodeLock 回调检查期间向 training_node_guards 写入带 claim: 前缀的保护记录，
// 语义与 db.Store.GuardTrainingReservation 等价，完成后独立释放。
func (s *Service) guardClaimTrainingReservation(ctx context.Context, nodeID string) (context.Context, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	token := claimTrainingGuardTokenPrefix + uuid.NewString()
	err := db.RunWithRetry(ctx, 3, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		if s.store.Dialect == db.DialectPostgres {
			var locked string
			if err := tx.QueryRowContext(ctx, "SELECT id FROM pool_nodes WHERE id = ? FOR UPDATE", nodeID).Scan(&locked); err != nil {
				return err
			}
		}
		now := time.Now()
		if s.store.Dialect == db.DialectPostgres {
			if err := tx.QueryRowContext(ctx, "SELECT clock_timestamp()").Scan(&now); err != nil {
				return err
			}
		}
		if _, err = tx.ExecContext(ctx, "DELETE FROM training_node_guards WHERE expires_at <= ?", now.Unix()); err != nil {
			return err
		}
		// 两种数据库均在写入保护记录时校验节点仍存在，缺卡返回 sql.ErrNoRows，避免登记孤儿保护。
		var stored string
		if err = tx.QueryRowContext(ctx, `INSERT INTO training_node_guards(token,node_id,expires_at)
 SELECT ?,id,? FROM pool_nodes WHERE id=? RETURNING token`, token, now.Add(6*time.Minute).Unix(), nodeID).Scan(&stored); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		cancel()
		return nil, nil, err
	}
	return ctx, func() {
		cancel()
		finish, done := context.WithTimeout(context.Background(), 5*time.Second)
		defer done()
		if err := db.RunWithRetry(finish, 3, func() error {
			_, err := s.store.SQL.ExecContext(finish, "DELETE FROM training_node_guards WHERE token = ?", token)
			return err
		}); err != nil {
			log.Printf("认领保护暂未释放，将在租期结束后自动失效（节点=%s）：%s", nodeID, SanitizeLogError(err.Error(), 200))
		}
	}, nil
}

// ClaimNodeLock 在同一写事务内原子校验运行模式、在线态、无独占锁、无活跃训练任务及无外部非认领型维护保护（training_node_guards），
// 消除与训练预留之间的跨事务 TOCTOU 竞态，同时确保多并发认领同一空闲卡严格恰有 1 胜 N-1 负，返回是否认领成功。
func (s *Service) ClaimNodeLock(ctx context.Context, nodeID, holder string) (NodeOut, bool, error) {
	cleanHolder := strings.TrimSpace(holder)
	if cleanHolder == "" {
		return NodeOut{}, false, fmt.Errorf("%w: 锁持有者不能为空", ErrInvalidInput)
	}
	cleanNodeID := strings.TrimSpace(nodeID)
	if cleanNodeID == "" {
		return NodeOut{}, false, nil
	}
	if s.hasActiveTraining != nil {
		guarded, unguard, err := s.guardClaimTrainingReservation(ctx, cleanNodeID)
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
	activeMode := string(s.effectiveMode(ctx))
	nowISO := s.nowISO()
	var claimed bool
	var out NodeOut
	err := db.RunWithRetry(ctx, 5, func() error {
		claimed = false
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		nodeQuery := `SELECT status, mode, COALESCE(lock_holder, '') FROM pool_nodes WHERE id = ?`
		if s.store.Dialect == db.DialectPostgres {
			// 与 training.reserveNode 保持相同行锁顺序（先锁 pool_nodes 行），彻底消除并发 TOCTOU。
			nodeQuery += ` FOR UPDATE`
		}
		var nodeStatus, nodeMode, curHolder string
		if err := tx.QueryRowContext(ctx, nodeQuery, cleanNodeID).Scan(&nodeStatus, &nodeMode, &curHolder); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return nil
			}
			return err
		}
		if nodeMode != activeMode || (nodeStatus != "running" && nodeStatus != "warm") || strings.TrimSpace(curHolder) != "" {
			return nil
		}

		// 在同一写事务内复核活跃训练任务，阻断与 training.reserveNode 的并发竞态。
		var activeJobs int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM training_jobs WHERE node_id = ? AND status IN ('preparing', 'training', 'saving') AND finished_at = ''`,
			cleanNodeID,
		).Scan(&activeJobs); err != nil {
			return err
		}
		if activeJobs > 0 {
			return nil
		}

		// 在同一写事务内仅拦截外部非认领型维护保护（如停机/删卡/重置登记的普通令牌），
		// 并发认领彼此通过 pool_nodes 行锁与 lock_holder='' 原子竞争，保证严格 1 胜 N-1 负不双败。
		guardNow := time.Now()
		if s.store.Dialect == db.DialectPostgres {
			if err := tx.QueryRowContext(ctx, `SELECT clock_timestamp()`).Scan(&guardNow); err != nil {
				return err
			}
		}
		var externalMaintenanceGuards int
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(1) FROM training_node_guards WHERE node_id = ? AND expires_at > ? AND token NOT LIKE ?`,
			cleanNodeID, guardNow.Unix(), claimTrainingGuardTokenPrefix+"%",
		).Scan(&externalMaintenanceGuards); err != nil {
			return err
		}
		if externalMaintenanceGuards > 0 {
			return nil
		}

		res, execErr := tx.ExecContext(ctx, `UPDATE pool_nodes SET lock_holder = ?, locked_at = ?, updated_at = ?
			WHERE id = ? AND mode = ? AND (lock_holder IS NULL OR TRIM(lock_holder) = '') AND status IN ('running', 'warm')`,
			cleanHolder, nowISO, nowISO, cleanNodeID, activeMode)
		if execErr != nil {
			return execErr
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		if affected == 0 {
			return nil
		}
		// 在提交前读取脱敏快照。回查失败与认领一起回滚，避免返回错误但留下独占锁。
		rows, err := tx.QueryContext(ctx, nodeSelectColumns+`WHERE n.id=?`, cleanNodeID)
		if err != nil {
			return err
		}
		defer rows.Close()
		if !rows.Next() {
			if err := rows.Err(); err != nil {
				return err
			}
			return ErrNodeNotFound
		}
		out, err = s.scanNodeRow(rows)
		if err != nil {
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		claimed = true
		return nil
	})
	if err != nil || !claimed {
		return NodeOut{}, false, err
	}
	return out, true, nil
}

// UnlockNodeByHolder 按预期持有者执行原子比较并交换（CAS）释放独占锁（供 MCP WithNodeUnlocker 等并发路径使用）：
// - 节点不存在返回 false, ErrNodeNotFound；跨模式操作返回 false, ErrNodeStateConflict；
// - expectedHolder 非空且节点当前被其他持有者独占，拒绝误解并返回 false, ErrNodeStateConflict；
// - 节点当前已无独占锁，幂等返回 false, nil；
// - 命中持有者（或 expectedHolder 为空强制解锁）成功释放独占锁并返回 true, nil。
func (s *Service) UnlockNodeByHolder(ctx context.Context, id, expectedHolder string) (bool, error) {
	return s.unlockNodeAtomic(ctx, id, expectedHolder, "admin")
}

// UnlockNodeByHolderInMode 仅供已知节点原运行模式与明确锁持有者的补偿回滚调用（例如领卡后复核期间全局运行模式并发切换）：
//   - nodeMode 与 expectedHolder 均必须非空，否则返回 ErrNodeStateConflict；
//   - 按指定原模式与精确持有者执行原子 CAS 解锁（WHERE id=? AND mode=? AND TRIM(COALESCE(lock_holder,”))=?），
//     不受全局 runtime_mode 并发切换阻断，同时不放宽外部 UnlockNodeByHolder 的跨模式拦截契约；
//   - 节点不存在返回 ErrNodeNotFound；模式或持有者失配返回 ErrNodeStateConflict；已无锁则幂等返回 nil。
func (s *Service) UnlockNodeByHolderInMode(ctx context.Context, id, nodeMode, expectedHolder string) error {
	cleanID := strings.TrimSpace(id)
	if cleanID == "" {
		return ErrNodeNotFound
	}
	wantMode := strings.TrimSpace(nodeMode)
	if wantMode == "" {
		return fmt.Errorf("%w: 按原模式补偿解锁必须指定节点所属运行模式", ErrNodeStateConflict)
	}
	wantHolder := strings.TrimSpace(expectedHolder)
	if wantHolder == "" {
		return fmt.Errorf("%w: 按原模式补偿解锁必须指定锁持有者", ErrNodeStateConflict)
	}
	nowISO := s.nowISO()
	return db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		nodeQuery := `SELECT name, mode, COALESCE(lock_holder, '') FROM pool_nodes WHERE id = ?`
		if s.store.Dialect == db.DialectPostgres {
			nodeQuery += ` FOR UPDATE`
		}
		var nodeName, dbMode, rawHolder string
		if err := tx.QueryRowContext(ctx, nodeQuery, cleanID).Scan(&nodeName, &dbMode, &rawHolder); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNodeNotFound
			}
			return err
		}
		if dbMode != wantMode {
			return fmt.Errorf("%w: 节点属于 %s 模式，与指定补偿模式（%s）不一致，已拒绝解锁", ErrNodeStateConflict, dbMode, wantMode)
		}
		curHolder := strings.TrimSpace(rawHolder)
		if curHolder == "" {
			return nil
		}
		if curHolder != wantHolder {
			return fmt.Errorf("%w: 节点当前由「%s」独占，与传入的持有者「%s」不一致，已拒绝误解锁", ErrNodeStateConflict, curHolder, wantHolder)
		}

		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE pool_nodes SET lock_holder = NULL, locked_at = NULL, updated_at = ?
			 WHERE id = ? AND mode = ? AND TRIM(COALESCE(lock_holder, '')) = ?`,
			nowISO, cleanID, wantMode, wantHolder,
		)
		if execErr != nil {
			return execErr
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		if affected == 0 {
			return fmt.Errorf("%w: 独占锁持有状态已变更，请刷新后重试", ErrNodeStateConflict)
		}
		if err := writeAuditInTx(ctx, tx, "admin", "pool.node_unlocked", cleanID, "ok",
			fmt.Sprintf("释放算力节点「%s」独占锁（原持有者：%s，模式：%s）", nodeName, curHolder, wantMode),
			map[string]any{"previous_holder": curHolder, "mode": wantMode}, nowISO); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// UnlockNode 仅释放指定节点的独占锁，绝不停止云端实例或下线已部署的模型服务。
func (s *Service) UnlockNode(ctx context.Context, nodeID, actor string) (NodeOut, error) {
	if _, err := s.unlockNodeAtomic(ctx, nodeID, "", actor); err != nil {
		return NodeOut{}, err
	}
	return s.GetNode(ctx, strings.TrimSpace(nodeID))
}

func (s *Service) unlockNodeAtomic(ctx context.Context, nodeID, expectedHolder, actor string) (bool, error) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return false, ErrNodeNotFound
	}
	wantHolder := strings.TrimSpace(expectedHolder)
	activeMode := string(s.effectiveMode(ctx))
	nowISO := s.nowISO()
	var unlocked bool
	err := db.RunWithRetry(ctx, 5, func() error {
		unlocked = false
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()

		nodeQuery := `SELECT name, mode, COALESCE(lock_holder, '') FROM pool_nodes WHERE id = ?`
		if s.store.Dialect == db.DialectPostgres {
			nodeQuery += ` FOR UPDATE`
		}
		var nodeName, nodeMode, rawHolder string
		if err := tx.QueryRowContext(ctx, nodeQuery, cleanID).Scan(&nodeName, &nodeMode, &rawHolder); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				return ErrNodeNotFound
			}
			return err
		}
		if nodeMode != activeMode {
			return fmt.Errorf("%w: 节点属于 %s 模式，与当前运行模式（%s）不一致，已拒绝跨模式解锁", ErrNodeStateConflict, nodeMode, activeMode)
		}
		curHolder := strings.TrimSpace(rawHolder)
		if curHolder == "" {
			return nil
		}
		if wantHolder != "" && curHolder != wantHolder {
			return fmt.Errorf("%w: 节点当前由「%s」独占，与传入的持有者「%s」不一致，已拒绝误解锁", ErrNodeStateConflict, curHolder, wantHolder)
		}

		res, execErr := tx.ExecContext(
			ctx,
			`UPDATE pool_nodes SET lock_holder = NULL, locked_at = NULL, updated_at = ?
			 WHERE id = ? AND mode = ? AND (? = '' OR TRIM(COALESCE(lock_holder, '')) = ?)`,
			nowISO, cleanID, activeMode, wantHolder, wantHolder,
		)
		if execErr != nil {
			return execErr
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		if affected == 0 {
			return fmt.Errorf("%w: 独占锁持有状态已变更，请刷新后重试", ErrNodeStateConflict)
		}
		if err := writeAuditInTx(ctx, tx, actor, "pool.node_unlocked", cleanID, "ok",
			fmt.Sprintf("释放算力节点「%s」独占锁（原持有者：%s）", nodeName, curHolder),
			map[string]any{"previous_holder": curHolder}, nowISO); err != nil {
			return err
		}
		if err := tx.Commit(); err != nil {
			return err
		}
		unlocked = true
		return nil
	})
	if err != nil {
		return false, err
	}
	return unlocked, nil
}

// UpdateNode 局部更新节点名称、备注、自有 SSH 参数/加密凭据或实时遥测（严禁经本接口覆写独占锁）。
func (s *Service) UpdateNode(ctx context.Context, nodeID string, req UpdateNodeRequest, actor string) (NodeOut, error) {
	existing, existingSSHCredEnc, err := s.getNodeSnapshot(ctx, nodeID)
	if err != nil {
		return NodeOut{}, err
	}
	activeMode := string(s.effectiveMode(ctx))
	if existing.Mode != activeMode {
		return NodeOut{}, fmt.Errorf("%w: 节点属于 %s 模式，与当前运行模式（%s）不一致，已拒绝跨模式更新", ErrNodeStateConflict, existing.Mode, activeMode)
	}
	if req.LockHolder != nil {
		return NodeOut{}, fmt.Errorf("%w: 禁止通过局部更新接口直接修改独占锁，请改用专用认领/解锁接口", ErrInvalidInput)
	}
	if existing.SourceType != "ssh" &&
		(req.Status != nil || req.GPUType != nil || req.SSHHost != nil || req.SSHPort != nil ||
			req.SSHUser != nil || req.SSHAuthType != nil || req.SSHCredential != nil) {
		return NodeOut{}, fmt.Errorf("%w: 非自有安全外壳（SSH）节点不支持修改状态、显卡型号或安全外壳连接参数", ErrInvalidInput)
	}
	telemetryRequested := req.VRAMUsedGB != nil || req.GPUUtilPercent != nil || req.GPUTemperatureC != nil
	if existing.Status == "stopped" && telemetryRequested {
		return NodeOut{}, fmt.Errorf("%w: 已停机节点不支持写入在线显卡遥测", ErrNodeStateConflict)
	}

	nowISO := s.nowISO()
	sets := make([]string, 0, 12)
	args := make([]any, 0, 16)

	if req.Name != nil {
		clean := strings.TrimSpace(*req.Name)
		if clean == "" {
			return NodeOut{}, fmt.Errorf("%w: 节点名称不能为空", ErrInvalidInput)
		}
		if clean != existing.Name {
			sets = append(sets, "name = ?")
			args = append(args, clean)
		}
	}
	if req.Note != nil {
		cleanNote := strings.TrimSpace(*req.Note)
		if cleanNote != existing.Note {
			sets = append(sets, "note = ?")
			args = append(args, cleanNote)
		}
	}
	effectiveVRAMTotal := RoundFloat(existing.VRAMTotalGB, 2)
	if req.VRAMTotalGB != nil {
		if math.IsNaN(*req.VRAMTotalGB) || math.IsInf(*req.VRAMTotalGB, 0) || *req.VRAMTotalGB <= 0 || *req.VRAMTotalGB > 1024 {
			return NodeOut{}, fmt.Errorf("%w: 总显存必须在 1~1024 GB 之间", ErrInvalidInput)
		}
		roundedVRAM := RoundFloat(*req.VRAMTotalGB, 2)
		effectiveVRAMTotal = roundedVRAM
		if roundedVRAM != RoundFloat(existing.VRAMTotalGB, 2) {
			sets = append(sets, "vram_total_gb = ?")
			args = append(args, roundedVRAM)
		}
	}
	if req.VRAMUsedGB != nil {
		if math.IsNaN(*req.VRAMUsedGB) || math.IsInf(*req.VRAMUsedGB, 0) || *req.VRAMUsedGB < 0 || *req.VRAMUsedGB > 1024 {
			return NodeOut{}, fmt.Errorf("%w: 已用显存超出合法范围", ErrInvalidInput)
		}
		roundedUsed := RoundFloat(*req.VRAMUsedGB, 2)
		if effectiveVRAMTotal > 0 && roundedUsed > effectiveVRAMTotal {
			return NodeOut{}, fmt.Errorf("%w: 已用显存不能大于总显存容量", ErrInvalidInput)
		}
		sets = append(sets, "vram_used_gb = ?", "vram_used_observed = TRUE")
		args = append(args, roundedUsed)
	}
	if req.RAMTotalGB != nil {
		if math.IsNaN(*req.RAMTotalGB) || math.IsInf(*req.RAMTotalGB, 0) || *req.RAMTotalGB <= 0 || *req.RAMTotalGB > 16384 {
			return NodeOut{}, fmt.Errorf("%w: 主机系统总内存必须在 1~16384 GiB 之间", ErrInvalidInput)
		}
		roundedRAM := RoundFloat(*req.RAMTotalGB, 2)
		if roundedRAM != RoundFloat(existing.ramTotalStored, 2) {
			sets = append(sets, "ram_total_gb = ?", "ram_avail_gb = CASE WHEN ram_avail_gb > ? THEN ? ELSE ram_avail_gb END")
			args = append(args, roundedRAM, roundedRAM, roundedRAM)
		}
	}
	if req.GPUUtilPercent != nil {
		if math.IsNaN(*req.GPUUtilPercent) || math.IsInf(*req.GPUUtilPercent, 0) || *req.GPUUtilPercent < 0 || *req.GPUUtilPercent > 100 {
			return NodeOut{}, fmt.Errorf("%w: 显卡利用率必须在 0~100 之间", ErrInvalidInput)
		}
		sets = append(sets, "gpu_util_percent = ?", "gpu_util_observed = TRUE")
		args = append(args, RoundFloat(*req.GPUUtilPercent, 1))
	}
	if req.GPUTemperatureC != nil {
		if math.IsNaN(*req.GPUTemperatureC) || math.IsInf(*req.GPUTemperatureC, 0) || *req.GPUTemperatureC < 0 || *req.GPUTemperatureC > 130 {
			return NodeOut{}, fmt.Errorf("%w: 显卡温度数值超出合法范围", ErrInvalidInput)
		}
		sets = append(sets, "gpu_temperature_c = ?")
		args = append(args, RoundFloat(*req.GPUTemperatureC, 1))
	}
	needInvalidateTunnel := false
	statusUpdated := false
	sshHostOrPortChanged := false
	if existing.SourceType == "ssh" {
		oldHost := strings.TrimSpace(derefStr(existing.SSHHost))
		oldPort := existing.SSHPort
		if oldPort <= 0 {
			oldPort = 22
		}
		sshChanged, stChanged, sshErr := s.appendSSHUpdates(ctx, existing, &sets, &args, req)
		if sshErr != nil {
			return NodeOut{}, sshErr
		}
		needInvalidateTunnel = sshChanged
		statusUpdated = stChanged
		if req.SSHHost != nil && strings.TrimSpace(*req.SSHHost) != oldHost {
			sshHostOrPortChanged = true
		}
		if req.SSHPort != nil && *req.SSHPort != oldPort {
			sshHostOrPortChanged = true
		}
	}

	// 无任何实际变更时不执行写库，避免无意义推进 updated_at（POOL-11）。
	if len(sets) == 0 {
		return existing, nil
	}

	// 仅真实在线遥测更新心跳时间；改配断隧道时同步推进心跳与遥测修订号以拦截旧连接在途回执。
	if telemetryRequested {
		sets = append(sets, "last_heartbeat_at = ?")
		args = append(args, nowISO)
	}
	if telemetryRequested || needInvalidateTunnel {
		sets = append(sets, "gpu_revision=gpu_revision+1", "gpu_sample_revision=gpu_revision+1")
	}
	if needInvalidateTunnel {
		sets = append(sets,
			"heartbeat_revision=heartbeat_revision+1",
			"heartbeat_sample_revision=heartbeat_revision+1",
			"heartbeat_result_revision=heartbeat_revision+1",
		)
	}
	sets = append(sets, "updated_at = ?")
	args = append(args, nowISO, existing.ID, activeMode)

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		whereClause := " WHERE id = ? AND mode = ?"
		if statusUpdated {
			// 数据库层原子护栏：防止并发停机窗口内借 running/warm 局部更新把已停用节点复活为在线态。
			whereClause += " AND status IN ('running', 'warm')"
		} else if telemetryRequested {
			whereClause += " AND status <> 'stopped'"
		}
		// 认证方式、连接地址与加密凭据五元组必须基于同一快照更新，避免并发修改导致主机与凭据错配。
		writeArgs := args
		if existing.SourceType == "ssh" && (req.SSHAuthType != nil || req.SSHCredential != nil || needInvalidateTunnel) {
			whereClause += " AND COALESCE(ssh_auth_type,'')=? AND COALESCE(ssh_host,'')=? AND COALESCE(ssh_user,'')=? AND ssh_port=? AND COALESCE(ssh_credential_encrypted,'')=?"
			writeArgs = append(args, derefStr(existing.SSHAuthType), derefStr(existing.SSHHost), derefStr(existing.SSHUser), existing.SSHPort, existingSSHCredEnc)
		}
		q := "UPDATE pool_nodes SET " + strings.Join(sets, ", ") + whereClause
		res, execErr := tx.ExecContext(ctx, q, writeArgs...)
		if execErr != nil {
			return execErr
		}
		affected, affErr := res.RowsAffected()
		if affErr != nil {
			return affErr
		}
		if affected == 0 {
			var curStatus, curMode string
			qErr := tx.QueryRowContext(ctx, `SELECT status, mode FROM pool_nodes WHERE id = ?`, existing.ID).Scan(&curStatus, &curMode)
			if errors.Is(qErr, sql.ErrNoRows) {
				return ErrNodeNotFound
			}
			if qErr != nil {
				return qErr
			}
			if statusUpdated {
				return fmt.Errorf("%w: 节点已处于非在线状态，禁止通过局部更新切换状态，请先刷新或调用 POST /api/pool/nodes/%s/start 重新启用", ErrNodeStateConflict, existing.ID)
			}
			return fmt.Errorf("%w: 节点状态或运行模式已变更，本次更新未生效", ErrNodeStateConflict)
		}
		if err := writeAuditInTx(ctx, tx, actor, "pool.node_updated", existing.ID, "ok",
			fmt.Sprintf("更新算力节点「%s」属性", existing.Name), nil, nowISO); err != nil {
			return err
		}
		return tx.Commit()
	})
	if err != nil {
		return NodeOut{}, err
	}
	if needInvalidateTunnel {
		s.invalidateNodeTunnel(existing.ID)
	}
	if sshHostOrPortChanged {
		s.notifySSHHostChanged(ctx, existing)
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
	if req.SSHCredential != nil && strings.TrimSpace(*req.SSHCredential) == "" {
		return false, false, fmt.Errorf("%w: SSH 凭据不能为空白，保留原凭据请省略此字段", ErrInvalidInput)
	}

	if req.GPUType != nil && strings.TrimSpace(*req.GPUType) != "" && strings.TrimSpace(*req.GPUType) != existing.GPUType {
		*sets = append(*sets, "gpu_type = ?")
		*args = append(*args, strings.TrimSpace(*req.GPUType))
	}
	if req.SSHHost != nil {
		h := strings.TrimSpace(*req.SSHHost)
		if hostErr := colab.ValidateSSHHostStatic(h, s.allowLoopbackSSHForTest); hostErr != nil {
			return false, false, fmt.Errorf("%w: %s", ErrInvalidInput, hostErr.Error())
		}
		if nextHost != h {
			*sets = append(*sets, "ssh_host = ?")
			*args = append(*args, h)
			endpointChanged = true
			nextHost = h
		}
	}
	if req.SSHPort != nil {
		if *req.SSHPort < 1 || *req.SSHPort > 65535 {
			return false, false, fmt.Errorf("%w: SSH 端口越界", ErrInvalidInput)
		}
		if nextPort != *req.SSHPort {
			*sets = append(*sets, "ssh_port = ?")
			*args = append(*args, *req.SSHPort)
			endpointChanged = true
			nextPort = *req.SSHPort
		}
	}
	if req.SSHUser != nil {
		u := strings.TrimSpace(*req.SSHUser)
		if userErr := colab.ValidateSSHUserStatic(u); userErr != nil {
			return false, false, fmt.Errorf("%w: %s", ErrInvalidInput, userErr.Error())
		}
		if nextUser != u {
			*sets = append(*sets, "ssh_user = ?")
			*args = append(*args, u)
			endpointChanged = true
			nextUser = u
		}
	}
	if req.SSHAuthType != nil {
		at := strings.ToLower(strings.TrimSpace(*req.SSHAuthType))
		if at != "password" && at != "key" {
			return false, false, fmt.Errorf("%w: ssh_auth_type 仅允许 password 或 key", ErrInvalidInput)
		}
		if nextAuthType != at {
			if req.SSHCredential == nil {
				return false, false, fmt.Errorf("%w: 切换 SSH 认证方式必须提供新的对应凭据", ErrInvalidInput)
			}
			*sets = append(*sets, "ssh_auth_type = ?")
			*args = append(*args, at)
			nextAuthType = at
		}
	}
	if req.SSHCredential != nil {
		if nextAuthType != "password" && nextAuthType != "key" {
			return false, false, fmt.Errorf("%w: 请明确指定 SSH 认证方式", ErrInvalidInput)
		}
		cleanCred := strings.TrimSpace(*req.SSHCredential)
		if nextAuthType == "password" && strings.Contains(cleanCred, "PRIVATE KEY-----") {
			return false, false, fmt.Errorf("%w: 私钥不可用作 SSH 密码", ErrInvalidInput)
		}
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
	}
	sshChanged = sshChanged || endpointChanged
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
		if st != cur {
			*sets = append(*sets, "status = ?")
			*args = append(*args, st)
			statusUpdated = true
		}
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
	activeMode := string(s.effectiveMode(ctx))
	if node.Mode != activeMode {
		return fmt.Errorf("%w: 节点属于 %s 模式，与当前运行模式（%s）不一致，已拒绝跨模式删除", ErrNodeStateConflict, node.Mode, activeMode)
	}
	ctx, unguard, err := s.store.GuardTrainingReservation(ctx, node.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return ErrNodeNotFound
	}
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
	now := s.nowUTC()
	nowISO := now.Format("2006-01-02T15:04:05Z")
	nodeAccountID := strings.TrimSpace(derefStr(node.AccountID))
	unverifiedForceRisk := false
	if err := db.RunWithRetry(ctx, 5, func() error {
		unverifiedForceRisk = false
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer tx.Rollback()
		// 严格遵守全仓统一偏序：LockModelGatewayKeys -> accounts -> pool_nodes -> recipe_deployments -> gateway_keys。
		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		if node.SourceType == "colab" && node.Mode == string(core.ModeLive) && nodeAccountID != "" {
			if err := lockSettlementAccount(ctx, tx, s.store.Dialect, nodeAccountID); err != nil {
				return err
			}
		}
		var delStoppedAt, delEp, delStatus, delGPUType, delCreatedAt, delRuntimeStartedAt string
		var delCUPerHour float64
		var delVerified, delZeroCUT4 bool
		var delErr error
		if force {
			delErr = tx.QueryRowContext(ctx, `DELETE FROM pool_nodes
				WHERE id = ? AND mode = ? AND source_type = ? AND COALESCE(account_id, '') = ?
				RETURNING COALESCE(NULLIF(stopped_at, ''), updated_at), TRIM(COALESCE(colab_endpoint, '')), verified_stopped, status,
				          COALESCE(gpu_type, ''), cu_per_hour, COALESCE(zero_cu_t4, 0) != 0, COALESCE(created_at, ''), COALESCE(runtime_started_at, '')`,
				node.ID, activeMode, node.SourceType, nodeAccountID).Scan(
				&delStoppedAt, &delEp, &delVerified, &delStatus,
				&delGPUType, &delCUPerHour, &delZeroCUT4, &delCreatedAt, &delRuntimeStartedAt,
			)
		} else {
			delErr = tx.QueryRowContext(ctx, `DELETE FROM pool_nodes
				WHERE id = ? AND mode = ? AND source_type = ? AND COALESCE(account_id, '') = ?
				AND (lock_holder IS NULL OR TRIM(lock_holder) = '')
				AND NOT EXISTS (SELECT 1 FROM training_jobs WHERE node_id = pool_nodes.id AND status IN ('preparing', 'training', 'saving') AND finished_at = '')
				AND (source_type != 'colab' OR (status = 'stopped' AND verified_stopped = 1))
				RETURNING COALESCE(NULLIF(stopped_at, ''), updated_at), TRIM(COALESCE(colab_endpoint, '')), verified_stopped, status,
				          COALESCE(gpu_type, ''), cu_per_hour, COALESCE(zero_cu_t4, 0) != 0, COALESCE(created_at, ''), COALESCE(runtime_started_at, '')`,
				node.ID, activeMode, node.SourceType, nodeAccountID).Scan(
				&delStoppedAt, &delEp, &delVerified, &delStatus,
				&delGPUType, &delCUPerHour, &delZeroCUT4, &delCreatedAt, &delRuntimeStartedAt,
			)
		}
		if errors.Is(delErr, sql.ErrNoRows) {
			var exists bool
			if qErr := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pool_nodes WHERE id = ?)`, node.ID).Scan(&exists); qErr == nil && !exists {
				return ErrNodeNotFound
			}
			if force {
				return fmt.Errorf("%w: 节点归属或模式已变更，请刷新后重试强制移除", ErrNodeStateConflict)
			}
			return fmt.Errorf("%w: 节点当前仍被占用、归属已变更或云端节点尚未完成释放复核，无法移除记录", ErrNodeStateConflict)
		}
		if delErr != nil {
			return delErr
		}
		if node.SourceType == "colab" && node.Mode == string(core.ModeLive) && nodeAccountID != "" {
			if _, _, err := advanceAccountSyncRevisionInTx(ctx, tx, nodeAccountID); err != nil {
				return err
			}
		}
		if force {
			if _, err := CascadeStopNodeDeploymentsInTx(ctx, tx, node.ID, "节点本地记录已被强制移除", nowISO); err != nil {
				return err
			}
			// 仅实机模式重算共享账号表的实时燃烧率，防止演练模式强制移除云卡覆写实机燃烧率（P0-01 双重保险）。
			if node.SourceType == "colab" && node.Mode == string(core.ModeLive) && nodeAccountID != "" {
				if err := RecalculateAccountBurnRateInTx(ctx, tx, nodeAccountID, node.Mode, nowISO); err != nil {
					return err
				}
			}
			meta := buildDeletedCloudNodeAuditMeta(node.Mode, nodeAccountID, delEp, delStoppedAt, delVerified, delGPUType, delCUPerHour, delZeroCUT4, delCreatedAt, delRuntimeStartedAt)
			meta["force"] = true
			meta["source_type"] = node.SourceType
			meta["status"] = delStatus
			meta["account_missing"] = node.AccountMissing
			if !delVerified {
				delete(meta, "stopped_at")
			}
			// 若强制移除了尚未确认停机且所属账号仍存在的实机云卡，写入可核销待核对提示防幽灵扣费假安全。
			if node.SourceType == "colab" && node.Mode == string(core.ModeLive) && !delVerified && !node.AccountMissing && nodeAccountID != "" {
				var accAlias, accEmail string
				accErr := tx.QueryRowContext(ctx, `SELECT alias, email FROM accounts WHERE id = ?`, nodeAccountID).Scan(&accAlias, &accEmail)
				if accErr == nil {
					unverifiedForceRisk = true
					meta["unverified_billing_risk"] = true
					noticeMeta := map[string]any{
						"mode":          node.Mode,
						"account_id":    nodeAccountID,
						"account_alias": accAlias,
						"source_type":   "force_delete",
						"phase":         "pool_force_delete",
						"node_id":       node.ID,
					}
					if cleanEmail := strings.TrimSpace(accEmail); cleanEmail != "" {
						noticeMeta["owner"] = core.HashToken(strings.ToLower(cleanEmail))
					}
					if isRealCloudEndpoint(delEp) {
						noticeMeta["endpoint"] = delEp
					} else {
						noticeMeta["endpoint_is_label"] = true
						noticeMeta["claim_label"] = fmt.Sprintf("强制移除未确认停机卡「%s」", node.Name)
					}
					noticeDetail := fmt.Sprintf("强制移除未确认停机云卡「%s」，云端可能仍在计费，请核对官方会话或同步确认", node.Name)
					if err := writeAuditInTx(ctx, tx, actor, "racer.winner_unlocated", nodeAccountID, "warning",
						noticeDetail, noticeMeta, now.Format(time.RFC3339Nano)); err != nil {
						return err
					}
				} else if !errors.Is(accErr, sql.ErrNoRows) {
					return accErr
				}
			}
			detail := fmt.Sprintf("强制移除本地算力节点记录「%s」（来源：%s，未向云端发送停卡请求）", node.Name, node.SourceType)
			if unverifiedForceRisk {
				detail += "；云端可能仍在计费，已挂出待核对提示"
			}
			if err := writeAuditInTx(ctx, tx, actor, "pool.node_deleted", node.ID, "ok", detail, meta, nowISO); err != nil {
				return err
			}
		} else {
			if node.SourceType == "colab" && node.Mode == string(core.ModeLive) && nodeAccountID != "" {
				if err := RecalculateAccountBurnRateInTx(ctx, tx, nodeAccountID, node.Mode, nowISO); err != nil {
					return err
				}
			}
			var meta map[string]any
			if node.SourceType == "colab" {
				meta = buildDeletedCloudNodeAuditMeta(node.Mode, nodeAccountID, delEp, delStoppedAt, delVerified, delGPUType, delCUPerHour, delZeroCUT4, delCreatedAt, delRuntimeStartedAt)
			}
			if err := recordNodeRemovalWithMetaInTx(ctx, tx, actor, node.ID, node.Name, node.SourceType, meta, nowISO); err != nil {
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
		ev := map[string]any{"node_id": node.ID, "status": "stopped", "removed": true, "forced": true}
		if unverifiedForceRisk {
			ev["unverified_billing_risk"] = true
			ev["message"] = fmt.Sprintf("已强制移除未确认停机云卡「%s」，云端可能仍在计费，已启动自动云端核对", node.Name)
		}
		s.publishPoolEvent(ctx, ev)
		if unverifiedForceRisk && nodeAccountID != "" {
			s.NotifyUnlocatedVerifyRequested(ctx, []string{nodeAccountID}, "pool_force_delete")
		}
	}
	return nil
}

// buildDeletedCloudNodeAuditMeta 构造已删除云端节点的只读对账归因快照：
// 将「从显卡池列表隐藏已停机记录」与「72 小时对账窗口内的延迟实扣归因证据」分离，
// 保障用户单删、批量清空或自动清理后，延迟到账的谷歌官方扣费仍能按完整生命周期与费率准确归因。
func buildDeletedCloudNodeAuditMeta(
	mode, accountID, endpoint, stoppedAt string,
	verifiedStopped bool,
	gpuType string,
	cuPerHour float64,
	zeroCUT4 bool,
	createdAt, runtimeStartedAt string,
) map[string]any {
	meta := map[string]any{
		"mode":             mode,
		"verified_stopped": verifiedStopped,
		"gpu_type":         strings.TrimSpace(gpuType),
		"cu_per_hour":      RoundFloat(cuPerHour, 4),
		"zero_cu_t4":       zeroCUT4,
	}
	if cleanStop := strings.TrimSpace(stoppedAt); cleanStop != "" {
		meta["stopped_at"] = cleanStop
	}
	if cleanAcc := strings.TrimSpace(accountID); cleanAcc != "" {
		meta["account_id"] = cleanAcc
	}
	if cleanEp := strings.TrimSpace(endpoint); cleanEp != "" {
		meta["colab_endpoint"] = cleanEp
	}
	if cleanCreated := strings.TrimSpace(createdAt); cleanCreated != "" {
		meta["created_at"] = cleanCreated
	}
	if cleanRT := strings.TrimSpace(runtimeStartedAt); cleanRT != "" {
		meta["runtime_started_at"] = cleanRT
	}
	return meta
}

func recordNodeRemovalWithMetaInTx(ctx context.Context, tx *sql.Tx, actor, nodeID, name, sourceType string, meta map[string]any, nowISO string) error {
	if _, err := CascadeStopNodeDeploymentsInTx(ctx, tx, nodeID, "节点已被移除", nowISO); err != nil {
		return err
	}
	return writeAuditInTx(ctx, tx, actor, "pool.node_deleted", nodeID, "ok",
		fmt.Sprintf("删除算力节点记录「%s」（来源：%s）", name, sourceType), meta, nowISO)
}

const maxClearStoppedNodeIDs = 500

// ClearStoppedNodes 批量清除当前运行模式下已确认停止（verified_stopped=1）的云端记录（涵盖 CPU/TPU/新型号显卡）。
func (s *Service) ClearStoppedNodes(ctx context.Context, nodeIDs []string, actor string) (ClearStoppedNodesResult, error) {
	if len(nodeIDs) > maxClearStoppedNodeIDs {
		return ClearStoppedNodesResult{}, fmt.Errorf("%w: 单次批量清除节点数量不能超过 %d 个", ErrInvalidInput, maxClearStoppedNodeIDs)
	}
	return s.clearStoppedNodesInModeBefore(ctx, string(s.effectiveMode(ctx)), nodeIDs, actor, nil)
}

func (s *Service) clearStoppedNodesInMode(ctx context.Context, mode string, nodeIDs []string, actor string) (ClearStoppedNodesResult, error) {
	return s.clearStoppedNodesInModeBefore(ctx, mode, nodeIDs, actor, nil)
}

func (s *Service) clearStoppedNodesInModeBefore(ctx context.Context, mode string, nodeIDs []string, actor string, stoppedBefore *time.Time) (ClearStoppedNodesResult, error) {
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
		if err := db.LockModelGatewayKeys(ctx, tx, s.store); err != nil {
			return err
		}
		const staticScope = "id = ? AND mode = ? AND source_type = 'colab'"
		const eligible = staticScope + " AND status = 'stopped' AND verified_stopped = 1"
		// PostgreSQL 实机模式下严格遵循先 accounts 后 pool_nodes 锁序：预读仅按静态标识过滤，
		// 避免 READ COMMITTED 下并发停机提交后触发先删 pool_nodes 再更新未预锁 accounts 的逆序加锁；
		// SQLite 写事务已由全局单写锁串行化且 lockSettlementAccount 直接返回 nil，跳过该 N 次冗余点查。
		if s.store.Dialect == db.DialectPostgres && mode == string(core.ModeLive) && len(ids) > 0 {
			var lockAccounts []string
			for _, id := range ids {
				var accID string
				if qErr := tx.QueryRowContext(ctx, "SELECT COALESCE(account_id,'') FROM pool_nodes WHERE "+staticScope, id, mode).Scan(&accID); qErr == nil {
					if accID = strings.TrimSpace(accID); accID != "" {
						lockAccounts = append(lockAccounts, accID)
					}
				} else if !errors.Is(qErr, sql.ErrNoRows) {
					return qErr
				}
			}
			slices.Sort(lockAccounts)
			lockAccounts = slices.Compact(lockAccounts)
			for _, accID := range lockAccounts {
				if err := lockSettlementAccount(ctx, tx, s.store.Dialect, accID); err != nil {
					return err
				}
			}
		}
		removed := 0
		var affectedAccounts []string
		for _, id := range ids {
			// 自动清理传入 stoppedBefore 时，在写事务内按行复核 stopped_at 仍早于 72 小时截止时刻，防读写间隙误删窗内留痕。
			if stoppedBefore != nil && mode == string(core.ModeLive) {
				var curStoppedRaw string
				qErr := tx.QueryRowContext(ctx, "SELECT COALESCE(NULLIF(stopped_at,''), updated_at) FROM pool_nodes WHERE "+eligible, id, mode).Scan(&curStoppedRaw)
				if errors.Is(qErr, sql.ErrNoRows) {
					continue
				}
				if qErr != nil {
					return qErr
				}
				parsedStop, ok := parseISOUTC(strings.TrimSpace(curStoppedRaw))
				if !ok || !parsedStop.Before(*stoppedBefore) {
					continue
				}
			}
			var name, accID, ep, stoppedAt, gpuType, createdAt, runtimeStartedAt string
			var cuPerHour float64
			var zeroCUT4 bool
			err := tx.QueryRowContext(ctx, "DELETE FROM pool_nodes WHERE "+eligible+
				" RETURNING name, COALESCE(account_id,''), TRIM(COALESCE(colab_endpoint,'')), COALESCE(NULLIF(stopped_at,''), updated_at), "+
				"COALESCE(gpu_type,''), cu_per_hour, COALESCE(zero_cu_t4,0) != 0, COALESCE(created_at,''), COALESCE(runtime_started_at,'')",
				id, mode).Scan(&name, &accID, &ep, &stoppedAt, &gpuType, &cuPerHour, &zeroCUT4, &createdAt, &runtimeStartedAt)
			if err == sql.ErrNoRows {
				continue
			}
			if err != nil {
				return err
			}
			accID = strings.TrimSpace(accID)
			meta := buildDeletedCloudNodeAuditMeta(mode, accID, ep, stoppedAt, true, gpuType, cuPerHour, zeroCUT4, createdAt, runtimeStartedAt)
			if accID != "" && mode == string(core.ModeLive) {
				affectedAccounts = append(affectedAccounts, accID)
			}
			if err := recordNodeRemovalWithMetaInTx(ctx, tx, actor, id, name, "colab", meta, nowISO); err != nil {
				return err
			}
			removed++
			retired = append(retired, id)
		}
		slices.Sort(affectedAccounts)
		affectedAccounts = slices.Compact(affectedAccounts)
		for _, accID := range affectedAccounts {
			if _, _, err := advanceAccountSyncRevisionInTx(ctx, tx, accID); err != nil {
				return err
			}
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
