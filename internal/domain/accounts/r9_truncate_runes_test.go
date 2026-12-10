package accounts

import (
	"strings"
	"testing"
	"unicode/utf8"
)

func TestR9TruncateRunesKeepsValidUTF8(t *testing.T) {
	long := strings.Repeat("同步失败原因", 100)
	got := truncateRunes(long, 280)
	if !utf8.ValidString(got) || utf8.RuneCountInString(got) != 280 {
		t.Fatalf("截断结果非法或长度错误: valid=%v runes=%d", utf8.ValidString(got), utf8.RuneCountInString(got))
	}
	if truncateRunes("短", 280) != "短" {
		t.Fatal("短文本不应改变")
	}
}
