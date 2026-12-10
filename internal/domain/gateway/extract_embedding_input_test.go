package gateway

import (
	"reflect"
	"testing"
)

func TestExtractEmbeddingInputTextsAllFormats(t *testing.T) {
	if got := extractEmbeddingInputTexts("hello"); !reflect.DeepEqual(got, []string{"hello"}) {
		t.Fatalf("单字符串抽取失败: %v", got)
	}
	if got := extractEmbeddingInputTexts([]string{"a", "b"}); !reflect.DeepEqual(got, []string{"a", "b"}) {
		t.Fatalf("字符串切片抽取失败: %v", got)
	}
	if got := extractEmbeddingInputTexts([]int{10, 20, 30}); !reflect.DeepEqual(got, []string{"10 20 30"}) {
		t.Fatalf("一维整型令牌切片抽取失败: %v", got)
	}
	if got := extractEmbeddingInputTexts([][]int{{1, 2}, {3, 4, 5}, {}}); !reflect.DeepEqual(got, []string{"1 2", "3 4 5"}) {
		t.Fatalf("二维整型令牌切片抽取失败: %v", got)
	}
	if got := extractEmbeddingInputTexts([]any{float64(101), float64(202)}); !reflect.DeepEqual(got, []string{"101 202"}) {
		t.Fatalf("JSON 一维整数令牌数组抽取失败: %v", got)
	}
	if got := extractEmbeddingInputTexts([]any{[]any{float64(1), float64(2)}, "text-row"}); !reflect.DeepEqual(got, []string{"1 2", "text-row"}) {
		t.Fatalf("JSON 混合二维令牌数组抽取失败: %v", got)
	}
	// 反向边界：空切片、负数令牌、浮点数、非合法类型均安全忽略不 panic
	if got := extractEmbeddingInputTexts([]any{}); len(got) != 0 {
		t.Fatalf("空数组应返回空，实际 %v", got)
	}
	if got := extractEmbeddingInputTexts([]int{}); len(got) != 0 {
		t.Fatalf("空整型切片应返回空，实际 %v", got)
	}
	if got := extractEmbeddingInputTexts([]any{float64(-1), float64(1.5)}); len(got) != 0 {
		t.Fatalf("非法负数/小数令牌不应误识别为整数令牌数组，实际 %v", got)
	}
	if got := extractEmbeddingInputTexts(12345); len(got) != 0 {
		t.Fatalf("非法标量输入应返回空，实际 %v", got)
	}
}
