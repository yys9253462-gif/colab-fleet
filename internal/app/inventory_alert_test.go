package app

import (
	"strings"
	"testing"
)

func TestUnlocatedAssignmentImportantAlert(t *testing.T) {
	a, ok := poolAlert([]byte(`{"type":"unlocated_assignment","account_id":"account","message":"请在 Colab 管理会话中人工终止"}`))
	if !ok || a.event != "account.unlocated_assignment" || !strings.Contains(a.body, "人工终止") || a.dedupKey == "" {
		t.Fatal("云端实例未定位未进入重要告警通道")
	}
	other, ok := poolAlert([]byte(`{"type":"unlocated_assignment","account_id":"account","message":"第二条"}`))
	if !ok || a.dedupKey != other.dedupKey {
		t.Fatal("重复告警应按账号去重")
	}
}
