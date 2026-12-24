package runtimes

import (
	"encoding/json"
	"os/exec"
	"strings"
	"testing"
)

// Executes selected real assembled runtime functions against synthetic providers,
// not a model/GPU/API. Exercises the installer verifier's actual Python body too.
func TestS73MediaRecoveryAndCancellation(t *testing.T) {
	py := requirePythonForTest(t)
	setup, err := embeddedAssetsFS.ReadFile("assets/multimodal_ext_setup.sh")
	if err != nil {
		t.Fatal(err)
	}
	input, err := json.Marshal(map[string]string{"source": MultimodalServerSource(), "setup": string(setup)})
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(py, "-X", "utf8", "-I", "-B", "testdata/media_recovery.py")
	cmd.Stdin = strings.NewReader(string(input))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("media recovery: %v\n%s", err, out)
	}
	for _, want := range []string{
		"WEIGHT_AND_OUTPUT_BUDGET_OK", "CANCEL_CONFIRMED_NO_RETRY_OK",
		"TIMEOUT_CONFIRMED_NO_RETRY_OK", "LOST_SUBMIT_ACK_STOPS_CHILD_OK",
		"UNKNOWN_STOP_RECONCILIATION_OK", "SUCCESS_SINGLE_GRAPH_OK",
		"QUEUED_RUNNING_LATE_CANCEL_OK", "DEAD_CHILD_HEALTH_AND_RELOAD_OK",
		"PEFT_FAILED_EVICTION_FAILS_CLOSED_OK", "COMFY_PIN_AND_MISSING_WHEEL_GATE_OK",
	} {
		if !strings.Contains(string(out), want) {
			t.Fatalf("missing %s\n%s", want, out)
		}
	}
	t.Log(string(out))
}
