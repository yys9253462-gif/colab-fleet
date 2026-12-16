package colab

import (
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// 迟到卡认领必须有时间窗口：超时申请 10 分钟后同账号新出现的无名同型卡不能认领停卡。
func TestP1R12LateUnnamedClaimHasWindow(t *testing.T) {
	rows := []CLIListedSession{{Name: "old", Endpoint: "old-ep", Accelerator: "T4"}, {Endpoint: "manual-g4", Accelerator: "G4"}}
	for _, tc := range []struct {
		name  string
		after time.Duration
		claim bool
	}{
		{"窗口内认领", 9 * time.Minute, true},
		{"超出窗口不停卡", 605 * time.Second, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := lateTestProfile(t)
				guard := &cliLateGuard{}
				guard.remember(p, &cliBillingBaseline{known: map[string]string{"old-ep": "old"}}, map[string]string{"late-g4": "G4"})
				time.Sleep(tc.after)
				matched, err := guard.candidates(rows)
				if tc.claim && (err != nil || len(matched) != 1) {
					t.Fatalf("窗口内应认领：matched=%d err=%v", len(matched), err)
				}
				if !tc.claim && (len(matched) != 0 || !errors.Is(err, errCLIWrongSession)) {
					t.Fatalf("after=%v 未知手开卡被认领：matched=%d err=%v", tc.after, len(matched), err)
				}
			})
		})
	}
}
