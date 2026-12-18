// 包 core 提供跨领域共享的运行模式解析、路由策略归一化、反代源址清洗与活跃部署状态契约常量。
package core

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
)

// ActiveDeploymentStatuses 列出全部视为活跃占位（占用显存且节点停机时须级联下线）的模型部署状态。
var ActiveDeploymentStatuses = []string{
	"running",
	"deployed",
	"deploying",
	"starting",
	"loading",
	"downloading",
}

// ActiveDeploymentStatusSQLIn 是可直接用于 SQL `status IN (...)` 的活跃部署状态静态字面量片段。
const ActiveDeploymentStatusSQLIn = "'running', 'deployed', 'deploying', 'starting', 'loading', 'downloading'"

// RoutableDeploymentSQL 是网关、MCP 清单和计数共用的在线条件。
// 调用方将部署命名为 d、承载节点命名为 n，并按 d.node_id 关联。
const RoutableDeploymentSQL = `d.mode = ? AND n.mode = d.mode AND d.status IN ('running', 'deployed')
    AND n.status IN ('running', 'warm') AND TRIM(d.model_name) <> ''`

// IsActiveDeploymentStatus 判断给定部署状态是否属于活跃占位状态。
func IsActiveDeploymentStatus(status string) bool {
	s := strings.ToLower(strings.TrimSpace(status))
	for _, item := range ActiveDeploymentStatuses {
		if s == item {
			return true
		}
	}
	return false
}

type runtimeModeQuery interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// ResolveRuntimeMode 统一解析当前生效的系统运行模式：
// 优先查 system_settings 中 key='runtime_mode'，空则兜底查 key='mode'；
// 合法值为 live 或 simulation，均缺失或无效时返回 fallback（若为空则默认 ModeLive）。
func ResolveRuntimeMode(ctx context.Context, q runtimeModeQuery, fallback RuntimeMode) RuntimeMode {
	mode, _ := ReadRuntimeMode(ctx, q, fallback)
	return mode
}

// ReadRuntimeMode 同时返回查询错误，让按模式停止或删除数据的调用方先确认操作范围。
func ReadRuntimeMode(ctx context.Context, q runtimeModeQuery, fallback RuntimeMode) (RuntimeMode, error) {
	var primary, legacy sql.NullString
	if q != nil {
		// 单次往返取两个键：该函数在每个推理请求上会被调用多次，原先 runtime_mode 缺失时要查两次。
		err := q.QueryRowContext(ctx, `SELECT
			(SELECT value_json FROM system_settings WHERE key = 'runtime_mode'),
			(SELECT value_json FROM system_settings WHERE key = 'mode')`).Scan(&primary, &legacy)
		if err != nil {
			return RuntimeModeFromSettings("", "", fallback), err
		}
	}
	return RuntimeModeFromSettings(primary.String, legacy.String, fallback), nil
}

// RuntimeModeFromSettings 从同一份已读配置中选择有效模式，依次采用 runtime_mode、旧键 mode、启动默认值。
func RuntimeModeFromSettings(primary, legacy string, fallback RuntimeMode) RuntimeMode {
	for _, raw := range [...]string{primary, legacy} {
		if mode, ok := parseRuntimeModeJSON(raw); ok {
			return mode
		}
	}
	if strings.EqualFold(strings.TrimSpace(string(fallback)), string(ModeSimulation)) {
		return ModeSimulation
	}
	return ModeLive
}

func parseRuntimeModeJSON(raw string) (RuntimeMode, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}
	// 1. 兼容标准 JSON 字符串（如 "live" / "simulation"）。
	var strVal string
	if json.Unmarshal([]byte(trimmed), &strVal) == nil {
		if m, ok := normalizeRuntimeModeLiteral(strVal); ok {
			return m, true
		}
	}
	// 2. 兼容 JSON 对象封装（如 {"mode":"simulation"}）。
	var objVal struct {
		Mode string `json:"mode"`
	}
	if json.Unmarshal([]byte(trimmed), &objVal) == nil {
		if m, ok := normalizeRuntimeModeLiteral(objVal.Mode); ok {
			return m, true
		}
	}
	// 3. 兼容直接写入的裸文本值。
	return normalizeRuntimeModeLiteral(trimmed)
}

func normalizeRuntimeModeLiteral(val string) (RuntimeMode, bool) {
	switch strings.ToLower(strings.TrimSpace(val)) {
	case string(ModeLive):
		return ModeLive, true
	case string(ModeSimulation):
		return ModeSimulation, true
	default:
		return "", false
	}
}

// NormalizeRoutingStrategy 统一校验并平滑归一化统一网关路由策略：
// 认可七种标准策略 least_inflight、cache_aware、round_robin、lowest_latency、lowest_cost、highest_balance、failover；
// 对一代遗留值 health_first、least_loaded、priority 及空值平滑映射为默认最优策略 cache_aware 并返回 (mapped, true)；
// 其余非法策略返回 ("", false)。
func NormalizeRoutingStrategy(raw string) (string, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "least_inflight":
		return "least_inflight", true
	case "cache_aware":
		return "cache_aware", true
	case "round_robin":
		return "round_robin", true
	case "lowest_latency":
		return "lowest_latency", true
	case "lowest_cost":
		return "lowest_cost", true
	case "highest_balance":
		return "highest_balance", true
	case "failover":
		return "failover", true
	case "", "health_first", "least_loaded", "priority":
		return "cache_aware", true
	default:
		return "", false
	}
}

// ResolveOriginFromHeaders 从 Host 与 X-Forwarded-Proto 安全解析公网源址（如 https://example.com）：
// 对逗号分隔的多级反代头仅取首段，严格按 RFC 3986 校验 host[:port] 合法性（拒绝控制字符、特殊符号、越界端口及无括号 IPv6），
// 并严格校验 http/https 协议，严防协议与头注入污染。
func ResolveOriginFromHeaders(host, forwardedProto string) string {
	cleanHost := strings.TrimSpace(host)
	if idx := strings.IndexByte(cleanHost, ','); idx >= 0 {
		cleanHost = strings.TrimSpace(cleanHost[:idx])
	}
	if !isValidOriginHost(cleanHost) {
		return ""
	}

	proto := "http"
	rawProto := strings.TrimSpace(forwardedProto)
	if rawProto != "" {
		if idx := strings.IndexByte(rawProto, ','); idx >= 0 {
			rawProto = rawProto[:idx]
		}
		switch strings.ToLower(strings.TrimSpace(rawProto)) {
		case "https":
			proto = "https"
		case "http":
			proto = "http"
		}
	}
	return proto + "://" + cleanHost
}

func isValidOriginHost(cleanHost string) bool {
	if cleanHost == "" {
		return false
	}
	for i := 0; i < len(cleanHost); i++ {
		c := cleanHost[i]
		if c <= 0x20 || c >= 0x7f {
			return false
		}
		if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') ||
			c == '.' || c == '-' || c == ':' || c == '[' || c == ']') {
			return false
		}
	}

	if strings.HasPrefix(cleanHost, "[") {
		endBracket := strings.IndexByte(cleanHost, ']')
		if endBracket <= 1 {
			return false
		}
		addr, err := netip.ParseAddr(cleanHost[1:endBracket])
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return false
		}
		rest := cleanHost[endBracket+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") || !isValidOriginPort(rest[1:]) {
				return false
			}
		}
	} else {
		if strings.ContainsAny(cleanHost, "[]") {
			return false
		}
		hostPart := cleanHost
		switch strings.Count(cleanHost, ":") {
		case 0:
		case 1:
			colon := strings.IndexByte(cleanHost, ':')
			hostPart = cleanHost[:colon]
			if !isValidOriginPort(cleanHost[colon+1:]) {
				return false
			}
		default:
			// 拒绝未加方括号的裸 IPv6 地址（如 ::1）或畸形多冒号主机。
			return false
		}
		if !isValidOriginHostNameOrIPv4(hostPart) {
			return false
		}
	}

	u, err := url.Parse("http://" + cleanHost)
	return err == nil && u.Host == cleanHost && u.Path == "" && u.RawQuery == "" && u.Fragment == "" && u.User == nil
}

func isValidOriginPort(portStr string) bool {
	if portStr == "" || len(portStr) > 5 {
		return false
	}
	for i := 0; i < len(portStr); i++ {
		if portStr[i] < '0' || portStr[i] > '9' {
			return false
		}
	}
	p, err := strconv.Atoi(portStr)
	return err == nil && p >= 1 && p <= 65535
}

func isValidOriginHostNameOrIPv4(hostPart string) bool {
	if hostPart == "" || len(hostPart) > 253 {
		return false
	}
	if addr, err := netip.ParseAddr(hostPart); err == nil {
		return addr.Is4()
	}
	labels := strings.Split(hostPart, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}
