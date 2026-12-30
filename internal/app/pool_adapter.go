package app

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

// 编译期护栏（X3-05）：确保 colabRuntimeBridge 始终满足算力池主接口、带用量清单扫描、单卡离线二次核验与非阻塞公开意向自动核对契约。
var (
	_ pool.ColabRuntimeOperator = (*colabRuntimeBridge)(nil)
	_ pool.PublicIntentVerifier = (*colabRuntimeBridge)(nil)
	_ interface {
		ScanRemoteInventory(ctx context.Context, accountID string) ([]pool.RemoteAssignment, *colab.CCUInfo, error)
	} = (*colabRuntimeBridge)(nil)
	_ interface {
		ConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error)
	} = (*colabRuntimeBridge)(nil)
	_ interface {
		TryConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error)
	} = (*colabRuntimeBridge)(nil)
)

// ReleaseRuntime 满足 pool.ColabRuntimeOperator：执行原生谷歌运行时卸载与二次停费复核。
func (b *colabRuntimeBridge) ReleaseRuntime(ctx context.Context, req pool.ReleaseRuntimeRequest) (bool, error) {
	return b.releaseRuntime(ctx, req, true)
}

func (b *colabRuntimeBridge) releaseRuntime(ctx context.Context, req pool.ReleaseRuntimeRequest, fromPool bool) (bool, error) {
	if req.NodeID != "" {
		b.invalidateNodeTunnelAndRoute(req.NodeID)
	}
	if strings.EqualFold(req.Mode, string(core.ModeSimulation)) {
		return true, nil
	}
	if strings.TrimSpace(req.AccountID) == "" || strings.TrimSpace(req.ColabEndpoint) == "" {
		return false, fmt.Errorf("%w: 缺少账号或远端端点标识", pool.ErrStopNotVerified)
	}
	// 常规原生命令行释放绕过 60 秒身份核验缓存，在单次 .nexus-operation.lock 锁内先核对登记邮箱一致再查会话/停卡。
	profile, err := b.accountCLIForVerifiedOp(ctx, req.AccountID)
	if err != nil {
		return false, err
	}
	if profile != nil {
		if fromPool && req.CLISessionName == "" {
			return b.releaseAdoptedCLI(ctx, profile, req)
		}
		email, mailErr := b.registeredCLIEmail(ctx, req.AccountID)
		if mailErr != nil {
			return false, mailErr
		}
		verified, relErr := b.releaseCLIVerifiedWithFallback(ctx, profile, email, req)
		if errors.Is(relErr, colab.ErrCLIIdentityMismatch) {
			b.EvictAccountCLICache(req.AccountID)
		}
		return verified, relErr
	}
	cli, tok, err := b.newColabClientForAccount(ctx, req.AccountID, nil)
	if err != nil {
		return false, err
	}
	verified, releaseErr := releaseAssignedRuntime(ctx, cli, tok, req.ColabEndpoint, req.EnforceDoubleCheck)
	if releaseErr == nil && verified && cli.UsesPublicAPI() {
		if e := b.forgetPublicRuntimeIDIfMatch(ctx, req.AccountID, req.ColabEndpoint, req.ColabEndpoint); e != nil {
			return false, fmt.Errorf("%w: cannot retire verified public runtime identity: %w", pool.ErrStopNotVerified, e)
		}
	}
	return verified, releaseErr
}

// deleteAndConfirmPublicRuntime 持账号锁经公开接口按 runtimeID 删卡并同步清理 sessions.json，
// 在要求二次核验时同时验证公开接口返回谷歌结构化 404 与单锁双清单离线，全部确认后才清理旁路映射。
func (b *colabRuntimeBridge) deleteAndConfirmPublicRuntime(
	ctx context.Context,
	profile *colab.CLIProfile,
	accountID, endpoint, pubID string,
	enforceDoubleCheck bool,
	priorErr error,
) (bool, error) {
	if delErr := profile.DeletePublicRuntimeWithEndpoint(ctx, pubID, endpoint); delErr != nil {
		if priorErr != nil {
			return false, fmt.Errorf("%w（公开接口兜底停机失败：%v）", priorErr, delErr)
		}
		return false, fmt.Errorf("%w：公开接口兜底停机失败：%w", pool.ErrStopNotVerified, delErr)
	}
	if !enforceDoubleCheck {
		// HTTP 200 is acceptance, not proof the public runtime has stopped.
		// Preserve the identity so a later recheck can use the public API.
		return false, nil
	}
	pubAbsent, pubCheckErr := profile.ConfirmPublicRuntimeAbsent(ctx, pubID)
	if pubCheckErr != nil {
		return false, fmt.Errorf("%w：公开接口离线核验失败：%w", pool.ErrStopNotVerified, pubCheckErr)
	}
	if !pubAbsent {
		return false, fmt.Errorf("%w：公开接口核验显示该运行时仍在线", pool.ErrStopNotVerified)
	}
	absent, checkErr := b.confirmLegacyCLIRuntimeAbsent(ctx, profile, accountID, endpoint)
	if checkErr != nil {
		return false, fmt.Errorf("%w：公开接口停机后双清单核验失败：%w", pool.ErrStopNotVerified, checkErr)
	}
	if !absent {
		return false, fmt.Errorf("%w：公开接口停机后云端清单仍可见该实例", pool.ErrStopNotVerified)
	}
	if err := b.forgetPublicRuntimeIDIfMatch(ctx, accountID, endpoint, pubID); err != nil {
		return false, fmt.Errorf("%w: cannot retire verified public runtime identity: %w", pool.ErrStopNotVerified, err)
	}
	return true, nil
}

// releaseCLIVerifiedWithFallback 在常规单锁按隧道端点停机后，若该实例关联有公开异步接口运行时编号（旁路映射或 nexus- 前缀），
// 绝不凭旧清单未见而直接假停机，必须经 DeletePublicRuntimeWithEndpoint 与 ConfirmPublicRuntimeAbsent 结构化 404 核验通过后方才清理映射。
func (b *colabRuntimeBridge) releaseCLIVerifiedWithFallback(ctx context.Context, profile *colab.CLIProfile, registeredEmail string, req pool.ReleaseRuntimeRequest) (bool, error) {
	pubID, identityErr := b.lookupPublicRuntimeIDChecked(ctx, req.AccountID, req.ColabEndpoint)
	if identityErr != nil {
		return false, fmt.Errorf("%w: %w", pool.ErrStopNotVerified, identityErr)
	}
	verified, relErr := releaseCLIVerified(ctx, profile, registeredEmail, req)
	if errors.Is(relErr, colab.ErrCLIIdentityMismatch) {
		return verified, relErr
	}
	if pubID == "" {
		return verified, relErr
	}
	if profile == nil {
		if relErr != nil {
			return verified, relErr
		}
		return false, fmt.Errorf("%w: 缺少官方 CLI 环境句柄", pool.ErrStopNotVerified)
	}
	// 只要存在公开运行时编号（无论端点是否为 nexus- 前缀，均覆盖真实隧道端点旁路映射），
	// 配额项目为空时绝不可跳过公开删除并返回假停机，更绝不可销毁 .nexus-public-runtimes.json 旁路映射。
	if profile.QuotaProject() == "" {
		if relErr != nil {
			return false, fmt.Errorf("%w：该实例关联公开运行时 %s，但账号当前缺少有效配额项目，无法经公开接口停机与核验，已保留旁路映射（前序错误：%v）", pool.ErrStopNotVerified, pubID, relErr)
		}
		return false, fmt.Errorf("%w：该实例关联公开运行时 %s，但账号当前缺少有效配额项目，无法经公开接口停机与核验，已保留旁路映射", pool.ErrStopNotVerified, pubID)
	}
	return b.deleteAndConfirmPublicRuntime(ctx, profile, req.AccountID, req.ColabEndpoint, pubID, req.EnforceDoubleCheck, relErr)
}

func releaseAssignedRuntime(ctx context.Context, cli *colab.Client, tok, endpoint string, doubleCheck bool) (bool, error) {
	if err := cli.Unassign(ctx, tok, endpoint); err != nil {
		return false, err
	}
	if !doubleCheck {
		return false, nil
	}
	absent, err := confirmRuntimeAbsent(ctx, cli, tok, endpoint)
	if err != nil {
		return false, err
	}
	if !absent {
		return false, pool.ErrStopNotVerified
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
		ramTotal := 50.0
		if b.store != nil && b.store.SQL != nil && strings.TrimSpace(req.NodeID) != "" {
			var gpuType string
			var origVRAMTotal, origVRAMUsed, origDiskTotal, origDiskUsed, origRAMTotal float64
			if qErr := b.store.Reader().QueryRowContext(
				ctx,
				`SELECT gpu_type, vram_total_gb, vram_used_gb, disk_total_gb, disk_used_gb, ram_total_gb FROM pool_nodes WHERE id = ?`,
				req.NodeID,
			).Scan(&gpuType, &origVRAMTotal, &origVRAMUsed, &origDiskTotal, &origDiskUsed, &origRAMTotal); qErr == nil {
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
				if origRAMTotal > 0 {
					ramTotal = origRAMTotal
				} else if specRAM := colab.UsableRAMForGPU(gpuType); specRAM > 0 {
					ramTotal = specRAM
				} else {
					ramTotal = 32.0
				}
			}
		}
		ramAvail := pool.RoundFloat(ramTotal*0.85, 2)
		if ramAvail > ramTotal {
			ramAvail = ramTotal
		}
		// 演练 GPU 采样沿用节点的显存规格，磁盘总量保留原值，同时按节点显卡档位返回模拟主机内存观测。
		return pool.KeepAliveResult{
			Alive: true,
			Telemetry: &pool.TelemetrySnapshot{
				VRAMTotalGB: vramTotal, VRAMUsedGB: usedVRAM,
				GPUUtilPercent: 8.0, GPUTemperatureC: &temp, DiskTotalGB: 0, DiskUsedGB: usedDisk,
				RAMTotalGB: ramTotal, RAMAvailGB: ramAvail, RAMObserved: true,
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
	// 保活在可能判定 SessionGone 前绕过 60 秒缓存，取登记邮箱并在单次账号锁内先核验 whoAmI 一致再查会话与用量。
	profile, err := b.accountCLIForVerifiedOp(ctx, req.AccountID)
	if err != nil {
		return pool.KeepAliveResult{}, err
	}
	if req.CheckCLISessionOnly && (profile == nil || profile.UsesWebADC()) {
		return pool.KeepAliveResult{}, errors.New("无法从原生命令行账号核对零余额 T4 会话")
	}
	if profile != nil {
		email, mailErr := b.registeredCLIEmail(ctx, req.AccountID)
		if mailErr != nil {
			return pool.KeepAliveResult{}, mailErr
		}
		pubID := b.lookupPublicRuntimeID(ctx, req.AccountID, req.ColabEndpoint)
		if pubID != "" && profile.QuotaProject() != "" {
			pubAbsent, pubErr := profile.ConfirmPublicRuntimeAbsent(ctx, pubID)
			if pubErr != nil {
				return pool.KeepAliveResult{}, pubErr
			}
			if !pubAbsent {
				// 公开接口明确确认该运行时仍在运行计费，绝不因旧清单滞后返空而误杀在线真卡。
				result := pool.KeepAliveResult{Alive: true}
				sessName := strings.TrimSpace(req.CLISessionName)
				runtimeEP := strings.TrimSpace(req.ColabEndpoint)
				if !req.CheckCLISessionOnly {
					if sessName == "" {
						session, findErr := profile.FindSessionVerified(ctx, req.ColabEndpoint, email)
						if errors.Is(findErr, colab.ErrCLIIdentityMismatch) {
							b.EvictAccountCLICache(req.AccountID)
							return pool.KeepAliveResult{}, findErr
						}
						if findErr == nil && session != nil {
							sessName = strings.TrimSpace(session.Name)
							if ep := strings.TrimSpace(session.Endpoint); ep != "" {
								runtimeEP = ep
							}
						}
					}
					if sessName != "" {
						result.Telemetry = b.probeColabTelemetryQuick(ctx, colab.TunnelConnectOptions{
							NodeID: req.NodeID, CLIProfile: profile, CLISessionName: sessName, RuntimeID: runtimeEP,
						})
					}
				}
				return result, nil
			}
		}
		session, findErr := profile.FindSessionVerified(ctx, req.ColabEndpoint, email)
		if findErr != nil {
			if errors.Is(findErr, colab.ErrCLIIdentityMismatch) {
				b.EvictAccountCLICache(req.AccountID)
			}
			return pool.KeepAliveResult{}, findErr
		}
		if session == nil {
			if pubID != "" && profile.QuotaProject() == "" {
				return pool.KeepAliveResult{}, fmt.Errorf("云端实例关联公开运行时 %s，但账号当前缺少有效配额项目，无法确认已离线", pubID)
			}
			b.invalidateNodeTunnelAndRoute(req.NodeID)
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
		opts, expAt, optsErr := b.buildKeepAliveTunnelOpts(ctx, req.NodeID, req.AccountID, cli.UsesPublicAPI(), item)
		if optsErr != nil {
			return pool.KeepAliveResult{Alive: false, ErrorMessage: optsErr.Error()}, optsErr
		}
		tel := b.probeColabTelemetryQuick(ctx, opts)
		return pool.KeepAliveResult{
			Alive:               true,
			Telemetry:           tel,
			ProxyURL:            item.RuntimeProxyInfo.URL,
			ProxyToken:          item.RuntimeProxyInfo.Token,
			ProxyTokenExpiresAt: expAt,
		}, nil
	}
	if req.NodeID != "" {
		b.invalidateNodeTunnelAndRoute(req.NodeID)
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
	wantEndpoint := strings.TrimSpace(endpoint)
	for _, item := range items {
		if strings.EqualFold(strings.TrimSpace(item.Endpoint), wantEndpoint) {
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

func (b *colabRuntimeBridge) buildKeepAliveTunnelOpts(ctx context.Context, nodeID, accountID string, publicV1Beta bool, item *colab.ListedAssignment) (colab.TunnelConnectOptions, string, error) {
	outboundProxy, err := b.resolveDefaultProxyForAccount(ctx, accountID)
	if err != nil {
		return colab.TunnelConnectOptions{}, "", err
	}
	expAt := ""
	var expires time.Time
	if strings.TrimSpace(item.RuntimeProxyInfo.Token) != "" {
		// 统一经 RuntimeProxyInfo.ExpiresAt 兜底零秒数令牌（默认 3600s），避免写空库字段破坏 6 分钟提前刷新。
		expires = item.RuntimeProxyInfo.ExpiresAt(time.Now().UTC())
		expAt = expires.Format("2006-01-02T15:04:05Z")
	}
	return colab.TunnelConnectOptions{
		NodeID:              nodeID,
		ProxyURL:            item.RuntimeProxyInfo.URL,
		ProxyToken:          item.RuntimeProxyInfo.Token,
		SSHUser:             "root",
		OutboundProxyURL:    outboundProxy,
		PublicV1Beta:        publicV1Beta,
		RuntimeID:           item.Endpoint,
		ProxyTokenExpiresAt: expires,
	}, expAt, nil
}

func (b *colabRuntimeBridge) probeColabTelemetryQuick(ctx context.Context, opts colab.TunnelConnectOptions) *pool.TelemetrySnapshot {
	return poolTelemetry(b.readColabTelemetry(ctx, opts))
}

func colabTelemetryTimeout(opts colab.TunnelConnectOptions, hasAliveTunnel bool) time.Duration {
	// 原生命令行节点与网页授权公开接口（PublicV1Beta）节点首次冷启隧道均需拉起外部 colab 子进程并完成 SSH 握手，
	// 统一放宽至 25 秒避免冷启遥测频繁超时为空。
	if (opts.CLIProfile != nil || opts.PublicV1Beta) && !hasAliveTunnel {
		return 25 * time.Second
	}
	return 8 * time.Second
}

func (b *colabRuntimeBridge) readColabTelemetry(ctx context.Context, opts colab.TunnelConnectOptions) *colab.NodeTelemetry {
	if b.tunnels == nil || opts.NodeID == "" || !canOpenColabTunnel(opts) {
		return nil
	}
	timeout := colabTelemetryTimeout(opts, b.tunnels.HasAliveTunnel(opts.NodeID))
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
	return poolTelemetry(colab.ParseTelemetryProbeOutput(res.Stdout)), nil
}

func poolTelemetry(raw *colab.NodeTelemetry) *pool.TelemetrySnapshot {
	if raw == nil {
		return nil
	}
	return &pool.TelemetrySnapshot{
		VRAMTotalGB:     raw.VRAMTotalGB,
		VRAMUsedGB:      raw.VRAMUsedGB,
		VRAMPercent:     pool.CalcVRAMPercent(raw.VRAMUsedGB, raw.VRAMTotalGB),
		GPUUtilPercent:  raw.GPUUtilPercent,
		GPUTemperatureC: raw.GPUTemperatureC,
		DiskTotalGB:     raw.DiskTotalGB,
		DiskUsedGB:      raw.DiskUsedGB,
		RAMTotalGB:      raw.RAMTotalGB,
		RAMAvailGB:      raw.RAMAvailGB,
		RAMObserved:     raw.RAMObserved,
	}
}

// ScanRemoteAssignments 满足 pool.ColabRuntimeOperator：拉取账号云端活跃运行时用于游离卡扫描。
func (b *colabRuntimeBridge) ScanRemoteAssignments(ctx context.Context, accountID string) ([]pool.RemoteAssignment, error) {
	list, _, err := b.scanRemoteInventory(ctx, accountID, false)
	return list, err
}

// remoteAssignmentFromListed 把云端清单项转换为扫描结果。CPU（NONE/CPU/空）会话统一标为 CPU、零显存零费率保留，
// 由扫描计入已知端点以对齐官方分配数，再跳过纳管；未知型号保留原始标签并按 0 显存、0 费率上报，
// 由扫描结果提示核对，不再回退成 16 GB T4。返回 false 仅表示清单项缺少端点。
func remoteAssignmentFromListed(item colab.ListedAssignment, public bool) (pool.RemoteAssignment, bool) {
	if strings.TrimSpace(item.Endpoint) == "" {
		return pool.RemoteAssignment{}, false
	}
	if colab.IsCPUAccelerator(item.Accelerator) {
		return pool.RemoteAssignment{ColabEndpoint: item.Endpoint, GPUType: "CPU", EndpointURL: item.RuntimeProxyInfo.URL}, true
	}
	spec, ok := colab.LookupGPUSpec(colab.NormalizeGPULabel(item.Accelerator, 0))
	if public || !ok {
		spec = item.PublicHardwareSpec()
	}
	return pool.RemoteAssignment{
		ColabEndpoint: item.Endpoint, GPUType: spec.Label,
		VRAMTotalGB: spec.VRAMGB, CUPerHour: spec.CUPerHour, EndpointURL: item.RuntimeProxyInfo.URL,
	}, true
}

func (b *colabRuntimeBridge) ScanRemoteInventory(ctx context.Context, accountID string) ([]pool.RemoteAssignment, *colab.CCUInfo, error) {
	return b.scanRemoteInventory(ctx, accountID, true)
}

func (b *colabRuntimeBridge) scanRemoteInventory(ctx context.Context, accountID string, checkUsage bool) ([]pool.RemoteAssignment, *colab.CCUInfo, error) {
	resolve := b.accountCLI
	if checkUsage {
		// 人工扫描和抢卡收尾核验在同一租约中执行身份检查，不在这里抢先等待 whoami。
		resolve = b.accountCLIUnverifiedFast
	}
	if profile, err := resolve(ctx, accountID); err != nil {
		return nil, nil, err
	} else if profile != nil {
		if !checkUsage {
			list, err := scanCLI(ctx, profile)
			return list, nil, err
		}
		email, err := b.registeredCLIEmail(ctx, accountID)
		if err != nil {
			return nil, nil, err
		}
		rows, info, scanErr := profile.TryScanInventory(ctx, email)
		if errors.Is(scanErr, colab.ErrCLIIdentityMismatch) {
			b.EvictAccountCLICache(accountID)
		}
		if rows == nil && scanErr != nil {
			return nil, nil, scanErr
		}
		list, err := remoteAssignmentsFromSessions(ctx, profile, rows)
		if err != nil {
			return nil, nil, err
		}
		return list, info, scanErr
	}
	cli, tok, err := b.newColabClientForAccount(ctx, accountID, nil)
	if err != nil {
		return nil, nil, err
	}
	list, err := cli.ListAssignments(ctx, tok)
	if err != nil {
		return nil, nil, err
	}
	out := make([]pool.RemoteAssignment, 0, len(list))
	for _, item := range list {
		if rem, ok := remoteAssignmentFromListed(item, cli.UsesPublicAPI()); ok {
			out = append(out, rem)
		}
	}
	if !checkUsage || cli.UsesPublicAPI() {
		return out, nil, nil
	}
	// 旧网页清单可以正常返回空数组，同时官方用量仍在增长。缺少计费回执时不影响已发现实例的纳管。
	checkCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	info, err := cli.GetCCUInfo(checkCtx, tok)
	return out, info, err
}

// tryAcquireCLILease 以严格非阻塞方式抢占账号 .nexus-operation.lock 文件锁（红线 2）：
// 若账号正被抢卡或手动停卡占用，立即返回 colab.ErrCLIProfileBusy，绝不阻塞等待。
func (b *colabRuntimeBridge) tryAcquireCLILease(ctx context.Context, accountID string) (func(), error) {
	if b.accounts == nil {
		return nil, errors.New("账号服务未初始化")
	}
	dir, err := b.accounts.NativeCLIProfile(ctx, accountID)
	if err != nil {
		return nil, err
	}
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return func() {}, nil
	}
	lease, ok, err := colab.TryCLIEnvironmentLease(filepath.Join(dir, ".nexus-operation.lock"))
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, colab.ErrCLIProfileBusy
	}
	return func() { _ = lease.Close() }, nil
}

// ProbePublicCreateIntent 满足 pool.PublicIntentVerifier：在严格非阻塞文件锁租约内复用公开异步运行时读取接口，
// 按已知在池端点集合精准探查 pending_create=1 对应的云端实例是否已建成，结构化 404 返回 (nil, nil)，锁忙立即返回 ErrCLIProfileBusy。
func (b *colabRuntimeBridge) ProbePublicCreateIntent(ctx context.Context, accountID, runtimeID string) (*pool.RemoteAssignment, error) {
	acc := strings.TrimSpace(accountID)
	rtID := strings.TrimSpace(runtimeID)
	if acc == "" || rtID == "" {
		return nil, errors.New("缺少账号编号或公开运行时标识")
	}
	profile, err := b.accountCLIUnverifiedFast(ctx, acc)
	if err != nil {
		return nil, err
	}
	if profile != nil {
		if profile.QuotaProject() == "" {
			return nil, errors.New("账号当前缺少有效配额项目，无法经公开接口核对公开创建意向")
		}
		managed, mErr := b.reviewPoolEndpoints(ctx, acc)
		if mErr != nil {
			return nil, mErr
		}
		prior := make(map[string]bool, len(managed))
		for _, ep := range managed {
			prior[ep] = true
		}
		unlock, leaseErr := b.tryAcquireCLILease(ctx, acc)
		if leaseErr != nil {
			return nil, leaseErr
		}
		defer unlock()
		item, rErr := profile.ReadPublicRuntimeWithKnown(ctx, rtID, prior, nil)
		if rErr != nil {
			return nil, rErr
		}
		if item == nil {
			return nil, nil
		}
		if strings.TrimSpace(item.Endpoint) == "" {
			item.Endpoint = rtID
		}
		rem, ok := remoteAssignmentFromListed(*item, true)
		if !ok {
			return nil, nil
		}
		if strings.TrimSpace(rem.CLISessionName) == "" {
			rem.CLISessionName = rtID
		}
		return &rem, nil
	}
	cli, tok, err := b.newColabClientForAccount(ctx, acc, nil)
	if err != nil {
		return nil, err
	}
	var item *colab.ListedAssignment
	if cli.UsesPublicAPI() {
		item, err = cli.GetAssignment(ctx, tok, rtID)
	} else {
		item, err = confirmedAssignment(ctx, cli, tok, rtID)
	}
	if err != nil || item == nil {
		return nil, err
	}
	rem, ok := remoteAssignmentFromListed(*item, cli.UsesPublicAPI())
	if !ok {
		return nil, nil
	}
	return &rem, nil
}

// ConfirmPublicIntentAbsent 满足 pool.PublicIntentVerifier：全程严格非阻塞租约（绝不走阻塞 p.lock），
// 先以 TryScanInventory 核验登录邮箱一致且常规分配清单不含该 ID，再于非阻塞锁内经公开接口确认结构化 404。
func (b *colabRuntimeBridge) ConfirmPublicIntentAbsent(ctx context.Context, accountID, runtimeID string) (bool, error) {
	acc := strings.TrimSpace(accountID)
	rtID := strings.TrimSpace(runtimeID)
	if acc == "" || rtID == "" {
		return false, errors.New("缺少账号编号或公开运行时标识")
	}
	profile, err := b.accountCLIUnverifiedFast(ctx, acc)
	if err != nil {
		return false, err
	}
	if profile != nil {
		if profile.QuotaProject() == "" {
			return false, errors.New("账号当前缺少有效配额项目，无法确认公开运行时已缺失")
		}
		email, mailErr := b.registeredCLIEmail(ctx, acc)
		if mailErr != nil {
			return false, mailErr
		}
		rows, _, scanErr := profile.TryScanInventory(ctx, email)
		if errors.Is(scanErr, colab.ErrCLIIdentityMismatch) {
			b.EvictAccountCLICache(acc)
		}
		if scanErr != nil {
			return false, scanErr
		}
		for _, r := range rows {
			if strings.EqualFold(strings.TrimSpace(r.Endpoint), rtID) || strings.EqualFold(strings.TrimSpace(r.Name), rtID) {
				return false, nil
			}
		}
		unlock, leaseErr := b.tryAcquireCLILease(ctx, acc)
		if leaseErr != nil {
			return false, leaseErr
		}
		defer unlock()
		item, pubErr := profile.ReadPublicRuntimeWithKnown(ctx, rtID, nil, nil)
		if pubErr != nil {
			return false, pubErr
		}
		return item == nil, nil
	}
	cli, tok, err := b.newColabClientForAccount(ctx, acc, nil)
	if err != nil {
		return false, err
	}
	return confirmRuntimeAbsent(ctx, cli, tok, rtID)
}

// TryConfirmRuntimeAbsent 为后台自动核对提供严格非阻塞的单端点离线确认（红线 2）：
// 锁忙立即返回 colab.ErrCLIProfileBusy，绝不阻塞正在进行的抢卡或手动停卡操作。
func (b *colabRuntimeBridge) TryConfirmRuntimeAbsent(ctx context.Context, accountID, endpoint string) (bool, error) {
	acc := strings.TrimSpace(accountID)
	ep := strings.TrimSpace(endpoint)
	if b.accounts == nil || acc == "" || ep == "" {
		return false, errors.New("缺少可核实的账号或云端实例")
	}
	profile, err := b.accountCLIUnverifiedFast(ctx, acc)
	if err != nil {
		return false, err
	}
	if profile != nil {
		pubID, identityErr := b.lookupPublicRuntimeIDChecked(ctx, acc, ep)
		if identityErr != nil {
			return false, identityErr
		}
		if pubID != "" {
			if profile.QuotaProject() == "" {
				return false, fmt.Errorf("云端实例关联公开运行时 %s，但账号当前缺少有效配额项目，无法确认已离线", pubID)
			}
			unlock, leaseErr := b.tryAcquireCLILease(ctx, acc)
			if leaseErr != nil {
				return false, leaseErr
			}
			item, pubErr := profile.ReadPublicRuntimeWithKnown(ctx, pubID, nil, nil)
			unlock()
			if pubErr != nil {
				return false, pubErr
			}
			if item != nil {
				return false, nil
			}
		}
		email, mailErr := b.registeredCLIEmail(ctx, acc)
		if mailErr != nil {
			return false, mailErr
		}
		rows, info, scanErr := profile.TryScanInventory(ctx, email)
		if errors.Is(scanErr, colab.ErrCLIIdentityMismatch) {
			b.EvictAccountCLICache(acc)
		}
		if scanErr != nil {
			return false, scanErr
		}
		for _, r := range rows {
			if strings.EqualFold(strings.TrimSpace(r.Endpoint), ep) {
				return false, nil
			}
		}
		if !legacyCLIAbsenceEndorsed(pubID, profile.UsesWebADC(), info, len(rows)) {
			return false, nil
		}
		return true, nil
	}
	client, token, err := b.newColabClientForAccount(ctx, acc, nil)
	if err != nil {
		return false, err
	}
	return confirmRuntimeAbsent(ctx, client, token, ep)
}

// legacyCLIAbsenceEndorsed 守住传统旧通道端点的防假安全门禁（红线 5）：
// 仅当已获公开接口结构化 404（pubID != ""），或传统通道非 WebADC 且具备完整一致的谷歌官方用量背书时才允许判定离线。
func legacyCLIAbsenceEndorsed(pubID string, usesWebADC bool, info *colab.CCUInfo, listedCount int) bool {
	if strings.TrimSpace(pubID) != "" {
		return true
	}
	if usesWebADC || info == nil || info.BalanceUnavailable {
		return false
	}
	return colab.UnlocatedBilling(info, listedCount) == nil && info.AssignmentsCount == listedCount
}
