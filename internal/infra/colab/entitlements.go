package colab

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"
)

// HardwareEligibility 保留官方各个清单的独立性。nil 表示未提供，非 nil 的空切片表示明确为空。
// 这些是硬件申请权限，不能据此判断订阅来源、实时库存或 A100 的具体容量。
type HardwareEligibility struct {
	EligibleGPUs   []string
	IneligibleGPUs []string
	EligibleTPUs   []string
	IneligibleTPUs []string
}

type subscriptionProbeKey struct{}

// WithSubscriptionProbe 仅供账号同步在需要刷新订阅时开启。抢卡和用量复核不追加请求。
func WithSubscriptionProbe(ctx context.Context) context.Context {
	return context.WithValue(ctx, subscriptionProbeKey{}, true)
}

func subscriptionRequested(ctx context.Context) bool {
	enabled, _ := ctx.Value(subscriptionProbeKey{}).(bool)
	return enabled
}

const publicColabBaseURL = "https://colaboratory.googleapis.com"

func (info *CCUInfo) subscription(tier string) {
	info.SubscriptionStatus = "ok"
	switch tier {
	case "SUBSCRIPTION_TIER_FREE":
		info.SubscriptionTier = "free"
	case "SUBSCRIPTION_TIER_PRO":
		info.SubscriptionTier = "pro"
	case "SUBSCRIPTION_TIER_PRO_PLUS":
		info.SubscriptionTier = "pro_plus"
	default:
		info.SubscriptionTier = ""
		info.SubscriptionStatus = "unknown"
	}
}

// 仅额外探测，不影响原本可读取的余额。自定义上游不得把其认证发送给另一台主机。
func (c *Client) probeSubscription(ctx context.Context, accessToken string, info *CCUInfo) {
	info.SubscriptionStatus = "unavailable"
	if c.baseURL != DefaultColabBaseURL {
		// 仅当测试覆写了原生隧道与公开接口本地测试服地址时允许联动探测，普通自定义上游严禁外发凭据。
		if gcpColabPublicBaseURL == publicColabBaseURL || c.baseURL != nativeColabBaseURL {
			return
		}
	}
	c.fetchSubscription(ctx, gcpColabPublicBaseURL, accessToken, info)
}

// fetchSubscription 查询 base 主机上的订阅接口，结果只写入 info 的订阅字段。
func (c *Client) fetchSubscription(ctx context.Context, base, accessToken string, info *CCUInfo) {
	if ctx.Err() != nil {
		return
	}
	if until, ok := ctx.Deadline(); ok && time.Until(until) < 5*time.Second {
		return
	}
	check, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(check, http.MethodGet, base+"/v1beta/subscription", nil)
	if err != nil {
		return
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Authorization", "Bearer "+strings.TrimSpace(accessToken))
	if c.quotaProject != "" {
		req.Header.Set(HeaderGoogleUserProject, c.quotaProject)
	}
	hc := *c.httpClient
	hc.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := hc.Do(req)
	if err != nil {
		return
	}
	defer resp.Body.Close()
	const limit = 32 << 10
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(raw) > limit {
		return
	}
	var body struct {
		Tier  string
		Error struct{ Details []struct{ Reason string } }
	}
	err = json.Unmarshal(raw, &body)
	if err != nil || !isJSONObject(raw) {
		return
	}
	switch resp.StatusCode {
	case http.StatusOK:
		info.subscription(body.Tier)
	case http.StatusUnauthorized, http.StatusForbidden:
		info.SubscriptionStatus = "permission_denied"
		for _, item := range body.Error.Details {
			if item.Reason == "SERVICE_DISABLED" {
				info.SubscriptionStatus = "api_disabled"
				break
			}
		}
	}
}

func isJSONObject(raw []byte) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '{'
}

var acceleratorCode = regexp.MustCompile(`^[A-Z]{1,3}[0-9]{1,4}[A-Z]?[0-9]{0,2}$`)

func hardwareList(raw json.RawMessage) []string {
	var values []string
	if len(raw) == 0 || json.Unmarshal(raw, &values) != nil || values == nil || len(values) > 64 {
		return nil
	}
	out := make([]string, 0, len(values))
	for _, v := range values {
		code := strings.ToUpper(strings.TrimSpace(v))
		// 不把结构异常或未知格式的字段当作空权限，避免误拦截整个账号。
		if !acceleratorCode.MatchString(code) {
			return nil
		}
		if !slices.Contains(out, code) {
			out = append(out, code)
		}
	}
	return out
}

func parseCCUInfo(raw []byte) (*CCUInfo, error) {
	// 必需的三个计费数值不能缺失；可选硬件字段的异常不能挤掉有效的计费证据。
	var fields struct {
		Balance        *float64        `json:"currentBalance"`
		Rate           *float64        `json:"consumptionRateHourly"`
		Count          *int            `json:"assignmentsCount"`
		EligibleGPUs   json.RawMessage `json:"eligibleGpus"`
		IneligibleGPUs json.RawMessage `json:"ineligibleGpus"`
		EligibleTPUs   json.RawMessage `json:"eligibleTpus"`
		IneligibleTPUs json.RawMessage `json:"ineligibleTpus"`
	}
	if err := json.Unmarshal(raw, &fields); err != nil {
		return nil, fmt.Errorf("解析谷歌计算单元余额响应失败: %w", err)
	}
	if fields.Balance == nil || fields.Rate == nil || fields.Count == nil || *fields.Count < 0 ||
		math.IsNaN(*fields.Balance) || math.IsInf(*fields.Balance, 0) || *fields.Balance < 0 ||
		math.IsNaN(*fields.Rate) || math.IsInf(*fields.Rate, 0) || *fields.Rate < 0 {
		return nil, errors.New("Colab 未返回完整有效的余额、消耗率和实例数，本次对账未更新")
	}
	info := &CCUInfo{CurrentBalance: *fields.Balance, ConsumptionRateHourly: *fields.Rate, AssignmentsCount: *fields.Count}
	h := HardwareEligibility{
		EligibleGPUs:   hardwareList(fields.EligibleGPUs),
		IneligibleGPUs: hardwareList(fields.IneligibleGPUs),
		EligibleTPUs:   hardwareList(fields.EligibleTPUs),
		IneligibleTPUs: hardwareList(fields.IneligibleTPUs),
	}
	if h.EligibleGPUs != nil || h.IneligibleGPUs != nil || h.EligibleTPUs != nil || h.IneligibleTPUs != nil {
		info.Hardware = &h
	}
	return info, nil
}
