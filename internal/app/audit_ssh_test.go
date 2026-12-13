package app

import (
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"testing"
)

func TestAuditPersistSSHTrust(t *testing.T) {
	a := newTestApp(t, core.RoleControl, core.ModeSimulation)
	ctx := t.Context()
	for range 2 {
		if err := sshHostVerifier(a.Store)(ctx, "example.invalid:22", "fixture1"); err != nil {
			t.Fatal(err)
		}
	}
	if sshHostVerifier(a.Store)(ctx, "example.invalid:22", "fixture2") == nil {
		t.Error("不应自动接受变化后的主机指纹")
	}
	if err := sshHostVerifier(a.Store)(ctx, "example.invalid:23", "fixture2"); err != nil {
		t.Error(err)
	}
}
