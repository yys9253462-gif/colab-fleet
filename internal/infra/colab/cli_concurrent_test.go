package colab

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// 只在临时账号目录内运行，使用文件屏障控制每个 new 退出的顺序。
func runParallelCLIFixture(dir, path, name, accel string) int {
	if os.Getenv("COLAB_CLI_ASSIGN_RETRIES") != "0" || os.Getenv("COLAB_CLI_RETRY_BACKOFF") != "0" {
		return 2
	}
	if err := os.WriteFile(filepath.Join(dir, name+".started"), nil, 0600); err != nil {
		return 2
	}
	if name == "parallel-deadline" {
		time.Sleep(8 * time.Second)
		return 2
	}
	if strings.HasPrefix(name, "parallel-wait-") {
		end := time.Now().Add(10 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(dir, name+".continue")); err == nil {
				break
			}
			if time.Now().After(end) {
				return 2
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	if strings.HasSuffix(name, "proxy") {
		return runProfileCLIProxyNewFixture(path, name, accel)
	}
	ep := "endpoint-" + name
	switch name {
	case "parallel-reused":
		ep = "existing-endpoint"
	case "parallel-foreign":
		name = "sibling"
	case "parallel-unattributed":
		name = "?"
	}
	// 模拟已写入官方本地存储但云上清单尚未可见的成功响应。
	if name == "parallel-wait-direct" || name == "parallel-reused" {
		body := "{\"" + name + "\":{\"name\":\"" + name + "\",\"endpoint\":\"" + ep + "\",\"accelerator\":\"" + accel + "\"}}"
		if err := os.WriteFile(filepath.Join(dir, "sessions.json"), []byte(body), 0600); err != nil {
			return 2
		}
		return 0
	}
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return 2
	}
	defer f.Close()
	_, err = io.WriteString(f, "["+name+"] "+ep+" | Hardware: "+accel+" | Shape: STANDARD | Variant: GPU\n")
	if err != nil {
		return 2
	}
	return 0
}

func TestConcurrentCLINewCollectsLateReceipts(t *testing.T) {
	p := fixtureCLIProfile(t)
	ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
	defer cancel()
	type result struct {
		s       *CLIListedSession
		err     error
		receipt AllocationReceipt
	}
	names := []string{"parallel-wait-direct", "parallel-wait-1-proxy", "parallel-wait-2-proxy"}
	done := make([]chan result, len(names))
	opens := make([]chan bool, len(names))
	for i, name := range names {
		done[i] = make(chan result, 1)
		opens[i] = make(chan bool, 1)
		var dial DialContextFunc
		if i > 0 {
			dial = func(_ context.Context, _, addr string) (net.Conn, error) {
				if addr != "colab.research.google.com:443" {
					return nil, errors.New("测试拨号地址错误")
				}
				conn, echo := net.Pipe()
				go func() {
					defer echo.Close()
					line, _ := bufio.NewReader(echo).ReadString('\n')
					opens[i] <- line == "PING\n"
					_, _ = io.WriteString(echo, "PONG\n")
				}()
				return conn, nil
			}
		}
		go func() {
			var r result
			r.s, r.err = p.AllocateConcurrentWithReceipt(ctx, name, "G4", false, dial, &r.receipt)
			done[i] <- r
		}()
	}
	for _, name := range names {
		end := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(filepath.Join(p.home, name+".started")); err == nil {
				break
			}
			if time.Now().After(end) {
				t.Fatal("各路 new 未同时到达屏障", name)
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	cancel()
	if s, err := p.AllocateConcurrentWithReceipt(ctx, "parallel-cancelled", "T4", false, nil, nil); s != nil || !errors.Is(err, context.Canceled) {
		t.Fatal("取消后仍发出申请", err)
	}
	scan, stop := context.WithTimeout(t.Context(), 100*time.Millisecond)
	_, err := p.Sessions(scan)
	stop()
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("申请仍在进行时清单提前执行，可能剪除别名：%v", err)
	}
	release := func(i int) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(p.home, names[i]+".continue"), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	collect := func(i int) {
		t.Helper()
		select {
		case r := <-done[i]:
			if r.err != nil || r.s == nil || r.s.Name != names[i] || r.s.Endpoint != "endpoint-"+names[i] || !r.receipt.Started {
				t.Errorf("迟到回执未归属到本次会话 %s：%v %v", names[i], r.s, r.err)
			}
		case <-time.After(6 * time.Second):
			t.Fatal("本次结果未及时返回", names[i])
		}
	}
	// 首个本地回执不应等待其余请求完成。
	release(0)
	collect(0)
	release(1)
	release(2)
	collect(1)
	collect(2)
	for _, ch := range opens[1:] {
		select {
		case ok := <-ch:
			if !ok {
				t.Error("代理桥读写异常")
			}
		default:
			t.Error("独立代理未被调用")
		}
	}
}

func TestConcurrentCLIRejectsPriorAndForeign(t *testing.T) {
	for _, name := range []string{"parallel-reused", "parallel-existing", "parallel-foreign"} {
		t.Run(name, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			writeCLIState(t, p, "sessions", "[parallel-existing] existing-endpoint | Hardware: G4 | Shape: STANDARD | Variant: GPU\n")
			var rec AllocationReceipt
			dial := func(context.Context, string, string) (net.Conn, error) {
				return nil, errors.New("测试替身不应联网")
			}
			s, err := p.AllocateConcurrentWithReceipt(t.Context(), name, "G4", false, dial, &rec)
			if s != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
				t.Fatalf("不能接管已有卡或其他路回执：%v %v", s, err)
			}
			if rec.Started == (name == "parallel-existing") {
				t.Fatal("未正确区分预检与已发出的申请")
			}
		})
	}
}

func TestConcurrentCLISnapshotSurvivesLocalPruning(t *testing.T) {
	p := fixtureCLIProfile(t)
	if err := os.WriteFile(filepath.Join(p.home, "sessions.json"), []byte(`{"elsewhere":{"name":"elsewhere","endpoint":"existing-endpoint","accelerator":"G4"}}`), 0600); err != nil {
		t.Fatal(err)
	}
	s, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-reused", "G4", false, nil, nil)
	if s != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) {
		t.Fatalf("不应接管云清单漏报的旧端点：%v %v", s, err)
	}
}

func TestConcurrentCLINewHonorsDeadline(t *testing.T) {
	p := fixtureCLIProfile(t)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	var rec AllocationReceipt
	start := time.Now()
	s, err := p.AllocateConcurrentWithReceipt(ctx, "parallel-deadline", "G4", false, nil, &rec)
	if s != nil || !rec.Started || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || time.Since(start) > 7*time.Second {
		t.Fatalf("超过原截止时间或丢失待核对标记：%v %v %+v", s, err, rec)
	}
}

func TestConcurrentCLISignalsNewUnattributedEndpoint(t *testing.T) {
	p := fixtureCLIProfile(t)
	s, err := p.AllocateConcurrentWithReceipt(t.Context(), "parallel-unattributed", "T4", false, nil, nil)
	if s != nil || !errors.Is(err, ErrRuntimeCleanupUnconfirmed) || !strings.Contains(err.Error(), "无法归属") {
		t.Fatalf("未明确提示新增无归属实例：%v", err)
	}
}

func TestConcurrentCancelledCLIHasReceiptGraceLimit(t *testing.T) {
	p := fixtureCLIProfile(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const name = "parallel-wait-direct"
	done := make(chan error, 1)
	go func() {
		got, err := p.AllocateConcurrentWithReceipt(ctx, name, "G4", false, nil, nil)
		if err == nil && (got == nil || got.Name != name || got.Endpoint != "endpoint-"+name) {
			err = errors.New("丢失已发出的申请回执")
		}
		done <- err
	}()
	awaitSignal(t, func() bool { _, err := os.Stat(filepath.Join(p.home, name+".started")); return err == nil })
	cancel()
	// 在原五秒窗口之后才返回本次会话，必须交给上层按名释放。
	time.Sleep(5500 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(p.home, name+".continue"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatal("首胜取消后未收齐已发申请的迟到回执", err)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("未在回执到达后正常结束")
	}
}

func TestConcurrentCLIPreservesRejectionAndReconcilesGateway(t *testing.T) {
	for _, dial := range []DialContextFunc{nil, func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("测试替身无需联网")
	}} {
		p := fixtureCLIProfile(t)
		var rec AllocationReceipt
		s, err := p.AllocateConcurrentWithReceipt(t.Context(), "capacity081", "G4", false, dial, &rec)
		if s != nil || !errors.Is(err, ErrNoCapacity) || rec.HTTPStatus != 503 || !rec.Started {
			t.Fatalf("明确拒绝回执异常：%v %v %+v", s, err, rec)
		}
		rec = AllocationReceipt{}
		s, err = p.AllocateConcurrentWithReceipt(t.Context(), "gateway-504-owned", "G4", false, dial, &rec)
		if err != nil || s == nil || s.Name != "gateway-504-owned" || rec.HTTPStatus != 504 || !rec.Started {
			t.Fatalf("超时后未核实归属：%v %v %+v", s, err, rec)
		}
	}
}
