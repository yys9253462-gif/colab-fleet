package main

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestManagedVPSStartupProtocol(t *testing.T) {
	t.Run("old entry cannot open DB without final snapshot validation", func(t *testing.T) {
		dir := t.TempDir()
		exe := filepath.Join(dir, "colab-nexus")
		menu := filepath.Join(dir, "install.sh")
		data := filepath.Join(dir, "data")
		if err := os.WriteFile(menu, []byte("# old upgrade only rolls back exe\n"), 0600); err != nil {
			t.Fatal(err)
		}
		settings := core.Settings{DBPath: filepath.Join(data, "nexus_v2.db")}
		denied := func(string) (bool, error) { return false, nil }
		allowed := func(string) (bool, error) { return true, nil }
		broken := func(string) (bool, error) { return false, errors.New("unavailable") }
		if err := checkManagedVPSStartup(exe, exe, data, settings, denied); err == nil {
			t.Fatal("legacy unsafe upgrade accepted")
		}
		if err := checkManagedVPSStartup(exe, exe, data, settings, broken); err == nil {
			t.Fatal("unknown validation accepted")
		}
		if err := checkManagedVPSStartup(exe, exe, data, settings, allowed); err != nil {
			t.Fatalf("safe transition denied: %v", err)
		}
		settings.DBPath = filepath.Join(data, "different.db")
		if err := checkManagedVPSStartup(exe, exe, data, settings, allowed); err == nil {
			t.Fatal("unsupported alternate database accepted")
		}
		settings.DBPath = filepath.Join(data, "nexus_v2.db")
		settings.DatabaseURL = "postgres://fixture.invalid/db"
		if err := checkManagedVPSStartup(exe, exe, data, settings, allowed); err == nil {
			t.Fatal("unsupported PostgreSQL accepted")
		}
		if err := os.WriteFile(menu, []byte(managedVPSProtocol+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		settings.DatabaseURL = ""
		if err := checkManagedVPSStartup(exe, exe, data, settings, denied); err != nil {
			t.Fatalf("normal protocol aware restart denied: %v", err)
		}
		if err := checkManagedVPSStartup(filepath.Join(dir, "manual"), exe, data, settings, broken); err != nil {
			t.Fatalf("manual install affected: %v", err)
		}
	})
}
