package app

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestR33DesktopUpdateValidation(t *testing.T) {
	data := t.TempDir()
	helper := filepath.Join(data, "desktop-updates", "backup-fixture", "previous.exe")
	if err := os.MkdirAll(filepath.Dir(helper), 0700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(data, "old.txt")
	stage := filepath.Join(data, ".colab-fleet-fixture.new")
	for _, path := range []string{target, stage, helper} {
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	digest := fmt.Sprintf("%X", sha256.Sum256([]byte("fixture")))
	for _, bad := range []string{target, stage} {
		if _, _, _, _, _, err := validateDesktopUpdatePaths(helper, data, bad, stage, digest); err == nil {
			t.Error("无效目标通过")
		}
	}
	cleanupTrustedDesktopStage(stage, stage)
	if _, err := os.Stat(stage); err != nil {
		t.Fatal("目标与暂存相同时误删目标")
	}
	if err := applyDesktopCandidate(filepath.Join(data, "target.exe"), stage, digest); err != nil {
		t.Errorf("大写摘要 %v", err)
	}
	for _, tag := range []string{"v1.2.3", "v2.0.0", "v2.1.0-rc.1", "2.2.0", "v2.2.0+build"} {
		if validDesktopUpgrade("2.0.0", tag) {
			t.Errorf("接受无效升级 %s", tag)
		}
	}
	if !validDesktopUpgrade("2.0.0", "v2.0.1") {
		t.Fatal("合法升级被拦截")
	}
	manager := newDesktopUpdateManager()
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	if err := manager.startHelper(canceled, &exec.Cmd{}); !errors.Is(err, context.Canceled) {
		t.Errorf("取消后仍启动 %v", err)
	}
	manager.parentCtx = canceled
	if err := manager.startHelper(t.Context(), &exec.Cmd{}); !errors.Is(err, context.Canceled) {
		t.Errorf("退出后仍启动 %v", err)
	}

}
