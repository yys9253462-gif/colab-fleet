//go:build linux

package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const panelUpdateInbox = "/run/colab-fleet-update/inbox"
const panelUpdateStatusPath = "/var/lib/colab-fleet-updater/status.json"
const panelUpdateEnableHint = "使用官方 VPS 安装器升级后，运行 sudo colab-fleet --enable-panel-updates 开启面板更新。"

func linuxManagedPanel(settings core.Settings) bool {
	if filepath.Clean(settings.DataDir) != "/var/lib/colab-nexus-v2" || filepath.Clean(settings.DBPath) != "/var/lib/colab-nexus-v2/nexus_v2.db" {
		return false
	}
	exe, err := os.Stat("/proc/self/exe")
	if err != nil {
		return false
	}
	expected, err := os.Stat("/opt/colab-nexus-v2/colab-nexus")
	return err == nil && os.SameFile(exe, expected)
}

func linuxUpdateEnabled() bool {
	marker, err := os.Lstat("/run/colab-fleet-update/enabled")
	if err != nil || !marker.Mode().IsRegular() || marker.Mode().Perm()&0o002 != 0 {
		return false
	}
	inbox, err := os.Lstat(panelUpdateInbox)
	return err == nil && inbox.IsDir() && inbox.Mode().Perm()&0o002 == 0
}

func readUpdateFile(path string) ([]byte, time.Time, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, time.Time{}, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, time.Time{}, err
	}
	if !fi.Mode().IsRegular() || fi.Size() > 8192 {
		return nil, fi.ModTime(), errLinuxUpdateFileCorrupted
	}
	data, readErr := io.ReadAll(io.LimitReader(f, 8192))
	return data, fi.ModTime(), readErr
}

func inspectPanelUpdate(settings core.Settings) panelUpdatePlatform {
	if !linuxManagedPanel(settings) {
		return panelUpdatePlatform{Hint: "当前使用手工或容器部署，请按原部署方式升级。", State: "idle"}
	}
	if !linuxUpdateEnabled() {
		return panelUpdatePlatform{Hint: panelUpdateEnableHint, State: "idle"}
	}
	statusData, statusMod, statusErr := readUpdateFile(panelUpdateStatusPath)
	reqData, _, reqErr := readUpdateFile(filepath.Join(panelUpdateInbox, "request"))
	bootRaw, _ := os.ReadFile("/proc/sys/kernel/random/boot_id")
	return evaluateLinuxPanelUpdateState(
		statusData, statusErr, statusMod,
		reqData, reqErr,
		core.Version, strings.TrimSpace(string(bootRaw)), time.Now(),
	)
}

func enqueuePanelUpdate(ctx context.Context, settings core.Settings, _ *db.Store, tag string) error {
	if !officialPanelTag(tag) || !linuxManagedPanel(settings) || !linuxUpdateEnabled() {
		return errors.New("当前实例尚未启用面板更新")
	}
	return queueLinuxPanelUpdate(ctx, panelUpdateInbox, tag)
}
func queueLinuxPanelUpdate(ctx context.Context, inbox, tag string) error {
	f, err := os.CreateTemp(inbox, ".request-*")
	if err != nil {
		return fmt.Errorf("无法写入更新队列，请检查更新目录权限：%w", err)
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(tag + "\n")
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return fmt.Errorf("保存更新请求失败，请稍后重试：%w", err)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	// 同目录硬链接原子发布完整请求；队列中已有请求时绝不覆盖。
	err = os.Link(f.Name(), filepath.Join(inbox, "request"))
	if os.IsExist(err) {
		return errors.New("已有更新在排队，请查看安装进度")
	}
	if err != nil {
		return fmt.Errorf("提交更新失败，请检查更新目录权限：%w", err)
	}
	return nil
}
