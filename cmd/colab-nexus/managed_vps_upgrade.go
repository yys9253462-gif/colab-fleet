package main

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const managedVPSExecutable = "/opt/colab-nexus-v2/colab-nexus"
const managedVPSData = "/var/lib/colab-nexus-v2"
const managedVPSProtocol = "# colab-fleet-upgrade-protocol: final-snapshot-v1"

// Older VPS menus only roll back the executable, not migrated data. Refuse to
// open the database unless the installed menu is protocol aware or the current
// installer holds its exclusive validation lock and final-snapshot proof for the candidate inode.
func validateManagedVPSStartup(settings core.Settings) error {
	if runtime.GOOS != "linux" {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return checkManagedVPSStartup(exe, managedVPSExecutable, managedVPSData, settings, managedVPSValidationLocked)
}

func checkManagedVPSStartup(exe, managedExe, managedData string, settings core.Settings, validationLocked func(string) (bool, error)) error {
	if filepath.Clean(exe) != filepath.Clean(managedExe) {
		return nil
	}
	menu := filepath.Join(filepath.Dir(managedExe), "install.sh")
	info, err := os.Lstat(menu)
	// A manually installed executable at the traditional path has no menu.
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil || !info.Mode().IsRegular() || (runtime.GOOS == "linux" && info.Mode().Perm()&0o022 != 0) {
		return errors.New("托管维护菜单归属异常，未打开数据库。请从受信官方发行包恢复安装器")
	}
	raw, err := os.ReadFile(menu)
	if err != nil {
		return errors.New("无法核对托管维护菜单，未打开数据库")
	}
	if bytes.Contains(raw, []byte(managedVPSProtocol+"\n")) {
		return nil
	}
	if settings.DatabaseURL != "" || filepath.Clean(settings.DBPath) != filepath.Join(managedData, "nexus_v2.db") {
		return errors.New("托管安装器仅支持默认 SQLite 数据库的自动升级；请使用适合实际数据库的手工备份及升级方式")
	}
	locked, err := validationLocked(exe)
	if err == nil && locked {
		return nil
	}
	return errors.New("旧维护菜单缺少安全升级协议，已在打开数据库前停止；请下载并核验目标正式版 install.sh 后使用 sudo bash install.sh --upgrade --tag <版本>")
}
