package workbench

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
)

// P1-35：交互终端执行器超时时下发 error 帧，而不是伪造退出码的 output 帧。
func TestS53WSTerminalExecTimeoutSendsErrorFrame(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	exec := NodeExecutorFunc(func(context.Context, NodeTarget, string, string, time.Duration) (ExecOutput, error) {
		return ExecOutput{}, context.DeadlineExceeded
	})
	srv, _ := newV27WSTerminalFixture(t, exec, nil)
	conn := dialV27WS(t, ctx, srv)
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"sleep 99"}`)); err != nil {
		t.Fatal(err)
	}
	var frame wsServerFrame
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if json.Unmarshal(raw, &frame) != nil || frame.Type == "pong" {
			continue
		}
		break
	}
	if frame.Type != "error" || !strings.Contains(frame.Message, "未确认远端退出码") {
		t.Fatalf("执行器超时应返回 error 帧，实际 %+v", frame)
	}
}
