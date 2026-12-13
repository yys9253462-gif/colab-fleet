// 包 app 的跨领域最小解耦适配器集合（原生谷歌协议、多候选零泄漏代理池、自有 SSH 直连与精确端口隧道桥接）。
package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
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
		if err := b.store.Reader().QueryRowContext(ctx, `SELECT COALESCE(proxy_encrypted, '') FROM accounts WHERE id = ?`, accountID).Scan(&accEnc); err == nil {
			if raw := strings.TrimSpace(accEnc.String); raw != "" {
				if plain, decErr := b.vault.Decrypt(raw); decErr == nil && strings.TrimSpace(plain) != "" {
					return strings.TrimSpace(plain)
				}
			}
		}
	}
	var sysRaw string
	if err := b.store.Reader().QueryRowContext(ctx, `SELECT value_json FROM system_settings WHERE key = 'default_proxy_encrypted'`).Scan(&sysRaw); err == nil {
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

var (
	_ gateway.EndpointResolver      = (*colabRuntimeBridge)(nil).ResolveEndpoint
	_ racer.MultiSlotRegionProvider = (*proxyRegionAdapter)(nil)
)
