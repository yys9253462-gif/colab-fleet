package training

import (
	"context"
	"fmt"
	"io"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// 除入口外，每一次实际上传、执行和下载前再检查。排队期间可能切换运行模式。
func (s *Service) requireLiveNode(ctx context.Context, nodeID string) error {
	mode, err := core.ReadRuntimeMode(ctx, s.store.Reader(), s.mode)
	if err != nil {
		return fmt.Errorf("核对训练运行模式失败：%w", err)
	}
	if mode != core.ModeLive {
		return fmt.Errorf("%w: 演练模式不能执行真实训练或连接谷歌云盘", ErrInvalid)
	}
	var status string
	err = s.store.Reader().QueryRowContext(ctx, `SELECT status FROM pool_nodes WHERE id = ? AND mode = ?`, nodeID, mode).Scan(&status)
	if err != nil || status != "running" && status != "warm" {
		return fmt.Errorf("%w: 找不到当前模式下的在线训练节点", ErrInvalid)
	}
	return nil
}

type liveTrainingNodes struct {
	service *Service
	remote  NodeOps
}

func (n liveTrainingNodes) check(ctx context.Context, id string) error {
	if err := n.service.requireLiveNode(ctx, id); err != nil {
		return err
	}
	if n.remote == nil {
		return fmt.Errorf("%w: 未配置训练节点通道", ErrInvalid)
	}
	return nil
}
func (n liveTrainingNodes) ExecNodeCommand(ctx context.Context, id, command string, timeout time.Duration) (string, string, int, error) {
	if err := n.check(ctx, id); err != nil {
		return "", "", 0, err
	}
	return n.remote.ExecNodeCommand(ctx, id, command, timeout)
}
func (n liveTrainingNodes) UploadToNode(ctx context.Context, id, path string, r io.Reader) error {
	if err := n.check(ctx, id); err != nil {
		return err
	}
	return n.remote.UploadToNode(ctx, id, path, r)
}
func (n liveTrainingNodes) DownloadFromNode(ctx context.Context, id, path string, w io.Writer) error {
	if err := n.check(ctx, id); err != nil {
		return err
	}
	return n.remote.DownloadFromNode(ctx, id, path, w)
}
