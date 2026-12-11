package colab

import (
	"context"
	"errors"
	"net"
	"testing"
)

// 将部分写入与未写出模拟为同一个网络错误，确保只有未交付的申请能直接换出口。
type shortCLIWriteConn struct {
	*failingEarlyConn
	bytesWritten int
}

func (c *shortCLIWriteConn) Write(p []byte) (int, error) {
	_, err := c.failingEarlyConn.Write(p)
	return min(len(p), c.bytesWritten), err
}

func TestCLILazyDialDistinguishesZeroFromPartialDelivery(t *testing.T) {
	for _, tc := range []struct {
		name      string
		n         int
		inventory string
		want      error
	}{
		{"连上但首包未写出", 0, "partial inventory", ErrCLIProxyFailed},
		{"首包已部分写出", 1, "[colab] No active sessions found on server.", ErrRuntimeCleanupUnconfirmed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fixtureCLIProfile(t)
			writeCLIState(t, p, "sessions", tc.inventory)
			dial := func(context.Context, string, string) (net.Conn, error) {
				return &shortCLIWriteConn{newFailingEarlyConn(errors.New("写入中断")), tc.n}, nil
			}
			res, err := p.AllocateViaProxy(context.Background(), "proxy-fail", "G4", false, dial)
			if res != nil || !errors.Is(err, tc.want) {
				t.Fatalf("已写出 %d 字节，期望 %v，实际 %v", tc.n, tc.want, err)
			}
		})
	}
}
