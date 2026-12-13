package accounts

import "testing"

func TestAuditProfileOnlyData(t *testing.T) {
	for _, p := range []string{"unrelated.txt", "config/actions.py", ".config/other/data.json", "unrelated/.cache/data", "nested/../settings.json"} {
		if _, ok := safeTransferPath(p); ok {
			t.Errorf("不应允许非授权配置 %s", p)
		}
	}
	for _, p := range []string{".config/colab-cli/settings.json", "settings.json"} {
		if _, ok := safeTransferPath(p); !ok {
			t.Errorf("应允许 %s", p)
		}
	}
}
