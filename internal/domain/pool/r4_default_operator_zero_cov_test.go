// 本文件清零第 4 轮 pool A 档剩余 0% 函数 (defaultLocalOperator).ScanRemoteAssignments。
package pool

import (
	"context"
	"testing"
)

func TestR4DefaultLocalOperatorScanRemoteAssignments(t *testing.T) {
	var op defaultLocalOperator
	items, err := op.ScanRemoteAssignments(context.Background(), "acc-any")
	if err != nil || len(items) != 0 {
		t.Fatalf("defaultLocalOperator.ScanRemoteAssignments 预期 nil,nil 实际 items=%+v err=%v", items, err)
	}
}
