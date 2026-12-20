// 包 colab 实现进程内 Colab 节点持久隧道管理器（支持端口转发复用与远端命令执行）。
package colab

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coder/websocket"
	"golang.org/x/crypto/ssh"
)

const (
	// maxTunnelExecOutputBytes 限制单次远端命令标准输出与错误输出各自最大缓存 16 MiB（兼顾 10 MB 文件 Base64 编码约 13.33 MiB 读取，严防刷屏 OOM）。
	maxTunnelExecOutputBytes = 16 * 1024 * 1024
	// defaultTunnelIdleTTL 默认闲置持久隧道自动回收周期（15 分钟无命令与转发活动时回收释放资源）。
	defaultTunnelIdleTTL      = 15 * time.Minute
	defaultTunnelReapInterval = 1 * time.Minute
	tunnelOutputTruncatedNote = "\n[输出已超过 16 MiB 上限，已自动截断以保护内存]"
)

// limitedOutputBuffer 提供带硬容量上限的 io.Writer，超限后静默吸收后续写入并标记截断，防止远端刷屏导致 OOM 或 SIGPIPE。
type limitedOutputBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	limit     int
	truncated bool
}

func newLimitedOutputBuffer(limit int) *limitedOutputBuffer {
	if limit <= 0 {
		limit = maxTunnelExecOutputBytes
	}
	return &limitedOutputBuffer{limit: limit}
}

func (b *limitedOutputBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.truncated {
		return len(p), nil
	}
	remain := b.limit - b.buf.Len()
	if remain > 0 {
		if len(p) <= remain {
			_, _ = b.buf.Write(p)
		} else {
			cut := remain
			for cut > 0 && !utf8.RuneStart(p[cut]) {
				cut--
			}
			_, _ = b.buf.Write(p[:cut])
			b.truncated = true
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedOutputBuffer) Truncated() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.truncated
}

func (b *limitedOutputBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.truncated {
		return b.buf.String()
	}
	return b.buf.String() + tunnelOutputTruncatedNote
}

// TunnelConnectOptions 描述建立或复用单节点 Colab WebSocket-SSH 隧道所需的连接参数。
type TunnelConnectOptions struct {
	NodeID               string
	ProxyURL             string
	ProxyToken           string
	PublicV1Beta         bool
	RuntimeID            string
	CLIProfile           *CLIProfile
	CLISessionName       string
	ProxyTokenExpiresAt  time.Time
	SSHUser              string
	OutboundProxyURL     string
	RouteKey             string
	HTTPClient           *http.Client
	DialContext          DialContextFunc
	HandshakeTimeout     time.Duration
	KeepAliveInterval    time.Duration
	KeepAliveTimeout     time.Duration
	KeepAliveMaxFailures int
}

// ExecResult 描述经由 SSH 隧道在云端运行时执行命令的结果。
type ExecResult struct {
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	ExitCode   int    `json:"exit_code"`
	DurationMS int64  `json:"duration_ms"`
}

type forwardEntry struct {
	listener  net.Listener
	localPort int
}

type nodeTunnel struct {
	nodeID        string
	proxyURL      string
	targetKey     string
	ctx           context.Context
	cancel        context.CancelFunc
	wsConn        *websocket.Conn
	sshClient     *ssh.Client
	closed        chan struct{}
	closeOnce     sync.Once
	closedChanOne sync.Once

	mu             sync.Mutex
	forwards       map[int]*forwardEntry
	lastUsed       time.Time
	activeChannels int
}

func (t *nodeTunnel) adjustActiveChannels(delta int) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.activeChannels += delta
	if t.activeChannels < 0 {
		t.activeChannels = 0
	}
	t.lastUsed = time.Now()
	t.mu.Unlock()
}

func (t *nodeTunnel) markClosed() {
	if t == nil || t.closed == nil {
		return
	}
	t.closedChanOne.Do(func() {
		close(t.closed)
	})
}

func (t *nodeTunnel) isAlive() bool {
	if t == nil || t.sshClient == nil {
		return false
	}
	select {
	case <-t.closed:
		return false
	default:
		return true
	}
}

func (t *nodeTunnel) close() {
	if t == nil {
		return
	}
	t.closeOnce.Do(func() {
		t.markClosed()
		if t.cancel != nil {
			t.cancel()
		}
		t.mu.Lock()
		for port, fw := range t.forwards {
			_ = fw.listener.Close()
			delete(t.forwards, port)
		}
		t.mu.Unlock()

		if t.sshClient != nil {
			_ = t.sshClient.Close()
		}
		if t.wsConn != nil {
			_ = t.wsConn.CloseNow()
		}
	})
}

type nodeLockSlot struct {
	held chan struct{}
	refs int
}

// TunnelManager 管理进程内所有 Colab 节点的持久化 WebSocket-SSH 隧道与本机端口转发。
type SSHHostVerifier func(context.Context, string, string) error

type TunnelManager struct {
	closed     bool
	VerifyHost SSHHostVerifier
	// PreferredHostKeyAlgorithm 可选：按规范化 host:port 查询历史已钉扎的公钥算法，握手时优先置顶该算法避免多密钥漂移。
	PreferredHostKeyAlgorithm func(ctx context.Context, target string) string
	mu                        sync.Mutex
	tunnels                   map[string]*nodeTunnel
	nodeLocks                 map[string]*nodeLockSlot
	idleTTL                   time.Duration
	reapInterval              time.Duration
	allowLoopbackSSHForTest   bool
	stopCh                    chan struct{}
	stopOnce                  sync.Once
}

// SetAllowLoopbackSSHForTest 仅允许 go test 离线单元测试直连本机回环模拟 SSH 端口（生产进程中调用恒不生效）。
func (m *TunnelManager) SetAllowLoopbackSSHForTest(allow bool) {
	if m == nil || !testing.Testing() {
		return
	}
	m.mu.Lock()
	m.allowLoopbackSSHForTest = allow
	m.mu.Unlock()
}

func (m *TunnelManager) allowLoopbackSSH() bool {
	if m == nil || !testing.Testing() {
		return false
	}
	m.mu.Lock()
	v := m.allowLoopbackSSHForTest
	m.mu.Unlock()
	return v
}

// NewTunnelManager 创建新的原生 Colab 隧道管理器实例，并启动后台闲置隧道定期清理协程（CloseAll 时优雅退出）。
func NewTunnelManager() *TunnelManager {
	m := &TunnelManager{
		tunnels:      make(map[string]*nodeTunnel),
		nodeLocks:    make(map[string]*nodeLockSlot),
		idleTTL:      defaultTunnelIdleTTL,
		reapInterval: defaultTunnelReapInterval,
		stopCh:       make(chan struct{}),
	}
	go m.idleReapLoop()
	return m
}

func (m *TunnelManager) idleReapLoop() {
	interval := m.reapInterval
	if interval <= 0 {
		interval = defaultTunnelReapInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-m.stopCh:
			return
		case now := <-ticker.C:
			m.ReapIdle(now)
		}
	}
}

// ReapIdle 回收超过 idleTTL 且没有命令、端口转发或正在建立的通道的连接。
func (m *TunnelManager) ReapIdle(now time.Time) int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	ttl := m.idleTTL
	if ttl <= 0 {
		ttl = defaultTunnelIdleTTL
	}
	var expired []*nodeTunnel
	for id, tun := range m.tunnels {
		if tun == nil || !tun.isAlive() {
			delete(m.tunnels, id)
			if slot := m.nodeLocks[id]; slot != nil && slot.refs <= 0 {
				delete(m.nodeLocks, id)
			}
			continue
		}
		if slot := m.nodeLocks[id]; slot != nil && slot.refs > 0 {
			continue
		}
		tun.mu.Lock()
		idle := tun.activeChannels == 0 && !tun.lastUsed.IsZero() && now.Sub(tun.lastUsed) >= ttl
		tun.mu.Unlock()
		if idle {
			delete(m.tunnels, id)
			if slot := m.nodeLocks[id]; slot != nil && slot.refs <= 0 {
				delete(m.nodeLocks, id)
			}
			expired = append(expired, tun)
		}
	}
	m.mu.Unlock()

	for _, tun := range expired {
		tun.close()
	}
	return len(expired)
}

// 主动失效与回收必须等已有的节点操作结束。
func (m *TunnelManager) acquireNodeLock(nodeID string) func() {
	release, _ := m.acquireNodeLockContext(context.Background(), nodeID)
	return release
}

func (m *TunnelManager) acquireNodeLockContext(ctx context.Context, nodeID string) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	slot, ok := m.nodeLocks[nodeID]
	if !ok {
		slot = &nodeLockSlot{held: make(chan struct{}, 1)}
		m.nodeLocks[nodeID] = slot
	}
	slot.refs++
	m.mu.Unlock()

	dropRef := func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		slot.refs--
		if slot.refs == 0 && m.nodeLocks[nodeID] == slot && !m.tunnels[nodeID].isAlive() {
			delete(m.nodeLocks, nodeID)
		}
	}
	select {
	case slot.held <- struct{}{}:
	case <-ctx.Done():
		dropRef()
		return nil, ctx.Err()
	}
	release := sync.OnceFunc(func() {
		<-slot.held
		dropRef()
	})
	// 锁和取消可能同时就绪；进入缓存或打开远端通道之前，再核对一次请求。
	if err := ctx.Err(); err != nil {
		release()
		return nil, err
	}
	return release, nil
}

// NodeLockCount 返回当前驻留在内存中的节点分段锁槽数量（用于监控与内存止漏测试）。
func (m *TunnelManager) NodeLockCount() int {
	if m == nil {
		return 0
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.nodeLocks)
}

// EnsureForward 确保目标节点指定远端端口已映射到本机回环，返回 `http://127.0.0.1:<local_port>`。
func (m *TunnelManager) EnsureForward(ctx context.Context, opts TunnelConnectOptions, remotePort int) (string, error) {
	if remotePort < 1 || remotePort > 65535 {
		return "", fmt.Errorf("非法远端模型端口：%d", remotePort)
	}
	if err := validateTunnelOptions(opts); err != nil {
		return "", err
	}

	unlock, err := m.acquireNodeLockContext(ctx, opts.NodeID)
	if err != nil {
		return "", err
	}
	defer unlock()

	tun, err := m.getOrOpenLocked(ctx, opts, false)
	if err != nil {
		return "", err
	}

	tun.mu.Lock()
	if existing, ok := tun.forwards[remotePort]; ok && tun.isAlive() {
		tun.lastUsed = time.Now()
		localPort := existing.localPort
		tun.mu.Unlock()
		return fmt.Sprintf("http://127.0.0.1:%d", localPort), nil
	}
	tun.mu.Unlock()

	if !tun.isAlive() {
		tun, err = m.getOrOpenLocked(ctx, opts, true)
		if err != nil {
			return "", err
		}
	}

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", fmt.Errorf("绑定本机回环转发端口失败: %w", err)
	}
	localPort := ln.Addr().(*net.TCPAddr).Port

	tun.mu.Lock()
	if !tun.isAlive() {
		// 空闲回收器可能在取到隧道后将其关闭；已关闭隧道的 close 不会再执行，写入的 listener 将永久泄漏。
		tun.mu.Unlock()
		_ = ln.Close()
		return "", fmt.Errorf("Colab 隧道已被回收，请重试")
	}
	tun.forwards[remotePort] = &forwardEntry{listener: ln, localPort: localPort}
	tun.lastUsed = time.Now()
	tun.mu.Unlock()

	go serveLocalForward(tun, ln, remotePort)
	return fmt.Sprintf("http://127.0.0.1:%d", localPort), nil
}

// ExecCommand 复用目标节点的持久 SSH 隧道执行单条远端命令并采集标准输出、错误输出与退出码。
func (m *TunnelManager) ExecCommand(ctx context.Context, opts TunnelConnectOptions, command string) (*ExecResult, error) {
	return m.ExecCommandIO(ctx, opts, command, nil, nil)
}

// ExecCommandIO 与 ExecCommand 相同，但可把 stdin 流式送入远端命令、把 stdout 直接写到调用方（用于大文件传输，不受 16 MiB 输出缓冲限制）。
func (m *TunnelManager) ExecCommandIO(ctx context.Context, opts TunnelConnectOptions, command string, stdin io.Reader, stdout io.Writer) (*ExecResult, error) {
	if strings.TrimSpace(command) == "" {
		return nil, errors.New("待执行的远端命令不能为空")
	}
	if err := validateTunnelOptions(opts); err != nil {
		return nil, err
	}

	tun, session, err := m.acquireCommandSession(ctx, opts.NodeID, " Colab SSH 隧道", func(rebuild bool) (*nodeTunnel, error) {
		return m.getOrOpenLocked(ctx, opts, rebuild)
	})
	if err != nil {
		return nil, err
	}
	return runCommandSession(ctx, tun, session, "远端命令", command, stdin, stdout)
}

// InvalidateNode 主动断开并回收指定节点的持久隧道、端口转发及对应节点锁槽。
func (m *TunnelManager) InvalidateNode(nodeID string) {
	unlock := m.acquireNodeLock(nodeID)
	defer unlock()

	m.mu.Lock()
	tun, ok := m.tunnels[nodeID]
	if ok {
		delete(m.tunnels, nodeID)
	}
	m.mu.Unlock()
	if ok {
		tun.close()
	}
}

// HasAliveTunnel 检查指定节点当前是否已有可复用的存活持久隧道（持管理器短锁取指针后无锁检测存活态）。
func (m *TunnelManager) HasAliveTunnel(nodeID string) bool {
	if m == nil || strings.TrimSpace(nodeID) == "" {
		return false
	}
	m.mu.Lock()
	tun := m.tunnels[nodeID]
	m.mu.Unlock()
	return tun != nil && tun.isAlive()
}

// CloseAll 优雅停机时停止后台闲置回收协程并回收全部活跃节点隧道，返回关闭的隧道数量。
func (m *TunnelManager) CloseAll() int {
	if m == nil {
		return 0
	}
	m.stopOnce.Do(func() {
		if m.stopCh != nil {
			close(m.stopCh)
		}
	})
	m.mu.Lock()
	m.closed = true
	all := make([]*nodeTunnel, 0, len(m.tunnels))
	for id, tun := range m.tunnels {
		all = append(all, tun)
		delete(m.tunnels, id)
	}
	for id, slot := range m.nodeLocks {
		if slot.refs <= 0 {
			delete(m.nodeLocks, id)
		}
	}
	m.mu.Unlock()

	var wg sync.WaitGroup
	for _, tun := range all {
		wg.Add(1)
		go func(t *nodeTunnel) {
			defer wg.Done()
			t.close()
		}(tun)
	}
	wg.Wait()
	return len(all)
}

func (m *TunnelManager) getOrOpenLocked(ctx context.Context, opts TunnelConnectOptions, forceRebuild bool) (*nodeTunnel, error) {

	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return nil, net.ErrClosed
	}
	existing := m.tunnels[opts.NodeID]
	m.mu.Unlock()

	if existing != nil {
		if !forceRebuild && existing.targetKey == tunnelTargetKey(opts) && existing.isAlive() {
			return existing, nil
		}
		m.mu.Lock()
		if m.tunnels[opts.NodeID] == existing {
			delete(m.tunnels, opts.NodeID)
		}
		m.mu.Unlock()
		existing.close()
	}

	tun, err := openNodeTunnel(ctx, opts)
	if err != nil {
		return nil, err
	}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		tun.close()
		return nil, net.ErrClosed
	}
	m.tunnels[opts.NodeID] = tun
	m.mu.Unlock()
	return tun, nil
}

func tunnelTargetKey(opts TunnelConnectOptions) string {
	user := strings.TrimSpace(opts.SSHUser)
	if user == "" {
		user = "root"
	}
	routeSuffix := ""
	if rk := strings.TrimSpace(opts.RouteKey); rk != "" {
		routeSuffix = "|route=" + rk
	}
	if opts.HTTPClient != nil {
		routeSuffix += fmt.Sprintf("|hc=%p", opts.HTTPClient)
	}
	hasCustomDial := opts.DialContext != nil
	if opts.CLIProfile != nil {
		proxyDigest := "custom-dial"
		if !hasCustomDial {
			proxy, err := opts.CLIProfile.defaultProxyConfig()
			proxyDigest = tunnelProxyDigest(proxy)
			if err != nil {
				proxyDigest = "invalid-proxy"
			}
		}
		return "profile-cli:" + opts.CLIProfile.home + "|" + opts.CLISessionName + "|" + opts.RuntimeID + "|" + user + "|" + proxyDigest + routeSuffix
	}
	proxyURL := strings.TrimRight(strings.TrimSpace(opts.ProxyURL), "/")
	outboundDigest := tunnelProxyDigest(opts.OutboundProxyURL)
	if hasCustomDial {
		outboundDigest = "custom-dial"
	}
	if opts.PublicV1Beta {
		return "official-cli:" + opts.RuntimeID + "|" + proxyURL + "|" + user + "|" + outboundDigest + routeSuffix
	}
	return "colab:" + proxyURL + "|" + user + "|" + outboundDigest + routeSuffix
}

// tunnelProxyDigest 将出口代理地址做脱敏短摘要纳入隧道复用键，确保更换代理后立即触发重建且内存中不留明文代理账密。
func tunnelProxyDigest(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(clean))
	return hex.EncodeToString(sum[:8])
}
