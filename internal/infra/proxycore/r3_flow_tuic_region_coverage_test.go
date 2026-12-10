// 本文件攻克第 3 轮 proxycore 的 parseFlowSequence、toMapSlice、sanitizeTUIC* 与 RegionMetaByCode 零覆盖路径。
package proxycore

import "testing"

func TestR3FlowSequenceToMapSliceTUICAndRegionMetaCoverage(t *testing.T) {
	// 1. 覆盖 parseFlowSequence 合法、空数组、嵌套映射与非法格式分支。
	if items, ok := parseFlowSequence(`[1, "hello", {a: true}, ]`); !ok || len(items) != 3 {
		t.Fatalf("parseFlowSequence 混合数组解析失败: ok=%v items=%#v", ok, items)
	}
	if items, ok := parseFlowSequence(` [ ] `); !ok || len(items) != 0 {
		t.Fatalf("parseFlowSequence 空数组解析失败: ok=%v items=%#v", ok, items)
	}
	if _, ok := parseFlowSequence(`not-a-seq`); ok {
		t.Fatal("parseFlowSequence 非方括号输入应返回 false")
	}

	// 2. 覆盖 toMapSlice 过滤非映射元素。
	maps := toMapSlice([]any{
		map[string]any{"name": "node-1"},
		"ignored-string",
		42,
		map[string]any{"name": "node-2"},
	})
	if len(maps) != 2 || maps[0]["name"] != "node-1" || maps[1]["name"] != "node-2" {
		t.Fatalf("toMapSlice 过滤结果异常: %#v", maps)
	}

	// 3. 覆盖 sanitizeTUICCC 与 sanitizeTUICUDPMode 合法值与回退默认值。
	if got := sanitizeTUICCC("CUBIC"); got != "cubic" {
		t.Fatalf("sanitizeTUICCC(CUBIC) 预期 cubic 实际 %q", got)
	}
	if got := sanitizeTUICCC(" new_reno "); got != "new_reno" {
		t.Fatalf("sanitizeTUICCC(new_reno) 预期 new_reno 实际 %q", got)
	}
	if got := sanitizeTUICCC("unknown-cc"); got != "bbr" {
		t.Fatalf("sanitizeTUICCC 未知值应回退 bbr 实际 %q", got)
	}
	if got := sanitizeTUICUDPMode("QUIC"); got != "quic" {
		t.Fatalf("sanitizeTUICUDPMode(QUIC) 预期 quic 实际 %q", got)
	}
	if got := sanitizeTUICUDPMode("native"); got != "native" {
		t.Fatalf("sanitizeTUICUDPMode(native) 预期 native 实际 %q", got)
	}
	if got := sanitizeTUICUDPMode("invalid-mode"); got != "native" {
		t.Fatalf("sanitizeTUICUDPMode 未知值应回退 native 实际 %q", got)
	}

	// 4. 覆盖 RegionMetaByCode 命中已知国家与回退未知地区。
	us := RegionMetaByCode(" us ")
	if us.Code != "US" || us.Label == "" {
		t.Fatalf("RegionMetaByCode(us) 异常: %+v", us)
	}
	unk := RegionMetaByCode("ZZ-UNKNOWN")
	if unk.Code != "UN" {
		t.Fatalf("RegionMetaByCode 未知代码应回退 UN 实际 %+v", unk)
	}
}
