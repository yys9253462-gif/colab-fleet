package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const linuxPanelUpdateStaleTimeout = 35 * time.Minute

var errLinuxUpdateFileCorrupted = errors.New("更新状态文件已损坏")

// evaluateLinuxPanelUpdateState 统一评估 Linux 托管自更新状态文件与队列请求，
// 损坏的 status.json 对称降级为可重试 failed 态（不永久封禁更新），并对异常中断超时的 running 态按 updated_at 收敛。
func evaluateLinuxPanelUpdateState(
	statusData []byte,
	statusErr error,
	statusModTime time.Time,
	reqData []byte,
	reqErr error,
	currentVersion string,
	currentBootID string,
	now time.Time,
) panelUpdatePlatform {
	p := panelUpdatePlatform{Supported: true, State: "idle"}
	convergedTag := ""
	if statusErr == nil {
		var record struct {
			State        string `json:"status"`
			Tag, Message string
			BootID       string `json:"boot_id"`
			UpdatedAt    string `json:"updated_at"`
		}
		decodeErr := json.Unmarshal(statusData, &record)
		validTag := officialPanelTag(record.Tag) || (record.Tag == "" && record.State == "failed")
		if decodeErr == nil && validTag && (record.State == "running" || record.State == "succeeded" || record.State == "failed") {
			p.State = record.State
			p.Tag = record.Tag
			p.Message = record.Message
			if p.State == "running" {
				if record.BootID != "" && currentBootID != "" && strings.TrimSpace(currentBootID) != strings.TrimSpace(record.BootID) {
					convergedTag = p.Tag
					if canonicalPanelVersion(currentVersion) == p.Tag {
						p.State = "succeeded"
						p.Message = "主机重启后已运行目标版本。"
					} else {
						p.State = "failed"
						p.Message = "主机在更新期间重启，请核对服务状态后重试。"
					}
				} else {
					var updatedAt time.Time
					if t, ok := parseRFC3339Flexible(record.UpdatedAt); ok {
						updatedAt = t
					} else if !statusModTime.IsZero() {
						updatedAt = statusModTime.UTC()
					}
					if !updatedAt.IsZero() && now.UTC().Sub(updatedAt) > linuxPanelUpdateStaleTimeout {
						convergedTag = p.Tag
						if canonicalPanelVersion(currentVersion) == p.Tag && os.IsNotExist(reqErr) {
							p.State = "succeeded"
							p.Message = "已运行目标版本，超时的旧更新状态已自动收敛。"
						} else {
							p.State = "failed"
							p.Message = "上次更新任务已超时中断，请核对 sudo journalctl -u colab-fleet-update.service 后重试。"
						}
					}
				}
			}
		} else {
			// 与 Windows 端对称：损坏的状态记录降级为可重试 failed 态，绝不永久锁死面板自更新。
			p.State = "failed"
			p.Message = "更新服务状态文件已损坏，请核对 sudo journalctl -u colab-fleet-update.service 后重试更新。"
		}
	} else if errors.Is(statusErr, errLinuxUpdateFileCorrupted) {
		p.State = "failed"
		p.Message = "更新服务状态文件已损坏，请核对 sudo journalctl -u colab-fleet-update.service 后重试更新。"
	} else if !os.IsNotExist(statusErr) {
		p.Supported = false
		p.Hint = "无法读取更新服务状态，请检查更新服务的日志和文件权限。"
	}

	if !p.Supported {
		return p
	}
	if reqErr == nil {
		tag := strings.TrimSpace(string(reqData))
		if !officialPanelTag(tag) {
			p.Supported = false
			p.Hint = "更新队列中的版本无效，请检查更新服务日志。"
		} else if (p.State != "running" || p.Tag != tag) && convergedTag != tag {
			p.State = "queued"
			p.Tag = tag
			p.Message = "更新请求已提交，等待系统服务处理。"
		}
	} else if !os.IsNotExist(reqErr) {
		p.Supported = false
		p.Hint = "无法读取更新队列，请检查系统更新服务和目录权限。"
	}
	return p
}

type panelUpdatePlatform struct {
	Supported                 bool
	Hint, State, Tag, Message string
}

type panelPlatformInspector func(core.Settings) panelUpdatePlatform
type panelUpdateSubmitter func(context.Context, core.Settings, *db.Store, string) error

type PanelUpdateStatus struct {
	CurrentVersion   string             `json:"current_version"`
	Comparison       string             `json:"comparison" enum:"unknown,current,available,ahead"`
	Latest           *PanelReleaseInfo  `json:"latest,omitempty"`
	Releases         []PanelReleaseInfo `json:"releases" nullable:"false"`
	ReleasesURL      string             `json:"releases_url"`
	CheckedAt        string             `json:"checked_at"`
	CheckError       string             `json:"check_error"`
	Checking         bool               `json:"checking"`
	InstallSupported bool               `json:"install_supported"`
	InstallHint      string             `json:"install_hint"`
	InstallState     string             `json:"install_state" enum:"idle,queued,running,succeeded,failed"`
	InstallTag       string             `json:"install_tag"`
	InstallMessage   string             `json:"install_message"`
}

func (a *Application) panelUpdateStatus() PanelUpdateStatus {
	p := a.updates.inspect(a.Settings)
	if p.State == "" {
		p.State = "idle"
	}
	if a.Settings.Role != core.RoleAll || a.Settings.RedisURL != "" || a.Settings.DatabaseURL != "" {
		p.Supported = false
		p.Hint = "集群部署请使用当前部署流程升级全部实例。"
	}
	c := a.updates
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current == "" {
		p.Supported = false
		p.Hint = "当前为开发构建或非正式版本，请按原部署方式升级。"
	} else if !c.officialBuild {
		p.Supported = false
		p.Hint = "当前为带提交号的手动构建，可检查新版本，请按原部署方式升级。"
	}
	out := PanelUpdateStatus{CurrentVersion: core.Version, Comparison: "unknown", ReleasesURL: panelReleasesURL,
		Releases: []PanelReleaseInfo{}, Checking: c.inFlight != nil, InstallSupported: p.Supported, InstallHint: p.Hint, InstallState: p.State, InstallTag: p.Tag, InstallMessage: p.Message}
	if !c.cache.CheckedAt.IsZero() {
		out.CheckedAt = c.cache.CheckedAt.Format(time.RFC3339)
	}
	if c.lastError != nil {
		out.CheckError = c.lastError.Error()
	}
	if len(c.cache.Releases) > 0 {
		latest := c.cache.Releases[0]
		out.Latest = &latest
		out.Comparison = comparePanelVersions(c.current, latest.Tag)
		out.Releases = append(out.Releases, latest)
		for _, v := range c.cache.Releases[1:] {
			if comparePanelVersions(c.current, v.Tag) == "available" {
				out.Releases = append(out.Releases, v)
			}
		}
	}
	return out
}

// crossModeHandedOffRecheckSQL 匹配另一运行模式已交权、无心跳且不含待登记胜卡的留置补查任务（REV1-01）。
// 仅依赖既有表列与 racer.PendingWinnerSQL，不耦合其他分支新增 SQL 常量，兼容 SQLite 与 PostgreSQL。
const crossModeHandedOffRecheckSQL = `COALESCE(NULLIF(TRIM(mode),''),'live')<>? AND status IN ('cancelled','succeeded') AND COALESCE(owner_id,'')='' AND COALESCE(owner_heartbeat_at,'')='' AND NOT (` + racer.PendingWinnerSQL + `)`

func panelUpdateTasksIdle(ctx context.Context, store *db.Store) error {
	return panelUpdateTasksIdleInMode(ctx, store, "")
}

func panelUpdateTasksIdleInMode(ctx context.Context, store *db.Store, fallbackMode core.RuntimeMode) error {
	return panelUpdateTasksIdleWithUnsettled(ctx, store, fallbackMode, racer.UnsettledTaskSQL)
}

func panelUpdateTasksIdleWithUnsettled(ctx context.Context, store *db.Store, fallbackMode core.RuntimeMode, unsettledSQL string) error {
	if store == nil {
		return errors.New("无法核对抢卡、训练与模型部署任务，请稍后重试")
	}
	activeMode, err := core.ReadRuntimeMode(ctx, store.Reader(), fallbackMode)
	if err != nil {
		return errors.New("无法核对抢卡、训练与模型部署任务，请稍后重试")
	}
	var busy bool
	err = store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE (`+unsettledSQL+`
 AND (status IN ('cancelled','succeeded') OR max_attempts<>0 OR zero_cu_t4<>0 OR finished_at IS NOT NULL)
 AND NOT (`+crossModeHandedOffRecheckSQL+`))
 OR (`+racer.PendingWinnerSQL+`))
 OR EXISTS(SELECT 1 FROM training_jobs WHERE status IN ('preparing','training','saving'))
 OR EXISTS(SELECT 1 FROM recipe_deployments WHERE status IN ('deploying','starting','loading','downloading','pending','queued','stopping','reloading','reconfiguring'))`, string(activeMode)).Scan(&busy)
	if err != nil {
		return errors.New("无法核对抢卡、训练与模型部署任务，请稍后重试")
	}
	if busy {
		return errors.New("存在进行中的抢卡、训练或模型部署任务，请等任务结束后重试")
	}
	return nil
}

type panelUpdateInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
}
type panelInstallInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
	Body          struct {
		Tag string `json:"tag" maxLength:"48" doc:"管理员确认的正式版本标签"`
	}
}
type panelUpdateOutput struct{ Body PanelUpdateStatus }

func (a *Application) registerPanelUpdateRoutes(api huma.API) {
	tags := []string{"账单与系统治理"}
	huma.Register(api, huma.Operation{OperationID: "get-panel-updates", Method: http.MethodGet, Path: "/api/system/updates", Tags: tags, Summary: "查看程序版本、发行说明和安装进度"}, func(ctx context.Context, in *panelUpdateInput) (*panelUpdateOutput, error) {
		if _, err := auth.MustAuth(ctx, a.Auth, in.Authorization); err != nil {
			return nil, err
		}
		return &panelUpdateOutput{a.panelUpdateStatus()}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "check-panel-updates", Method: http.MethodPost, Path: "/api/system/updates/check", Tags: tags, Summary: "检查 GitHub 正式发行版本"}, func(ctx context.Context, in *panelUpdateInput) (*panelUpdateOutput, error) {
		if _, err := auth.MustAuth(ctx, a.Auth, in.Authorization); err != nil {
			return nil, err
		}
		// 失败信息连同上次成功结果一并交给界面。
		_ = a.updates.check(ctx, panelCheckCooldown)
		return &panelUpdateOutput{a.panelUpdateStatus()}, nil
	})
	huma.Register(api, huma.Operation{OperationID: "install-panel-update", Method: http.MethodPost, Path: "/api/system/updates/install", Tags: tags, Summary: "安装管理员确认的正式发行版本", DefaultStatus: http.StatusAccepted}, func(ctx context.Context, in *panelInstallInput) (*panelUpdateOutput, error) {
		if _, err := auth.MustAuth(ctx, a.Auth, in.Authorization); err != nil {
			return nil, err
		}
		out, err := a.requestPanelInstall(ctx, in.Body.Tag)
		if err != nil {
			return nil, err
		}
		return &panelUpdateOutput{out}, nil
	})
}

func (a *Application) requestPanelInstall(ctx context.Context, tag string) (PanelUpdateStatus, error) {
	var empty PanelUpdateStatus
	if a.shuttingDown.Load() {
		return empty, huma.Error503ServiceUnavailable("服务正在退出，暂不可提交更新请求")
	}
	if !officialPanelTag(tag) {
		return empty, huma.Error400BadRequest("请选择完整正式版本标签")
	}
	c := a.updates
	if !c.installing.TryLock() {
		return empty, huma.Error409Conflict("已有更新请求正在处理")
	}
	defer c.installing.Unlock()
	old := a.panelUpdateStatus()
	if !old.InstallSupported {
		return empty, huma.Error409Conflict(old.InstallHint)
	}
	if old.InstallState == "running" || old.InstallState == "queued" {
		return empty, huma.Error409Conflict("已有更新已提交，请查看安装进度")
	}
	if old.Latest == nil || old.Latest.Tag != tag || old.Comparison != "available" {
		return empty, huma.Error409Conflict("可用版本已变化，请重新检查并确认目标版本")
	}
	// 显式安装绕过 30 秒检查冷却，强制实时复核 GitHub 最新正式版本，防止安装前命中旧缓存。
	if err := c.check(ctx, 0); err != nil {
		return empty, huma.Error503ServiceUnavailable("无法确认 GitHub 正式发行版本，请稍后重试")
	}
	out := a.panelUpdateStatus()
	if !out.InstallSupported {
		return empty, huma.Error409Conflict(out.InstallHint)
	}
	if out.InstallState == "running" || out.InstallState == "queued" {
		return empty, huma.Error409Conflict("已有更新已提交，请查看安装进度")
	}
	if out.Latest == nil || out.Latest.Tag != tag || out.Comparison != "available" {
		return empty, huma.Error409Conflict("可用版本已变化，请重新查看发行说明")
	}
	if err := panelUpdateTasksIdleInMode(ctx, a.Store, a.Settings.Mode); err != nil {
		return empty, huma.Error409Conflict(err.Error())
	}
	if a.shuttingDown.Load() {
		return empty, huma.Error503ServiceUnavailable("服务正在退出，暂不可提交更新请求")
	}
	if err := c.enqueue(ctx, a.Settings, a.Store, tag); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return empty, huma.Error503ServiceUnavailable("提交更新请求已取消或超时，请稍后重试")
		}
		if errors.Is(err, os.ErrPermission) {
			return empty, huma.Error500InternalServerError(err.Error())
		}
		return empty, huma.Error409Conflict(err.Error())
	}

	if a.Store != nil && a.Store.SQL != nil {
		source := auth.MaskClientSource(appClientSourceFromCtx(ctx))
		metaRaw, _ := json.Marshal(map[string]any{
			"tag":             tag,
			"current_version": core.Version,
			"source":          source,
		})
		detail := fmt.Sprintf("管理员提交面板自更新安装请求（目标版本=%s，当前版本=%s）", tag, core.Version)
		auditID := "aud-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer auditCancel()
		if auditErr := db.RunWithRetry(auditCtx, 3, func() error {
			_, execErr := a.Store.SQL.ExecContext(
				auditCtx,
				`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
				 VALUES (?, 'admin', 'system.panel_update_install', ?, 'ok', ?, ?, ?)`,
				auditID, tag, detail, string(metaRaw), core.UTCNowISO(),
			)
			return execErr
		}); auditErr != nil {
			log.Printf("[星穹二代] 写入面板自更新安装安全审计失败（版本=%s，来源=%s）：%v", tag, source, auditErr)
		}
	}
	return a.panelUpdateStatus(), nil
}
