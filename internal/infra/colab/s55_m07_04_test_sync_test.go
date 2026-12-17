package colab

import (
	"os"
	"strings"
	"testing"
)

// TestS55M0704PositiveStdinTestHasExplicitHappensBeforeSync 验证 M07-04：
// s54_s53_p2_16_test.go 的「正常输入流完整送达」子用例不得在跨协程回调中裸写共享切片 received，
// 必须经由显式缓冲通道建立 Go 内存模型先行发生（happens-before）同步边。
func TestS55M0704PositiveStdinTestHasExplicitHappensBeforeSync(t *testing.T) {
	raw, err := os.ReadFile("s54_s53_p2_16_test.go")
	if err != nil {
		t.Fatalf("读取 s54_s53_p2_16_test.go 失败：%v", err)
	}
	src := string(raw)
	idx := strings.Index(src, `t.Run("正常输入流完整送达"`)
	if idx < 0 {
		t.Fatal("未找到「正常输入流完整送达」子用例")
	}
	section := src[idx:]
	if strings.Contains(section, "var received []byte") {
		t.Fatal("「正常输入流完整送达」仍直接声明跨协程共享切片 var received []byte，缺少 Go 内存模型同步边")
	}
	if !strings.Contains(section, "receivedCh := make(chan []byte, 1)") {
		t.Fatal("「正常输入流完整送达」应使用缓冲通道 receivedCh := make(chan []byte, 1) 传递服务端读取结果")
	}
}
