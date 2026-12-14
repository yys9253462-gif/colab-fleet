package app

import (
	"context"
	"github.com/coder/websocket"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestR33RevokeAfterCommit(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	events, stop := a.Bus.Subscribe(t.Context(), bus.TopicClusterControl)
	defer stop()
	logout := func(v string) {
		r := httptest.NewRequest(http.MethodPost, "/api/auth/logout", nil)
		r.Header.Set("Authorization", "Bearer "+v)
		w := httptest.NewRecorder()
		a.Router.ServeHTTP(w, r)
		if w.Code != 200 {
			t.Fatalf("退出返回%d", w.Code)
		}
	}
	logout("unrecognized-fixture")
	select {
	case <-events:
		t.Error("未知会话不应广播注销")
	case <-time.After(50 * time.Millisecond):
	}
	held, err := a.Store.SQL.Begin()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		a.Router.ServeHTTP(w, httptest.NewRequest(http.MethodDelete, "/api/auth/sessions/123456789abc", nil))
		done <- w.Code
	}()
	select {
	case status := <-done:
		if status != 401 {
			t.Error("需要登录")
		}
	case <-time.After(300 * time.Millisecond):
		t.Error("未登录的吊销请求等待写连接")
	}
	held.Rollback()
	v, _, err := a.Auth.SetupAdmin(t.Context(), "synthetic-test-only-9837")
	if err != nil {
		t.Fatal(err)
	}
	logout(v)
	select {
	case e := <-events:
		msg, err := bus.ParseClusterControl(e.Payload)
		if err != nil || msg.Action != controlDisconnectSessionStream || msg.Target != core.HashToken(v) {
			t.Error("事件目标不正确")
		}
	case <-time.After(time.Second):
		t.Fatal("缺少提交后回执")
	}
	logout(v)
	select {
	case <-events:
		t.Error("注销重复广播")
	case <-time.After(50 * time.Millisecond):
	}
}
func TestR33TerminalDisconnect(t *testing.T) {
	a := newTestApp(t, core.RoleAll, core.ModeSimulation)
	raw, _, e := a.Auth.SetupAdmin(t.Context(), "synthetic-test-only-9837")
	if e != nil {
		t.Fatal(e)
	}
	_, e = a.Store.SQL.Exec("INSERT INTO pool_nodes(id,name,gpu_type,status,mode,last_heartbeat_at,created_at,updated_at) VALUES ('demo','模拟','T4','running','simulation','','','')")
	if e != nil {
		t.Fatal(e)
	}
	h := httptest.NewServer(a.Router)
	defer h.Close()
	c, _, e := websocket.Dial(t.Context(), "ws"+strings.TrimPrefix(h.URL, "http")+"/api/workbench/ws/demo", &websocket.DialOptions{HTTPHeader: http.Header{"Authorization": {"Bearer " + raw}}})
	if e != nil {
		t.Fatal(e)
	}
	defer c.CloseNow()
	if e = a.Auth.Logout(t.Context(), raw); e != nil {
		t.Fatal(e)
	}
	check, stop := context.WithTimeout(t.Context(), time.Second)
	defer stop()
	sawError := false
	for {
		_, frame, err := c.Read(check)
		if err == nil && strings.Contains(string(frame), "会话已失效") {
			sawError = true
		}
		if err != nil {
			if !sawError || websocket.CloseStatus(err) != websocket.StatusPolicyViolation {
				t.Errorf("注销未发送会话失效提示及 1008 关闭码: %v", err)
			}
			if check.Err() != nil {
				t.Error("注销后空闲工作台未及时断开")
			}
			break
		}
	}
}
