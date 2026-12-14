package app

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"strings"
	"testing"
)

func TestR34ReportedRecheckNot503(t *testing.T) {
	var rows []racer.AllocationAttempt
	a := beginCardAttempt(racer.AllocateRequest{OnAttempt: func(s racer.AllocationAttempt) { rows = append(rows, s) }}, []string{"G4", "T4"}, 0)
	a.receipt.Started = true
	a.failed(colab.ErrCLIProxyIdle, false)
	got := rows[len(rows)-1]
	if got.Outcome != "checked_idle" || got.HTTPStatus != 0 || !strings.Contains(got.Detail, "三次") {
		t.Fatalf("出口复核结果未准确上报：%+v", got)
	}
}
