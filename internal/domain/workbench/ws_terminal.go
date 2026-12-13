// 包 workbench 的交互式网页终端 WebSocket 端点实现（基于 github.com/coder/websocket 与一次性 nxt_ 票据校验）。
package workbench

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

const (
	// terminalIdleTimeout 终端无交互空闲自动断连超时，防止反向代理下僵尸连接长期占内存。
	terminalIdleTimeout = 30 * time.Minute
	// terminalMaxMessageBytes 单帧命令最大允许字节数（64 KB）。
	terminalMaxMessageBytes = 64 * 1024
)

// terminalExecHeartbeatInterval 长耗时命令执行期间向客户端下发应用层保活心跳帧的周期（单测可安全缩窄）。
var terminalExecHeartbeatInterval = 15 * time.Second

type wsClientFrame struct {
	Type     string `json:"type"`
	Command  string `json:"command"`
	Data     string `json:"data"`
	Language string `json:"language"`
}

type wsServerFrame struct {
	Type       string `json:"type"`
	NodeID     string `json:"node_id,omitempty"`
	ExitCode   *int   `json:"exit_code,omitempty"`
	Stdout     string `json:"stdout,omitempty"`
	Stderr     string `json:"stderr,omitempty"`
	Message    string `json:"message,omitempty"`
	DurationMS int64  `json:"duration_ms,omitempty"`
	Timestamp  string `json:"timestamp"`
}

// MountWS 将基于 coder/websocket 的交互式远程终端挂载到 /api/workbench/ws/{node_id}，
// 同时兼容一代反代路由别名 /api/workbench/{node_id}/terminal，确保平滑切换无需改写已有反代配置。
func MountWS(r chi.Router, svc *Service, authSvc *auth.Service) {
	handler := func(w http.ResponseWriter, req *http.Request) {
		sessionHash, authed := authenticateWSRequest(req.Context(), authSvc, req)
		if !authed {
			writeWSError(w, http.StatusUnauthorized, "终端鉴权失败：请提供有效的一次性流票据或管理员会话令牌")
			return
		}
		select {
		case <-svc.ShutdownCh():
			writeWSError(w, http.StatusServiceUnavailable, "服务正在停机排水，请稍后重连终端")
			return
		default:
		}

		nodeID := strings.TrimSpace(chi.URLParam(req, "node_id"))
		node, err := svc.GetNode(req.Context(), nodeID)
		if err != nil {
			if errors.Is(err, ErrNodeNotFound) {
				writeWSError(w, http.StatusNotFound, ErrNodeNotFound.Error())
				return
			}
			writeWSError(w, http.StatusInternalServerError, "查询终端目标节点失败")
			return
		}
		if node.Status == "stopped" {
			writeWSError(w, http.StatusConflict, ErrNodeStopped.Error())
			return
		}

		conn, err := websocket.Accept(w, req, &websocket.AcceptOptions{
			InsecureSkipVerify: true, // 同源与反代子域统一由一次性票据/会话把关
		})
		if err != nil {
			return
		}
		defer conn.Close(websocket.StatusNormalClosure, "终端会话结束")
		conn.SetReadLimit(terminalMaxMessageBytes)

		// 终端是长连接：每条命令执行前复核管理员会话，登出、改密或会话过期后立即断开，不能只在升级时校验一次。
		sessionValid := func(ctx context.Context) bool {
			ok, vErr := authSvc.VerifySessionHash(ctx, sessionHash)
			return vErr == nil && ok
		}
		serveTerminalLoop(req.Context(), conn, svc, node, sessionValid)
	}
	r.Get("/api/workbench/ws/{node_id}", handler)
	r.Get("/api/workbench/{node_id}/terminal", handler)
}

const (
	// cwdFallbackSuffix 纯 cd 命令的目录包装：记录目录失效时回退家目录。
	cwdFallbackSuffix = " 2>/dev/null || cd ~; } && "
	// cwdGuardSuffix 普通命令的目录包装：记录目录失效时拒绝执行并提示。
	cwdGuardSuffix = " 2>/dev/null || { echo '当前工作目录已不存在，请先 cd 到有效目录' >&2; exit 1; }; "
)

// unwrapTerminalCwd 把终端的目录包装还原为 "cd 目录 && 命令"，供演练沙箱解析。
func unwrapTerminalCwd(cmd string) string {
	if strings.HasPrefix(cmd, "{ cd ") {
		if i := strings.Index(cmd, cwdFallbackSuffix); i > 0 {
			return "cd " + cmd[len("{ cd "):i] + " && " + cmd[i+len(cwdFallbackSuffix):]
		}
	}
	if strings.HasPrefix(cmd, "cd ") {
		if i := strings.Index(cmd, cwdGuardSuffix); i > 0 {
			return cmd[:i] + " && " + cmd[i+len(cwdGuardSuffix):]
		}
	}
	return cmd
}

func authenticateWSRequest(ctx context.Context, authSvc *auth.Service, r *http.Request) (string, bool) {
	if authSvc == nil {
		return "", false
	}
	if ticket := strings.TrimSpace(r.URL.Query().Get("ticket")); ticket != "" {
		return authSvc.ConsumeStreamTicketSession(ctx, ticket, "workbench_ws")
	}
	if raw := auth.ExtractBearerToken(r.Header.Get("Authorization")); raw != "" {
		ok, err := authSvc.VerifySession(ctx, raw)
		if err == nil && ok {
			return core.HashToken(raw), true
		}
	}
	return "", false
}

func serveTerminalLoop(ctx context.Context, conn *websocket.Conn, svc *Service, node NodeTarget, sessionValid func(context.Context) bool) {
	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()
	go func() {
		select {
		case <-svc.ShutdownCh():
			loopCancel()
			_ = conn.Close(websocket.StatusGoingAway, "服务正在优雅停机")
		case <-loopCtx.Done():
		}
	}()

	var writeMu sync.Mutex
	sendFrame := func(frame wsServerFrame) error {
		frame.Timestamp = core.UTCNowISO()
		raw, err := json.Marshal(frame)
		if err != nil {
			return err
		}
		writeMu.Lock()
		defer writeMu.Unlock()
		writeCtx, cancel := context.WithTimeout(loopCtx, 10*time.Second)
		defer cancel()
		return conn.Write(writeCtx, websocket.MessageText, raw)
	}

	cwd := "/content"
	if strings.EqualFold(node.SourceType, "ssh") {
		cwd = ""
	}
	welcome := fmt.Sprintf("已接入节点「%s」（%s · %s），支持会话级目录保持；输入 help 查看内置指令，输入 exit 断开连接。", node.Name, node.GPUType, node.ID)
	if err := sendFrame(wsServerFrame{Type: "system", NodeID: node.ID, Message: welcome}); err != nil {
		return
	}

	// 只有一个读取协程。执行中仍接收取消、断开和心跳，普通命令有界排队并按接收顺序返回。
	incoming := make(chan []byte, 1)
	go func() {
		defer loopCancel()
		for {
			readCtx, cancel := context.WithTimeout(loopCtx, terminalIdleTimeout)
			typ, data, err := conn.Read(readCtx)
			cancel()
			if err != nil {
				return
			}
			if typ != websocket.MessageText {
				continue
			}
			select {
			case incoming <- data:
			case <-loopCtx.Done():
				return
			}
		}
	}()
	var pending [][]byte
	for {
		var data []byte
		if len(pending) > 0 {
			data, pending = pending[0], pending[1:]
		} else {
			select {
			case data = <-incoming:
			case <-loopCtx.Done():
				return
			}
		}
		if loopCtx.Err() != nil {
			return
		}
		cmd, lang, frameType := parseWSInput(data)
		if frameType == "cancel" {
			continue
		}
		if frameType == "ping" {
			if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
				return
			}
			continue
		}
		if cmd == "" {
			continue
		}

		lower := strings.ToLower(cmd)
		switch lower {
		case "clear", "cls":
			if sendFrame(wsServerFrame{Type: "clear", NodeID: node.ID, Message: "屏幕已清空"}) != nil {
				return
			}
			continue
		case "help":
			helpText := "内置快捷指令：help（帮助）、clear（清屏）、exit（安全断开）；cd 命令会自动保持当前会话工作目录。"
			if sendFrame(wsServerFrame{Type: "system", NodeID: node.ID, Message: helpText}) != nil {
				return
			}
			continue
		case "exit", "quit":
			_ = sendFrame(wsServerFrame{Type: "system", NodeID: node.ID, Message: "正在断开交互终端会话，再见"})
			_ = conn.Close(websocket.StatusNormalClosure, "用户主动退出终端")
			return
		}

		if sessionValid != nil && !sessionValid(loopCtx) {
			_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），终端已断开，请重新登录"})
			_ = conn.Close(websocket.StatusPolicyViolation, "会话已失效")
			return
		}

		// 处理纯 cd 目录切换并维护本终端会话的当前工作目录状态。
		execCode := cmd
		isPureCD := lang == "bash" && (cmd == "cd" || strings.HasPrefix(cmd, "cd ")) && !strings.ContainsAny(cmd, "\n;|&")
		if isPureCD {
			cmd = trimCDComment(cmd)
			if cwd != "" {
				// 记录的目录可能已被删除：回退到家目录再执行 cd，避免会话永久卡死在无效目录。
				execCode = fmt.Sprintf("{ cd %s"+cwdFallbackSuffix+"%s && pwd", shellSingleQuote(cwd), cmd)
			} else {
				execCode = cmd + " && pwd"
			}
		} else if lang == "bash" && cwd != "" {
			// 非 cd 命令仍要求在记录目录内执行（不能悄悄换目录跑 rm 等命令），目录失效时给出明确提示。
			execCode = fmt.Sprintf("cd %s"+cwdGuardSuffix+"%s", shellSingleQuote(cwd), cmd)
		}

		var options struct {
			Timeout int `json:"timeout_seconds"`
		}
		if strings.HasPrefix(strings.TrimSpace(string(data)), "{") {
			_ = json.Unmarshal(data, &options)
		}
		if options.Timeout < 0 || options.Timeout > MaxExecTimeoutSec {
			if sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "执行时限须为 1 至 600 秒"}) != nil {
				return
			}
			continue
		}
		// 一条命令对应一个取消上下文，收到回执后才调度下一条。
		type result struct {
			rec ExecutionRecord
			err error
		}
		finished := make(chan result, 1)
		runCtx, stop := context.WithCancel(loopCtx)
		go func(req ExecRequest) {
			rec, err := svc.ExecCode(runCtx, node.ID, req)
			finished <- result{rec, err}
		}(ExecRequest{Language: lang, Code: execCode, TimeoutSeconds: options.Timeout})
		var rec ExecutionRecord
		var execErr error
		interval := terminalExecHeartbeatInterval
		if interval <= 0 {
			interval = 15 * time.Second
		}
		ticker := time.NewTicker(interval)
		cancelled := false
	executing:
		for {
			select {
			case <-loopCtx.Done():
				stop()
				ticker.Stop()
				return
			case <-ticker.C:
				if sessionValid != nil && !sessionValid(loopCtx) {
					stop()
					ticker.Stop()
					_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "无法确认管理员会话，命令已停止"})
					return
				}
				if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
					stop()
					ticker.Stop()
					return
				}
			case msg := <-incoming:
				_, _, kind := parseWSInput(msg)
				switch kind {
				case "cancel":
					cancelled = true
					stop()
				case "ping":
					if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
						stop()
						ticker.Stop()
						return
					}
				default:
					if len(pending) >= 8 {
						stop()
						ticker.Stop()
						_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "等待命令过多，终端已断开"})
						return
					}
					pending = append(pending, msg)
				}
			case result := <-finished:
				rec, execErr = result.rec, result.err
				stop()
				ticker.Stop()
				if cancelled && errors.Is(execErr, context.Canceled) {
					execErr = errors.New("本次命令已取消")
				}
				break executing
			}
		}
		if execErr != nil {
			if sendFrame(wsServerFrame{
				Type:    "error",
				NodeID:  node.ID,
				Message: execErr.Error(),
			}) != nil {
				return
			}
			continue
		}
		if isPureCD && rec.ExitCode == 0 {
			lines := strings.Split(strings.TrimSpace(rec.Stdout), "\n")
			if last := strings.TrimSpace(lines[len(lines)-1]); last != "" {
				cwd = last
			}
		}

		if sendFrame(wsServerFrame{
			Type:       "output",
			NodeID:     node.ID,
			ExitCode:   &rec.ExitCode,
			Stdout:     rec.Stdout,
			Stderr:     rec.Stderr,
			DurationMS: rec.DurationMS,
		}) != nil {
			return
		}
	}
}

func trimCDComment(cmd string) string {
	var quote byte
	for i := 0; i < len(cmd); i++ {
		ch := cmd[i]
		if ch == '\\' && quote != '\'' {
			i++
			continue
		}
		if quote != 0 {
			if ch == quote {
				quote = 0
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			continue
		}
		if ch == '#' && i > 0 && (cmd[i-1] == ' ' || cmd[i-1] == '\t') {
			return strings.TrimSpace(cmd[:i])
		}
	}
	return cmd
}

func shellSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func parseWSInput(raw []byte) (cmd, lang, frameType string) {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" {
		return "", "bash", ""
	}
	if strings.HasPrefix(trimmed, "{") {
		var f wsClientFrame
		if json.Unmarshal([]byte(trimmed), &f) == nil {
			ft := strings.ToLower(strings.TrimSpace(f.Type))
			if ft == "ping" {
				return "", "bash", "ping"
			}
			c := strings.TrimSpace(f.Command)
			if c == "" {
				c = strings.TrimSpace(f.Data)
			}
			l := strings.ToLower(strings.TrimSpace(f.Language))
			if l == "" {
				l = "bash"
			}
			return c, l, ft
		}
	}
	return trimmed, "bash", "exec"
}

func writeWSError(w http.ResponseWriter, statusCode int, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(statusCode)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"detail": message,
	})
}
