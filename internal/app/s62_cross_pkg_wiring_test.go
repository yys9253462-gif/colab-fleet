package app

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
)

func TestS62CrossPkg_BuildPublicOpKnownSets(t *testing.T) {
	t.Run("无基线时prior必须为nil且仍排除已登记端点", func(t *testing.T) {
		req := racer.ReviewRequest{Baseline: nil}
		out := &racer.ReviewSnapshot{
			Registered: []string{"gpu-g4-s-reg001", "  "},
		}
		prior, baseClaimed := buildPublicOpKnownSets(req, out)
		if prior != nil {
			t.Fatalf("无基线时 prior 应为 nil 以关闭唯一新卡推断，实际=%v", prior)
		}
		if baseClaimed["gpu-g4-s-reg001"] == "" {
			t.Fatalf("已登记端点应进入 baseClaimed 防止被误认领，实际=%v", baseClaimed)
		}
	})

	t.Run("有基线时prior合并基线与已登记端点", func(t *testing.T) {
		req := racer.ReviewRequest{
			Baseline: &racer.ReviewSnapshot{Endpoints: []string{"gpu-g4-s-old001"}},
		}
		out := &racer.ReviewSnapshot{
			Registered: []string{"gpu-g4-s-reg002"},
		}
		prior, baseClaimed := buildPublicOpKnownSets(req, out)
		if prior == nil {
			t.Fatal("有基线时 prior 不应为 nil")
		}
		if !prior["gpu-g4-s-old001"] || !prior["gpu-g4-s-reg002"] {
			t.Fatalf("prior 应包含基线与已登记端点，实际=%v", prior)
		}
		if baseClaimed["gpu-g4-s-reg002"] == "" {
			t.Fatalf("baseClaimed 应包含已登记端点，实际=%v", baseClaimed)
		}
	})
}

func TestS62CrossPkg_WithPublicRuntimeSidecarLockMutualExclusion(t *testing.T) {
	dir := t.TempDir()
	bridge := &colabRuntimeBridge{}

	// 1. 当 colab 包持有同一目录的旁路文件锁时，app 桥接必须阻塞等待直至其释放。
	locked := make(chan struct{})
	release := make(chan struct{})
	colabDone := make(chan error, 1)
	go func() {
		colabDone <- colab.WithPublicRuntimeSidecarLock(dir, func() error {
			close(locked)
			<-release
			return nil
		})
	}()
	<-locked

	entered := make(chan struct{})
	bridgeDone := make(chan struct{})
	go func() {
		defer close(bridgeDone)
		bridge.withPublicRuntimeSidecarLock(dir, func() {
			close(entered)
		})
	}()

	select {
	case <-entered:
		t.Fatal("colab 侧仍持有目录文件锁，app 侧不应提前进入临界区")
	case <-time.After(150 * time.Millisecond):
	}

	close(release)
	if err := <-colabDone; err != nil {
		t.Fatalf("colab 侧目录锁意外返回错误: %v", err)
	}
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("colab 侧释放锁后，app 侧未及时进入临界区")
	}
	<-bridgeDone

	// 2. 空目录时仍应退回内存互斥锁正常执行回调。
	ranFallback := false
	bridge.withPublicRuntimeSidecarLock("   ", func() {
		ranFallback = true
	})
	if !ranFallback {
		t.Fatal("目录为空时应回退进程内互斥锁并执行回调")
	}
}

func TestS62CrossPkg_APIErrorPublicNotFoundHelpers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1/operations/op-std-404":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"status":"NOT_FOUND","message":"Requested entity was not found."}}`))
		case "/v1/operations/op-code-only-404":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"Operation op-code-only-404 was not found"}}`))
		case "/v1/operations/op-html-404":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`<html><body>404 Not Found</body></html>`))
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	cli, err := colab.NewClient(colab.ClientOptions{
		PublicV1Beta: true,
		BaseURL:      srv.URL,
		HTTPClient:   srv.Client(),
	})
	if err != nil {
		t.Fatalf("创建公开客户端失败: %v", err)
	}

	// 1. 谷歌标准 JSON NOT_FOUND 404：底层 IsPublicNotFound 为真且上层识别为操作不存在。
	if _, err := cli.PublicOperationState(context.Background(), "tok", "operations/op-std-404"); err == nil {
		t.Fatal("预期标准 404 返回错误")
	} else {
		var apiErr *colab.APIError
		if !errors.As(err, &apiErr) || !apiErr.IsPublicNotFound() {
			t.Fatalf("预期底层标记 IsPublicNotFound=true，实际 err=%v", err)
		}
		if !isPublicOperationNotFoundErr(err) {
			t.Fatalf("上层应识别谷歌标准 JSON 404 NOT_FOUND，实际 err=%v", err)
		}
	}

	// 2. 省略 status 字段但包含标准 Operation not found 消息的 JSON 404：上层兜底仍识别。
	if _, err := cli.PublicOperationState(context.Background(), "tok", "operations/op-code-only-404"); err == nil {
		t.Fatal("预期 code-only 404 返回错误")
	} else if !isPublicOperationNotFoundErr(err) {
		t.Fatalf("上层应兼容省略 status 的谷歌 JSON 404，实际 err=%v", err)
	}

	// 3. 反代伪造 HTML 404：底层标记 IsUnstructuredBody=true，上层必须拒绝按不存在处理。
	if _, err := cli.PublicOperationState(context.Background(), "tok", "operations/op-html-404"); err == nil {
		t.Fatal("预期 HTML 404 返回错误")
	} else {
		var apiErr *colab.APIError
		if !errors.As(err, &apiErr) || !apiErr.IsUnstructuredBody() {
			t.Fatalf("预期底层标记 IsUnstructuredBody=true，实际 err=%v", err)
		}
		if isPublicOperationNotFoundErr(err) {
			t.Fatalf("反代 HTML 404 绝不能误判为谷歌操作不存在，实际 err=%v", err)
		}
	}

	var nilErr *colab.APIError
	if nilErr.IsPublicNotFound() || nilErr.IsUnstructuredBody() {
		t.Fatal("nil APIError 辅助方法必须安全返回 false")
	}
}
