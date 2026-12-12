package colab

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type measuredHistoryReader struct {
	io.ReaderAt
	bytesRead, requests, maxRequest int64
}

func (r *measuredHistoryReader) ReadAt(p []byte, at int64) (int, error) {
	n, err := r.ReaderAt.ReadAt(p, at)
	r.bytesRead += int64(n)
	r.requests++
	r.maxRequest = max(r.maxRequest, int64(len(p)))
	return n, err
}

func TestCLIHistoryReadsOnlyRecentLifecycle(t *testing.T) {
	const created = `{"timestamp":"2026-12-08T10:21:19Z","event_type":"session_created","endpoint":"fixture"}`
	const oldBytes int64 = 48 << 20
	f, err := os.Create(filepath.Join(t.TempDir(), "合成历史.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString(`{"event_type":"execution"}` + "\n"); err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(oldBytes); err != nil {
		t.Fatal(err)
	}
	t.Run("没有创建证据时分块读到开头", func(t *testing.T) {
		r := &measuredHistoryReader{ReaderAt: f}
		if _, ok := latestCLIHistoryStart(t.Context(), r, oldBytes, "fixture"); ok {
			t.Fatal("空历史错误回报创建时间")
		}
		if r.bytesRead < oldBytes || r.maxRequest > historyBlockSize {
			t.Fatalf("无证据时实读 %d 字节，单次最大 %d", r.bytesRead, r.maxRequest)
		}
		t.Logf("合成文件 %d 字节，无证据时完整分块读取，单次最大 %d 字节", oldBytes, r.maxRequest)
	})
	t.Run("近期创建只读尾部", func(t *testing.T) {
		tail := "\n" + created + "\n"
		if _, err := f.WriteAt([]byte(tail), oldBytes); err != nil {
			t.Fatal(err)
		}
		r := &measuredHistoryReader{ReaderAt: f}
		at, ok := latestCLIHistoryStart(t.Context(), r, oldBytes+int64(len(tail)), "fixture")
		if !ok || at.Format("2006-01-02T15:04:05Z") != "2026-12-08T10:21:19Z" || r.bytesRead > historyBlockSize {
			t.Fatalf("近期创建读取异常：找到 %t，读取 %d 字节", ok, r.bytesRead)
		}
		t.Logf("合成文件 %d 字节，定位最新创建实读 %d 字节、%d 次", oldBytes+int64(len(tail)), r.bytesRead, r.requests)
	})
	t.Run("跨块创建与无换行终止", func(t *testing.T) {
		data := strings.Repeat("\n", 1024) + created + "\n" + strings.Repeat("x", historyBlockSize-20)
		at, ok := latestCLIHistoryStart(t.Context(), strings.NewReader(data), int64(len(data)), "fixture")
		if !ok || at.IsZero() {
			t.Fatal("创建跨块时丢失有效记录")
		}
		data += "\n" + `{"event_type":"session_terminated"}`
		if _, ok := latestCLIHistoryStart(t.Context(), strings.NewReader(data), int64(len(data)), "fixture"); ok {
			t.Fatal("忽略了末尾终止")
		}
	})
	t.Run("取消后无需读取历史", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		r := &measuredHistoryReader{ReaderAt: bytes.NewReader([]byte(created))}
		if _, ok := latestCLIHistoryStart(ctx, r, int64(len(created)), "fixture"); ok || r.bytesRead != 0 {
			t.Fatal("取消后仍然读取历史或回报创建时间")
		}
	})
}

func TestCLIHistoryKeepsActiveCreationBeforeLongExecutionHistory(t *testing.T) {
	file, err := os.Create(filepath.Join(t.TempDir(), "long-running.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if _, err := io.WriteString(file, `{"timestamp":"2026-12-08T10:21:19Z","event_type":"session_created","endpoint":"fixture"}`+"\n"); err != nil {
		t.Fatal(err)
	}
	output := `{"event_type":"execution","outputs":"` + strings.Repeat("x", 192<<10) + `"}` + "\n"
	for range 96 {
		if _, err := io.WriteString(file, output); err != nil {
			t.Fatal(err)
		}
	}
	info, err := file.Stat()
	if err != nil {
		t.Fatal(err)
	}
	r := &measuredHistoryReader{ReaderAt: file}
	created, ok := latestCLIHistoryStart(t.Context(), r, info.Size(), "fixture")
	if !ok || created.Format("2006-01-02T15:04:05Z") != "2026-12-08T10:21:19Z" {
		t.Fatalf("有效创建后的普通执行历史增至 %d 字节，创建时间被丢失（实读 %d 字节）", info.Size(), r.bytesRead)
	}
	if r.maxRequest > historyBlockSize {
		t.Fatalf("读取超长执行记录时单次读取了 %d 字节", r.maxRequest)
	}
	t.Logf("创建在开头，合成历史 %d 字节，正确恢复同一端点的时间，单次读取最多 %d 字节", info.Size(), r.maxRequest)
}
