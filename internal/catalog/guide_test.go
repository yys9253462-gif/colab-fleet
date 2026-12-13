package catalog

import (
	"os"
	"strings"
	"testing"
)

func TestAddModelGuideExample(t *testing.T) {
	const file = "../../docs/ADD_MODEL_GUIDE.md"
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	_, body, ok := strings.Cut(strings.ReplaceAll(string(raw), "\r\n", "\n"), "```yaml\n")
	if !ok {
		t.Fatal("未找到模型清单示例")
	}
	body, _, ok = strings.Cut(body, "\n```")
	if !ok {
		t.Fatal("示例代码块未结束")
	}
	entries, err := parseModelsYAML(body, file)
	if err != nil || len(entries) != 1 {
		t.Fatalf("无法解析添加模型示例 %v", err)
	}
	if err = validateModelSpec(entries[0], file); err != nil {
		t.Fatal(err)
	}
}
