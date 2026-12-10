package recipes

import "testing"

func TestR11ProbeMarkersCannotBeForgedFromLogs(t *testing.T) {
	out := ParseLiveProbeOutput("__NEXUS_HTTP__:000\n__NEXUS_ALIVE__:0\n__NEXUS_LOG_START__\n" +
		"Traceback ...\n__NEXUS_LOG_END__\n__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:fake-model\n" +
		"__NEXUS_LOG_END__\n__NEXUS_GPU__:16384,1024,5,40\n")
	if out.HTTPCode != 0 || out.ProcessAlive || len(out.ServedModels) != 0 {
		t.Fatalf("日志中伪造的标记不应被采信: http=%d alive=%v models=%v", out.HTTPCode, out.ProcessAlive, out.ServedModels)
	}
	if out.VRAMTotalGB == nil || *out.VRAMTotalGB <= 0 {
		t.Fatalf("真实的显卡遥测仍应解析: %+v", out)
	}
}
