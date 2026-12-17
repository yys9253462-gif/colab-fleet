package workbench

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

type s54SlotBlockingExec struct {
	blockNode string
	entered   chan struct{}
	release   chan struct{}
	blocking  atomic.Bool
	execCalls atomic.Int32
}

func (e *s54SlotBlockingExec) Exec(_ context.Context, node NodeTarget, _, code string, _ time.Duration) (ExecOutput, error) {
	e.execCalls.Add(1)
	if node.ID == e.blockNode && e.release != nil && e.blocking.CompareAndSwap(false, true) {
		close(e.entered)
		<-e.release
	}
	if bytes.Contains([]byte(code), []byte("items")) {
		return ExecOutput{Stdout: `{"items":[],"truncated":false,"total_entries":0,"skipped_invalid":0}`}, nil
	}
	return ExecOutput{Stdout: "OK\n"}, nil
}

func (e *s54SlotBlockingExec) ExecPythonInput(_ context.Context, node NodeTarget, _ string, r io.Reader, _ time.Duration) (ExecOutput, error) {
	e.execCalls.Add(1)
	raw, _ := io.ReadAll(r)
	if node.ID == e.blockNode && e.release != nil && e.blocking.CompareAndSwap(false, true) {
		close(e.entered)
		<-e.release
	}
	b, _ := json.Marshal(map[string]any{
		"size":        len(raw),
		"etag":        contentSHA256Hex(raw),
		"modified_at": core.UTCNowISO(),
	})
	return ExecOutput{Stdout: string(b)}, nil
}

// TestS54S53P258RemoteFileOpsEnforceNodeExecSlot 验证 S53-P2-58：
// 五类远端文件接口均接入单节点并发执行槽位限制，占满时与 ExecCode 共享护栏并返回 429 ErrNodeExecBusy，且释放后无泄漏。
func TestS54S53P258RemoteFileOpsEnforceNodeExecSlot(t *testing.T) {
	execStub := &s54SlotBlockingExec{
		blockNode: "node-r45-a",
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	_, _, svc, router, token := newR45TestEnv(t, core.ModeLive, execStub, WithMaxConcurrentExecPerNode(1))
	ctx := t.Context()

	// 1. 先由一条在途 ExecCode 占满 node-r45-a 的单节点并发槽位。
	var wg sync.WaitGroup
	releaseOnce := sync.Once{}
	doRelease := func() {
		releaseOnce.Do(func() { close(execStub.release) })
	}
	t.Cleanup(func() {
		doRelease()
		wg.Wait()
	})
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = svc.ExecCode(ctx, "node-r45-a", ExecRequest{Language: "bash", Code: "sleep 1"})
	}()
	<-execStub.entered
	callsBefore := execStub.execCalls.Load()

	// 2. 五类服务层文件接口全部应立即命中 ErrNodeExecBusy，且不进入底层执行器。
	if _, err := svc.ListFiles(ctx, "node-r45-a", ""); !errors.Is(err, ErrNodeExecBusy) {
		t.Fatalf("占满槽位时 ListFiles 期望 ErrNodeExecBusy，实际 err=%v", err)
	}
	if _, err := svc.ReadFileContent(ctx, "node-r45-a", "a.txt"); !errors.Is(err, ErrNodeExecBusy) {
		t.Fatalf("占满槽位时 ReadFileContent 期望 ErrNodeExecBusy，实际 err=%v", err)
	}
	if _, err := svc.WriteFileContent(ctx, "node-r45-a", RemoteFileWriteInput{Path: "a.txt", Content: "hi"}); !errors.Is(err, ErrNodeExecBusy) {
		t.Fatalf("占满槽位时 WriteFileContent 期望 ErrNodeExecBusy，实际 err=%v", err)
	}
	if _, err := svc.MakeDir(ctx, "node-r45-a", "sub"); !errors.Is(err, ErrNodeExecBusy) {
		t.Fatalf("占满槽位时 MakeDir 期望 ErrNodeExecBusy，实际 err=%v", err)
	}
	if _, err := svc.DeletePath(ctx, "node-r45-a", "a.txt"); !errors.Is(err, ErrNodeExecBusy) {
		t.Fatalf("占满槽位时 DeletePath 期望 ErrNodeExecBusy，实际 err=%v", err)
	}

	// 3. 五类 HTTP 路由全部应返回 429 Too Many Requests。
	writeBody, _ := json.Marshal(RemoteFileWriteInput{Path: "a.txt", Content: "hi"})
	mkdirBody, _ := json.Marshal(RemoteFileMkdirInput{Path: "sub"})
	httpReqs := []struct {
		label  string
		method string
		url    string
		body   []byte
	}{
		{"ListFiles", http.MethodGet, "/api/workbench/node-r45-a/files", nil},
		{"ReadFileContent", http.MethodGet, "/api/workbench/node-r45-a/files/content?path=a.txt", nil},
		{"WriteFileContent", http.MethodPut, "/api/workbench/node-r45-a/files/content", writeBody},
		{"MakeDir", http.MethodPost, "/api/workbench/node-r45-a/files/mkdir", mkdirBody},
		{"DeletePath", http.MethodDelete, "/api/workbench/node-r45-a/files?path=a.txt", nil},
	}
	for _, rq := range httpReqs {
		var bodyReader io.Reader
		if rq.body != nil {
			bodyReader = bytes.NewReader(rq.body)
		}
		req := httptest.NewRequest(rq.method, rq.url, bodyReader)
		req.Header.Set("Authorization", "Bearer "+token)
		if rq.body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusTooManyRequests {
			t.Fatalf("占满槽位时 %s HTTP 状态码期望 429，实际 %d body=%s", rq.label, rec.Code, rec.Body.String())
		}
	}
	if got := execStub.execCalls.Load(); got != callsBefore {
		t.Fatalf("被 429 拦截的远端文件请求不应穿透进入底层执行器：拦截前=%d 拦截后=%d", callsBefore, got)
	}

	// 4. 不同节点（node-r45-b）的槽位互不干扰，应正常放行。
	if _, err := svc.MakeDir(ctx, "node-r45-b", "okdir"); err != nil {
		t.Fatalf("独立节点 node-r45-b 不应被 node-r45-a 槽位阻塞，实际 err=%v", err)
	}

	// 释放首个 ExecCode 后，双向验证：文件写入在途时同样阻断并发 ExecCode。
	doRelease()
	wg.Wait()

	execStub2 := &s54SlotBlockingExec{
		blockNode: "node-r45-a",
		entered:   make(chan struct{}),
		release:   make(chan struct{}),
	}
	svc.executor = execStub2
	wg.Add(1)
	go func() {
		defer wg.Done()
		_, _ = svc.WriteFileContent(ctx, "node-r45-a", RemoteFileWriteInput{Path: "a.txt", Content: "body"})
	}()
	<-execStub2.entered
	if _, err := svc.ExecCode(ctx, "node-r45-a", ExecRequest{Language: "bash", Code: "pwd"}); !errors.Is(err, ErrNodeExecBusy) {
		close(execStub2.release)
		wg.Wait()
		t.Fatalf("文件写入占用单节点槽位时，并发 ExecCode 应返 ErrNodeExecBusy，实际 err=%v", err)
	}
	close(execStub2.release)
	wg.Wait()

	// 全部完成后槽位归零，可再次正常调用。
	execStub2.release = nil
	if _, err := svc.MakeDir(ctx, "node-r45-a", "after"); err != nil {
		t.Fatalf("释放槽位后 MakeDir 应恢复正常，实际 err=%v", err)
	}
}
