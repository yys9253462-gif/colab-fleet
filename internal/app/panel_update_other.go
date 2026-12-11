//go:build !linux && !windows

package app

import (
	"context"
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

func inspectPanelUpdate(core.Settings) panelUpdatePlatform {
	return panelUpdatePlatform{State: "idle", Hint: "请按当前平台的部署方式升级。"}
}
func enqueuePanelUpdate(context.Context, core.Settings, *db.Store, string) error {
	return errors.New("当前平台请按原部署方式升级")
}
