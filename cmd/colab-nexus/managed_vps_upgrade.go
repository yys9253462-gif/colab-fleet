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

// legacySafeManagedUpgradeMarkers 标识 v2.2.74 等近期官方托管安装器已具备的三项安全升级能力：
// 1）停旧服务后生成并校验最终 SQLite 快照；2）验证失败时幂等回滚数据库与主程序；3）健康验收通过后原子更新维护脚本。
// 仅对使用官方默认 SQLite 的托管安装向下兼容放行，避免无辜阻断老用户通过控制台一键平滑升级。
var legacySafeManagedUpgradeMarkers = [][]byte{
	[]byte(`pause_races=stopped check_database "$dest/nexus_v2.db"`),
	[]byte(`rollback_switched_upgrade explicit`),
	[]byte(`mv -fT "$app/install.sh.new" "$app/install.sh"`),
}

func hasLegacySafeManagedUpgradeProtocol(raw []byte) bool {
	for _, marker := range legacySafeManagedUpgradeMarkers {
		if !bytes.Contains(raw, marker) {
			return false
		}
	}
	return true
}

// 远古版托管维护菜单失败时仅回滚主程序不回滚已迁移数据库。启动打开数据库前必须确认：
// 现有菜单已具备新协议标记，或（仅限默认 SQLite）已同时具备停服终态快照与数据库回滚能力，
// 或正处于新版安装器持有的独占验证锁与最终快照凭据保护下。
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
	// 传统路径手工部署的可执行文件没有维护菜单，直接放行。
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
	if hasLegacySafeManagedUpgradeProtocol(raw) {
		return nil
	}
	locked, err := validationLocked(exe)
	if err == nil && locked {
		return nil
	}
	return errors.New("旧维护菜单缺少安全升级协议，已在打开数据库前停止；请下载并核验目标正式版 install.sh 后使用 sudo bash install.sh --upgrade --tag <版本>")
}
