package app

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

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

func panelUpdateTasksIdle(ctx context.Context, store *db.Store) error {
	if store == nil {
		return errors.New("无法核对抢卡和训练任务，请稍后重试")
	}
	var busy bool
	err := store.Reader().QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM racer_tasks WHERE status IN `+racer.ActiveTaskStatusesSQL+`)
 OR EXISTS(SELECT 1 FROM training_jobs WHERE status IN ('preparing','training','saving'))`).Scan(&busy)
	if err != nil {
		return errors.New("无法核对抢卡和训练任务，请稍后重试")
	}
	if busy {
		return errors.New("存在进行中的抢卡或训练任务，请等任务结束后重试")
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
	if err := c.check(ctx, panelCheckCooldown); err != nil {
		return empty, huma.Error503ServiceUnavailable("无法确认 GitHub 正式发行版本，请稍后重试")
	}
	out := a.panelUpdateStatus()
	if out.Latest == nil || out.Latest.Tag != tag || out.Comparison != "available" {
		return empty, huma.Error409Conflict("可用版本已变化，请重新查看发行说明")
	}
	if err := panelUpdateTasksIdle(ctx, a.Store); err != nil {
		return empty, huma.Error409Conflict(err.Error())
	}
	if err := c.enqueue(ctx, a.Settings, a.Store, tag); err != nil {
		return empty, huma.Error409Conflict(err.Error())
	}
	return a.panelUpdateStatus(), nil
}
