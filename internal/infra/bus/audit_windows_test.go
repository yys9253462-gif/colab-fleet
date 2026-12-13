package bus

import (
	"os"
	"strings"
	"testing"
)

func TestAuditRedisTime(t *testing.T) {
	src, err := os.ReadFile("redis.go")
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(src), "bucket := time.Now().UnixMilli() / win") {
		t.Error("限流分桶依赖各副本本地时钟")
	}
	if !strings.Contains(string(src), "ttl < time.Millisecond") {
		t.Error("亚毫秒续期会截断为 0")
	}
}
