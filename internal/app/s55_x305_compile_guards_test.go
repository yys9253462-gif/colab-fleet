package app

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

type s55UnconfirmedPeerOnly struct{}

func (s55UnconfirmedPeerOnly) Error() string         { return "unconfirmed-peer" }
func (s55UnconfirmedPeerOnly) UnconfirmedPeer() bool { return true }

type s55HasUnconfirmedOnly struct{}

func (s55HasUnconfirmedOnly) Error() string        { return "has-unconfirmed" }
func (s55HasUnconfirmedOnly) HasUnconfirmed() bool { return true }

// TestS55X305AppCompileGuardsAndErrorMarkerContracts 验证 S55-P2-79（X3-05）应用层编译期接口护栏：
// 1）pool_adapter.go 必须对 *colabRuntimeBridge 的 ColabRuntimeOperator、ScanRemoteInventory 与 ConfirmRuntimeAbsent 提供 var _ 编译期断言；
// 2）cli_runtime.go 必须对自建跨包错误标记包装类型提供 var _ 编译期断言；
// 3）adapters.go 必须对 *colabRuntimeBridge 的 racer.RuntimeAllocator 提供 var _ 编译期断言；
// 4）isUnconfirmedPeerErr 同时兼容 UnconfirmedPeer/HasUnconfirmed 两种方法名，确保跨组集成零冲突。
func TestS55X305AppCompileGuardsAndErrorMarkerContracts(t *testing.T) {
	t.Run("生产代码包含完整编译期var_接口断言护栏", func(t *testing.T) {
		poolAdapterSrc, err := os.ReadFile("pool_adapter.go")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"pool.ColabRuntimeOperator = (*colabRuntimeBridge)(nil)",
			"ScanRemoteInventory(",
			"ConfirmRuntimeAbsent(",
		} {
			if !strings.Contains(string(poolAdapterSrc), want) {
				t.Fatalf("pool_adapter.go 缺少编译期接口断言片段：%s", want)
			}
		}
		if !strings.Contains(string(poolAdapterSrc), "var (") && !strings.Contains(string(poolAdapterSrc), "var _ ") {
			t.Fatal("pool_adapter.go 缺少 var _ 编译期断言块")
		}

		cliSrc, err := os.ReadFile("cli_runtime.go")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{
			"unconfirmedProxyPeerError{}",
			"proxyRouteNoFailoverError{}",
			"proxyIdleNoFailoverError{}",
		} {
			if !strings.Contains(string(cliSrc), "= "+want) {
				t.Fatalf("cli_runtime.go 缺少对 %s 的编译期 var _ 接口断言", want)
			}
		}

		adaptersSrc, err := os.ReadFile("adapters.go")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(adaptersSrc), "racer.RuntimeAllocator") {
			t.Fatal("adapters.go 缺少对 racer.RuntimeAllocator 的编译期 var _ 断言")
		}
	})

	t.Run("错误标记包装器与跨组双名兼容契约行为正确", func(t *testing.T) {
		if !isUnconfirmedPeerErr(s55UnconfirmedPeerOnly{}) {
			t.Fatal("isUnconfirmedPeerErr 应识别 UnconfirmedPeer()==true")
		}
		if !isUnconfirmedPeerErr(s55HasUnconfirmedOnly{}) {
			t.Fatal("isUnconfirmedPeerErr 应识别 HasUnconfirmed()==true")
		}
		if isUnconfirmedPeerErr(errors.New("plain")) {
			t.Fatal("普通错误不应误判为同批待核对同伴")
		}

		peerErr := unconfirmedProxyPeerError{cause: colab.ErrCLIProxyFailed}
		if !errors.Is(peerErr, colab.ErrRuntimeCleanupUnconfirmed) || !errors.Is(peerErr, colab.ErrCLIProxyFailed) || !peerErr.ProxyFailed() {
			t.Fatalf("unconfirmedProxyPeerError 契约异常：%v", peerErr)
		}
		nfRoute := proxyRouteNoFailoverError{route: &racer.ProxyRouteError{Message: "dead"}}
		var routeErr *racer.ProxyRouteError
		if !errors.As(nfRoute, &routeErr) || !nfRoute.NoFailover() {
			t.Fatalf("proxyRouteNoFailoverError 契约异常：%v", nfRoute)
		}
		nfIdle := proxyIdleNoFailoverError{cause: colab.ErrCLIProxyIdle}
		if !errors.Is(nfIdle, colab.ErrCLIProxyIdle) || !nfIdle.NoFailover() {
			t.Fatalf("proxyIdleNoFailoverError 契约异常：%v", nfIdle)
		}
	})
}
