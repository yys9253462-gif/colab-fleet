// 包 accounts 提供账号参数校验、脱敏、谷歌官方动态燃速权重分摊、全池续航预测与凭据解析工具。
package accounts

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

var (
	validTiers    = map[string]bool{"free": true, "pro": true, "pro_plus": true, "enterprise": true}
	validRoles    = map[string]bool{"compute": true, "storage": true, "hybrid": true}
	validStatuses = map[string]bool{"active": true, "frozen": true, "paused": true, "cooldown": true, "expired": true}
	validProxies  = map[string]bool{"http": true, "https": true, "socks5": true, "socks5h": true}
)

// rateNode 表示参与官方实时燃速分摊的单张活跃协作节点。
type rateNode struct {
	ID        string
	GPUType   string
	CUPerHour float64
}

// StoredCredentials 兼容二代与一代迁移来的谷歌 OAuth 加密凭据 JSON 格式。
type StoredCredentials struct {
	Type         string `json:"type,omitempty"`
	Mode         string `json:"mode,omitempty"`
	AccessToken  string `json:"access_token,omitempty"`
	Token        string `json:"token,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	TokenURI     string `json:"token_uri,omitempty"`
	TokenType    string `json:"token_type,omitempty"`
	Scope        string `json:"scope,omitempty"`
	ExpiresAt    string `json:"expires_at,omitempty"`
	Expiry       string `json:"expiry,omitempty"`
	GoogleEmail  string `json:"google_email,omitempty"`
	ObtainedAt   string `json:"obtained_at,omitempty"`
}

// EffectiveAccessToken 返回凭据中可用的访问令牌（兼容 access_token 与一代 token 字段）。
func (c StoredCredentials) EffectiveAccessToken() string {
	if s := strings.TrimSpace(c.AccessToken); s != "" {
		return s
	}
	return strings.TrimSpace(c.Token)
}

// EffectiveExpiresAt 解析凭据过期时间（兼容 expires_at 与 google-auth expiry 字段）。
func (c StoredCredentials) EffectiveExpiresAt() (time.Time, bool) {
	for _, raw := range []string{c.ExpiresAt, c.Expiry} {
		if t, ok := parseISOUTC(raw); ok {
			return t, true
		}
	}
	return time.Time{}, false
}

// parseStoredCredentialsMap 将通用 JSON 映射归一化为强类型 StoredCredentials。
func parseStoredCredentialsMap(raw map[string]any) (StoredCredentials, map[string]any) {
	if len(raw) == 0 {
		return StoredCredentials{}, nil
	}
	cloned := make(map[string]any, len(raw))
	for k, v := range raw {
		cloned[k] = v
	}
	b, _ := json.Marshal(cloned)
	var creds StoredCredentials
	_ = json.Unmarshal(b, &creds)
	return creds, cloned
}

// sanitizeAlias 严格校验账号别名，拦截控制字符并规范空白。
func sanitizeAlias(raw string) (string, error) {
	for _, r := range raw {
		if r < 32 || r == 127 {
			return "", fmt.Errorf("%w：账号别名不允许包含换行符或控制字符", ErrInvalidInput)
		}
	}
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "", fmt.Errorf("%w：账号别名不能为空或纯空白", ErrInvalidInput)
	}
	if len([]rune(clean)) > 60 {
		return "", fmt.Errorf("%w：账号别名长度不能超过 60 个字符", ErrInvalidInput)
	}
	return clean, nil
}

// sanitizeEmail 校验并规范化谷歌账号邮箱。
func sanitizeEmail(raw string) (string, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" || len(clean) > 254 || !strings.Contains(clean, "@") || strings.ContainsAny(clean, " \t\r\n") {
		return "", fmt.Errorf("%w：账号邮箱格式不正确", ErrInvalidInput)
	}
	parts := strings.Split(clean, "@")
	if len(parts) != 2 || parts[0] == "" || !strings.Contains(parts[1], ".") {
		return "", fmt.Errorf("%w：账号邮箱域名格式不正确", ErrInvalidInput)
	}
	return clean, nil
}

// sanitizeNote 校验并规范化账号备注说明。
func sanitizeNote(raw string) (string, error) {
	normalized := strings.ReplaceAll(strings.ReplaceAll(raw, "\r\n", "\n"), "\r", "\n")
	for _, r := range normalized {
		if (r < 32 && r != '\n' && r != '\t') || r == 127 {
			return "", fmt.Errorf("%w：账号备注包含非法控制字符", ErrInvalidInput)
		}
	}
	clean := strings.TrimSpace(normalized)
	if len([]rune(clean)) > 300 {
		return "", fmt.Errorf("%w：账号备注长度不能超过 300 个字符", ErrInvalidInput)
	}
	return clean, nil
}

// normalizeTier 校验并返回规范的订阅档位枚举。
func normalizeTier(raw string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(raw))
	if clean == "" {
		return "pro", nil
	}
	if !validTiers[clean] {
		return "", fmt.Errorf("%w：不支持的订阅档位 %q（仅支持 free/pro/pro_plus/enterprise）", ErrInvalidInput, raw)
	}
	return clean, nil
}

// normalizeRole 校验并返回规范的账号角色枚举。
func normalizeRole(raw string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(raw))
	if clean == "" {
		return "compute", nil
	}
	if !validRoles[clean] {
		return "", fmt.Errorf("%w：不支持的账号角色 %q（仅支持 compute/storage/hybrid）", ErrInvalidInput, raw)
	}
	return clean, nil
}

// normalizeStatus 校验并返回规范的账号状态枚举。
func normalizeStatus(raw string) (string, error) {
	clean := strings.ToLower(strings.TrimSpace(raw))
	if !validStatuses[clean] {
		return "", fmt.Errorf("%w：不支持的账号状态 %q（仅支持 active/frozen/paused/cooldown/expired）", ErrInvalidInput, raw)
	}
	return clean, nil
}

// validateProxyURL 校验并规范化独立出口代理地址，严防控制字符与非法协议注入。
func validateProxyURL(raw string) (string, error) {
	for _, r := range raw {
		if r < 32 || r == 127 {
			return "", fmt.Errorf("%w：代理地址包含非法控制字符或换行符", ErrInvalidInput)
		}
	}
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "", nil
	}
	if len(clean) > 512 {
		return "", fmt.Errorf("%w：代理地址长度不能超过 512 个字符", ErrInvalidInput)
	}
	if strings.ContainsAny(clean, " \t") {
		return "", fmt.Errorf("%w：代理地址不允许包含空白字符", ErrInvalidInput)
	}
	parsed, err := url.Parse(clean)
	if err != nil {
		return "", fmt.Errorf("%w：代理地址格式无效", ErrInvalidInput)
	}
	if !validProxies[strings.ToLower(parsed.Scheme)] {
		return "", fmt.Errorf("%w：代理协议仅支持 http、https、socks5 或 socks5h", ErrInvalidInput)
	}
	host := strings.TrimSuffix(strings.ToLower(strings.Trim(strings.TrimSpace(parsed.Hostname()), "[]")), ".")
	if host == "" {
		return "", fmt.Errorf("%w：代理地址缺少有效主机名", ErrInvalidInput)
	}
	if isCloudMetadataProxyHost(host) {
		return "", fmt.Errorf("%w：安全策略禁止将云厂商元数据地址配置为出口代理", ErrInvalidInput)
	}
	if portStr := parsed.Port(); portStr != "" {
		p, err := strconv.Atoi(portStr)
		if err != nil || p < 1 || p > 65535 {
			return "", fmt.Errorf("%w：代理端口必须在 1 至 65535 之间", ErrInvalidInput)
		}
	}
	return clean, nil
}

// isCloudMetadataProxyHost 识别常见云厂商元数据主机名与链路本地/阿里云元数据 IP（含混淆数值写法）。
func isCloudMetadataProxyHost(host string) bool {
	switch host {
	case "metadata", "metadata.google.internal", "metadata.goog", "instance-data",
		"metadata.azure.internal", "metadata.tencentyun.com",
		"169.254.169.254", "169.254.170.2", "100.100.100.200", "fd00:ec2::254":
		return true
	}
	if addr, ok := proxycore.ParseObfuscatedIP(host); ok {
		a := addr.Unmap()
		if a.IsLinkLocalUnicast() || a.String() == "100.100.100.200" || strings.EqualFold(a.String(), "fd00:ec2::254") {
			return true
		}
	}
	return false
}

// MaskEmail 对邮箱地址执行隐私脱敏，保护前端展示安全。
func MaskEmail(email string) string {
	clean := strings.TrimSpace(email)
	parts := strings.Split(clean, "@")
	if len(parts) != 2 || parts[0] == "" {
		return "***"
	}
	local := []rune(parts[0])
	if len(local) <= 2 {
		return string(local[0]) + "***@" + parts[1]
	}
	return string(local[:2]) + "***" + string(local[len(local)-1:]) + "@" + parts[1]
}

// MaskProxyURL 隐藏代理地址中的用户名与密码，仅保留协议、主机和端口用于前端展示。
func MaskProxyURL(rawProxy string) string {
	clean := strings.TrimSpace(rawProxy)
	if clean == "" {
		return ""
	}
	parsed, err := url.Parse(clean)
	if err != nil || parsed.Host == "" {
		return "***"
	}
	if parsed.User != nil {
		return fmt.Sprintf("%s://***:***@%s", parsed.Scheme, parsed.Host)
	}
	return fmt.Sprintf("%s://%s", parsed.Scheme, parsed.Host)
}

// DistributeOfficialBurnRate 将谷歌官方实测账号每小时总燃烧速率精准反写分摊至各活跃协作节点。
// 规则：
//  1. 官方燃速 <= 0 或无活跃节点时返回空映射（回退静态参考费率）；
//  2. 单张活跃卡时 100% 直写谷歌官方实时费率；
//  3. 多张活跃卡时按静态参考费率权重比例分摊，并通过末项余数修正保证各节点之和精确等于官方总燃速。
func DistributeOfficialBurnRate(nodes []rateNode, officialRate float64) map[string]float64 {
	targetTotal := round2(math.Max(0, officialRate))
	if targetTotal <= 0 || len(nodes) == 0 {
		return map[string]float64{}
	}
	ordered := make([]rateNode, len(nodes))
	copy(ordered, nodes)
	sort.Slice(ordered, func(i, j int) bool {
		return ordered[i].ID < ordered[j].ID
	})

	if len(ordered) == 1 {
		return map[string]float64{ordered[0].ID: targetTotal}
	}

	type weighted struct {
		id string
		w  float64
	}
	weights := make([]weighted, 0, len(ordered))
	totalWeight := 0.0
	for _, n := range ordered {
		w := colab.GetGPUSpec(n.GPUType).CUPerHour
		if w <= 0 {
			w = n.CUPerHour
		}
		if w <= 0 {
			w = 1.0
		}
		weights = append(weights, weighted{id: n.ID, w: w})
		totalWeight += w
	}

	allocated := make(map[string]float64, len(weights))
	runningSum := 0.0
	for idx, item := range weights {
		if idx < len(weights)-1 {
			share := round2(targetTotal * (item.w / totalWeight))
			allocated[item.id] = share
			runningSum = round2(runningSum + share)
		} else {
			remainder := round2(targetTotal - runningSum)
			if remainder < 0 {
				// 极端两位小数进位保护：从当前最大分摊项扣回溢出差额，保证非负且总和零误差。
				overflow := round2(math.Abs(remainder))
				maxID := ""
				maxVal := -1.0
				for k, v := range allocated {
					if v > maxVal || (v == maxVal && k < maxID) {
						maxVal = v
						maxID = k
					}
				}
				if maxID != "" {
					allocated[maxID] = round2(math.Max(0, allocated[maxID]-overflow))
				}
				sumNow := 0.0
				for _, v := range allocated {
					sumNow = round2(sumNow + v)
				}
				remainder = round2(math.Max(0, targetTotal-sumNow))
			}
			allocated[item.id] = remainder
		}
	}
	return allocated
}

// ComputeRunwayMetrics 根据账号余额、订阅档位与角色计算各档显卡预计续航小时数及推荐档位。
func ComputeRunwayMetrics(cuBalance float64, tier, role string) (map[string]float64, *string) {
	tiers := []struct {
		key  string
		rate float64
	}{
		{"T4", colab.GetGPUSpec("T4").CUPerHour},
		{"L4", colab.GetGPUSpec("L4").CUPerHour},
		{"A100-40GB", colab.GetGPUSpec("A100-40GB").CUPerHour},
		{"A100-80GB", colab.GetGPUSpec("A100-80GB").CUPerHour},
		{"H100-80GB", colab.GetGPUSpec("H100-80GB").CUPerHour},
		{"G4-Blackwell-96GB", colab.GetGPUSpec("G4-Blackwell-96GB").CUPerHour},
	}
	hours := make(map[string]float64, len(tiers))
	if strings.EqualFold(role, "storage") {
		for _, item := range tiers {
			hours[item.key] = 0.0
		}
		return hours, nil
	}
	bal := math.Max(0, cuBalance)
	for _, item := range tiers {
		if bal > 0 && item.rate > 0 {
			hours[item.key] = round1(bal / item.rate)
		} else {
			hours[item.key] = 0.0
		}
	}

	var rec string
	switch {
	case strings.EqualFold(tier, "free") || bal <= 0:
		rec = "T4-16GB"
	case strings.EqualFold(tier, "enterprise") && bal >= 200:
		rec = "G4-Blackwell-96GB"
	case (strings.EqualFold(tier, "pro_plus") || strings.EqualFold(tier, "enterprise")) && bal >= 120:
		rec = "H100-80GB"
	case bal >= 60:
		rec = "A100-40GB"
	case bal >= 15:
		rec = "L4-24GB"
	default:
		rec = "T4-16GB"
	}
	return hours, &rec
}

// parseISOUTC 兼容解析常见协调世界时时间戳格式。
func parseISOUTC(raw string) (time.Time, bool) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return time.Time{}, false
	}
	layouts := []string{
		time.RFC3339Nano,
		time.RFC3339,
		"2006-01-02T15:04:05Z",
		"2006-01-02 15:04:05",
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, clean); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

func formatISOUTC(t time.Time) string {
	return t.UTC().Format("2006-01-02T15:04:05Z")
}

func round1(v float64) float64 {
	return math.Round(v*10) / 10
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func round4(v float64) float64 {
	return math.Round(v*10000) / 10000
}

func validateStorageBindingTx(ctx context.Context, exec sqlExecutor, storageAccountID *string, selfID string) (*string, error) {
	if storageAccountID == nil {
		return nil, nil
	}
	target := strings.TrimSpace(*storageAccountID)
	if target == "" {
		return nil, nil
	}
	if selfID != "" && target == selfID {
		return nil, fmt.Errorf("%w：存算分离模式下，计算号不能绑定自身作为独立存储号", ErrInvalidInput)
	}
	var exists int
	if err := exec.QueryRowContext(ctx, `SELECT COUNT(1) FROM accounts WHERE id = ?`, target).Scan(&exists); err != nil {
		return nil, err
	}
	if exists == 0 {
		return nil, fmt.Errorf("%w：绑定的存储账号不存在（%s）", ErrInvalidInput, target)
	}
	return &target, nil
}
