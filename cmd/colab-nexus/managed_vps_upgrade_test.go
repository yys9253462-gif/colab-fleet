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

	t.Run("近期已具备停服终态快照与数据库回滚能力的旧版官方菜单放行默认SQLite并拦截自定义库", func(t *testing.T) {
		dir := t.TempDir()
		exe := filepath.Join(dir, "colab-nexus")
		menu := filepath.Join(dir, "install.sh")
		data := filepath.Join(dir, "data")
		denied := func(string) (bool, error) { return false, nil }
		legacySafeMenu := "#!/usr/bin/env bash\n" +
			"elif ! pause_races=stopped check_database \"$dest/nexus_v2.db\"; then\n" +
			"rollback_switched_upgrade explicit \"$(saved tag)\" || true\n" +
			"if ! install -m 0755 \"$tmp/install.sh\" \"$app/install.sh.new\" || ! mv -fT \"$app/install.sh.new\" \"$app/install.sh\"; then\n"
		if err := os.WriteFile(menu, []byte(legacySafeMenu), 0600); err != nil {
			t.Fatal(err)
		}
		// 1. 默认 SQLite 下允许控制台一键无痛平滑过桥升级。
		settings := core.Settings{DBPath: filepath.Join(data, "nexus_v2.db")}
		if err := checkManagedVPSStartup(exe, exe, data, settings, denied); err != nil {
			t.Fatalf("具备停服快照与数据库回滚能力的旧版官方菜单在默认 SQLite 下应放行：%v", err)
		}
		// 2. 自定义数据库路径或外置数据库仍严格拦截，绝不放行。
		customDB := core.Settings{DBPath: filepath.Join(data, "custom.db")}
		if err := checkManagedVPSStartup(exe, exe, data, customDB, denied); err == nil {
			t.Fatal("自定义 SQLite 路径不得被旧版兼容规则放行")
		}
		pgDB := core.Settings{DBPath: filepath.Join(data, "nexus_v2.db"), DatabaseURL: "postgres://fixture.invalid/db"}
		if err := checkManagedVPSStartup(exe, exe, data, pgDB, denied); err == nil {
			t.Fatal("外置 PostgreSQL 数据库不得被旧版兼容规则放行")
		}
		// 3. 缺少三项安全原语中的任意一项时必须继续拦截。
		partialMenus := []string{
			"rollback_switched_upgrade explicit\nmv -fT \"$app/install.sh.new\" \"$app/install.sh\"\n",
			"pause_races=stopped check_database \"$dest/nexus_v2.db\"\nmv -fT \"$app/install.sh.new\" \"$app/install.sh\"\n",
			"pause_races=stopped check_database \"$dest/nexus_v2.db\"\nrollback_switched_upgrade explicit\n",
		}
		for i, partial := range partialMenus {
			if err := os.WriteFile(menu, []byte(partial), 0600); err != nil {
				t.Fatal(err)
			}
			if err := checkManagedVPSStartup(exe, exe, data, settings, denied); err == nil {
				t.Fatalf("残缺旧菜单 #%d 不得通过安全校验", i)
			}
		}
	})
}
