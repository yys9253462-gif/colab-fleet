package recipes

import (
	"strings"
	"testing"
)

func TestS63DeploymentFailureDiagnosesPipResolutionImpossible(t *testing.T) {
	parsed := LiveProbeParsed{
		HTTPCode: 0,
		Logs: []string{
			"Additionally, some packages in these conflicts have no matching distributions available for your environment:",
			"protobuf",
			"To fix this you could try to:",
			"1. loosen the range of package versions you've specified",
			"ERROR: ResolutionImpossible: for help visit https://pip.pypa.io/en/latest/topics/dependency-resolution/#dealing-with-dependency-conflicts",
		},
	}
	got := deploymentFailureReason(parsed)
	if !strings.Contains(got, "依赖版本") && !strings.Contains(got, "依赖冲突") && !strings.Contains(got, "依赖解析失败") {
		t.Fatalf("ResolutionImpossible 应命中明确的依赖冲突诊断，实际=%q", got)
	}
}
