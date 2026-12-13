package catalog

import (
	"strings"
	"testing"
)

func TestAuditYAMLIndent(t *testing.T) {
	if _, err := parseModelsYAML("\tmodels:\n", "fixture"); err == nil || !strings.Contains(err.Error(), "制表符") {
		t.Errorf("未报告制表符缩进：%v", err)
	}
}
