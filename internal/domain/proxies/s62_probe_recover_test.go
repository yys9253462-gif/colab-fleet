// 本文件为 S62 专题 1 代理测活并发协程 panic 兜底测试（P0-01 防任意第三方内核崩溃杀崩主进程）。
package proxies

import (
	"context"
	"net/netip"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/proxycore"
)

type s62PanickingResolver struct {
	panicHost string
}

func (r s62PanickingResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if strings.EqualFold(host, r.panicHost) {
		panic("模拟第三方内核或解析器意外越界崩溃")
	}
	return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
}

// TestS62TestNodesWorkerRecoversFromPanic 验证单节点测活发生意外 panic 时不会杀崩进程，
// 并发槽位与 WaitGroup 均正常回收，且该节点被脱敏记录为失败。
func TestS62TestNodesWorkerRecoversFromPanic(t *testing.T) {
	env := newPhase2ProxyEnv(t,
		WithTestTargetURL("http://127.0.0.1:1/unreachable"),
		WithDialerOptions(proxycore.WithDNSResolver(s62PanickingResolver{panicHost: "panic-node.example.com"})),
	)
	ctx := t.Context()
	created, err := env.svc.CreateSubscription(ctx, CreateSubscriptionInput{
		Name: "S62-防崩溃测试订阅",
		RawContent: strings.Join([]string{
			"http://panic-node.example.com:8080#US-PanicNode",
			"http://normal-node.example.com:8080#JP-NormalNode",
		}, "\n"),
		AutoTest: false,
	}, "admin")
	if err != nil {
		t.Fatalf("导入测试订阅失败：%v", err)
	}
	if created.ImportedNodes != 2 {
		t.Fatalf("预期导入 2 个节点，实际 %d", created.ImportedNodes)
	}

	res, err := env.svc.TestNodes(ctx, TestNodesInput{TimeoutSeconds: 2}, "admin")
	if err != nil {
		t.Fatalf("TestNodes 在工作协程发生 panic 后不应返回整批错误，实际：%v", err)
	}
	if res.Tested != 2 || res.Failed != 2 {
		t.Fatalf("预期 2 个节点全部完成汇总且记失败，实际 tested=%d healthy=%d failed=%d", res.Tested, res.Healthy, res.Failed)
	}
	foundPanicNode := false
	for _, it := range res.Results {
		if it.NodeName == "US-PanicNode" {
			foundPanicNode = true
			if it.OK || it.Error == nil || !strings.Contains(*it.Error, "异常") {
				t.Fatalf("发生 panic 的节点应被安全兜底并记录中文异常诊断，实际：%#v", it)
			}
		}
	}
	if !foundPanicNode {
		t.Fatalf("未在结果中找到 panic 节点明细：%+v", res.Results)
	}
}
