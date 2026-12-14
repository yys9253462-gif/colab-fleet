// 本文件对 v2.2.27 远端工作台交互式终端三项 P1-08 缺陷执行真实行为回归验证：
// 1. 收到 cancel 取消当前命令时同步清空 pending 队列，绝不自动误执行已排队的后续命令；
// 2. 执行期过滤空帧、心跳回包、窗口尺寸调整等辅助控制帧，绝不计入 8 帧排队上限误杀长命令；
// 3. 恢复会话复核对数据库瞬时繁忙的宽容逻辑，明确吊销/过期立即以 1008 断开并等待后台协程收尾。
package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

type v27TerminalExecStub struct {
	mu       sync.Mutex
	executed []string

	slowStarted  chan struct{}
	slowRelease  chan struct{}
	slowFinished atomic.Bool
	startOnce    sync.Once
}

func newV27TerminalExecStub() *v27TerminalExecStub {
	return &v27TerminalExecStub{
		slowStarted: make(chan struct{}),
		slowRelease: make(chan struct{}),
	}
}

func (s *v27TerminalExecStub) Exec(ctx context.Context, _ NodeTarget, _, code string, _ time.Duration) (ExecOutput, error) {
	s.mu.Lock()
	s.executed = append(s.executed, code)
	s.mu.Unlock()
	if strings.Contains(code, "slow_task") {
		s.startOnce.Do(func() { close(s.slowStarted) })
		select {
		case <-ctx.Done():
			// 模拟远端进程收到终止信号后短暂清理再返回，验证 serveTerminalLoop 等待其收尾。
			time.Sleep(40 * time.Millisecond)
			s.slowFinished.Store(true)
			return ExecOutput{Stderr: "已终止", ExitCode: 137}, ctx.Err()
		case <-s.slowRelease:
			s.slowFinished.Store(true)
			return ExecOutput{Stdout: "SLOW_OK\n", ExitCode: 0}, nil
		}
	}
	return ExecOutput{Stdout: "RAN:" + strings.TrimSpace(code) + "\n", ExitCode: 0}, nil
}

func (s *v27TerminalExecStub) snapshotCommands() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.executed))
	copy(out, s.executed)
	return out
}

func newV27WSTerminalFixture(t *testing.T, exec NodeExecutor, verify func(context.Context) (bool, error)) (*httptest.Server, chan struct{}) {
	t.Helper()
	store, err := db.Open(t.Context(), filepath.Join(t.TempDir(), "v27_ws.db"), "")
	if err != nil {
		t.Fatalf("打开测试库失败: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	now := core.UTCNowISO()
	if _, err := store.SQL.Exec(
		`INSERT INTO pool_nodes (
			id, name, source_type, gpu_type, vram_total_gb, vram_used_gb,
			disk_total_gb, disk_used_gb, gpu_util_percent, cu_per_hour, status,
			mode, verified_stopped, last_heartbeat_at, created_at, updated_at
		) VALUES ('node-v27', '终端测试卡', 'ssh', 'T4-16GB', 16, 1, 100, 10, 5, 0, 'running', 'live', 0, ?, ?, ?)`,
		now, now, now,
	); err != nil {
		t.Fatalf("写入测试节点失败: %v", err)
	}
	svc := NewService(store, WithDefaultMode(core.ModeLive), WithExecutor(exec))
	loopDone := make(chan struct{})
	var closeOnce sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		defer closeOnce.Do(func() { close(loopDone) })
		serveTerminalLoop(r.Context(), conn, svc, NodeTarget{ID: "node-v27", Name: "终端测试卡", SourceType: "ssh", GPUType: "T4-16GB", Status: "running", Mode: "live"}, verify)
	}))
	t.Cleanup(srv.Close)
	return srv, loopDone
}

func dialV27WS(t *testing.T, ctx context.Context, srv *httptest.Server) *websocket.Conn {
	t.Helper()
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http"), nil)
	if err != nil {
		t.Fatalf("连接测试终端失败: %v", err)
	}
	t.Cleanup(func() { _ = conn.CloseNow() })
	// 消费欢迎系统帧。
	_, welcome, err := conn.Read(ctx)
	if err != nil || !strings.Contains(string(welcome), `"type":"system"`) {
		t.Fatalf("未收到终端欢迎帧: %q err=%v", string(welcome), err)
	}
	return conn
}

func TestV27WSTerminalCancelClearsPendingQueue(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	stub := newV27TerminalExecStub()
	srv, _ := newV27WSTerminalFixture(t, stub, nil)
	conn := dialV27WS(t, ctx, srv)

	// 1. 先发送耗时命令并确认已进入执行期。
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"slow_task"}`)); err != nil {
		t.Fatalf("发送慢命令失败: %v", err)
	}
	select {
	case <-stub.slowStarted:
	case <-ctx.Done():
		t.Fatal("慢命令未及时进入执行器")
	}

	// 2. 在慢命令执行期间排入 2 条危险后续命令，随后立即取消当前任务流。
	for _, queued := range []string{
		`{"type":"exec","command":"echo danger_queued_1"}`,
		`{"type":"exec","command":"echo danger_queued_2"}`,
	} {
		if err := conn.Write(ctx, websocket.MessageText, []byte(queued)); err != nil {
			t.Fatalf("发送排队命令失败: %v", err)
		}
	}
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"cancel"}`)); err != nil {
		t.Fatalf("发送取消帧失败: %v", err)
	}

	// 3. 收到取消提示帧。
	var cancelFrame wsServerFrame
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("等待取消回执失败: %v", err)
		}
		if err := json.Unmarshal(raw, &cancelFrame); err != nil {
			t.Fatalf("解析取消回执失败: %v", err)
		}
		if cancelFrame.Type == "pong" {
			continue
		}
		break
	}
	if cancelFrame.Type != "error" || !strings.Contains(cancelFrame.Message, "取消") {
		t.Fatalf("取消命令应返回取消错误帧，实际 %+v", cancelFrame)
	}

	// 4. 取消后再发送一条安全命令，确保终端仍可用且只执行这条新命令（绝不执行已清空的 danger_queued_*）。
	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"echo safe_after_cancel"}`)); err != nil {
		t.Fatalf("发送后续安全命令失败: %v", err)
	}
	var nextFrame wsServerFrame
	for {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("等待后续命令输出失败: %v", err)
		}
		if err := json.Unmarshal(raw, &nextFrame); err != nil {
			t.Fatalf("解析输出帧失败: %v", err)
		}
		if nextFrame.Type == "pong" {
			continue
		}
		break
	}
	if nextFrame.Type != "output" || !strings.Contains(nextFrame.Stdout, "safe_after_cancel") {
		t.Fatalf("取消后的下一条输出应为 safe_after_cancel，实际 %+v", nextFrame)
	}
	for _, ran := range stub.snapshotCommands() {
		if strings.Contains(ran, "danger_queued_") {
			t.Fatalf("收到 cancel 后未清空 pending 队列，误执行了排队命令: %q", ran)
		}
	}
}

func TestV27WSTerminalFiltersControlAndEmptyFramesDuringExec(t *testing.T) {
	stub := newV27TerminalExecStub()
	srv, _ := newV27WSTerminalFixture(t, stub, nil)
	stub2 := newV27TerminalExecStub()
	srv2, loopDone2 := newV27WSTerminalFixture(t, stub2, nil)
	// 两个临时库都初始化后再计时，两个连接继续共用五秒时限。
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	conn := dialV27WS(t, ctx, srv)

	if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"slow_task"}`)); err != nil {
		t.Fatalf("发送慢命令失败: %v", err)
	}
	select {
	case <-stub.slowStarted:
	case <-ctx.Done():
		t.Fatal("慢命令未启动")
	}

	// 执行期连续发送 14 条辅助控制帧与空帧（远超 8 帧命令队列上限），绝不能误杀运行中命令。
	noiseFrames := []string{
		`{"type":"resize","cols":120,"rows":40}`,
		`{"type":"resize","cols":140,"rows":45,"data":"140x45"}`,
		``,
		`   `,
		`{"type":"exec","command":"   "}`,
		`{"type":"heartbeat"}`,
		`{"type":"pong"}`,
		`{"type":"keepalive","data":"ok"}`,
		`{"type":"noop"}`,
		`{"type":"ack"}`,
		`{"type":"resize","cols":160,"rows":50}`,
		`{"type":"exec","data":"  "}`,
		`{"type":"resize","cols":100,"rows":30}`,
		`{"type":"ping"}`,
	}
	for _, f := range noiseFrames {
		if err := conn.Write(ctx, websocket.MessageText, []byte(f)); err != nil {
			t.Fatalf("发送辅助/空帧 %q 失败: %v", f, err)
		}
	}

	// 先等待最后一条 ping 收到服务端回发的 pong，确证前面全部 13 条辅助/空帧均已被执行期循环消费过滤且未触发误杀。
	_, pongRaw, err := conn.Read(ctx)
	if err != nil {
		t.Fatalf("辅助控制帧导致终端异常断开: %v", err)
	}
	var pongFrame wsServerFrame
	if err := json.Unmarshal(pongRaw, &pongFrame); err != nil {
		t.Fatalf("解析 pong 帧失败: %v", err)
	}
	if pongFrame.Type != "pong" {
		t.Fatalf("期望执行期收到 ping 对应的 pong 帧，实际 %+v", pongFrame)
	}

	// 放行慢命令，验证运行中命令完整返回结果且未断连。
	close(stub.slowRelease)
	gotOutput := false
	for !gotOutput {
		_, raw, err := conn.Read(ctx)
		if err != nil {
			t.Fatalf("辅助控制帧导致终端异常断开: %v", err)
		}
		var frame wsServerFrame
		if err := json.Unmarshal(raw, &frame); err != nil {
			t.Fatalf("解析响应帧失败: %v", err)
		}
		switch frame.Type {
		case "pong":
		case "output":
			gotOutput = true
			if !strings.Contains(frame.Stdout, "SLOW_OK") {
				t.Fatalf("慢命令输出异常: %+v", frame)
			}
		case "error":
			t.Fatalf("辅助控制帧不应触发错误或强杀命令: %+v", frame)
		}
	}

	// 反向验证：9 条真正有效的排队命令仍会触发 8 帧上限保护断开。
	conn2 := dialV27WS(t, ctx, srv2)
	if err := conn2.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"slow_task"}`)); err != nil {
		t.Fatal(err)
	}
	<-stub2.slowStarted
	for i := range 9 {
		_ = conn2.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"echo cmd_`+string(rune('a'+i))+`"}`))
	}
	var overflowErr wsServerFrame
	for {
		_, raw, err := conn2.Read(ctx)
		if err != nil {
			t.Fatalf("期望先收到队列溢出错误帧，实际直接读错: %v", err)
		}
		_ = json.Unmarshal(raw, &overflowErr)
		if overflowErr.Type == "pong" {
			continue
		}
		break
	}
	if overflowErr.Type != "error" || !strings.Contains(overflowErr.Message, "等待命令过多") {
		t.Fatalf("超过 8 条有效命令应返回排队过多错误，实际 %+v", overflowErr)
	}
	if _, _, err := conn2.Read(ctx); websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
		t.Fatalf("队列溢出未按协议关闭: %v", err)
	}
	select {
	case <-loopDone2:
	case <-ctx.Done():
		t.Fatal("终端退出未收敛")
	}
	if !stub2.slowFinished.Load() {
		t.Fatal("队列溢出强退未等待后台执行协程收尾")
	}
}

func TestV27WSTerminalSessionTransientDBBusyToleranceAndRevokeDrain(t *testing.T) {
	origInterval := terminalExecHeartbeatInterval
	terminalExecHeartbeatInterval = 20 * time.Millisecond
	t.Cleanup(func() { terminalExecHeartbeatInterval = origInterval })

	t.Run("数据库瞬时繁忙宽容不中断长命令", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		var checks atomic.Int32
		verify := func(context.Context) (bool, error) {
			n := checks.Add(1)
			// 第 1 次为命令执行前检查，第 2~4 次模拟执行期心跳恰逢 SQLITE_BUSY（连续 3 次以内应宽容放行）。
			if n >= 2 && n <= 4 {
				return false, errors.New("database is locked (SQLITE_BUSY)")
			}
			return true, nil
		}
		stub := newV27TerminalExecStub()
		srv, _ := newV27WSTerminalFixture(t, stub, verify)
		conn := dialV27WS(t, ctx, srv)

		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"slow_task"}`)); err != nil {
			t.Fatal(err)
		}
		<-stub.slowStarted
		// 等待至少经历 4 次心跳复核（覆盖连续 3 次瞬时锁忙后恢复正常）。
		deadline := time.Now().Add(2 * time.Second)
		for checks.Load() < 5 && time.Now().Before(deadline) {
			time.Sleep(15 * time.Millisecond)
		}
		if checks.Load() < 5 {
			t.Fatalf("心跳会话复核次数不足，期望 >=5，实际 %d", checks.Load())
		}
		close(stub.slowRelease)

		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("瞬时数据库繁忙不应中断长命令连接: %v", err)
			}
			var f wsServerFrame
			_ = json.Unmarshal(raw, &f)
			if f.Type == "pong" {
				continue
			}
			if f.Type != "output" || !strings.Contains(f.Stdout, "SLOW_OK") {
				t.Fatalf("长命令期望正常完成，实际帧: %+v", f)
			}
			break
		}
	})

	t.Run("会话明确吊销立即强断1008并等待后台协程收尾", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		var revoked atomic.Bool
		verify := func(context.Context) (bool, error) {
			if revoked.Load() {
				return false, nil
			}
			return true, nil
		}
		stub := newV27TerminalExecStub()
		srv, loopDone := newV27WSTerminalFixture(t, stub, verify)
		conn := dialV27WS(t, ctx, srv)

		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"slow_task"}`)); err != nil {
			t.Fatal(err)
		}
		<-stub.slowStarted
		revoked.Store(true)

		var errFrame wsServerFrame
		for {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("期望先收到会话失效错误帧再断连，实际直接读错: %v", err)
			}
			_ = json.Unmarshal(raw, &errFrame)
			if errFrame.Type == "pong" {
				continue
			}
			break
		}
		if errFrame.Type != "error" || !strings.Contains(errFrame.Message, "失效") {
			t.Fatalf("会话吊销应推送明确失效错误帧，实际 %+v", errFrame)
		}
		_, _, closeErr := conn.Read(ctx)
		if status := websocket.CloseStatus(closeErr); status != websocket.StatusPolicyViolation {
			t.Fatalf("会话失效断开关闭码期望 StatusPolicyViolation(1008)，实际 %v (err=%v)", status, closeErr)
		}
		select {
		case <-loopDone:
		case <-ctx.Done():
			t.Fatal("会话失效后 serveTerminalLoop 未收敛退出")
		}
		if !stub.slowFinished.Load() {
			t.Fatal("会话失效强退时未等待后台 ExecCode 协程完成收尾")
		}
	})

	t.Run("数据库持续不可用超出宽容上限最终安全断开", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()

		var checks atomic.Int32
		verify := func(context.Context) (bool, error) {
			if checks.Add(1) == 1 {
				return true, nil
			}
			return false, errors.New("database is locked (SQLITE_BUSY)")
		}
		stub := newV27TerminalExecStub()
		srv, loopDone := newV27WSTerminalFixture(t, stub, verify)
		conn := dialV27WS(t, ctx, srv)

		if err := conn.Write(ctx, websocket.MessageText, []byte(`{"type":"exec","command":"slow_task"}`)); err != nil {
			t.Fatal(err)
		}
		<-stub.slowStarted

		gotErr := false
		for !gotErr {
			_, raw, err := conn.Read(ctx)
			if err != nil {
				t.Fatalf("连续超限报错前未收到错误帧: %v", err)
			}
			var f wsServerFrame
			_ = json.Unmarshal(raw, &f)
			if f.Type == "error" {
				gotErr = true
			}
		}
		_, _, closeErr := conn.Read(ctx)
		if status := websocket.CloseStatus(closeErr); status != websocket.StatusPolicyViolation {
			t.Fatalf("持续库错超限断开关闭码期望 StatusPolicyViolation(1008)，实际 %v (err=%v)", status, closeErr)
		}
		select {
		case <-loopDone:
		case <-ctx.Done():
			t.Fatal("持续库错超限后终端未退出")
		}
		if !stub.slowFinished.Load() {
			t.Fatal("持续库错超限强退未等待后台执行协程收尾")
		}
	})
}
