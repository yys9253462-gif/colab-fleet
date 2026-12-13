package app

import (
	"os"
	"strings"
	"testing"
)

func TestAuditEventStreamContract(t *testing.T) {
	api := NewOpenAPIOnly().API.OpenAPI()
	if item := api.Paths["/api/racer/stream"]; item == nil || item.Get == nil {
		t.Error("缺少抢卡事件流接口描述")
	}
}
func TestAuditReaderOnly(t *testing.T) {
	for _, file := range []string{"gateway_adapter.go", "node_access.go", "adapters.go"} {
		src, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(src), "b.store.SQL.QueryRowContext(") {
			t.Errorf("%s 热路径读取占用写库", file)
		}
	}
}
