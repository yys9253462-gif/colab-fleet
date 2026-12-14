package gateway

import (
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// normalizeScopes 清洗并校验网关密钥权限范围列表：
// allowDefault 为真且入参为 nil（请求未提供该字段）时签发默认全模态与智能体协议权限；
// 显式传入空切片或全空白项时拒绝兜底提权，直接返回参数不合法错误。
func normalizeScopes(scopes []string, allowDefault bool) ([]string, error) {
	if scopes == nil && allowDefault {
		return []string{"chat", "messages", "images", "videos", "audio", "embeddings", "mcp"}, nil
	}
	if len(scopes) == 0 {
		return nil, fmt.Errorf("%w: 请至少保留一项访问权限范围", ErrInvalidRequest)
	}
	out := make([]string, 0, len(scopes))
	for _, sc := range scopes {
		clean := strings.ToLower(strings.TrimSpace(sc))
		if clean == "" {
			continue
		}
		if !validKeyScopes[clean] {
			return nil, fmt.Errorf("%w: 不支持的作用域「%s」", ErrInvalidRequest, clean)
		}
		if !slices.Contains(out, clean) {
			out = append(out, clean)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: 请至少保留一项访问权限范围", ErrInvalidRequest)
	}
	return out, nil
}

// normalizeAllowedModels 清洗并去重模型白名单，返回非 nil 切片（空切片表示不限模型）。
func normalizeAllowedModels(models []string) ([]string, error) {
	out := make([]string, 0, len(models))
	if len(models) == 0 {
		return out, nil
	}
	seen := make(map[string]bool, len(models))
	for _, raw := range models {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			continue
		}
		if len(clean) > 200 {
			return nil, fmt.Errorf("%w: 模型白名单条目长度不能超过 200 字符", ErrInvalidRequest)
		}
		for _, r := range clean {
			if r < 0x20 || r == 0x7f {
				return nil, fmt.Errorf("%w: 模型白名单包含非法控制字符", ErrInvalidRequest)
			}
		}
		low := strings.ToLower(clean)
		if seen[low] {
			continue
		}
		seen[low] = true
		out = append(out, clean)
		if len(out) > 200 {
			return nil, fmt.Errorf("%w: 单个密钥的模型白名单最多允许 200 项", ErrInvalidRequest)
		}
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: 模型白名单不能为空白项，如需不限模型请传空数组 []", ErrInvalidRequest)
	}
	return out, nil
}

// normalizeExpiresAt 校验并归一化 RFC3339 过期时间为 UTC 标准串（空串表示永不过期）。
func normalizeExpiresAt(raw string) (string, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return "", nil
	}
	parsed, err := time.Parse(time.RFC3339, clean)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339Nano, clean)
		if err != nil {
			return "", fmt.Errorf("%w: expires_at 必须是合法的 RFC3339 时间格式（如 2026-12-31T23:59:59Z）", ErrInvalidRequest)
		}
	}
	return parsed.UTC().Format(time.RFC3339), nil
}

// isKeyExpiredAt 判断给定过期时间字符串在 now 时刻是否已过期（空串永不过期；不可解析的非空脏值按安全优先视为过期）。
func isKeyExpiredAt(expiresAt string, now time.Time) bool {
	clean := strings.TrimSpace(expiresAt)
	if clean == "" {
		return false
	}
	parsed, err := time.Parse(time.RFC3339, clean)
	if err != nil {
		parsed, err = time.Parse(time.RFC3339Nano, clean)
		if err != nil {
			return true
		}
	}
	return !now.Before(parsed)
}

// 缺损配置与空名单语义相反。空字符串规则不可能匹配合法的模型标识。
func parseAllowedModelsJSON(raw string) []string {
	var parsed []string
	if json.Unmarshal([]byte(raw), &parsed) != nil || parsed == nil {
		return []string{""}
	}
	clean, err := normalizeAllowedModels(parsed)
	if err != nil || len(parsed) > 0 && len(clean) == 0 {
		return []string{""}
	}
	return clean
}

// allowedModelMatches 判断目标模型是否命中单条白名单规则（双全名带组织前缀时严格要求全名一致，杜绝跨组织冒名越权）。
func allowedModelMatches(allowed, target string) bool {
	a := strings.TrimSpace(allowed)
	t := strings.TrimSpace(target)
	if a == "" || t == "" {
		return false
	}
	if strings.EqualFold(a, t) {
		return true
	}
	if strings.Contains(a, "/") && strings.Contains(t, "/") {
		return false
	}
	return modelNameMatchLevel(a, t) > 0
}

// keyAllowsModelName 判断密钥的模型白名单是否放行目标模型（空白名单表示放行全部模型）。
func keyAllowsModelName(allowedModels []string, modelName string) bool {
	if len(allowedModels) == 0 {
		return true
	}
	for _, allowed := range allowedModels {
		if allowedModelMatches(allowed, modelName) {
			return true
		}
	}
	return false
}

func expiresAtSQLArg(expiresAt string) any {
	if strings.TrimSpace(expiresAt) == "" {
		return nil
	}
	return expiresAt
}

func (s *Service) encryptKeyPlaintext(rawKey string) (string, error) {
	if s.cipher == nil || strings.TrimSpace(rawKey) == "" {
		return "", nil
	}
	enc, err := s.cipher.Encrypt(rawKey)
	if err != nil {
		return "", fmt.Errorf("加密网关接口密钥失败: %w", err)
	}
	return enc, nil
}

// decryptKeyCiphertext 解密回显网关密钥明文，并校验明文哈希与入库 key_hash 一致：
// 密文未绑定所属行，若被替换成同一主密钥下的其他凭据密文，校验不通过即不回显，防止借密钥页明文泄露其他凭据。
func (s *Service) decryptKeyCiphertext(ciphertext, keyHash string) string {
	trimmed := strings.TrimSpace(ciphertext)
	if s.cipher == nil || trimmed == "" {
		return ""
	}
	plain, err := s.cipher.Decrypt(trimmed)
	if err != nil {
		return ""
	}
	plain = strings.TrimSpace(plain)
	if plain == "" || subtle.ConstantTimeCompare([]byte(core.HashToken(plain)), []byte(strings.TrimSpace(keyHash))) != 1 {
		return ""
	}
	return plain
}
