package recipes

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// 远端回显可能包含下载地址、授权信息或脚本片段。仅返回白名单内的原因和排查建议。
type deploymentLaunchError struct{ message string }

func (e *deploymentLaunchError) Error() string { return e.message }

func describeLaunchFailure(port, code int, stdout, stderr string, err error, unsettled bool) *deploymentLaunchError {
	detail := strings.ToLower(redactSecrets(stdout) + "\n" + redactSecrets(stderr))
	if err != nil {
		detail += "\n" + strings.ToLower(redactSecrets(err.Error()))
	}
	reason := "远端没有返回可识别的原因，请在远端工作台检查运行目录和端口占用。"
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		reason = "等待远端执行结果超时，请先核对节点连接和进程状态。"
	case errors.Is(err, context.Canceled):
		reason = "请求被取消，请先核对节点上的启动进程。"
	case strings.Contains(detail, "[安全拦截]") || strings.Contains(detail, "严重拦截"):
		reason = "远端安全预检已拦截启动（可能存在运行目录/虚拟环境符号链接、属主异常或安全校验未通过），请检查节点目录权限与环境状态。"
	case strings.Contains(detail, "转写需要") && strings.Contains(detail, "ffmpeg") || strings.Contains(detail, "ffmpeg: command not found") || strings.Contains(detail, "ffmpeg not found"):
		reason = "目标节点缺少 FFmpeg，语音转写服务无法启动，请先在节点安装 FFmpeg 后重试。"
	case strings.Contains(detail, "创建独立隔离虚拟环境失败") || strings.Contains(detail, "虚拟环境可执行文件校验失败") || strings.Contains(detail, "ensurepip"):
		reason = "目标节点创建 Python 独立隔离虚拟环境失败，请确认节点已安装 uv 或兼容 Python 3.10~3.12 环境后重试。"
	case strings.Contains(detail, "argument list too long"):
		reason = "超出远端系统的命令长度限制，启动脚本未能正常执行。请检查面板版本和远端命令限制。"
	case strings.Contains(detail, "no space left on device") || strings.Contains(detail, "disk quota exceeded"):
		reason = "远端磁盘空间或文件配额不足，请在远端工作台检查可用空间。"
	case strings.Contains(detail, "permission denied") || strings.Contains(detail, "read-only file system") || strings.Contains(detail, "属主异常"):
		reason = "远端执行权限不足或目录不可写，请检查登录用户和运行目录权限。"
	case strings.Contains(detail, "address already in use") || strings.Contains(detail, "端口仍被占用"):
		reason = "目标端口已被占用，请检查现有服务或更换端口。"
	case err != nil:
		reason = "远端执行通道未正常返回，请检查节点连接和授权状态。"
	}
	if unsettled {
		reason += " 清理或状态回写未确认，重试前请先核对该端口。"
	}
	return &deploymentLaunchError{message: fmt.Sprintf("远端启动脚本执行失败（端口 %d，退出码 %d）。%s", port, code, reason)}
}
