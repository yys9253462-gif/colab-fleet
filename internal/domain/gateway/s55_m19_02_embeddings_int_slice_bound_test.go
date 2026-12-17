package gateway

import "testing"

// TestS55M1902ValidateEmbeddingInputIntSliceSafeUpperBound 验证 S55-P2-48（M19-02）：
// validateEmbeddingInput 的 []int 与 [][]int 分支必须与 parseIntTokenSlice 保持单一校验口径，
// 同步拒绝超过 IEEE-754 双精度安全整数上限（maxSafeEmbeddingTokenID = 2^53 - 1）的词元编号，
// 同时放行恰好等于上限与 0 的合法词元编号。
func TestS55M1902ValidateEmbeddingInputIntSliceSafeUpperBound(t *testing.T) {
	maxSafeInt64 := int64(maxSafeEmbeddingTokenID)
	overSafeInt64 := maxSafeInt64 + 1
	if int64(int(overSafeInt64)) != overSafeInt64 {
		t.Skip("当前平台 int 位宽不足 64 位，跳过 2^53 边界溢出分支验证")
	}

	maxSafe := int(maxSafeInt64)
	overSafe := int(overSafeInt64)

	t.Run("一维整型切片拒绝超安全上限并放行临界值", func(t *testing.T) {
		if err := validateEmbeddingInput([]int{0, maxSafe}); err != nil {
			t.Fatalf("恰好等于双精度安全整数上限的 []int 应放行，实际报错：%v", err)
		}
		if err := validateEmbeddingInput([]int{1, overSafe}); err == nil {
			t.Fatalf("超过双精度安全整数上限的 []int（%d）必须被拒绝", overSafe)
		}
	})

	t.Run("二维整型切片拒绝超安全上限并放行临界值", func(t *testing.T) {
		if err := validateEmbeddingInput([][]int{{0, maxSafe}, {42}}); err != nil {
			t.Fatalf("恰好等于双精度安全整数上限的 [][]int 应放行，实际报错：%v", err)
		}
		if err := validateEmbeddingInput([][]int{{1, 2}, {overSafe}}); err == nil {
			t.Fatalf("超过双精度安全整数上限的 [][]int（%d）必须被拒绝", overSafe)
		}
	})
}
