//go:build linux

package app

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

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
	if err != nil || !marker.Mode().IsRegular() {
		return false
	}
	inbox, err := os.Lstat(panelUpdateInbox)
	return err == nil && inbox.IsDir()
}

func readUpdateFile(path string) ([]byte, error) {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() || fi.Size() > 8192 {
		return nil, errors.New("更新状态文件无效")
	}
	return io.ReadAll(io.LimitReader(f, 8192))
}

func inspectPanelUpdate(settings core.Settings) panelUpdatePlatform {
	if !linuxManagedPanel(settings) {
		return panelUpdatePlatform{Hint: "当前使用手工或容器部署，请按原部署方式升级。", State: "idle"}
	}
	if !linuxUpdateEnabled() {
		return panelUpdatePlatform{Hint: panelUpdateEnableHint, State: "idle"}
	}
	p := panelUpdatePlatform{Supported: true, State: "idle"}
	data, err := readUpdateFile(panelUpdateStatusPath)
	if err == nil {
		var record struct {
			State        string `json:"status"`
			Tag, Message string
			BootID       string `json:"boot_id"`
		}
		decodeErr := json.Unmarshal(data, &record)
		validTag := officialPanelTag(record.Tag) || (record.Tag == "" && record.State == "failed")
		if decodeErr == nil && validTag && (record.State == "running" || record.State == "succeeded" || record.State == "failed") {
			p.State = record.State
			p.Tag = record.Tag
			p.Message = record.Message
			if p.State == "running" && record.BootID != "" {
				boot, bootErr := os.ReadFile("/proc/sys/kernel/random/boot_id")
				if bootErr == nil && strings.TrimSpace(string(boot)) != record.BootID {
					if canonicalPanelVersion(core.Version) == p.Tag {
						p.State = "succeeded"
						p.Message = "主机重启后已运行目标版本。"
					} else {
						p.State = "failed"
						p.Message = "主机在更新期间重启，请核对服务状态后重试。"
					}
				}
			}
		} else {
			p.Supported = false
			p.Hint = "更新服务状态文件异常，请检查 sudo journalctl -u colab-fleet-update.service。"
		}
	} else if !os.IsNotExist(err) {
		p.Supported = false
		p.Hint = "无法读取更新服务状态，请检查更新服务的日志和文件权限。"
	}
	req, err := readUpdateFile(filepath.Join(panelUpdateInbox, "request"))
	if err == nil {
		tag := strings.TrimSpace(string(req))
		if !officialPanelTag(tag) {
			p.Supported = false
			p.Hint = "更新队列中的版本无效，请检查更新服务日志。"
		} else if p.State != "running" || p.Tag != tag {
			p.State = "queued"
			p.Tag = tag
			p.Message = "更新请求已提交，等待系统服务处理。"
		}
	} else if !os.IsNotExist(err) {
		p.Supported = false
		p.Hint = "无法读取更新队列，请检查系统更新服务和目录权限。"
	}
	return p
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
		return errors.New("无法写入更新队列，请检查更新目录权限")
	}
	defer os.Remove(f.Name())
	_, err = f.WriteString(tag + "\n")
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return errors.New("保存更新请求失败，请稍后重试")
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
		return errors.New("提交更新失败，请检查更新目录权限")
	}
	return nil
}
