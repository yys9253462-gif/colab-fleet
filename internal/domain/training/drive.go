package training

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// DriveState 查询这张卡是否已挂载谷歌云盘。
func (s *Service) DriveState(ctx context.Context, nodeID string) DriveStatus {
	stdout, _, _, err := s.nodes.ExecNodeCommand(ctx, nodeID, `test -d /content/drive/MyDrive && echo MOUNTED || echo NO`, 45*time.Second)
	if err != nil {
		return DriveStatus{Message: "连接显卡失败：" + core.RedactSecrets(err.Error())}
	}
	if strings.Contains(stdout, "MOUNTED") {
		return DriveStatus{Mounted: true, Message: "谷歌云盘已挂载"}
	}
	return DriveStatus{Message: "谷歌云盘未挂载"}
}

// BeginDrive 开始挂载谷歌云盘，返回需要用户打开的授权链接。
func (s *Service) BeginDrive(ctx context.Context, nodeID string) (DriveStatus, error) {
	if st := s.DriveState(ctx, nodeID); st.Mounted {
		return st, nil
	}
	if err := s.requireLiveNode(ctx, nodeID); err != nil {
		return DriveStatus{}, err
	}
	if s.drive == nil {
		return DriveStatus{}, fmt.Errorf("%w: 当前环境不支持挂载谷歌云盘", ErrInvalid)
	}
	url, err := s.drive.BeginDriveMount(ctx, nodeID)
	if err != nil {
		return DriveStatus{}, err
	}
	if url == "" {
		return s.DriveState(ctx, nodeID), nil
	}
	return DriveStatus{AuthURL: url, Pending: true, Message: "请在新窗口打开谷歌授权页并同意，完成后点「我已授权」"}, nil
}

// FinishDrive 用户完成授权后继续挂载。
func (s *Service) FinishDrive(ctx context.Context, nodeID string) (DriveStatus, error) {
	if err := s.requireLiveNode(ctx, nodeID); err != nil {
		return DriveStatus{}, err
	}
	if s.drive == nil {
		return DriveStatus{}, fmt.Errorf("%w: 当前环境不支持挂载谷歌云盘", ErrInvalid)
	}
	if err := s.drive.FinishDriveMount(ctx, nodeID); err != nil {
		return DriveStatus{}, err
	}
	st := s.DriveState(ctx, nodeID)
	if !st.Mounted {
		return st, fmt.Errorf("%w: 云盘仍未挂载，请确认已在谷歌授权页点了「允许」后重试", ErrInvalid)
	}
	return st, nil
}
