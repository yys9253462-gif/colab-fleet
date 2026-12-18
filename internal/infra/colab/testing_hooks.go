package colab

import (
	"net/url"
	"strings"
	"time"
)

// TestEndpointCleanup 定义测试清理钩子的最小鸭子接口（*testing.T / *testing.B / testing.TB 均天然满足），
// 避免在非测试源码中引入标准 testing 包从而将全局 -test.* 命令行标志链接进生产二进制。
type TestEndpointCleanup interface {
	Helper()
	Cleanup(func())
}

func validateLoopbackTestBaseURL(raw string) string {
	clean := strings.TrimRight(strings.TrimSpace(raw), "/")
	parsed, err := url.Parse(clean)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		panic("OverrideNativeEndpointsForTest 仅允许合法的本地回环 http/https 地址")
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Hostname()))
	if host != "127.0.0.1" && host != "::1" && host != "localhost" {
		panic("OverrideNativeEndpointsForTest 禁止指向非本地回环主机：" + host)
	}
	return clean
}

// OverrideNativeEndpointsForTest 仅供跨包集成测试将官方命令行原生 HTTP/2 与谷歌云配额引导请求
// 重定向到本地回环测试服务器，并在测试结束时自动恢复全部全局端点与轮询节拍。
// 严格校验目标主机必须为本地回环地址（127.0.0.1 / ::1 / localhost），严禁重定向至任何外部地址。
func OverrideNativeEndpointsForTest(tb TestEndpointCleanup, baseURL string) {
	if tb == nil {
		panic("OverrideNativeEndpointsForTest 必须传入有效的测试清理句柄")
	}
	tb.Helper()
	clean := validateLoopbackTestBaseURL(baseURL)

	origColab := nativeColabBaseURL
	origTokenInfo := nativeTokenInfoURL
	origTokenURL := nativeTokenURLOverride
	origDisablePin := nativeDisablePinnedDialForTest
	origCRM := gcpCRMBaseURL
	origSU := gcpServiceUsageBaseURL
	origPub := gcpColabPublicBaseURL
	origOpPoll := publicOpPollInterval
	origQuotaPoll := gcpQuotaOpPollInterval
	origQuotaVerifyDelay := gcpQuotaVerifyRetryDelay

	nativeColabBaseURL = clean
	nativeTokenInfoURL = clean + "/tokeninfo"
	nativeTokenURLOverride = clean + "/token"
	nativeDisablePinnedDialForTest = true
	gcpCRMBaseURL = clean
	gcpServiceUsageBaseURL = clean
	gcpColabPublicBaseURL = clean
	publicOpPollInterval = 5 * time.Millisecond
	gcpQuotaOpPollInterval = 5 * time.Millisecond
	gcpQuotaVerifyRetryDelay = 5 * time.Millisecond

	tb.Cleanup(func() {
		nativeColabBaseURL = origColab
		nativeTokenInfoURL = origTokenInfo
		nativeTokenURLOverride = origTokenURL
		nativeDisablePinnedDialForTest = origDisablePin
		gcpCRMBaseURL = origCRM
		gcpServiceUsageBaseURL = origSU
		gcpColabPublicBaseURL = origPub
		publicOpPollInterval = origOpPoll
		gcpQuotaOpPollInterval = origQuotaPoll
		gcpQuotaVerifyRetryDelay = origQuotaVerifyDelay
	})
}

// ResetAsyncQuotaLimiterForTest 清空单账号异步配额节流器全部在途与冷却状态，并在测试结束时自动再次清理，
// 供单测与跨包集成测试在同一测试账号连续发起多次异步申请时重置 62 秒冷却窗口并防止跨用例串扰。
func ResetAsyncQuotaLimiterForTest(tb TestEndpointCleanup) {
	if tb == nil {
		panic("ResetAsyncQuotaLimiterForTest 必须传入有效的测试清理句柄")
	}
	tb.Helper()
	defaultCLIAsyncQuotaLimiter.reset()
	tb.Cleanup(func() {
		defaultCLIAsyncQuotaLimiter.reset()
	})
}
