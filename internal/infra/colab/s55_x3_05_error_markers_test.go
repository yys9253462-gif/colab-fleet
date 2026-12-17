package colab

import (
	"errors"
	"os"
	"strings"
	"testing"
)

// TestS55X305CompileTimeAssertionsPresentForCrossPackageErrorMarkers 验证 X3-05：
// 1）跨包错误标记实现类型旁必须存在显式 var _ 编译期接口断言，防止重构漂移静默失效；
// 2）所有导出错误标记接口均可经 errors.As 准确匹配对应实现，且保留 app 既有 UnconfirmedPeer 兼容别名。
func TestS55X305CompileTimeAssertionsPresentForCrossPackageErrorMarkers(t *testing.T) {
	checks := []struct {
		file    string
		snippet string
	}{
		{"cli_allocation.go", "var _ ProxyFailedError = (*cliUnconfirmedProxyError)(nil)"},
		{"cli_concurrent.go", "var _ VerifiedNoExtraError = (*cliVerifiedCancelError)(nil)"},
		{"cli_concurrent.go", "var _ PeerPreflightSkippedError = (*peerPreflightSkippedError)(nil)"},
		{"cli_concurrent.go", "var _ StopRetryOnlyError = (*cliBatchStopRetryError)(nil)"},
		{"cli_concurrent.go", "var _ HasUnconfirmedError = (*cliBatchStopRetryError)(nil)"},
	}
	for _, tc := range checks {
		raw, err := os.ReadFile(tc.file)
		if err != nil {
			t.Fatalf("读取 %s 失败：%v", tc.file, err)
		}
		if !strings.Contains(string(raw), tc.snippet) {
			t.Errorf("%s 缺少编译期接口断言：%s", tc.file, tc.snippet)
		}
	}

	var pf ProxyFailedError
	proxyErr := &cliUnconfirmedProxyError{msg: "proxy fault"}
	if !errors.As(proxyErr, &pf) || !pf.ProxyFailed() {
		t.Fatalf("cliUnconfirmedProxyError 应满足 ProxyFailedError")
	}

	var vn VerifiedNoExtraError
	if !errors.As(errCLIVerifiedCancel, &vn) || !vn.VerifiedNoExtra() {
		t.Fatalf("errCLIVerifiedCancel 应满足 VerifiedNoExtraError")
	}

	var ps PeerPreflightSkippedError
	if !errors.As(ErrAllocationPeerPreflightSkipped, &ps) || !ps.PeerPreflightSkipped() {
		t.Fatalf("ErrAllocationPeerPreflightSkipped 应满足 PeerPreflightSkippedError")
	}

	stopOnly := wrapBatchStopRetry(ErrNoCapacity, true, false)
	var sro StopRetryOnlyError
	var hu HasUnconfirmedError
	var up interface{ UnconfirmedPeer() bool }
	if !errors.As(stopOnly, &sro) || !sro.StopRetryOnly() || !errors.As(stopOnly, &hu) || hu.HasUnconfirmed() || !errors.As(stopOnly, &up) || up.UnconfirmedPeer() {
		t.Fatalf("纯停止换档错误契约不符：%v", stopOnly)
	}

	unconfirmed := wrapBatchStopRetry(ErrNoCapacity, true, true)
	if !errors.As(unconfirmed, &sro) || sro.StopRetryOnly() || !errors.As(unconfirmed, &hu) || !hu.HasUnconfirmed() || !errors.As(unconfirmed, &up) || !up.UnconfirmedPeer() {
		t.Fatalf("含待核对同伴的停止换档错误契约不符：%v", unconfirmed)
	}
}
