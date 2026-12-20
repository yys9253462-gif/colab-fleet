// 包 core 提供星穹算力台二代的强类型配置、加密保险箱与基础运行设施。
package core

import (
	"bufio"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// 版本常量（编译期亦可通过 ldflags 覆盖）。
var (
	Version   = "2.0.0-alpha.1"
	BuildTime = "dev"
)

// ProcessRole 表示当前单二进制进程的运行角色（支持单机全能与高并发分离双模）。
type ProcessRole string

const (
	RoleAll     ProcessRole = "all"
	RoleControl ProcessRole = "control"
	RoleGateway ProcessRole = "gateway"
	RoleWorker  ProcessRole = "worker"
)

// RuntimeMode 表示系统运行模式（真实云端或仿真测试）。
type RuntimeMode string

const (
	ModeLive       RuntimeMode = "live"
	ModeSimulation RuntimeMode = "simulation"
)

// Settings 定义全局不可变运行配置。
type Settings struct {
	// RequestDesktopShutdown 只在 Windows 桌面入口设置，供已校验的升级触发优雅停机。
	RequestDesktopShutdown      func() `json:"-"`
	Host                        string
	Port                        int
	Role                        ProcessRole
	Mode                        RuntimeMode
	DataDir                     string
	DBPath                      string
	VaultDir                    string
	DatabaseURL                 string
	RedisURL                    string
	MasterKeyEnv                string
	RootPath                    string
	PublicBaseURL               string
	TrustProxyHeaders           bool
	TrustedProxies              []string
	BillingReconcileIntervalSec int
	AdminSessionTTLHours        int
	EnablePublicDocs            bool
}

// LoadDotEnv 从指定路径静默加载键值对（已存在的进程环境变量优先，绝不覆写）。
// 自动剥离 UTF-8 BOM（\ufeff）、兼容可选 export 前缀，并安全剥离未加引号行内 # 注释与引号后尾注释。
func LoadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			slog.Warn("打开 .env 配置文件失败", "path", path, "error", err)
		}
		return
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	firstLine := true
	for scanner.Scan() {
		rawLine := scanner.Text()
		if firstLine {
			rawLine = strings.TrimPrefix(rawLine, "\ufeff")
			firstLine = false
		}
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if strings.HasPrefix(line, "export ") || strings.HasPrefix(line, "export\t") {
			line = strings.TrimSpace(line[len("export"):])
		}
		idx := strings.IndexByte(line, '=')
		if idx <= 0 {
			continue
		}
		key := strings.TrimSpace(strings.TrimPrefix(line[:idx], "\ufeff"))
		if key == "" {
			continue
		}
		val := parseDotEnvValue(line[idx+1:])
		if _, exists := os.LookupEnv(key); !exists {
			_ = os.Setenv(key, val)
		}
	}
	if scanErr := scanner.Err(); scanErr != nil {
		slog.Warn("读取 .env 配置文件失败", "path", path, "error", scanErr)
	}
}

func parseDotEnvValue(raw string) string {
	val := strings.TrimSpace(raw)
	if val == "" {
		return ""
	}
	if val[0] == '"' || val[0] == '\'' {
		quote := val[0]
		closeIdx := -1
		for i := 1; i < len(val); i++ {
			if quote == '"' && val[i] == '\\' && i+1 < len(val) && (val[i+1] == '"' || val[i+1] == '\\') {
				i++
				continue
			}
			if val[i] == quote {
				closeIdx = i
				break
			}
		}
		if closeIdx >= 1 {
			rest := strings.TrimSpace(val[closeIdx+1:])
			if rest == "" || strings.HasPrefix(rest, "#") {
				inner := val[1:closeIdx]
				if quote == '"' {
					inner = strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(inner)
				}
				return inner
			}
		}
	}
	if val[0] == '#' {
		return ""
	}
	for i := 1; i < len(val); i++ {
		if val[i] == '#' && (val[i-1] == ' ' || val[i-1] == '\t') {
			return strings.TrimSpace(val[:i])
		}
	}
	return val
}

// LoadSettings 解析环境变量与默认值，生成校验后的全局运行配置。
func LoadSettings() Settings {
	LoadDotEnv(".env")

	dataDir := getEnvString("COLAB_NEXUS_DATA_DIR", "./data")
	absDataDir, err := filepath.Abs(dataDir)
	if err == nil {
		dataDir = absDataDir
	}

	roleRaw := strings.ToLower(strings.TrimSpace(getEnvString("COLAB_NEXUS_ROLE", "all")))
	role := ProcessRole(roleRaw)
	mode := RuntimeMode(strings.ToLower(strings.TrimSpace(getEnvString("COLAB_NEXUS_MODE", "live"))))
	port, err := strconv.Atoi(strings.TrimSpace(getEnvString("COLAB_NEXUS_PORT", "8765")))
	if err != nil || port < 1 || port > 65535 {
		port = 0
	}

	masterKey := strings.TrimSpace(os.Getenv("COLAB_NEXUS_MASTER_KEY"))
	if masterKey == "" {
		masterKey = strings.TrimSpace(os.Getenv("COLAB_NEXUS_VAULT_MASTER_KEY"))
	}

	dbPath := getEnvString("COLAB_NEXUS_DB_PATH", filepath.Join(dataDir, "nexus_v2.db"))
	if absDB, err := filepath.Abs(dbPath); err == nil {
		dbPath = absDB
	}

	return Settings{
		Host:                        getEnvString("COLAB_NEXUS_HOST", "127.0.0.1"),
		Port:                        port,
		Role:                        role,
		Mode:                        mode,
		DataDir:                     dataDir,
		DBPath:                      dbPath,
		VaultDir:                    filepath.Join(dataDir, "vault"),
		DatabaseURL:                 strings.TrimSpace(os.Getenv("COLAB_NEXUS_DATABASE_URL")),
		RedisURL:                    strings.TrimSpace(os.Getenv("COLAB_NEXUS_REDIS_URL")),
		MasterKeyEnv:                masterKey,
		RootPath:                    normalizeRootPath(os.Getenv("COLAB_NEXUS_ROOT_PATH")),
		PublicBaseURL:               strings.TrimRight(strings.TrimSpace(os.Getenv("COLAB_NEXUS_PUBLIC_BASE_URL")), "/"),
		TrustProxyHeaders:           getEnvBool("COLAB_NEXUS_TRUST_PROXY_HEADERS", false),
		TrustedProxies:              parseCSV(getEnvString("COLAB_NEXUS_TRUSTED_PROXIES", "127.0.0.1,::1")),
		BillingReconcileIntervalSec: getEnvInt("COLAB_NEXUS_BILLING_RECONCILE_INTERVAL_SECONDS", 900, 60, 86400),
		AdminSessionTTLHours:        getEnvInt("COLAB_NEXUS_SESSION_TTL_HOURS", 168, 1, 720),
		EnablePublicDocs:            getEnvBool("COLAB_NEXUS_ENABLE_PUBLIC_DOCS", false),
	}
}

// ListenAddr 返回完整监听地址。
func (s Settings) ListenAddr() string {
	host, err := NormalizeBindHost(s.Host)
	if err != nil {
		host = strings.TrimPrefix(strings.TrimSuffix(strings.TrimSpace(s.Host), "]"), "[")
	}
	return net.JoinHostPort(host, strconv.Itoa(s.Port))
}

// NormalizeBindHost 校验并规范化监听主机地址（剥离合法成对 IPv6 方括号，拦截空串、带端口、残缺括号及非法主机名）。
func NormalizeBindHost(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("COLAB_NEXUS_HOST 不能为空，必须为有效的监听 IP 地址或主机名")
	}
	if strings.HasPrefix(trimmed, "[") || strings.HasSuffix(trimmed, "]") {
		if !(strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]")) {
			return "", errors.New("COLAB_NEXUS_HOST 包含不配对的方括号，请填写有效的监听 IP 地址或主机名")
		}
		inner := trimmed[1 : len(trimmed)-1]
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() {
			return "", errors.New("COLAB_NEXUS_HOST 方括号内必须为有效的 IPv6 地址")
		}
		return inner, nil
	}
	if _, err := netip.ParseAddr(trimmed); err == nil {
		return trimmed, nil
	}
	if isValidBindHostname(trimmed) {
		return trimmed, nil
	}
	return "", errors.New("COLAB_NEXUS_HOST 必须为有效的监听 IP 地址或主机名（不可携带端口、协议头、路径或空白）")
}

func isValidBindHostname(host string) bool {
	if len(host) == 0 || len(host) > 253 {
		return false
	}
	trimmed := strings.TrimSuffix(host, ".")
	if trimmed == "" {
		return false
	}
	labels := strings.Split(trimmed, ".")
	for _, label := range labels {
		if len(label) == 0 || len(label) > 63 {
			return false
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-') {
				return false
			}
		}
	}
	return true
}

// IsLoopbackHost 判断当前配置的监听地址是否为本机回环 IP（兼容 127.0.0.1、::1 与 [::1]，与 ListenAddr 口径一致）。
func (s Settings) IsLoopbackHost() bool {
	host, err := NormalizeBindHost(s.Host)
	if err != nil {
		return false
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	return addr.Unmap().IsLoopback()
}

// IsTrustedProxyAddr 判断指定 IP 地址是否命中可信反向代理清单（支持单个 IP 与 CIDR 网段）；
// 若未显式配置 TrustedProxies，默认仅信任本机环回地址（127.0.0.1 与 ::1），绝不信任公网直连伪造头。
func (s Settings) IsTrustedProxyAddr(rawIP string) bool {
	addr, err := netip.ParseAddr(strings.Trim(strings.TrimSpace(rawIP), "[]"))
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	entries := s.TrustedProxies
	if len(entries) == 0 {
		entries = []string{"127.0.0.1", "::1"}
	}
	for _, entry := range entries {
		clean := strings.TrimSpace(entry)
		if clean == "" {
			continue
		}
		if strings.Contains(clean, "/") {
			if pfx, pErr := netip.ParsePrefix(clean); pErr == nil && pfx.Contains(addr) {
				return true
			}
			continue
		}
		if target, aErr := netip.ParseAddr(strings.Trim(clean, "[]")); aErr == nil && target.Unmap() == addr {
			return true
		}
	}
	return false
}

// HasControl 判断当前进程角色是否承载控制面管理接口。
func (s Settings) HasControl() bool {
	return s.Role == RoleAll || s.Role == RoleControl
}

// HasGateway 判断当前进程角色是否承载统一推理转发数据面。
func (s Settings) HasGateway() bool {
	return s.Role == RoleAll || s.Role == RoleGateway
}

// HasWorker 判断当前进程角色是否承载后台定时调度器。
func (s Settings) HasWorker() bool {
	return s.Role == RoleAll || s.Role == RoleWorker
}

func getEnvString(key, fallback string) string {
	val := strings.TrimSpace(os.Getenv(key))
	if val == "" {
		return fallback
	}
	return val
}

func getEnvInt(key string, fallback, minVal, maxVal int) int {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(raw)
	if err != nil {
		return fallback
	}
	if parsed < minVal {
		return minVal
	}
	if parsed > maxVal {
		return maxVal
	}
	return parsed
}

func getEnvBool(key string, fallback bool) bool {
	raw := strings.ToLower(strings.TrimSpace(os.Getenv(key)))
	switch raw {
	case "1", "true", "yes", "on":
		return true
	case "0", "false", "no", "off":
		return false
	default:
		return fallback
	}
}

func parseCSV(raw string) []string {
	parts := strings.Split(raw, ",")
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		if trimmed := strings.TrimSpace(p); trimmed != "" {
			out = append(out, trimmed)
		}
	}
	return out
}

func normalizeRootPath(raw string) string {
	cleaned := strings.Trim(strings.TrimSpace(raw), "/")
	if cleaned == "" {
		return ""
	}
	return "/" + cleaned
}

// ValidateRuntime 拒绝把拼写错误当作真实运行模式或全部角色。
func (s Settings) ValidateRuntime() error {
	switch s.Role {
	case RoleAll, RoleControl, RoleGateway, RoleWorker:
	default:
		return errors.New("COLAB_NEXUS_ROLE 必须为 all、control、gateway 或 worker")
	}
	if s.Mode != ModeLive && s.Mode != ModeSimulation {
		return errors.New("COLAB_NEXUS_MODE 必须为 live 或 simulation")
	}
	if s.Port < 1 || s.Port > 65535 {
		return errors.New("COLAB_NEXUS_PORT 必须为 1 至 65535 之间的整数")
	}
	if _, err := NormalizeBindHost(s.Host); err != nil {
		return err
	}
	return nil
}
