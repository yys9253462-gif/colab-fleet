package gateway

import (
	"strings"
	"testing"
)

// TestS55M1806AnthropicStreamTailDrainNoDropAtHighWatermark 验证 S55-P2-45（M18-06）：
// 克劳德流式结束排空思考/正文标签扫描器的未闭合字面文本时，
// 必须先闭合工具块并刷出暂存队列再直接 emitText 输出扫描残余，彻底绕开 1 MiB / 1024 段队列上限避免高水位静默丢字，
// 同时保持事件顺序严格正确且无开放工具时不拆碎已打开的文本块。
func TestS55M1806AnthropicStreamTailDrainNoDropAtHighWatermark(t *testing.T) {
	t.Run("字节高水位接近1MiB时流尾排空不丢未闭合标签文本且先闭工具再吐正文", func(t *testing.T) {
		var q anthropicPendingTextQueue
		base := strings.Repeat("a", maxAnthropicPendingTextBytes-8)
		if !q.queue("text", base) {
			t.Fatal("前置填充近 1 MiB 队列不应失败")
		}
		var events []string
		var emittedThink, emittedText strings.Builder

		flushAnthropicStreamTail(
			func() {
				events = append(events, "close_tools")
			},
			func() {
				events = append(events, "close_single")
			},
			&q,
			func(kind, val string) {
				if val == "" {
					return
				}
				events = append(events, "emit:"+kind)
				if kind == "thinking" {
					emittedThink.WriteString(val)
				} else {
					emittedText.WriteString(val)
				}
			},
			"<tool_call>未闭合思考尾巴",
			"<tool_call>未闭合正文尾巴",
		)

		if emittedThink.String() != "<tool_call>未闭合思考尾巴" {
			t.Fatalf("高水位下流尾未闭合思考文本被静默丢弃：got=%q", emittedThink.String())
		}
		wantText := base + "<tool_call>未闭合正文尾巴"
		if emittedText.String() != wantText {
			t.Fatalf("高水位下流尾未闭合正文文本被静默丢弃：gotLen=%d wantLen=%d tail=%q", emittedText.Len(), len(wantText), emittedText.String()[max(0, emittedText.Len()-40):])
		}
		if len(events) == 0 || events[0] != "close_tools" {
			t.Fatalf("有未闭合工具时必须先闭合工具块再吐出队列与残余文本：events=%v", events)
		}
	})

	t.Run("分段数满1024段时流尾排空同样不丢字", func(t *testing.T) {
		var q anthropicPendingTextQueue
		for i := 0; i < maxAnthropicPendingTextChunks; i++ {
			kind := "text"
			if i%2 == 1 {
				kind = "thinking"
			}
			if !q.queue(kind, "x") {
				t.Fatalf("第 %d 段填充队列不应失败", i)
			}
		}
		var gotTail strings.Builder
		flushAnthropicStreamTail(
			func() {},
			func() {},
			&q,
			func(kind, val string) {
				if kind == "text" {
					gotTail.WriteString(val)
				}
			},
			"",
			"<tool_call>第1025段不能丢",
		)
		if !strings.HasSuffix(gotTail.String(), "<tool_call>第1025段不能丢") {
			t.Fatalf("满 1024 段时流尾未闭合正文被静默丢弃：tail=%q", gotTail.String()[max(0, gotTail.Len()-40):])
		}
	})

	t.Run("端到端同帧工具后接未闭合标签与无工具续写文本块均不丢字不拆块", func(t *testing.T) {
		toolsJSON := `[{"name":"read_file","input_schema":{"type":"object","properties":{"path":{"type":"string"}}}}]`
		gotWithTool := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"content":"<tool_call>{\"name\":\"read_file\",\"arguments\":{\"path\":\"a.txt\"}}</tool_call><tool_call>未闭合尾字"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if len(gotWithTool.blocks) != 2 ||
			gotWithTool.blocks[0].kind != "tool_use" || gotWithTool.blocks[0].name != "read_file" ||
			gotWithTool.blocks[1].kind != "text" || gotWithTool.blocks[1].text.String() != "<tool_call>未闭合尾字" {
			t.Fatalf("工具后接未闭合标签顺序或内容异常：blocks=%+v", gotWithTool.blocks)
		}

		gotSingleText := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"content":"前段说明 "}}]}`,
			`{"choices":[{"delta":{"content":"<tool_call>未闭合示例"}}]}`,
			`{"choices":[{"delta":{},"finish_reason":"stop"}]}`,
		})
		if len(gotSingleText.blocks) != 1 || gotSingleText.blocks[0].kind != "text" ||
			gotSingleText.blocks[0].text.String() != "前段说明 <tool_call>未闭合示例" {
			t.Fatalf("无工具场景流尾排空不得拆碎已有文本块：blocks=%+v", gotSingleText.blocks)
		}
	})
}
