// 包 app 的跨领域最小解耦适配器集合（原生谷歌协议、多候选零泄漏代理池、自有 SSH 直连与精确端口隧道桥接）。
package app

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

var probeTempJSONRe = regexp.MustCompile(`"gpu_temperature_c"\s*:\s*([0-9]+(?:\.[0-9]+)?)`)

// colabRuntimeBridge 统一桥接原生谷歌协议、WebSocket-SSH 隧道与自有 SSH 主机，满足算力池、抢卡、配方与工作台最小接口。
type colabRuntimeBridge struct {
	store    *db.Store
	vault    *core.Vault
	accounts *accounts.Service
	tunnels  *colab.TunnelManager

	sinkMu   sync.RWMutex
	tempSink func(nodeID string, tempC float64)

	cliVerifyMu       sync.Mutex
	cliVerifyInflight map[string]*cliVerifyFlight
	cliVerifyCache    map[string]cliVerifyCacheEntry

	routeCache  routeCache
	driveMounts driveMounts
}

const cliVerifyCacheTTL = 60 * time.Second

type cliVerifyCacheEntry struct {
	profile   *colab.CLIProfile
	dir       string
	email     string
	proxyURL  string
	expiresAt time.Time
}

type cliVerifyFlight struct {
	done    chan struct{}
	profile *colab.CLIProfile
	err     error
}

func newColabRuntimeBridge(store *db.Store, vault *core.Vault, accSvc *accounts.Service, tunnels *colab.TunnelManager) *colabRuntimeBridge {
	return &colabRuntimeBridge{
		store:             store,
		vault:             vault,
		accounts:          accSvc,
		tunnels:           tunnels,
		cliVerifyInflight: make(map[string]*cliVerifyFlight),
		cliVerifyCache:    make(map[string]cliVerifyCacheEntry),
	}
}

// resolveDefaultProxyForAccount 按「账号专属代理 > 系统全局默认代理」优先级解析脱敏前的出口代理地址。
func (b *colabRuntimeBridge) resolveDefaultProxyForAccount(ctx context.Context, accountID string) string {
	if b.store == nil || b.store.SQL == nil || b.vault == nil {
		return ""
	}
	if strings.TrimSpace(accountID) != "" {
		var accEnc sql.NullString
		if err := b.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(proxy_encrypted, '') FROM accounts WHERE id = ?`, accountID).Scan(&accEnc); err == nil {
			if raw := strings.TrimSpace(accEnc.String); raw != "" {
				if plain, decErr := b.vault.Decrypt(raw); decErr == nil && strings.TrimSpace(plain) != "" {
					return strings.TrimSpace(plain)
				}
			}
		}
	}
	var sysRaw string
	if err := b.store.SQL.QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'default_proxy_encrypted'`).Scan(&sysRaw); err == nil {
		var enc string
		if json.Unmarshal([]byte(sysRaw), &enc) == nil && strings.TrimSpace(enc) != "" {
			if plain, decErr := b.vault.Decrypt(enc); decErr == nil && strings.TrimSpace(plain) != "" {
				return strings.TrimSpace(plain)
			}
		}
	}
	return ""
}

// SetTemperatureSink 绑定温度回写回调（如 poolSvc.SetNodeTemperature），使保活与配方探针采集到的温度实时同步算力池。
func (b *colabRuntimeBridge) SetTemperatureSink(fn func(nodeID string, tempC float64)) {
	b.sinkMu.Lock()
	b.tempSink = fn
	b.sinkMu.Unlock()
}

func (b *colabRuntimeBridge) emitNodeTemperature(nodeID string, tempC float64) {
	if nodeID == "" || tempC < 0 || tempC > 130 {
		return
	}
	b.sinkMu.RLock()
	fn := b.tempSink
	b.sinkMu.RUnlock()
	if fn != nil {
		fn(nodeID, tempC)
	}
}

func (b *colabRuntimeBridge) newColabClientForAccount(ctx context.Context, accountID string, dial racer.DialFunc) (*colab.Client, string, error) {
	tok, proxyPlain, publicV1Beta, err := b.accounts.EnsureAccountAccess(ctx, accountID)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(proxyPlain) == "" {
		proxyPlain = b.resolveDefaultProxyForAccount(ctx, accountID)
	}
	opts := colab.ClientOptions{ProxyURL: proxyPlain, Timeout: 45 * time.Second, PublicV1Beta: publicV1Beta}
	if dial != nil && publicV1Beta {
		return nil, "", errors.New("请选择单个账号、关闭多地区并发，再通过 Colab 官方 API 申请运行时")
	}
	if dial != nil {
		opts.DialContext = colab.DialContextFunc(dial)
		opts.ProxyURL = ""
	}
	cli, err := colab.NewClient(opts)
	if err != nil {
		return nil, "", err
	}
	return cli, tok, nil
}

// ReleaseRuntime 满足 pool.ColabRuntimeOperator：执行原生谷歌运行时卸载与二次停费复核。
func (b *colabRuntimeBridge) ReleaseRuntime(ctx context.Context, req pool.ReleaseRuntimeRequest) (bool, error) {
	if req.NodeID != "" && b.tunnels != nil {
		b.tunnels.InvalidateNode(req.NodeID)
		b.routeCache.dropNode(req.NodeID)
	}
	if strings.EqualFold(req.Mode, string(core.ModeSimulation)) {
		return true, nil
	}
	if strings.TrimSpace(req.AccountID) == "" || strings.TrimSpace(req.ColabEndpoint) == "" {
		return false, fmt.Errorf("%w: 缺少账号或远端端点标识", pool.ErrStopNotVerified)
	}
	if profile, err := b.accountCLI(ctx, req.AccountID); err != nil {
		return false, err
	} else if profile != nil {
		return releaseCLI(ctx, profile, req)
	}
	cli, tok, err := b.newColabClientForAccount(ctx, req.AccountID, nil)
	if err != nil {
		return false, err
	}
	return releaseAssignedRuntime(ctx, cli, tok, req.ColabEndpoint, req.EnforceDoubleCheck)
}

func releaseAssignedRuntime(ctx context.Context, cli *colab.Client, tok, endpoint string, doubleCheck bool) (bool, error) {
	if err := cli.Unassign(ctx, tok, endpoint); err != nil {
		return false, err
	}
	if !doubleCheck {
		return false, nil
	}
	item, err := confirmedAssignment(ctx, cli, tok, endpoint)
	if err != nil {
		return false, err
	}
	if item != nil {
		return false, pool.ErrStopNotVerified
	}
	if !cli.UsesPublicAPI() {
		// The legacy absence check already matched two inventories and CCU usage.
		return true, nil
	}
	// An idempotent public DELETE also needs absence from the owner's list.
	list, err := cli.ListAssignments(ctx, tok)
	if err != nil {
		return false, err
	}
	for _, item := range list {
		if strings.EqualFold(strings.TrimSpace(item.Endpoint), strings.TrimSpace(endpoint)) {
			return false, pool.ErrStopNotVerified
		}
	}
	return true, nil
}

// PingKeepAlive 满足 pool.ColabRuntimeOperator：确认在线、刷新代理令牌并复用隧道以 8 秒短超时采集显存/利用率/温度/磁盘。
func (b *colabRuntimeBridge) PingKeepAlive(ctx context.Context, req pool.KeepAliveRequest) (pool.KeepAliveResult, error) {
	if strings.EqualFold(req.Mode, string(core.ModeSimulation)) {
		temp := 41.5
		var vramTotal float64
		usedVRAM := 2.4
		usedDisk := 28.0
		if b.store != nil && b.store.SQL != nil && strings.TrimSpace(req.NodeID) != "" {
			var origVRAMTotal, origVRAMUsed, origDiskTotal, origDiskUsed float64
			if qErr := b.store.Reader().QueryRowContext(
				ctx,
				`SELECT vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb FROM pool_nodes WHERE id = ?`,
				req.NodeID,
			).Scan(&origVRAMTotal, &origVRAMUsed, &origDiskTotal, &origDiskUsed); qErr == nil {
				vramTotal = origVRAMTotal
				if origVRAMUsed > usedVRAM {
					usedVRAM = origVRAMUsed
				}
				if origVRAMTotal > 0 && usedVRAM > origVRAMTotal {
					usedVRAM = origVRAMTotal
				}
				if origDiskUsed > usedDisk {
					usedDisk = origDiskUsed
				}
				if origDiskTotal > 0 && usedDisk > origDiskTotal {
					usedDisk = origDiskTotal
				}
			}
		}
		// 演练 GPU 采样沿用节点的显存规格，磁盘总量保留原值。
		return pool.KeepAliveResult{
			Alive: true,
			Telemetry: &pool.TelemetrySnapshot{
				VRAMTotalGB: vramTotal, VRAMUsedGB: usedVRAM,
				GPUUtilPercent: 8.0, GPUTemperatureC: &temp, DiskTotalGB: 0, DiskUsedGB: usedDisk,
			},
		}, nil
	}

	// 支持自有 SSH 显卡节点立即心跳与遥测采集（BUG-V2-05 / OPS-P1-01）。
	if !req.CheckCLISessionOnly && req.NodeID != "" && b.isSSHNode(ctx, req.NodeID) {
		tel, sshErr := b.probeSSHNodeTelemetry(ctx, req.NodeID)
		if sshErr != nil {
			return pool.KeepAliveResult{Alive: false, ErrorMessage: sshErr.Error()}, nil
		}
		return pool.KeepAliveResult{Alive: true, Telemetry: tel}, nil
	}

	if strings.TrimSpace(req.AccountID) == "" || strings.TrimSpace(req.ColabEndpoint) == "" {
		return pool.KeepAliveResult{ErrorMessage: "缺少账号或远端端点标识，无法核实云端会话状态"}, nil
	}
	profile, err := b.accountCLI(ctx, req.AccountID)
	if err != nil {
		return pool.KeepAliveResult{}, err
	}
	if req.CheckCLISessionOnly && (profile == nil || profile.UsesWebADC()) {
		return pool.KeepAliveResult{}, errors.New("无法从原生命令行账号核对零余额 T4 会话")
	}
	if profile != nil {
		session, err := findCLIRuntime(ctx, profile, req.ColabEndpoint)
		if err != nil {
			return pool.KeepAliveResult{}, err
		}
		if session == nil {
			if b.tunnels != nil {
				b.tunnels.InvalidateNode(req.NodeID)
				b.routeCache.dropNode(req.NodeID)
			}
			return pool.KeepAliveResult{SessionGone: true, ErrorMessage: "官方 CLI 已确认该实例离线"}, nil
		}
		result := pool.KeepAliveResult{Alive: true}
		if !req.CheckCLISessionOnly && session.Name != "" {
			result.Telemetry = b.probeColabTelemetryQuick(ctx, colab.TunnelConnectOptions{
				NodeID: req.NodeID, CLIProfile: profile, CLISessionName: session.Name, RuntimeID: session.Endpoint,
			})
		}
		return result, nil
	}
	cli, tok, err := b.newColabClientForAccount(ctx, req.AccountID, nil)
	if err != nil {
		return pool.KeepAliveResult{Alive: false, ErrorMessage: err.Error()}, err
	}
	item, err := confirmedAssignment(ctx, cli, tok, req.ColabEndpoint)
	if err != nil {
		return pool.KeepAliveResult{Alive: false, ErrorMessage: err.Error()}, err
	}
	if item != nil {
		expAt := ""
		if item.RuntimeProxyInfo.TokenExpiresInSeconds > 0 {
			expAt = time.Now().UTC().Add(time.Duration(item.RuntimeProxyInfo.TokenExpiresInSeconds) * time.Second).Format("2006-01-02T15:04:05Z")
		}
		expires, _ := parseRFC3339Flexible(expAt)
		tel := b.probeColabTelemetryQuick(ctx, colab.TunnelConnectOptions{NodeID: req.NodeID, ProxyURL: item.RuntimeProxyInfo.URL, ProxyToken: item.RuntimeProxyInfo.Token, SSHUser: "root", PublicV1Beta: cli.UsesPublicAPI(), RuntimeID: item.Endpoint, ProxyTokenExpiresAt: expires})
		return pool.KeepAliveResult{
			Alive:               true,
			Telemetry:           tel,
			ProxyURL:            item.RuntimeProxyInfo.URL,
			ProxyToken:          item.RuntimeProxyInfo.Token,
			ProxyTokenExpiresAt: expAt,
		}, nil
	}
	if b.tunnels != nil && req.NodeID != "" {
		b.tunnels.InvalidateNode(req.NodeID)
		b.routeCache.dropNode(req.NodeID)
	}
	return pool.KeepAliveResult{Alive: false, SessionGone: true, ErrorMessage: "远端运行时已释放或断开"}, nil
}

func confirmedAssignment(ctx context.Context, cli *colab.Client, token, endpoint string) (*colab.ListedAssignment, error) {
	if cli.UsesPublicAPI() {
		return cli.GetAssignment(ctx, token, endpoint)
	}
	items, err := cli.ListAssignments(ctx, token)
	if err != nil {
		return nil, err
	}
	for _, item := range items {
		if strings.TrimSpace(item.Endpoint) == endpoint {
			return &item, nil
		}
	}
	info, err := cli.GetCCUInfo(ctx, token)
	if err != nil {
		return nil, err
	}
	first, err := colab.LegacyInventoryEndpoints(info, items)
	if err != nil {
		return nil, err
	}
	return nil, colab.ConfirmLegacyInventory(ctx, token, info, first, cli.ListAssignments)
}

func (b *colabRuntimeBridge) probeColabTelemetryQuick(ctx context.Context, opts colab.TunnelConnectOptions) *pool.TelemetrySnapshot {
	return b.convertTelemetry(opts.NodeID, b.readColabTelemetry(ctx, opts))
}

func (b *colabRuntimeBridge) readColabTelemetry(ctx context.Context, opts colab.TunnelConnectOptions) *colab.NodeTelemetry {
	if b.tunnels == nil || opts.NodeID == "" || !canOpenColabTunnel(opts) {
		return nil
	}
	timeout := 8 * time.Second
	// 原生命令行节点首次冷启隧道需要串行拉起 CLI 并完成 SSH 握手，放宽至 25 秒避免遥测永远超时为空。
	if opts.CLIProfile != nil && !b.tunnels.HasAliveTunnel(opts.NodeID) {
		timeout = 25 * time.Second
	}
	probeCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	res, err := b.tunnels.ExecCommand(probeCtx, opts, colab.TelemetryProbeCommand)
	if err != nil || res == nil {
		return nil
	}
	return colab.ParseTelemetryProbeOutput(res.Stdout)
}

func (b *colabRuntimeBridge) probeSSHNodeTelemetry(ctx context.Context, nodeID string) (*pool.TelemetrySnapshot, error) {
	if b.tunnels == nil {
		return nil, errors.New("未初始化 SSH 隧道管理器")
	}
	sshOpts, err := b.loadSSHDirectOpts(ctx, nodeID)
	if err != nil {
		return nil, err
	}
	probeCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	res, err := b.tunnels.ExecCommandSSH(probeCtx, sshOpts, colab.TelemetryProbeCommand)
	if err != nil {
		return nil, err
	}
	if res == nil {
		return nil, nil
	}
	return b.convertTelemetry(nodeID, colab.ParseTelemetryProbeOutput(res.Stdout)), nil
}

func (b *colabRuntimeBridge) convertTelemetry(nodeID string, raw *colab.NodeTelemetry) *pool.TelemetrySnapshot {
	if raw == nil {
		return nil
	}
	if raw.VRAMTotalGB > 0 && raw.GPUTemperatureC != nil {
		b.emitNodeTemperature(nodeID, *raw.GPUTemperatureC)
	}
	return &pool.TelemetrySnapshot{
		VRAMTotalGB:     raw.VRAMTotalGB,
		VRAMUsedGB:      raw.VRAMUsedGB,
		VRAMPercent:     pool.CalcVRAMPercent(raw.VRAMUsedGB, raw.VRAMTotalGB),
		GPUUtilPercent:  raw.GPUUtilPercent,
		GPUTemperatureC: raw.GPUTemperatureC,
		DiskTotalGB:     raw.DiskTotalGB,
		DiskUsedGB:      raw.DiskUsedGB,
	}
}

// ScanRemoteAssignments 满足 pool.ColabRuntimeOperator：拉取账号云端活跃运行时用于游离卡扫描。
func (b *colabRuntimeBridge) ScanRemoteAssignments(ctx context.Context, accountID string) ([]pool.RemoteAssignment, error) {
	if profile, err := b.accountCLI(ctx, accountID); err != nil {
		return nil, err
	} else if profile != nil {
		return scanCLI(ctx, profile)
	}
	cli, tok, err := b.newColabClientForAccount(ctx, accountID, nil)
	if err != nil {
		return nil, err
	}
	list, err := cli.ListAssignments(ctx, tok)
	if err != nil {
		return nil, err
	}
	out := make([]pool.RemoteAssignment, 0, len(list))
	for _, item := range list {
		label := colab.NormalizeGPULabel(item.Accelerator, 0)
		spec := colab.OfficialGPUSpecs[label]
		if spec.Label == "" {
			spec = colab.OfficialGPUSpecs["T4-16GB"]
		}
		if cli.UsesPublicAPI() {
			spec = item.PublicHardwareSpec()
			label = spec.Label
		}
		out = append(out, pool.RemoteAssignment{
			ColabEndpoint: item.Endpoint, GPUType: spec.Label,
			VRAMTotalGB: spec.VRAMGB, CUPerHour: spec.CUPerHour, EndpointURL: item.RuntimeProxyInfo.URL,
		})
	}
	return out, nil
}

// Allocate 满足 racer.RuntimeAllocator：经指定国家区域原生拨号器向谷歌发起抢卡分配。
func (b *colabRuntimeBridge) Allocate(ctx context.Context, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	if strings.EqualFold(req.Mode, string(core.ModeSimulation)) {
		tier := "L4-24GB"
		if len(req.GPUPriority) > 0 && strings.TrimSpace(req.GPUPriority[0]) != "" {
			tier = req.GPUPriority[0]
		}
		label := colab.NormalizeGPULabel(tier, 0)
		spec := colab.OfficialGPUSpecs[label]
		if spec.Label == "" {
			spec = colab.OfficialGPUSpecs["L4-24GB"]
		}
		if req.ZeroCUT4 {
			// 演练使用虚拟资源，不产生计算单元费用。
			spec.CUPerHour = 0
		}
		req.ReportSimulatedAllocation(tier, spec.Label)
		return &racer.AllocateResult{
			RuntimeID: "node-race-" + uuid.NewString()[:10], AccountID: req.AccountID,
			GPUType: spec.Label, VRAMTotalGB: spec.VRAMGB, VerifiedVRAMGB: spec.VRAMGB,
			DiskTotalGB: 195, CUPerHour: spec.CUPerHour, EndpointURL: "http://127.0.0.1:8000",
			ColabEndpoint: "sim-ep-" + uuid.NewString()[:8], AllocatedRegion: req.RegionLabel, Mode: string(core.ModeSimulation),
		}, nil
	}

	if req.ZeroCUT4 {
		if req.Mode != string(core.ModeLive) || b.accounts == nil || req.AccountID == "" {
			return nil, errors.New("0 CU 档位需要真实模式下的一个原生 CLI 账号")
		}
		profile, err := b.accountCLIUnverifiedFast(ctx, req.AccountID)
		if err != nil {
			return nil, err
		}
		if profile == nil {
			return nil, errors.New("无法确认原生 CLI 账号绑定，未提交 T4 申请")
		}
		email, err := b.registeredCLIEmail(ctx, req.AccountID)
		if err != nil {
			return nil, err
		}
		return allocateCLIForIdentity(ctx, profile, req, email)
	}

	profile, err := b.accountCLI(ctx, req.AccountID)
	if err != nil {
		skipCardAttempts(req, racer.AcceleratorPriority(req.GPUPriority), 0, "账号授权准备未完成，未发出显卡申请")
		return nil, err
	}
	var allocated *racer.AllocateResult
	if profile != nil {
		allocated, err = allocateCLI(ctx, profile, req)
	} else {
		cli, tok, clientErr := b.newColabClientForAccount(ctx, req.AccountID, req.DialContext)
		if clientErr != nil {
			skipCardAttempts(req, racer.AcceleratorPriority(req.GPUPriority), 0, "账号连接准备未完成，未发出显卡申请")
			return nil, clientErr
		}
		allocated, err = allocateWithColabClient(ctx, cli, tok, req)
	}
	if err == nil && allocated != nil && allocated.GPUType == "A100" {
		b.measureAllocatedA100(ctx, req, profile, allocated)
	}
	return allocated, err
}

func allocateWithColabClient(ctx context.Context, cli *colab.Client, tok string, req racer.AllocateRequest) (*racer.AllocateResult, error) {
	accels := racer.AcceleratorPriority(req.GPUPriority)
	var (
		res       *colab.AssignResult
		chosenNBH string
		lastErr   error
	)
	for i, accel := range accels {
		if ctx.Err() != nil {
			skipCardAttempts(req, accels, i, "当前出口已取消，尚未开始此档申请")
			return nil, ctx.Err()
		}
		attempt := beginCardAttempt(req, accels, i)
		nbh := colab.GenerateNotebookHash()
		assignRes, assignErr := cli.Assign(ctx, tok, colab.AssignOptions{
			NotebookHash: nbh, Variant: "GPU", Accelerator: accel, HighMem: false, Receipt: &attempt.receipt,
		})
		if assignErr == nil && assignRes != nil {
			if assignRes.ReusedExisting {
				attempt.report("error", "预检返回已有运行时，未创建新实例", false)
				return nil, errors.New("Google 返回了已经存在的运行时，本次申请没有新建实例。请在账号池同步后查看。")
			}
			// 即使同毫秒 ctx 恰好已被其他胜出路取消，也必须返回已拿到的 assignRes 交由上层立刻补释并计入重复释放统计！
			attempt.allocated(assignRes.Accelerator, "官方创建回执")
			res, chosenNBH, lastErr = assignRes, nbh, nil
			break
		}
		reason, retry := colabAllocationFailure(req, assignErr)
		attempt.failed(assignErr, retry)
		if !retry {
			return nil, reason
		}
		lastErr = reason
	}
	if res == nil {
		if lastErr != nil {
			return nil, lastErr
		}
		return nil, colab.ErrNoCapacity
	}
	accelerator := strings.TrimSpace(res.Accelerator)
	if accelerator == "" && !cli.UsesPublicAPI() && ctx.Err() == nil {
		// 旧式创建接口可省略卡型。即使补读清单失败，仍须把此实例句柄交给引擎释放。
		readCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		items, listErr := cli.ListAssignments(readCtx, tok)
		cancel()
		if listErr == nil {
			accelerator = assignedEndpointHardware(items, res.Endpoint)
		}
	}
	spec := colab.GPUSpec{Label: accelerator}
	if accelerator != "" {
		if known, ok := colab.OfficialGPUSpecs[colab.NormalizeGPULabel(accelerator, 0)]; ok {
			spec = allocationHardwareSpec(known)
		}
	}
	expAt := ""
	if res.RuntimeProxyInfo.TokenExpiresInSeconds > 0 {
		expAt = time.Now().UTC().Add(time.Duration(res.RuntimeProxyInfo.TokenExpiresInSeconds) * time.Second).Format("2006-01-02T15:04:05Z")
	}
	allocatedRegion := strings.TrimSpace(req.RegionLabel)
	if allocatedRegion == "" {
		allocatedRegion = strings.TrimSpace(req.RegionCode)
	}
	return &racer.AllocateResult{
		RuntimeID: "node-race-" + uuid.NewString()[:10], AccountID: req.AccountID,
		GPUType: spec.Label, VRAMTotalGB: spec.VRAMGB, VerifiedVRAMGB: spec.VRAMGB,
		DiskTotalGB: 195, CUPerHour: spec.CUPerHour, EndpointURL: res.RuntimeProxyInfo.URL,
		ColabEndpoint: res.Endpoint, ProxyURL: res.RuntimeProxyInfo.URL, ProxyToken: res.RuntimeProxyInfo.Token,
		PublicV1Beta:        cli.UsesPublicAPI(),
		ProxyTokenExpiresAt: expAt, NotebookHash: chosenNBH, AllocatedRegion: allocatedRegion, Mode: string(core.ModeLive),
	}, nil
}

// 保留原有换档策略，同时把实际决策交给本次卡型的日志。
func colabAllocationFailure(req racer.AllocateRequest, err error) (reason error, retry bool) {
	if errors.Is(err, colab.ErrRuntimeCleanupUnconfirmed) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err, false
	}
	proxied := !req.IsDirect && req.DialContext != nil
	var apiErr *colab.APIError
	if errors.As(err, &apiErr) {
		if apiErr.StatusCode == http.StatusTooManyRequests || apiErr.StatusCode == http.StatusPreconditionFailed {
			return &racer.RateLimitError{StatusCode: apiErr.StatusCode, CooldownSeconds: 90, Message: apiErr.Error()}, false
		}
		if errors.Is(err, colab.ErrGeoRestricted) && proxied {
			return &racer.ProxyRouteError{Message: apiErr.Error()}, false
		}
		return err, !errors.Is(err, colab.ErrAuth) && !errors.Is(err, colab.ErrBillingRestricted)
	}
	if proxied {
		return &racer.ProxyRouteError{Message: err.Error()}, false
	}
	return err, false
}

func assignedEndpointHardware(items []colab.ListedAssignment, endpoint string) string {
	device := ""
	for _, item := range items {
		if item.Endpoint != endpoint {
			continue
		}
		if device != "" || strings.TrimSpace(item.Accelerator) == "" {
			return ""
		}
		device = strings.TrimSpace(item.Accelerator)
	}
	return device
}

// Release 满足 racer.RuntimeAllocator：释放降级拦截或竞速多余实例。
func (b *colabRuntimeBridge) Release(ctx context.Context, req racer.ReleaseRequest) (bool, error) {
	return b.ReleaseRuntime(ctx, pool.ReleaseRuntimeRequest{
		NodeID: req.RuntimeID, AccountID: req.AccountID, ColabEndpoint: req.ColabEndpoint,
		EndpointURL: req.EndpointURL, CLISessionName: req.CLISessionName,
		EnforceDoubleCheck: req.EnforceDoubleCheck, Mode: req.Mode,
	})
}

func (b *colabRuntimeBridge) isSSHNode(ctx context.Context, nodeID string) bool {
	if b.store == nil || b.store.SQL == nil || nodeID == "" {
		return false
	}
	var src sql.NullString
	if err := b.store.SQL.QueryRowContext(ctx, `SELECT COALESCE(source_type, 'colab') FROM pool_nodes WHERE id = ?`, nodeID).Scan(&src); err != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(src.String), "ssh")
}

func (b *colabRuntimeBridge) loadSSHDirectOpts(ctx context.Context, nodeID string) (colab.SSHDirectOptions, error) {
	var host, user, authType, credEnc sql.NullString
	var port int
	err := b.store.SQL.QueryRowContext(
		ctx,
		`SELECT ssh_host, COALESCE(ssh_port, 22), ssh_user, COALESCE(ssh_auth_type, 'password'), COALESCE(ssh_credential_encrypted, '')
		 FROM pool_nodes WHERE id = ?`,
		nodeID,
	).Scan(&host, &port, &user, &authType, &credEnc)
	if err != nil {
		return colab.SSHDirectOptions{}, fmt.Errorf("未找到自有 SSH 节点 %s 连接配置: %w", nodeID, err)
	}
	credPlain := ""
	if strings.TrimSpace(credEnc.String) != "" && b.vault != nil {
		dec, decErr := b.vault.Decrypt(credEnc.String)
		if decErr != nil {
			return colab.SSHDirectOptions{}, fmt.Errorf("解密自有 SSH 节点凭据失败: %w", decErr)
		}
		credPlain = dec
	}
	return colab.SSHDirectOptions{
		NodeID: nodeID, Host: strings.TrimSpace(host.String), Port: port,
		User: strings.TrimSpace(user.String), AuthType: strings.TrimSpace(authType.String), Credential: credPlain,
	}, nil
}

func (b *colabRuntimeBridge) loadTunnelOpts(ctx context.Context, nodeID string, forceRefresh bool) (colab.TunnelConnectOptions, string, error) {
	var sourceType, proxyURL, tokenEnc, tokenExp, accountID, colabEndpoint, cliName sql.NullString
	var publicV1Beta bool
	err := b.store.Reader().QueryRowContext(
		ctx,
		`SELECT COALESCE(source_type, 'colab'), proxy_url, proxy_token_encrypted, proxy_token_expires_at, account_id, colab_endpoint, cli_session_name,
		EXISTS (SELECT 1 FROM google_account_bindings gb WHERE gb.account_id=pool_nodes.account_id AND gb.mode='live')
		 FROM pool_nodes WHERE id = ?`,
		nodeID,
	).Scan(&sourceType, &proxyURL, &tokenEnc, &tokenExp, &accountID, &colabEndpoint, &cliName, &publicV1Beta)
	if err != nil {
		return colab.TunnelConnectOptions{}, "", fmt.Errorf("未找到算力节点 %s 隧道参数: %w", nodeID, err)
	}
	src := strings.ToLower(strings.TrimSpace(sourceType.String))
	if src == "ssh" {
		return colab.TunnelConnectOptions{NodeID: nodeID}, src, nil
	}
	// 已有存活复用隧道且非强制刷新时，免拉起外部 colab whoami 核验直接复构 CLIProfile 命中复用隧道。
	var profile *colab.CLIProfile
	if !forceRefresh && b.tunnels != nil && b.tunnels.HasAliveTunnel(nodeID) && strings.TrimSpace(cliName.String) != "" {
		profile, err = b.accountCLIUnverifiedFast(ctx, accountID.String)
		if err != nil {
			profile, err = b.accountCLI(ctx, accountID.String)
		}
	} else {
		profile, err = b.accountCLI(ctx, accountID.String)
	}
	if err != nil {
		return colab.TunnelConnectOptions{}, src, err
	} else if profile != nil {
		name := cliName.String
		if name == "" || forceRefresh {
			session, err := findCLIRuntime(ctx, profile, colabEndpoint.String)
			if err != nil {
				return colab.TunnelConnectOptions{}, src, err
			}
			if session == nil || session.Name == "" {
				return colab.TunnelConnectOptions{}, src, errors.New("此实例没有可连接的官方 CLI 会话")
			}
			name = session.Name
		}
		return colab.TunnelConnectOptions{NodeID: nodeID, CLIProfile: profile, CLISessionName: name, RuntimeID: colabEndpoint.String}, src, nil
	}
	pURL, tokenPlain := strings.TrimSpace(proxyURL.String), ""
	if tokenEnc.Valid && strings.TrimSpace(tokenEnc.String) != "" && b.vault != nil {
		if dec, decErr := b.vault.Decrypt(tokenEnc.String); decErr == nil {
			tokenPlain = strings.TrimSpace(dec)
		}
	}
	needRefresh := forceRefresh || tokenPlain == "" || pURL == ""
	if !needRefresh && tokenExp.Valid && strings.TrimSpace(tokenExp.String) != "" {
		if expTime, ok := parseRFC3339Flexible(tokenExp.String); ok && !expTime.After(time.Now().UTC().Add(5*time.Minute)) {
			needRefresh = true
		}
	}
	if needRefresh && src == "colab" && strings.TrimSpace(accountID.String) != "" && strings.TrimSpace(colabEndpoint.String) != "" {
		if rURL, rTok, expiry, refErr := b.refreshNodeProxyToken(ctx, nodeID, accountID.String, colabEndpoint.String); refErr == nil {
			pURL, tokenPlain = rURL, rTok
			tokenExp = sql.NullString{String: expiry, Valid: true}
		} else if publicV1Beta {
			return colab.TunnelConnectOptions{}, src, refErr
		}
	}
	expires, _ := parseRFC3339Flexible(tokenExp.String)
	return colab.TunnelConnectOptions{NodeID: nodeID, ProxyURL: pURL, ProxyToken: tokenPlain, SSHUser: "root", PublicV1Beta: publicV1Beta, RuntimeID: colabEndpoint.String, ProxyTokenExpiresAt: expires}, src, nil
}

func (b *colabRuntimeBridge) refreshNodeProxyToken(ctx context.Context, nodeID, accountID, colabEndpoint string) (string, string, string, error) {
	cli, tok, err := b.newColabClientForAccount(ctx, accountID, nil)
	if err != nil {
		return "", "", "", err
	}
	item, err := cli.GetAssignment(ctx, tok, colabEndpoint)
	if err != nil {
		return "", "", "", err
	}
	if item != nil {
		pURL, pTok := strings.TrimSpace(item.RuntimeProxyInfo.URL), strings.TrimSpace(item.RuntimeProxyInfo.Token)
		if pURL == "" || pTok == "" {
			return "", "", "", errors.New("谷歌返回的运行时代理令牌为空")
		}
		expAt := item.RuntimeProxyInfo.ExpiresAt(time.Now().UTC()).Format("2006-01-02T15:04:05Z")
		if encTok, encErr := b.vault.Encrypt(pTok); encErr == nil {
			_ = db.RunWithRetry(ctx, 3, func() error {
				_, uErr := b.store.SQL.ExecContext(ctx,
					`UPDATE pool_nodes SET proxy_url = ?, proxy_token_encrypted = ?, proxy_token_expires_at = ?, updated_at = ? WHERE id = ?`,
					pURL, encTok, expAt, core.UTCNowISO(), nodeID)
				return uErr
			})
		}
		return pURL, pTok, expAt, nil
	}
	return "", "", "", fmt.Errorf("谷歌云端未找到活跃运行时 %s", colabEndpoint)
}

func parseRFC3339Flexible(raw string) (time.Time, bool) {
	s := strings.TrimSpace(raw)
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z"} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// ExecNodeCommand 满足 recipes.RemoteExecutor：支持 Colab 持久隧道与自有 SSH 显卡服务器双通道命令执行。
func (b *colabRuntimeBridge) ExecNodeCommand(ctx context.Context, nodeID, command string, timeout time.Duration) (string, string, int, error) {
	return b.execNodeIO(ctx, nodeID, command, timeout, nil, nil)
}

// UploadToNode 把本地数据流式写到节点上的文件（先写临时文件再改名，避免半截文件）。
func (b *colabRuntimeBridge) UploadToNode(ctx context.Context, nodeID, remotePath string, r io.Reader) error {
	if !safeRemoteFileRe.MatchString(remotePath) {
		return fmt.Errorf("远端路径不合法: %s", remotePath)
	}
	q := "'" + remotePath + "'"
	cmd := `mkdir -p "$(dirname ` + q + `)" && cat > ` + q + `.part && mv -f ` + q + `.part ` + q
	_, stderr, code, err := b.execNodeIO(ctx, nodeID, cmd, 0, r, nil)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("写入远端文件失败（%d）：%s", code, strings.TrimSpace(stderr))
	}
	return nil
}

// DownloadFromNode 把节点上的文件流式读到 w。
func (b *colabRuntimeBridge) DownloadFromNode(ctx context.Context, nodeID, remotePath string, w io.Writer) error {
	if !safeRemoteFileRe.MatchString(remotePath) {
		return fmt.Errorf("远端路径不合法: %s", remotePath)
	}
	_, stderr, code, err := b.execNodeIO(ctx, nodeID, "cat '"+remotePath+"'", 0, nil, w)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("读取远端文件失败（%d）：%s", code, strings.TrimSpace(stderr))
	}
	return nil
}

func (b *colabRuntimeBridge) execNodeIO(ctx context.Context, nodeID, command string, timeout time.Duration, stdin io.Reader, stdout io.Writer) (string, string, int, error) {
	opts, src, err := b.loadTunnelOpts(ctx, nodeID, false)
	if err != nil {
		return "", err.Error(), 1, err
	}
	execCtx := ctx
	var cancel context.CancelFunc
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	var res *colab.ExecResult
	if src == "ssh" {
		sshOpts, sshErr := b.loadSSHDirectOpts(ctx, nodeID)
		if sshErr != nil {
			return "", sshErr.Error(), 1, sshErr
		}
		res, err = b.tunnels.ExecCommandSSHIO(execCtx, sshOpts, command, stdin, stdout)
	} else {
		if !canOpenColabTunnel(opts) {
			return "", "节点缺少实时隧道连接令牌", 1, errors.New("节点缺少实时隧道连接令牌")
		}
		res, err = b.tunnels.ExecCommandIO(execCtx, opts, command, stdin, stdout)
		if err != nil && errors.Is(err, colab.ErrTunnelAuth) && stdin == nil && stdout == nil {
			b.tunnels.InvalidateNode(nodeID)
			b.routeCache.dropNode(nodeID)
			if freshOpts, _, rErr := b.loadTunnelOpts(ctx, nodeID, true); rErr == nil && canOpenColabTunnel(freshOpts) {
				res, err = b.tunnels.ExecCommand(execCtx, freshOpts, command)
			}
		}
	}
	if err != nil {
		return "", err.Error(), 1, err
	}
	// 顺便从配方健康探针 JSON 输出提取显卡温度同步回算力池缓存（OPS-P1-01）。
	if m := probeTempJSONRe.FindStringSubmatch(res.Stdout); len(m) == 2 {
		if tc, pErr := strconv.ParseFloat(m[1], 64); pErr == nil {
			b.emitNodeTemperature(nodeID, tc)
		}
	}
	return res.Stdout, res.Stderr, res.ExitCode, nil
}

// buildPythonHeredocCommand 使用每次随机生成的 128 位十六进制后缀构造安全多行脚本分隔符，彻底阻断正文闭合注入。
// safeRemoteFileRe 限定可传输的远端文件路径（训练目录与训练音色缓存目录）。
var safeRemoteFileRe = regexp.MustCompile(`^/(content/nexus_train|tmp/nexus_voice_loras)/[A-Za-z0-9_-][A-Za-z0-9._-]*(/[A-Za-z0-9_-][A-Za-z0-9._-]*){0,5}$`)

func buildPythonHeredocCommand(code string) string {
	var raw [16]byte
	if _, err := rand.Read(raw[:]); err != nil {
		marker := "__NEXUS_PY_" + strings.ReplaceAll(uuid.NewString(), "-", "") + "__"
		return "python3 - <<'" + marker + "'\n" + code + "\n" + marker
	}
	marker := "__NEXUS_PY_" + hex.EncodeToString(raw[:]) + "__"
	return "python3 - <<'" + marker + "'\n" + code + "\n" + marker
}

// Exec 满足 workbench.NodeExecutor：复用 Colab 隧道或自有 SSH 通道在远端节点执行 bash/python 脚本。
func (b *colabRuntimeBridge) Exec(ctx context.Context, node workbench.NodeTarget, language, code string, timeout time.Duration) (workbench.ExecOutput, error) {
	cmd := code
	if strings.EqualFold(strings.TrimSpace(language), "python") {
		cmd = buildPythonHeredocCommand(code)
	}
	stdout, stderr, exitCode, err := b.ExecNodeCommand(ctx, node.ID, cmd, timeout)
	return workbench.ExecOutput{ExitCode: exitCode, Stdout: stdout, Stderr: stderr}, err
}

// ResolveEndpoint 满足 gateway.EndpointResolver：自动识别部署监听端口并经 Colab 隧道或自有 SSH 建立本地回环转发。
func (b *colabRuntimeBridge) ResolveEndpoint(ctx context.Context, nodeID, endpointURL, protocol string) (string, error) {
	return b.ResolveEndpointForDeployment(ctx, extractDeploymentHint(endpointURL), nodeID, endpointURL, protocol)
}

// ResolveEndpointForDeployment 按精确部署编号优先解析远端模型端口（防同卡多部署撞端口）并转发至本机回环。
func (b *colabRuntimeBridge) ResolveEndpointForDeployment(ctx context.Context, deploymentID, nodeID, endpointURL, protocol string) (string, error) {
	cacheKey := deploymentID + "|" + nodeID + "|" + protocol + "|" + endpointURL
	if hit, ok := b.routeCache.get(cacheKey); ok {
		if localURL, err := b.forwardResolved(ctx, nodeID, endpointURL, hit); err == nil {
			return localURL, nil
		}
		b.routeCache.dropNode(nodeID)
	}
	opts, sourceType, err := b.loadTunnelOpts(ctx, nodeID, false)
	if err != nil {
		cleanFallback := strings.TrimRight(strings.TrimSpace(endpointURL), "/")
		// 仅当目标节点确实是离线/测试静态外部直连 URL（非缺失隧道的 colab/ssh 节点）才允许原样回退；严禁吞错返回空地址！
		if cleanFallback != "" && sourceType != "colab" && sourceType != "ssh" &&
			(strings.HasPrefix(cleanFallback, "http://") || strings.HasPrefix(cleanFallback, "https://")) {
			return cleanFallback, nil
		}
		return "", fmt.Errorf("建立节点 %s 远端模型转发隧道失败: %w", nodeID, err)
	}
	remotePort := b.resolveDeploymentRemotePort(ctx, deploymentID, nodeID, endpointURL, protocol)
	if sourceType == "ssh" {
		sshOpts, sshErr := b.loadSSHDirectOpts(ctx, nodeID)
		if sshErr != nil {
			return "", sshErr
		}
		localURL, fErr := b.tunnels.EnsureForwardSSH(ctx, sshOpts, remotePort)
		if fErr != nil {
			return "", fErr
		}
		b.routeCache.put(cacheKey, nodeID, resolvedRoute{sourceType: "ssh", sshOpts: sshOpts, remotePort: remotePort})
		return strings.TrimRight(localURL, "/"), nil
	}
	if sourceType != "colab" || !canOpenColabTunnel(opts) {
		return strings.TrimRight(endpointURL, "/"), nil
	}
	localURL, fErr := b.tunnels.EnsureForward(ctx, opts, remotePort)
	if fErr != nil && errors.Is(fErr, colab.ErrTunnelAuth) {
		b.tunnels.InvalidateNode(nodeID)
		b.routeCache.dropNode(nodeID)
		if freshOpts, _, rErr := b.loadTunnelOpts(ctx, nodeID, true); rErr == nil && canOpenColabTunnel(freshOpts) {
			localURL, fErr = b.tunnels.EnsureForward(ctx, freshOpts, remotePort)
		}
	}
	if fErr != nil {
		return "", fErr
	}
	if canOpenColabTunnel(opts) {
		b.routeCache.put(cacheKey, nodeID, resolvedRoute{sourceType: "colab", opts: opts, remotePort: remotePort})
	}
	return strings.TrimRight(localURL, "/"), nil
}

// forwardResolved 用缓存的隧道参数与远端端口直接建立或复用转发（跳过每请求 3~6 次数据库读取与解密）。
func (b *colabRuntimeBridge) forwardResolved(ctx context.Context, nodeID, endpointURL string, r resolvedRoute) (string, error) {
	var localURL string
	var err error
	if r.sourceType == "ssh" {
		localURL, err = b.tunnels.EnsureForwardSSH(ctx, r.sshOpts, r.remotePort)
	} else {
		localURL, err = b.tunnels.EnsureForward(ctx, r.opts, r.remotePort)
	}
	if err != nil {
		return "", err
	}
	return strings.TrimRight(localURL, "/"), nil
}

func (b *colabRuntimeBridge) resolveDeploymentRemotePort(ctx context.Context, deploymentID, nodeID, endpointURL, protocol string) int {
	var paramsRaw string
	if depID := strings.TrimSpace(deploymentID); depID != "" {
		_ = b.store.SQL.QueryRowContext(
			ctx,
			`SELECT COALESCE(params_json, '{}') FROM recipe_deployments WHERE id = ? AND node_id = ? LIMIT 1`,
			depID, nodeID,
		).Scan(&paramsRaw)
	}
	if strings.TrimSpace(paramsRaw) == "" {
		err := b.store.SQL.QueryRowContext(
			ctx,
			`SELECT COALESCE(params_json, '{}') FROM recipe_deployments
			 WHERE node_id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`) AND LOWER(gateway_protocol) = LOWER(?)
			 ORDER BY created_at DESC LIMIT 1`,
			nodeID, strings.TrimSpace(protocol),
		).Scan(&paramsRaw)
		if err != nil {
			_ = b.store.SQL.QueryRowContext(
				ctx,
				`SELECT COALESCE(params_json, '{}') FROM recipe_deployments
				 WHERE node_id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)
				 ORDER BY created_at DESC LIMIT 1`,
				nodeID,
			).Scan(&paramsRaw)
		}
	}
	if strings.TrimSpace(paramsRaw) != "" {
		var params map[string]any
		if json.Unmarshal([]byte(paramsRaw), &params) == nil {
			for _, key := range []string{"port", "service_port", "listen_port", "server_port"} {
				if p := parseAnyPort(params[key]); p > 0 {
					return p
				}
			}
		}
	}
	if u, uErr := url.Parse(strings.TrimSpace(endpointURL)); uErr == nil && u.Port() != "" {
		if p, pErr := strconv.Atoi(u.Port()); pErr == nil && p > 0 && p != 8080 && p != 443 && p != 80 && p != 22 {
			return p
		}
	}
	switch strings.ToLower(strings.TrimSpace(protocol)) {
	case "openai-image", "image", "images":
		return 8188
	case "openai-video", "video", "videos":
		return 8200
	case "openai-audio", "audio", "audio-speech", "audio-transcriptions":
		return 8090
	default:
		return 8000
	}
}

func extractDeploymentHint(endpointURL string) string {
	u, err := url.Parse(strings.TrimSpace(endpointURL))
	if err != nil {
		return ""
	}
	if dep := strings.TrimSpace(u.Query().Get("deployment_id")); dep != "" {
		return dep
	}
	if strings.HasPrefix(u.Fragment, "dep=") {
		return strings.TrimSpace(strings.TrimPrefix(u.Fragment, "dep="))
	}
	return ""
}

func parseAnyPort(v any) int {
	switch t := v.(type) {
	case float64:
		if p := int(t); p >= 1 && p <= 65535 {
			return p
		}
	case int:
		if t >= 1 && t <= 65535 {
			return t
		}
	case string:
		if p, err := strconv.Atoi(strings.TrimSpace(t)); err == nil && p >= 1 && p <= 65535 {
			return p
		}
	}
	return 0
}

// proxyRegionAdapter 将 proxies.Service 适配至 racer.RegionDialerProvider 与 racer.MultiSlotRegionProvider（懒建连零泄漏 + 同国多备胎热切）。
type proxyRegionAdapter struct {
	svc *proxies.Service
}

func (a *proxyRegionAdapter) PickRegionDialer(ctx context.Context, regionCode string) (racer.DialFunc, *racer.RegionCandidate, error) {
	rd, err := a.svc.PickRegionDialer(ctx, regionCode)
	if err != nil {
		return nil, nil, err
	}
	lat := 0
	if rd.LatencyMs != nil {
		lat = *rd.LatencyMs
	}
	dial := racer.DialFunc(rd.DialContext)
	return dial, &racer.RegionCandidate{
		NodeID: rd.NodeID, NodeName: rd.NodeName, RegionCode: rd.RegionCode,
		RegionLabel: rd.RegionLabel, RegionFlag: rd.RegionFlag, IsDirect: rd.IsDirect,
		LatencyMs: lat, Dial: dial, Close: rd.Close,
	}, nil
}

// ResolveRegionSlots 实现 racer.MultiSlotRegionProvider：按国返回全部多备胎候选并绑定按需懒建连与统一关闭钩子（BUG-V2-01）。
func (a *proxyRegionAdapter) ResolveRegionSlots(ctx context.Context, regionCodes []string, includeDirect bool) ([]racer.RegionExitSlot, error) {
	slotMetas, err := a.svc.ListRegionCandidates(ctx, regionCodes, includeDirect)
	if err != nil {
		return nil, err
	}
	out := make([]racer.RegionExitSlot, 0, len(slotMetas))
	for _, sm := range slotMetas {
		cands := make([]racer.RegionCandidate, 0, len(sm.Candidates))
		for _, cm := range sm.Candidates {
			nodeID := cm.NodeID
			isDirect := cm.IsDirect || sm.IsDirect
			cand := racer.RegionCandidate{
				NodeID: cm.NodeID, NodeName: cm.NodeName, RegionCode: cm.RegionCode,
				RegionLabel: cm.RegionLabel, RegionFlag: cm.RegionFlag,
				IsDirect: isDirect, LatencyMs: cm.LatencyMs,
			}
			if !isDirect {
				cand.OpenDialer = func(openCtx context.Context) (racer.DialFunc, func() error, error) {
					rd, dErr := a.svc.DialNodeByID(openCtx, nodeID)
					if dErr != nil {
						return nil, nil, dErr
					}
					return racer.DialFunc(rd.DialContext), rd.Close, nil
				}
			}
			cands = append(cands, cand)
		}
		out = append(out, racer.RegionExitSlot{
			RegionCode: sm.RegionCode, RegionLabel: sm.RegionLabel,
			RegionFlag: sm.RegionFlag, IsDirect: sm.IsDirect, Candidates: cands,
		})
	}
	return out, nil
}

var (
	_ gateway.EndpointResolver      = (*colabRuntimeBridge)(nil).ResolveEndpoint
	_ racer.MultiSlotRegionProvider = (*proxyRegionAdapter)(nil)
)
