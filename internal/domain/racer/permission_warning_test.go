package racer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func capturePermissionWarnings(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	logger, output, flags := slog.Default(), log.Writer(), log.Flags()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(logger)
		log.SetOutput(output)
		log.SetFlags(flags)
	})
	return &buf
}

func startPermissionCheck(t *testing.T, s *Service, id string) *continuousRun {
	t.Helper()
	c := &continuousRun{svc: s, ctx: t.Context(), permissionDue: make(map[string]time.Time), permissionReady: make(chan struct{}, 1)}
	c.refreshPermissions([]string{id}, time.Hour)
	return c
}

func TestR49PermissionWarningRedactionAndHourlyLimit(t *testing.T) {
	buf := capturePermissionWarnings(t)
	now := time.Date(2026, 12, 16, 10, 48, 0, 0, time.UTC)
	s := &Service{nowFunc: func() time.Time { return now }}
	check := func(id string, err error, wantReason string) {
		t.Helper()
		s.SetPermissionRefresh(func(context.Context, string) error { return err })
		c := startPermissionCheck(t, s, id)
		c.wg.Wait()
		if (len(c.permissionReady) == 1) != (err == nil) {
			t.Fatal("只有成功的权限补查才能唤醒派发")
		}
		defer buf.Reset()
		if wantReason == "" {
			if buf.Len() != 0 {
				t.Errorf("意外日志 %s", buf)
			}
			return
		}
		if buf.Len() == 0 {
			t.Errorf("缺少账号 %s 的补查警告，预期原因 %s", id, wantReason)
			return
		}
		var ev map[string]string
		if err := json.Unmarshal(buf.Bytes(), &ev); err != nil {
			t.Fatalf("预期一条结构化警告 %v", err)
		}
		delete(ev, "time")
		if len(ev) != 4 || ev["level"] != "WARN" || ev["msg"] != "抢卡权限补查失败" || ev["account_id"] != id || ev["reason"] != wantReason {
			t.Errorf("补查警告应只附账号 ID 和脱敏原因，实际 %v", ev)
		}
	}

	const raw = "Bearer fake-credential user@example.invalid https://guest:secret@proxy.invalid/node-01"
	check("acc-a", fmt.Errorf("%s: %w", raw, colab.ErrAuth), "授权失败")
	check("acc-a", nil, "")
	check("acc-b", colab.ErrAuth, "授权失败")
	check("acc-a", &colab.APIError{Err: colab.ErrRateLimit, Message: raw}, "请求受限")
	check("acc-a", &colab.APIError{StatusCode: 503, Message: raw}, "上游接口异常")
	check("acc-a", fmt.Errorf("%s: %w", raw, context.DeadlineExceeded), "请求超时")
	check("acc-a", errors.New(raw), "其他错误")
	check("acc-a", errors.New("另一段不可信错误原文"), "")
	now = now.Add(time.Hour - time.Second)
	check("acc-a", colab.ErrAuth, "")
	now = now.Add(time.Second)
	check("acc-a", colab.ErrAuth, "授权失败")
}

func TestR49PermissionWarningCacheBound(t *testing.T) {
	now := time.Now()
	s := &Service{nowFunc: func() time.Time { return now }}
	for i := range maxPermissionWarnings {
		if !s.allowPermissionWarning(fmt.Sprintf("acc-%d", i), "授权失败") {
			t.Fatalf("未满时不应抑制账号 %d", i)
		}
	}
	if s.allowPermissionWarning("acc-new", "授权失败") || s.allowPermissionWarning("acc-0", "授权失败") {
		t.Fatal("限频表满时不应突破上限或驱逐未过期记录")
	}
	now = now.Add(time.Hour)
	if !s.allowPermissionWarning("acc-new", "授权失败") || len(s.permissionWarnings) != 1 {
		t.Fatal("限频表应回收已过期的记录并接纳新账号")
	}
}

func TestR49PermissionWarningConcurrentTasks(t *testing.T) {
	buf := capturePermissionWarnings(t)
	s := &Service{}
	gate := make(chan struct{})
	s.SetPermissionRefresh(func(context.Context, string) error {
		<-gate
		return colab.ErrRateLimit
	})
	var runs [20]*continuousRun
	for i := range runs {
		runs[i] = startPermissionCheck(t, s, "acc-concurrent")
	}
	close(gate)
	for _, c := range runs {
		c.wg.Wait()
	}
	if n := bytes.Count(buf.Bytes(), []byte("\n")); n != 1 {
		t.Fatalf("并发任务对相同账号、相同原因应只警告一次，实际 %d 次", n)
	}
}

func TestR49PermissionWarningSkipStoppedTask(t *testing.T) {
	buf := capturePermissionWarnings(t)
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	s := &Service{}
	s.SetPermissionRefresh(func(ctx context.Context, id string) error {
		stop()
		<-ctx.Done()
		return errors.New("命令已停止")
	})
	c := &continuousRun{svc: s, ctx: ctx, permissionDue: make(map[string]time.Time)}
	c.refreshPermissions([]string{"acc-stop"}, time.Hour)
	c.wg.Wait()
	if buf.Len() != 0 {
		t.Fatalf("停止任务不应告警 %s", buf)
	}
}
