package app

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestDesktopDiskSpaceBudget(t *testing.T) {
	if err := checkDesktopDiskSpace("fixture", 100, func(string) (uint64, error) { return 99, nil }); err == nil {
		t.Fatal("insufficient space accepted")
	}
	if err := checkDesktopDiskSpace("fixture", 100, func(string) (uint64, error) { return 100, nil }); err != nil {
		t.Fatal(err)
	}
}

func TestDesktopSuccessfulBackupRetention(t *testing.T) {
	root := t.TempDir()
	now := time.Now()
	makeBackup := func(name string, when time.Time, success bool, failure bool) string {
		t.Helper()
		dir := filepath.Join(root, name)
		if err := os.Mkdir(dir, 0700); err != nil {
			t.Fatal(err)
		}
		for _, n := range []string{"previous.exe", "nexus_v2.db"} {
			if err := os.WriteFile(filepath.Join(dir, n), []byte("fixture"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if success {
			if err := markDesktopBackupSuccess(dir, "v2.2.74"); err != nil {
				t.Fatal(err)
			}
			if err := os.Chtimes(filepath.Join(dir, desktopSuccessMarker), when, when); err != nil {
				t.Fatal(err)
			}
		}
		if failure {
			if err := os.Mkdir(filepath.Join(dir, "failed-database"), 0700); err != nil {
				t.Fatal(err)
			}
		}
		return dir
	}
	oldest := makeBackup("backup-old", now.Add(-4*time.Hour), true, false)
	middle := makeBackup("backup-middle", now.Add(-3*time.Hour), true, false)
	newest := makeBackup("backup-new", now.Add(-2*time.Hour), true, false)
	current := makeBackup("backup-current", now.Add(-5*time.Hour), true, false)
	legacy := makeBackup("backup-legacy", now.Add(-6*time.Hour), false, false)
	failed := makeBackup("backup-failed", now.Add(-7*time.Hour), true, true)
	if err := pruneDesktopSuccessfulBackups(root, current, 2); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{oldest, middle} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Fatalf("expired backup not removed: %s (%v)", dir, err)
		}
	}
	for _, dir := range []string{current, newest, legacy, failed} {
		if _, err := os.Stat(dir); err != nil {
			t.Fatalf("protected backup lost: %s (%v)", dir, err)
		}
	}
}
