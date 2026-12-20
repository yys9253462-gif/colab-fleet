// 包 workbench 实现星穹算力台二代远程节点代码执行、历史记录与受控演练沙箱服务。
package workbench

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"path"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	// MaxSnippetsCount 单库允许保存的自定义常用命令书签上限。
	MaxSnippetsCount = core.WorkbenchSnippetLimit
	// DefaultExecTimeoutSec 默认单次命令执行超时秒数。
	DefaultExecTimeoutSec = 30
	// MaxExecTimeoutSec 单次命令执行允许的最大超时秒数（与前端对齐 600 秒）。
	MaxExecTimeoutSec = 600
	// MaxRemoteFileSizeBytes 远程文件读写单次体积上限（10 MB）。
	MaxRemoteFileSizeBytes = 10 * 1024 * 1024
	// MaxRemoteListEntries 单次远端目录浏览最多返回的条目上限，防止海量目录撑爆输出缓冲或触发超时。
	MaxRemoteListEntries = 2000
	// MaxSimFileNodes 演练模式内存文件沙箱最多保留的节点数量（超出时按最近访问时间淘汰）。
	MaxSimFileNodes = 64
	// MaxSimFilesPerNode 演练模式单个节点沙箱内最多允许存放的文件与目录总数。
	MaxSimFilesPerNode = 200
	// MaxSimBytesPerNode 演练模式单个节点沙箱允许占用的内存正文总字节上限（32 MB）。
	MaxSimBytesPerNode = 32 * 1024 * 1024
	// MaxSimTotalBytes 演练模式全部节点沙箱允许占用的全局内存正文总字节上限（128 MB）。
	MaxSimTotalBytes = 128 * 1024 * 1024
	// DefaultMaxTerminalsPerSession 单个管理员会话允许同时保持的交互终端连接上限。
	DefaultMaxTerminalsPerSession = 4
	// DefaultMaxTerminalsPerNode 单个算力节点允许同时保持的交互终端连接上限。
	DefaultMaxTerminalsPerNode = 8
	// DefaultMaxTerminalsGlobal 单个控制面实例允许同时保持的全局交互终端连接上限。
	DefaultMaxTerminalsGlobal = 32
	// DefaultMaxConcurrentExecPerNode 单个节点允许同时在途执行的命令上限，防止打满远端并发会话配额。
	DefaultMaxConcurrentExecPerNode = 4
	// MaxExecCodeBytes 单次工作台命令或脚本正文允许的最大字节数（120 KiB），
	// 为目录切换包装留出 4 KiB 后仍严格低于 Linux 单参数硬上限 MAX_ARG_STRLEN（131,072 字节含结束符，S64-A28-05）。
	MaxExecCodeBytes = 120 * 1024
	// DefaultMaxLargePutConcurrency 控制面同时处理 >1 MiB 远端文本文件写入的并发上限，防止大 JSON 解码放大内存峰值。
	DefaultMaxLargePutConcurrency = 4
	// DefaultMaxLingeringExecPerSessionNode 单会话对单节点允许在终端断开/取消后尚未收敛的后台滞留执行上限。
	DefaultMaxLingeringExecPerSessionNode = 2
)

var validSnippetCategories = map[string]bool{
	"general": true,
	"gpu":     true,
	"model":   true,
	"network": true,
	"cleanup": true,
}

var (
	// ErrNodeNotFound 目标算力节点不存在。
	ErrNodeNotFound = errors.New("目标算力节点不存在")
	// ErrNodeStopped 目标算力节点处于停机状态，无法执行远程命令。
	ErrNodeStopped    = errors.New("目标节点已停机，请先启动或重新抢卡后再执行命令")
	ErrSimulationNode = errors.New("该节点属于演练模式，请选择真实节点执行云端命令")
	// ErrInvalidInput 请求参数校验未通过。
	ErrInvalidInput = errors.New("请求参数不合法")
	// ErrSnippetNotFound 目标命令书签不存在。
	ErrSnippetConflict = errors.New("书签已被修改，请刷新最新内容后重试")
	ErrSnippetNotFound = errors.New("命令书签不存在")
	// ErrSnippetLimitReached 命令书签数量已达上限。
	ErrSnippetLimitReached = errors.New("命令书签数量已达 100 条上限，请先清理旧书签")
	// ErrExecutorUnavailable 实时云端模式下未配置远端节点执行器。
	ErrExecutorUnavailable = errors.New("实时云端模式远端命令执行通道尚未就绪")
	// ErrFileConflict 远端文件已被其他操作修改（乐观锁版本冲突）。
	ErrFileConflict = errors.New("远端文件已被其他操作修改，请刷新最新内容后重试")
	// ErrFileNotFound 远端目标文件或目录不存在。
	ErrFileNotFound = errors.New("远端目标文件或目录不存在")
	// ErrFileTooLarge 远端文件体积超出 10 MB 在线处理上限。
	ErrFileTooLarge = errors.New("远端文件体积超出 10 MB 在线处理上限")
	// ErrRemoteUnavailable 远端节点连接中断或执行超时，属于基础设施暂时不可用。
	ErrRemoteUnavailable = errors.New("远端节点连接中断或执行超时，请稍后重试")
	// ErrRemoteFileIO 远端文件读写或系统调用失败。
	ErrRemoteFileIO = errors.New("远端文件操作执行失败，请检查节点磁盘空间或权限后重试")
	// ErrNodeExecBusy 目标节点当前并发执行任务已达上限。
	ErrNodeExecBusy = errors.New("目标节点当前并发执行命令已达上限，请等待在途命令完成后重试")
)

// NodeTarget 描述待执行命令的目标节点摘要。
type NodeTarget struct {
	ID            string
	Name          string
	SourceType    string
	GPUType       string
	Status        string
	VRAMTotalGB   float64
	VRAMUsedGB    float64
	EndpointURL   string
	ColabEndpoint string
	SSHHost       string
	SSHPort       int
	SSHUser       string
	Mode          string
}

// ExecOutput 表示底层远端执行器返回的标准输出、标准错误与退出码。
type ExecOutput struct {
	ExitCode int
	Stdout   string
	Stderr   string
}

// NodeExecutor 定义与 Colab 隧道或 SSH 执行层解耦的最小命令执行接口。
type NodeExecutor interface {
	Exec(ctx context.Context, node NodeTarget, language, code string, timeout time.Duration) (ExecOutput, error)
}

// NodeExecutorFunc 允许以函数字面量快速实现 NodeExecutor。
type NodeExecutorFunc func(ctx context.Context, node NodeTarget, language, code string, timeout time.Duration) (ExecOutput, error)

// Exec 满足 NodeExecutor 接口。
func (f NodeExecutorFunc) Exec(ctx context.Context, node NodeTarget, language, code string, timeout time.Duration) (ExecOutput, error) {
	return f(ctx, node, language, code, timeout)
}

// ExecRequest 表示远程节点代码或命令执行入参。
type ExecRequest struct {
	Language       string `json:"language,omitempty" default:"bash" doc:"执行语言（bash 或 python）"`
	Code           string `json:"code" minLength:"1" doc:"待执行命令或脚本代码"`
	TimeoutSeconds int    `json:"timeout_seconds,omitempty" default:"30" minimum:"1" maximum:"600" doc:"执行超时秒数"`
}

// ExecutionRecord 表示持久化的单条节点执行结果记录。
type ExecutionRecord struct {
	ID         string `json:"id" doc:"执行记录编号"`
	NodeID     string `json:"node_id" doc:"目标节点编号"`
	Language   string `json:"language" doc:"执行语言"`
	Code       string `json:"code" doc:"执行命令或代码片段"`
	ExitCode   int    `json:"exit_code" doc:"进程退出码（0 代表成功）"`
	Stdout     string `json:"stdout" doc:"标准输出内容"`
	Stderr     string `json:"stderr" doc:"标准错误内容"`
	DurationMS int64  `json:"duration_ms" doc:"执行耗时毫秒"`
	Mode       string `json:"mode" doc:"运行模式"`
	CreatedAt  string `json:"created_at" doc:"执行时间"`
}

// Option 定义构造工作台服务时的扩展选项。
type Option func(*Service)

// WithExecutor 注入远端真实命令执行器（如原生 Colab/SSH TunnelManager）。
func WithExecutor(exec NodeExecutor) Option {
	return func(s *Service) {
		s.executor = exec
	}
}

// WithDefaultMode 设置当 system_settings 未指定 mode 时的默认运行模式。
func WithDefaultMode(mode core.RuntimeMode) Option {
	return func(s *Service) {
		if mode == core.ModeLive || mode == core.ModeSimulation {
			s.defaultMode = mode
		}
	}
}

// WithAllowedWSOrigins 配置交互终端允许的受信任来源白名单（如公网面板地址）。
func WithAllowedWSOrigins(origins ...string) Option {
	return func(s *Service) {
		for _, o := range origins {
			if trimmed := strings.TrimSpace(o); trimmed != "" {
				s.allowedWSOrigins = append(s.allowedWSOrigins, trimmed)
			}
		}
	}
}

// WithOriginSettings 注入反向代理信任配置与公网基址，用于交互终端来源头与协议降级核验。
func WithOriginSettings(settings core.Settings) Option {
	return func(s *Service) {
		s.proxySettings = core.Settings{
			PublicBaseURL:     strings.TrimSpace(settings.PublicBaseURL),
			TrustProxyHeaders: settings.TrustProxyHeaders,
			TrustedProxies:    append([]string(nil), settings.TrustedProxies...),
		}
		s.proxySettingsSet = true
	}
}

// WithTrustProxyHeaders 显式控制交互终端来源校验是否采信可信反向代理透传的 X-Forwarded-Proto 协议头。
func WithTrustProxyHeaders(trust bool) Option {
	return func(s *Service) {
		s.proxySettings.TrustProxyHeaders = trust
		s.proxySettingsSet = true
	}
}

// WithTerminalLimits 配置交互终端单会话、单节点与全局并发连接上限。
func WithTerminalLimits(perSession, perNode, global int) Option {
	return func(s *Service) {
		if perSession > 0 {
			s.maxTerminalsSession = perSession
		}
		if perNode > 0 {
			s.maxTerminalsNode = perNode
		}
		if global > 0 {
			s.maxTerminalsGlobal = global
		}
	}
}

// WithMaxConcurrentExecPerNode 配置单节点同时在途执行命令的并发上限。
func WithMaxConcurrentExecPerNode(limit int) Option {
	return func(s *Service) {
		if limit > 0 {
			s.maxExecPerNode = limit
		}
	}
}

// WithSimFileByteLimits 配置演练模式单节点与全局内存文件沙箱总字节上限。
func WithSimFileByteLimits(perNode, total int64) Option {
	return func(s *Service) {
		if perNode > 0 {
			s.simMaxNodeBytes = perNode
		}
		if total > 0 {
			s.simMaxTotalBytes = total
		}
	}
}

type terminalRegMeta struct {
	sessionHash string
	nodeID      string
}

// Service 承载远程节点工作台与交互终端业务。
type Service struct {
	termMu              sync.Mutex
	termRegs            map[*terminalRegistration]terminalRegMeta
	termBySession       map[string]int
	termByNode          map[string]int
	maxTerminalsSession int
	maxTerminalsNode    int
	maxTerminalsGlobal  int
	allowedWSOrigins    []string
	proxySettings       core.Settings
	proxySettingsSet    bool

	execMu         sync.Mutex
	execByNode     map[string]int
	maxExecPerNode int

	largePutSem    chan struct{}
	lingeringMu    sync.Mutex
	lingeringByKey map[string]int

	store       *db.Store
	executor    NodeExecutor
	defaultMode core.RuntimeMode

	shutdownOnce sync.Once
	shutdownCh   chan struct{}

	bgMu         sync.Mutex
	bgWG         sync.WaitGroup
	shuttingDown bool

	simFilesMu       sync.Mutex
	simFiles         map[string]map[string]*simFileEntry
	simFilesOrder    map[string]uint64
	simFilesSeq      uint64
	simMaxNodeBytes  int64
	simMaxTotalBytes int64
}

// NewService 创建远程节点工作台服务实例。
func NewService(store *db.Store, opts ...Option) *Service {
	s := &Service{
		termRegs:            make(map[*terminalRegistration]terminalRegMeta),
		termBySession:       make(map[string]int),
		termByNode:          make(map[string]int),
		maxTerminalsSession: DefaultMaxTerminalsPerSession,
		maxTerminalsNode:    DefaultMaxTerminalsPerNode,
		maxTerminalsGlobal:  DefaultMaxTerminalsGlobal,
		execByNode:          make(map[string]int),
		maxExecPerNode:      DefaultMaxConcurrentExecPerNode,
		largePutSem:         make(chan struct{}, DefaultMaxLargePutConcurrency),
		lingeringByKey:      make(map[string]int),
		store:               store,
		defaultMode:         core.ModeLive,
		shutdownCh:          make(chan struct{}),
		simFiles:            make(map[string]map[string]*simFileEntry),
		simMaxNodeBytes:     MaxSimBytesPerNode,
		simMaxTotalBytes:    MaxSimTotalBytes,
	}
	for _, opt := range opts {
		if opt != nil {
			opt(s)
		}
	}
	return s
}

// ShutdownCh 返回服务停机广播通道，供交互终端 WebSocket 毫秒级安全退出。
func (s *Service) ShutdownCh() <-chan struct{} {
	if s.shutdownCh == nil {
		ch := make(chan struct{})
		close(ch)
		return ch
	}
	return s.shutdownCh
}

// CloseStreams 立即非阻塞广播关闭全部工作台交互终端长连接，防止停机卡满超时。
func (s *Service) CloseStreams() {
	s.shutdownOnce.Do(func() {
		s.bgMu.Lock()
		s.shuttingDown = true
		if s.shutdownCh != nil {
			close(s.shutdownCh)
		}
		s.bgMu.Unlock()
	})
}

func (s *Service) acquireBgTask() bool {
	s.bgMu.Lock()
	defer s.bgMu.Unlock()
	if s.shuttingDown {
		return false
	}
	s.bgWG.Add(1)
	return true
}

func (s *Service) releaseBgTask() {
	s.bgWG.Done()
}

// ShutdownWithTimeout 关闭全部工作台交互终端并在超时预算内等待在途终端与命令执行协程优雅排水完成。
func (s *Service) ShutdownWithTimeout(timeout time.Duration) bool {
	s.CloseStreams()
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	done := make(chan struct{})
	go func() {
		s.bgWG.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// Shutdown 以默认超时优雅排空工作台交互终端与在途命令执行协程。
func (s *Service) Shutdown() {
	_ = s.ShutdownWithTimeout(10 * time.Second)
}

// RuntimeMode 统一经由 core.ResolveRuntimeMode 读取当前系统运行模式（优先 runtime_mode，兜底 mode）。
func (s *Service) RuntimeMode(ctx context.Context) core.RuntimeMode {
	if s.store == nil || s.store.SQL == nil {
		return s.defaultMode
	}
	return core.ResolveRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
}

// GetNode 查询并校验指定节点是否存在。
func (s *Service) GetNode(ctx context.Context, nodeID string) (NodeTarget, error) {
	cleanID := strings.TrimSpace(nodeID)
	if cleanID == "" {
		return NodeTarget{}, ErrNodeNotFound
	}
	var n NodeTarget
	err := s.store.Reader().QueryRowContext(
		ctx,
		`SELECT id, name, source_type, gpu_type, status, vram_total_gb, vram_used_gb,
		        COALESCE(endpoint_url, ''), COALESCE(colab_endpoint, ''),
		        COALESCE(ssh_host, ''), COALESCE(ssh_port, 22), COALESCE(ssh_user, ''), mode
		 FROM pool_nodes WHERE id = ?`,
		cleanID,
	).Scan(
		&n.ID, &n.Name, &n.SourceType, &n.GPUType, &n.Status,
		&n.VRAMTotalGB, &n.VRAMUsedGB, &n.EndpointURL, &n.ColabEndpoint,
		&n.SSHHost, &n.SSHPort, &n.SSHUser, &n.Mode,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return NodeTarget{}, ErrNodeNotFound
	}
	if err != nil {
		return NodeTarget{}, fmt.Errorf("查询节点档案失败: %w", err)
	}
	return n, nil
}

func (s *Service) acquireNodeExecSlot(nodeID string) bool {
	s.execMu.Lock()
	defer s.execMu.Unlock()
	if s.execByNode == nil {
		s.execByNode = make(map[string]int)
	}
	limit := s.maxExecPerNode
	if limit <= 0 {
		limit = DefaultMaxConcurrentExecPerNode
	}
	if s.execByNode[nodeID] >= limit {
		return false
	}
	s.execByNode[nodeID]++
	return true
}

func (s *Service) releaseNodeExecSlot(nodeID string) {
	s.execMu.Lock()
	if cur := s.execByNode[nodeID]; cur <= 1 {
		delete(s.execByNode, nodeID)
	} else {
		s.execByNode[nodeID] = cur - 1
	}
	s.execMu.Unlock()
}

func (s *Service) acquireLargePutSlot() (bool, func()) {
	if s == nil || s.largePutSem == nil {
		return true, func() {}
	}
	select {
	case s.largePutSem <- struct{}{}:
		var once sync.Once
		return true, func() {
			once.Do(func() { <-s.largePutSem })
		}
	default:
		return false, func() {}
	}
}

func lingeringExecKey(sessionHash, nodeID string) string {
	return sessionHash + "\x00" + nodeID
}

func (s *Service) canStartTerminalExec(sessionHash, nodeID string) bool {
	if s == nil || nodeID == "" {
		return true
	}
	s.lingeringMu.Lock()
	defer s.lingeringMu.Unlock()
	return s.lingeringByKey[lingeringExecKey(sessionHash, nodeID)] < DefaultMaxLingeringExecPerSessionNode
}

func (s *Service) incLingeringExec(sessionHash, nodeID string) {
	if s == nil || nodeID == "" {
		return
	}
	k := lingeringExecKey(sessionHash, nodeID)
	s.lingeringMu.Lock()
	if s.lingeringByKey == nil {
		s.lingeringByKey = make(map[string]int)
	}
	s.lingeringByKey[k]++
	s.lingeringMu.Unlock()
}

func (s *Service) decLingeringExec(sessionHash, nodeID string) {
	if s == nil || nodeID == "" {
		return
	}
	k := lingeringExecKey(sessionHash, nodeID)
	s.lingeringMu.Lock()
	if cur := s.lingeringByKey[k]; cur <= 1 {
		delete(s.lingeringByKey, k)
	} else {
		s.lingeringByKey[k] = cur - 1
	}
	s.lingeringMu.Unlock()
}

// ExecCode 在指定节点执行命令或脚本，并将标准输出、错误与耗时持久化到 workbench_executions。
func (s *Service) ExecCode(ctx context.Context, nodeID string, req ExecRequest) (ExecutionRecord, error) {
	return s.execCodeWithRecord(ctx, nodeID, req, req.Language, req.Code)
}

// execCodeWithRecord 将发往远端执行器的目录包装命令与落盘历史的用户原始命令分离，防止执行历史被包装脚本污染。
func (s *Service) execCodeWithRecord(ctx context.Context, nodeID string, req ExecRequest, recordLang, recordCode string) (ExecutionRecord, error) {
	node, err := s.GetNode(ctx, nodeID)
	if err != nil {
		return ExecutionRecord{}, err
	}
	if node.Status == "stopped" {
		return ExecutionRecord{}, ErrNodeStopped
	}
	code := req.Code
	if strings.TrimSpace(code) == "" {
		return ExecutionRecord{}, fmt.Errorf("%w: 执行命令内容不能为空", ErrInvalidInput)
	}
	if len(recordCode) > MaxExecCodeBytes || len(code) > MaxExecCodeBytes+4096 {
		return ExecutionRecord{}, fmt.Errorf("%w: 执行命令或脚本长度不能超过 120 KiB", ErrInvalidInput)
	}
	lang := strings.ToLower(strings.TrimSpace(req.Language))
	if lang == "" {
		lang = "bash"
	}
	if lang != "bash" && lang != "python" {
		return ExecutionRecord{}, fmt.Errorf("%w: 仅支持 bash 或 python 执行语言", ErrInvalidInput)
	}
	histLang := strings.ToLower(strings.TrimSpace(recordLang))
	if histLang == "" {
		histLang = lang
	}
	if histLang != "bash" && histLang != "python" {
		return ExecutionRecord{}, fmt.Errorf("%w: 仅支持 bash 或 python 执行语言", ErrInvalidInput)
	}
	histCode := recordCode
	if strings.TrimSpace(histCode) == "" {
		histCode = code
	}
	timeoutSec := req.TimeoutSeconds
	if timeoutSec <= 0 {
		timeoutSec = DefaultExecTimeoutSec
	}
	if timeoutSec > MaxExecTimeoutSec {
		timeoutSec = MaxExecTimeoutSec
	}

	mode := s.RuntimeMode(ctx)
	if err := ctx.Err(); err != nil {
		return ExecutionRecord{}, err
	}
	if mode == core.ModeLive && node.Mode == string(core.ModeSimulation) {
		return ExecutionRecord{}, ErrSimulationNode
	}
	if !s.acquireNodeExecSlot(node.ID) {
		return ExecutionRecord{}, ErrNodeExecBusy
	}
	defer s.releaseNodeExecSlot(node.ID)

	started := time.Now()
	var out ExecOutput

	// 演练模式绝对优先走安全隔离沙箱回显，绝不误走真实远端隧道导致报错。
	if mode == core.ModeSimulation {
		if histLang == "python" {
			out = simulateExec(node, "python", histCode)
		} else {
			out = simulateExec(node, lang, code)
		}
	} else if s.executor != nil {
		out, err = s.executor.Exec(ctx, node, lang, code, time.Duration(timeoutSec)*time.Second)
		if err != nil {
			// 执行器报错表示未拿到远端确认的退出码（超时、隧道断连、令牌刷新失败等）。
			// 不伪造退出码、不写执行历史，按基础设施暂时不可用返回；正常非零退出由执行器以 err == nil 返回。
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ExecutionRecord{}, ctxErr
			}
			log.Printf("[工作台] 节点 %s 执行命令底层异常（未确认远端退出码）：%s", node.ID, redactWorkbenchLogError(err.Error()))
			reason := classifyExecUnavailableReason(err, timeoutSec)
			return ExecutionRecord{}, fmt.Errorf("%w（%s，未确认远端退出码）", ErrRemoteUnavailable, reason)
		}
	} else {
		return ExecutionRecord{}, ErrExecutorUnavailable
	}

	rec := ExecutionRecord{
		ID:         "wbe-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12],
		NodeID:     node.ID,
		Language:   histLang,
		Code:       histCode,
		ExitCode:   out.ExitCode,
		Stdout:     out.Stdout,
		Stderr:     out.Stderr,
		DurationMS: max(int64(1), time.Since(started).Milliseconds()),
		Mode:       string(mode),
		CreatedAt:  core.UTCNowISO(),
	}

	// 落盘历史前必须先全量脱敏再按与查询完全一致的字节上限截断，防止截断边界切半敏感令牌或带密连接串导致明文残留。
	persistedCode := historyCommand(redactWorkbenchHistoryText(rec.Code))
	persistedStdout := historyExcerpt(redactWorkbenchHistoryText(rec.Stdout), workbenchHistoryMaxStdoutBytes)
	persistedStderr := historyExcerpt(redactWorkbenchHistoryText(rec.Stderr), workbenchHistoryMaxStderrBytes)

	// 进程正常返回了退出码（包括非零退出）；只让结果落库独立于浏览器连接。
	saveCtx, cancelSave := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancelSave()
	saveErr := db.RunWithRetry(saveCtx, 5, func() error {
		tx, e := s.store.SQL.BeginTx(saveCtx, nil)
		if e != nil {
			return e
		}
		defer tx.Rollback()
		_, e = tx.ExecContext(
			saveCtx,
			`INSERT INTO workbench_executions (
				id, node_id, language, code, exit_code, stdout, stderr, duration_ms, mode, created_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			rec.ID, rec.NodeID, rec.Language, persistedCode, rec.ExitCode,
			persistedStdout, persistedStderr, rec.DurationMS, rec.Mode, rec.CreatedAt,
		)
		if e != nil {
			return e
		}
		// 每个节点仅保留最近 200 条（本次刚写入记录 + 其余最新 199 条），避免 CASE 临时排序。
		_, e = tx.ExecContext(saveCtx, `DELETE FROM workbench_executions WHERE node_id=? AND id<>? AND id NOT IN
			(SELECT id FROM workbench_executions WHERE node_id=? AND id<>? ORDER BY created_at DESC, id DESC LIMIT 199)`, node.ID, rec.ID, node.ID, rec.ID)
		if e != nil {
			return e
		}
		return tx.Commit()
	})
	if saveErr != nil {
		return rec, fmt.Errorf("保存工作台执行历史失败: %w", saveErr)
	}
	return rec, nil
}

// simulateExec 为离线演练模式提供安全可控、可验证的常用运维命令与基础 Python 仿真回显。
func simulateExec(node NodeTarget, lang, code string) ExecOutput {
	trimmed := unwrapTerminalCwd(strings.TrimSpace(code))
	lower := strings.ToLower(trimmed)
	if lang == "python" {
		return simulatePythonExec(node, trimmed)
	}
	switch {
	case lower == "nvidia-smi" || strings.HasPrefix(lower, "nvidia-smi "):
		return ExecOutput{
			ExitCode: 0,
			Stdout: fmt.Sprintf(
				"显卡型号: %s | 显存已用: %.1f / %.1f GB | 利用率: 12%% | 温度: 43°C | 节点: %s（演练遥测回显）\n",
				node.GPUType, node.VRAMUsedGB, node.VRAMTotalGB, node.ID,
			),
		}
	case strings.HasPrefix(lower, "df "):
		return ExecOutput{
			ExitCode: 0,
			Stdout: "文件系统        容量  已用  可用 已用% 挂载点\n" +
				"/dev/root       195G   32G  163G   17% /\n" +
				"tmpfs            42G  1.2G   41G    3% /tmp\n",
		}
	case lower == "df":
		return ExecOutput{
			ExitCode: 0,
			Stdout:   "文件系统        容量  已用  可用 已用% 挂载点\n/dev/root       195G   32G  163G   17% /\n",
		}
	case lower == "free" || strings.HasPrefix(lower, "free "):
		return ExecOutput{
			ExitCode: 0,
			Stdout: "              总内存     已用     空闲     共享  缓冲/缓存     可用\n" +
				"内存:           83Gi    4.6Gi     68Gi    128Mi     10Gi     77Gi\n" +
				"交换:             0B       0B       0B\n",
		}
	case lower == "ps" || strings.HasPrefix(lower, "ps "):
		return ExecOutput{
			ExitCode: 0,
			Stdout: "  PID %CPU %MEM CMD\n" +
				"    1  0.0  0.1 /sbin/init\n" +
				"  142  1.2  2.4 python3 -m vllm.entrypoints.openai.api_server --port 8000\n" +
				"  288  0.1  0.2 /usr/sbin/sshd -D\n",
		}
	case lower == "ls" || strings.HasPrefix(lower, "ls "):
		return ExecOutput{
			ExitCode: 0,
			Stdout:   "README.md\nmodels/\nscripts/\n",
		}
	case strings.HasPrefix(lower, "echo "):
		return ExecOutput{ExitCode: 0, Stdout: strings.TrimSpace(trimmed[5:]) + "\n"}
	case lower == "whoami":
		return ExecOutput{ExitCode: 0, Stdout: "nexus-sim-root\n"}
	case lower == "pwd":
		return ExecOutput{ExitCode: 0, Stdout: "/content\n"}
	case lower == "uname -a" || lower == "uname":
		return ExecOutput{ExitCode: 0, Stdout: "Linux colab-nexus-sim 6.8.0 x86_64 GNU/Linux\n"}
	case lower == "cd" || strings.HasPrefix(lower, "cd "):
		cwd := "/content"
		for {
			part, rest, more := strings.Cut(trimmed, "&&")
			tokens := tokenizePureCDArgs(strings.TrimSpace(part))
			var operands []pureCDToken
			endOfOpts := false
			isPrevDash := false
			for _, tok := range tokens {
				if !endOfOpts {
					if tok.val == "--" {
						endOfOpts = true
						continue
					}
					if tok.val == "-" {
						isPrevDash = true
						operands = append(operands, tok)
						continue
					}
					if strings.HasPrefix(tok.val, "-") && isValidCDFlag(tok.val) {
						continue
					}
				}
				operands = append(operands, tok)
			}
			switch {
			case len(operands) == 0:
				cwd = "/content"
			case len(operands) > 1:
				return ExecOutput{ExitCode: 1, Stderr: "cd: 参数过多\n"}
			case isPrevDash:
				return ExecOutput{ExitCode: 1, Stderr: "尚无上一个工作目录，请先切换到有效目录\n"}
			default:
				target := operands[0]
				dir := target.val
				switch {
				case dir == "", !target.prefixQuoted && dir == "~":
					cwd = "/content"
				case !target.prefixQuoted && strings.HasPrefix(dir, "~/"):
					cwd = path.Clean(path.Join("/content", dir[2:]))
				case path.IsAbs(dir):
					cwd = path.Clean(dir)
				default:
					cwd = path.Clean(path.Join(cwd, dir))
				}
			}
			if !more {
				return ExecOutput{}
			}
			trimmed = strings.TrimSpace(rest)
			if strings.EqualFold(trimmed, "pwd") {
				return ExecOutput{Stdout: cwd + "\n"}
			}
			trimmedLower := strings.ToLower(trimmed)
			if trimmedLower != "cd" && !strings.HasPrefix(trimmedLower, "cd ") {
				return simulateExec(node, lang, trimmed)
			}
		}
	default:
		return ExecOutput{
			ExitCode: 127,
			Stderr:   "演练沙箱支持 nvidia-smi、df、free、ps、ls、echo、whoami、pwd、uname、cd 及受控 Python 体检，当前命令未执行。\n",
		}
	}
}

func simulatePythonExec(node NodeTarget, code string) ExecOutput {
	lower := strings.ToLower(code)
	// 严格禁止系统调用或未授权导入，避免演练模式假成功。
	for _, banned := range []string{"os.system", "subprocess", "shutil", "open(", "__import__", "eval(", "exec("} {
		if strings.Contains(lower, banned) {
			return ExecOutput{
				ExitCode: 127,
				Stderr:   "演练沙箱安全策略禁止执行系统调用或高危 Python 语句，请切换真实运行时执行。\n",
			}
		}
	}
	var out strings.Builder
	if strings.Contains(lower, "torch") {
		freeGB := node.VRAMTotalGB - node.VRAMUsedGB
		if freeGB < 0 {
			freeGB = 0
		}
		fmt.Fprintf(&out, "PyTorch 版本：2.6.0+cu124（演练沙箱）\nCUDA 是否可用：True\n当前显卡：%s\n可用显存：%.2f GB / 总显存：%.2f GB\n",
			node.GPUType, freeGB, node.VRAMTotalGB)
		return ExecOutput{ExitCode: 0, Stdout: out.String()}
	}
	for _, rawLine := range strings.Split(code, "\n") {
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "print(") && strings.HasSuffix(line, ")") {
			inner := strings.TrimSpace(line[len("print(") : len(line)-1])
			inner = strings.Trim(inner, `"'`)
			out.WriteString(inner + "\n")
		}
	}
	if out.Len() == 0 {
		return ExecOutput{
			ExitCode: 127,
			Stderr:   "演练沙箱仅支持 PyTorch/CUDA 体检与基础 print() 回显，复杂 Python 脚本请切换真实运行时。\n",
		}
	}
	return ExecOutput{ExitCode: 0, Stdout: out.String()}
}

const (
	workbenchHistoryMaxCodeBytes    = 64 << 10
	workbenchHistoryMaxStdoutBytes  = 32 << 10
	workbenchHistoryMaxStderrBytes  = 16 << 10
	workbenchHistoryReadMarginBytes = 4 << 10
)

// 命令可被一键复用，不能将半条命令截断后当作可执行内容交给客户端。
func historyCommand(value string) string {
	if len(value) > workbenchHistoryMaxCodeBytes {
		return "# 命令过长，历史记录未保留命令正文"
	}
	return value
}

func historyExcerpt(value string, limit int) string {
	if len(value) <= limit {
		return value
	}
	const suffix = "\n…（历史记录已截断）"
	end := limit - len(suffix)
	for end > 0 && !utf8.RuneStart(value[end]) {
		end--
	}
	return value[:end] + suffix
}

// trimTrailingInvalidUTF8Bytes 剔除按字节截断后末尾可能残留的不完整 UTF-8 字符尾字节，避免产生乱码替换符。
func trimTrailingInvalidUTF8Bytes(raw []byte) string {
	if len(raw) == 0 {
		return ""
	}
	end := len(raw)
	for end > 0 && end > len(raw)-utf8.UTFMax {
		r, size := utf8.DecodeLastRune(raw[:end])
		if r != utf8.RuneError || size != 1 {
			break
		}
		// 仅剥离处于串尾的截断 UTF-8 起始/续字节，合法单字节 ASCII 已在上面退出。
		if raw[end-1] < 0x80 {
			break
		}
		end--
	}
	return string(raw[:end])
}

// ListExecHistory 查询指定节点最近的代码执行历史记录。
func (s *Service) ListExecHistory(ctx context.Context, nodeID string, limit int) ([]ExecutionRecord, error) {
	if _, err := s.GetNode(ctx, nodeID); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = 30
	}
	if limit > 200 {
		limit = 200
	}
	// 按字节上限叠加 4 KiB 安全缓冲读取，既防止多字节中文放大内存，又确保升级前遗留的跨截断边界凭据能完整识别脱敏后再裁切。
	query := `SELECT id, node_id, language,
		 CAST(substr(CAST(code AS BLOB), 1, 69632) AS BLOB),
		 exit_code,
		 CAST(substr(CAST(stdout AS BLOB), 1, 36864) AS BLOB),
		 CAST(substr(CAST(stderr AS BLOB), 1, 20480) AS BLOB),
		 duration_ms, mode, created_at
		 FROM workbench_executions WHERE node_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`
	if s.store.Dialect == db.DialectPostgres {
		query = `SELECT id, node_id, language,
		 substring(convert_to(code, 'UTF8') FROM 1 FOR 69632),
		 exit_code,
		 substring(convert_to(stdout, 'UTF8') FROM 1 FOR 36864),
		 substring(convert_to(stderr, 'UTF8') FROM 1 FOR 20480),
		 duration_ms, mode, created_at
		 FROM workbench_executions WHERE node_id = ? ORDER BY created_at DESC, id DESC LIMIT ?`
	}
	rows, err := s.store.Reader().QueryContext(ctx, query, strings.TrimSpace(nodeID), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	items := make([]ExecutionRecord, 0)
	for rows.Next() {
		var r ExecutionRecord
		var codeBytes, stdoutBytes, stderrBytes []byte
		if scanErr := rows.Scan(
			&r.ID, &r.NodeID, &r.Language, &codeBytes, &r.ExitCode,
			&stdoutBytes, &stderrBytes, &r.DurationMS, &r.Mode, &r.CreatedAt,
		); scanErr != nil {
			return nil, scanErr
		}
		r.Code = historyCommand(redactWorkbenchHistoryText(trimTrailingInvalidUTF8Bytes(codeBytes)))
		r.Stdout = historyExcerpt(redactWorkbenchHistoryText(trimTrailingInvalidUTF8Bytes(stdoutBytes)), workbenchHistoryMaxStdoutBytes)
		r.Stderr = historyExcerpt(redactWorkbenchHistoryText(trimTrailingInvalidUTF8Bytes(stderrBytes)), workbenchHistoryMaxStderrBytes)
		items = append(items, r)
	}
	return items, rows.Err()
}

var (
	// 匹配整行多值敏感协议头（允许含分号的多段 Cookie 值，遇到换行或闭合引号边界停止以保留命令外围结构）。
	workbenchSensitiveHeaderRe = regexp.MustCompile(`(?i)\b(X-Goog-Colab-Token|Set-Cookie|Cookie|Proxy-Authorization|X-API-Key|Authorization)([ \t]*:[ \t]*)([^\r\n"']+)`)
	workbenchPrivateKeyRe      = regexp.MustCompile(`(?s)-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----.*?(?:-----END [A-Z0-9 ]*PRIVATE KEY-----|$)`)
	workbenchSensitiveEnvRe    = regexp.MustCompile(`(?i)\b([A-Z0-9_]*(?:_TOKEN|_API_KEY|_SECRET_KEY|_ACCESS_KEY|_PRIVATE_KEY|_SECRET|_PASSWORD|_PASSWD|_MASTER_KEY)|HF_TOKEN|HUGGING_FACE_HUB_TOKEN|OPENAI_API_KEY|ANTHROPIC_API_KEY|API_KEY|SECRET_KEY|AUTH_TOKEN|GATEWAY_KEY|PRIVATE_KEY|ACCESS_KEY|MASTER_KEY|TOKEN|SECRET|PASSWORD|PASSWD)\b([ \t]*=[ \t]*)("(?:\\.|[^"\\\r\n])+"|'(?:\\.|[^'\\\r\n])+'|[^\s"'` + "`" + `;,|&]+)`)
	// 仅放行标准大写 Shell 环境变量占位（含空默认值展开 ${VAR:-} / ${VAR-}），严禁放行 $ecret 或 bcrypt $2b$... 哈希。
	workbenchEnvVarPlaceholderRe = regexp.MustCompile(`^\$(?:[A-Z_][A-Z0-9_]*|\{[A-Z_][A-Z0-9_]*(?::-|-)?\})$`)
)

// isExcludedWorkbenchEnvKey 排除明确的非凭据配置键（如公钥或大语言模型词元计数/特殊词元配置），降低脱敏误伤。
func isExcludedWorkbenchEnvKey(rawKey string) bool {
	up := strings.ToUpper(strings.TrimSpace(rawKey))
	switch up {
	case "PUBLIC_KEY", "MAX_TOKENS", "TOKEN_LIMIT", "TOKEN_TYPE", "TOKEN_COUNT":
		return true
	}
	if strings.HasSuffix(up, "_PUBLIC_KEY") {
		return true
	}
	if strings.HasSuffix(up, "_TOKEN") {
		// 含明确凭据语境前缀的令牌键一律不排除。
		for _, cred := range []string{"AUTH", "API", "ACCESS", "REFRESH", "BEARER", "SESSION", "BOT", "HF", "HUGGING", "GITHUB", "GH", "CF", "CLOUDFLARE", "WEBHOOK", "GATEWAY", "ADMIN", "LOGIN", "USER", "CLIENT", "SECRET", "PRIVATE", "PAT", "JWT", "CSRF", "OAUTH", "SERVICE", "DEPLOY", "NEXUS", "COLAB", "PROXY", "TELEGRAM", "DISCORD", "SLACK"} {
			if strings.Contains(up, cred+"_") {
				return false
			}
		}
		prefix := strings.TrimSuffix(up, "_TOKEN")
		switch prefix {
		case "MAX", "MIN", "NUM", "N", "PROMPT", "COMPLETION", "INPUT", "OUTPUT", "TOTAL",
			"BATCH", "BATCHED", "CONTEXT", "THINKING", "CACHED", "NEW", "GENERATED",
			"PREFILL", "DECODE", "TARGET", "SOURCE", "SEQ", "SEQUENCE",
			"EOS", "BOS", "PAD", "UNK", "SEP", "CLS", "MASK", "STOP", "SPECIAL":
			return true
		}
	}
	return false
}

// redactWorkbenchHistoryText 对落盘及回读的工作台执行命令与输出执行全量凭据脱敏。
func redactWorkbenchHistoryText(raw string) string {
	if raw == "" {
		return ""
	}
	masked := workbenchPrivateKeyRe.ReplaceAllString(raw, "[已脱敏私钥]")
	masked = core.RedactSecretsForBackup(masked)
	masked = workbenchSensitiveHeaderRe.ReplaceAllString(masked, "${1}${2}[已脱敏]")
	masked = workbenchSensitiveEnvRe.ReplaceAllStringFunc(masked, func(match string) string {
		sub := workbenchSensitiveEnvRe.FindStringSubmatch(match)
		if len(sub) != 4 {
			return match
		}
		key, eqPart, rawVal := sub[1], sub[2], sub[3]
		if isExcludedWorkbenchEnvKey(key) {
			return match
		}
		singleQuoted := len(rawVal) >= 2 && rawVal[0] == '\'' && rawVal[len(rawVal)-1] == '\''
		val := strings.Trim(rawVal, `"'`)
		if val == "" || val == "[已脱敏]" {
			return match
		}
		// 单引号在 Shell 中不展开环境变量，仅对无引号或双引号内的标准环境变量占位豁免。
		if !singleQuoted && workbenchEnvVarPlaceholderRe.MatchString(val) {
			return match
		}
		return key + eqPart + "[已脱敏]"
	})
	return masked
}

// redactWorkbenchLogError 对写入服务端日志的底层错误做全量凭据脱敏（覆盖核心脱敏及 Colab/Cookie/代理鉴权头）。
func redactWorkbenchLogError(raw string) string {
	masked := core.RedactSecrets(raw)
	return workbenchSensitiveHeaderRe.ReplaceAllString(masked, "${1}${2}[已脱敏]")
}

// classifyExecUnavailableReason 将底层执行器故障归类为纯中文原因，严禁向客户端透出本机路径、数据库原文或敏感协议头。
func classifyExecUnavailableReason(err error, timeoutSec int) string {
	if err == nil {
		return "远端连接中断"
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return fmt.Sprintf("命令超过 %d 秒未返回", timeoutSec)
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "timed out") ||
		strings.Contains(lower, "deadline exceeded") || strings.Contains(lower, "超时"):
		return fmt.Sprintf("命令超过 %d 秒未返回", timeoutSec)
	case strings.Contains(lower, "not_found") || strings.Contains(lower, "活跃运行时"):
		return "云端运行时实例已失联或被回收"
	case strings.Contains(lower, "401") || strings.Contains(lower, "403") ||
		strings.Contains(lower, "auth") || strings.Contains(lower, "token") ||
		strings.Contains(lower, "令牌") || strings.Contains(lower, "鉴权") ||
		strings.Contains(lower, "凭据") || strings.Contains(lower, "官方 cli 会话"):
		return "远端隧道鉴权或运行令牌异常"
	case strings.Contains(lower, "sql:") || strings.Contains(lower, "sqlite") ||
		strings.Contains(lower, "pq:") || strings.Contains(lower, "pgconn") ||
		strings.Contains(lower, "database") || strings.Contains(lower, "no such table"):
		return "控制面存储暂不可用"
	case strings.Contains(lower, "lstat ") || strings.Contains(lower, "stat ") ||
		strings.Contains(lower, "open ") || strings.Contains(lower, "no such file") ||
		strings.Contains(lower, "permission denied"):
		return "本地执行通道环境异常"
	default:
		return "远端连接中断"
	}
}

const (
	orphanExecPruneBatchSize  = 500
	orphanExecPruneMaxBatches = 20
	// pruneOrphanExecutionsBatchSQL 分批删除已从 pool_nodes 物理清除的孤儿节点执行历史（SQLite 与 PostgreSQL 双库标准兼容）。
	pruneOrphanExecutionsBatchSQL = `DELETE FROM workbench_executions
WHERE id IN (
	SELECT e.id FROM workbench_executions e
	WHERE NOT EXISTS (SELECT 1 FROM pool_nodes n WHERE n.id = e.node_id)
	LIMIT ?
)`
)

// PruneOrphanExecutions 分批小事务回收已物理删除算力节点的孤儿工作台执行历史，供后台存储维护周期任务或启动清理调用。
func (s *Service) PruneOrphanExecutions(ctx context.Context) (int64, error) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return 0, nil
	}
	var total int64
	for batch := 0; batch < orphanExecPruneMaxBatches; batch++ {
		if ctx != nil && ctx.Err() != nil {
			return total, ctx.Err()
		}
		var affected int64
		err := db.RunWithRetry(ctx, 3, func() error {
			res, e := s.store.SQL.ExecContext(ctx, pruneOrphanExecutionsBatchSQL, orphanExecPruneBatchSize)
			if e != nil {
				return e
			}
			n, _ := res.RowsAffected()
			affected = n
			return nil
		})
		if err != nil {
			return total, fmt.Errorf("清理孤儿工作台执行历史失败: %w", err)
		}
		total += affected
		if affected < orphanExecPruneBatchSize {
			break
		}
	}
	return total, nil
}
