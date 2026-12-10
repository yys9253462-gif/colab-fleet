package colab

import (
	"strings"
	"testing"
)

func TestR17DiagSummarySkipsProgressLines(t *testing.T) {
	got := extractCLIDiagSummary("[colab] Creating session 'nexus-abc'...\n", "")
	if strings.Contains(got, "Creating session") || got == "" {
		t.Fatalf("进度行不应作为错误摘要: %q", got)
	}
	got = extractCLIDiagSummary("[colab] Creating session 'x'...\nrequests.exceptions.ProxyError: Unable to connect to proxy\n", "")
	if !strings.Contains(got, "ProxyError") {
		t.Fatalf("应取真实错误行: %q", got)
	}
}
