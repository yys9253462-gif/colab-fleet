package workbench

import "testing"

func TestR9UnwrapTerminalCwdRoundTrip(t *testing.T) {
	cd := "{ cd '/tmp/x'" + cwdFallbackSuffix + "cd /root && pwd"
	if got := unwrapTerminalCwd(cd); got != "cd '/tmp/x' && cd /root && pwd" {
		t.Fatalf("纯 cd 包装还原异常: %q", got)
	}
	run := "cd '/tmp/x'" + cwdGuardSuffix + "ls -la"
	if got := unwrapTerminalCwd(run); got != "cd '/tmp/x' && ls -la" {
		t.Fatalf("普通命令包装还原异常: %q", got)
	}
	if got := unwrapTerminalCwd("nvidia-smi"); got != "nvidia-smi" {
		t.Fatalf("未包装命令不应改变: %q", got)
	}
}
