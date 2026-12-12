package proxycore

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
)

func TestSubscriptionUniqueNodeLimitFormats(t *testing.T) {
	const limit = 600
	if MaxNodesPerSubscription != limit {
		t.Fatal("单订阅节点上限应为 600")
	}
	for _, format := range []struct {
		name, prefix, entry, sep, suffix string
	}{
		{"分享链接", "", "http://fixture.example.invalid:%d#JP", "\n", ""},
		{"Base64", "", "http://fixture.example.invalid:%d#JP", "\n", ""},
		{"Clash YAML", "proxies:\n", "  - {name: JP, type: http, server: fixture.example.invalid, port: %d}", "\n", ""},
		{"Clash JSON", `{"proxies":[`, `{"name":"JP","type":"http","server":"fixture.example.invalid","port":%d}`, ",", "]}"},
		{"出站列表", `{"outbounds":[`, `{"tag":"JP","type":"http","server":"fixture.example.invalid","server_port":%d}`, ",", "]}"},
		{"JSON 数组", "[", `{"tag":"JP","type":"http","server":"fixture.example.invalid","server_port":%d}`, ",", "]"},
	} {
		t.Run(format.name, func(t *testing.T) {
			// 同名不同端口均保留。首尾重复不占名额，达到上限后还要识别真正超额的有效项。
			entries := []string{fmt.Sprintf(format.entry, 10000)}
			for i := range limit {
				entries = append(entries, fmt.Sprintf(format.entry, 10000+i))
			}
			entries = append(entries, entries[0])
			parse := func() ParseResult {
				body := format.prefix + strings.Join(entries, format.sep) + format.suffix
				if format.name == "Base64" {
					body = base64.StdEncoding.EncodeToString([]byte(body))
				}
				return ParseSubscription(body)
			}
			res := parse()
			if len(res.Nodes) != limit || res.Nodes[limit-1].Port != 10000+limit-1 {
				t.Errorf("600 个唯一节点夹有重复项，实际保留 %d 个", len(res.Nodes))
			}
			entries = append(entries, fmt.Sprintf(format.entry, 10000+limit))
			over := parse()
			if len(over.Nodes) != 0 || !strings.Contains(BuildEmptySubscriptionDiagnostic(over, false), "600") {
				t.Errorf("601 个唯一节点应拒绝整份订阅并提示上限，实际返回 %d 个节点", len(over.Nodes))
			}
		})
	}
}

func TestSubscriptionLimitKeepsFirstIdentityAndSkipCounts(t *testing.T) {
	const first = "https://fixture.example.invalid:8100?sni=first.example.invalid#US\n"
	const duplicate = "https://FIXTURE.example.invalid:8100?sni=next.example.invalid#US\n"
	var text strings.Builder
	text.WriteString(first)
	for i := 1; i < MaxNodesPerSubscription; i++ {
		fmt.Fprintf(&text, "https://fixture.example.invalid:8100#US-%d\n", i)
	}
	text.WriteString(duplicate + "# 注释\n\nunsupported://fixture.example.invalid:8100\n")
	result := ParseSubscription(text.String())
	if len(result.Nodes) != 600 || result.Nodes[0].Config.SNI != "first.example.invalid" || result.SkippedUnsupported != 1 || result.TotalCandidates != 602 {
		t.Fatalf("同名同端点保持首项，异名分别保留，尾部无效项仍计数。节点 %d，跳过 %d，候选 %d", len(result.Nodes), result.SkippedUnsupported, result.TotalCandidates)
	}
}
