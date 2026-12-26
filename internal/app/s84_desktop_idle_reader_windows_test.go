//go:build windows

package app

import (
	"errors"
	"io"
	"strings"
	"sync"
	"testing"
	"time"
)

type s84ChunkedReadCloser struct {
	chunks [][]byte
	idx    int
	closed bool
}

func (c *s84ChunkedReadCloser) Read(p []byte) (int, error) {
	if c.closed {
		return 0, errors.New("reader closed")
	}
	if c.idx >= len(c.chunks) {
		return 0, io.EOF
	}
	n := copy(p, c.chunks[c.idx])
	c.idx++
	return n, nil
}

func (c *s84ChunkedReadCloser) Close() error {
	c.closed = true
	return nil
}

type s84BlockingReadCloser struct {
	mu     sync.Mutex
	closed chan struct{}
	once   sync.Once
}

func newS84BlockingReadCloser() *s84BlockingReadCloser {
	return &s84BlockingReadCloser{closed: make(chan struct{})}
}

func (b *s84BlockingReadCloser) Read(p []byte) (int, error) {
	<-b.closed
	return 0, errors.New("connection closed")
}

func (b *s84BlockingReadCloser) Close() error {
	b.once.Do(func() { close(b.closed) })
	return nil
}

// TestS84_OPT_05_DesktopIdleTimeoutReaderReusesTimer 验证 OPT-05：
// 1）连续多次 Read 全程复用同一个底层 time.Timer 指针，消除每 32 KiB 一次堆分配；
// 2）底层连接真实停滞超时时能触发关闭并返回中文停滞超时错误。
func TestS84_OPT_05_DesktopIdleTimeoutReaderReusesTimer(t *testing.T) {
	t.Run("连续多块读取复用同一Timer实例", func(t *testing.T) {
		chunks := make([][]byte, 16)
		for i := range chunks {
			chunks[i] = []byte("hello-chunk")
		}
		rc := newDesktopIdleTimeoutReader(&s84ChunkedReadCloser{chunks: chunks}, 5*time.Second)
		r := rc.(*desktopIdleTimeoutReader)
		defer r.Close()

		buf := make([]byte, 32)
		if _, err := r.Read(buf); err != nil {
			t.Fatalf("首次读取失败：%v", err)
		}
		firstTimer := r.timer
		if firstTimer == nil {
			t.Fatal("首次读取后应惰性初始化可复用定时器")
		}
		for i := 1; i < len(chunks); i++ {
			if _, err := r.Read(buf); err != nil {
				t.Fatalf("第 %d 次读取失败：%v", i+1, err)
			}
			if r.timer != firstTimer {
				t.Fatalf("第 %d 次读取重新分配了 Timer，未复用同一实例", i+1)
			}
		}
		if _, err := r.Read(buf); !errors.Is(err, io.EOF) {
			t.Fatalf("读完后应返回 io.EOF，实际 %v", err)
		}
	})

	t.Run("底层读取真实停滞时触发超时并关闭连接", func(t *testing.T) {
		blk := newS84BlockingReadCloser()
		rc := newDesktopIdleTimeoutReader(blk, 40*time.Millisecond)
		defer rc.Close()

		buf := make([]byte, 16)
		_, err := rc.Read(buf)
		if err == nil || !strings.Contains(err.Error(), "停滞超时") {
			t.Fatalf("停滞读取应返回中文停滞超时错误，实际：%v", err)
		}
	})
}
