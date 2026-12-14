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
	// terminalMaxPendingCommands 单条命令执行期间允许排队等待的后续有效命令上限。
	terminalMaxPendingCommands = 8
	// terminalSessionVerifyTimeout 单次复核管理员会话的数据库查询超时上限。
	terminalSessionVerifyTimeout = 5 * time.Second
	// terminalMaxTransientSessionErrors 数据库瞬时繁忙或锁竞争时最多连续宽容的复核次数。
	terminalMaxTransientSessionErrors = 3
)

// terminalExecHeartbeatInterval 长耗时命令执行期间向客户端下发应用层保活心跳帧的周期（单测可安全缩窄）。
var terminalExecHeartbeatInterval = 15 * time.Second

// terminalIdleSessionCheckInterval 空闲交互终端定期复核管理员会话有效性的周期（单测可独立缩窄）。
var terminalIdleSessionCheckInterval = 30 * time.Second

// terminalExecDrainTimeout 终端断开或强退时等待后台命令执行协程收尾的上限（单测可调整）。
var terminalExecDrainTimeout = 3 * time.Second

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
		if svc.RuntimeMode(req.Context()) == core.ModeLive && node.Mode == string(core.ModeSimulation) {
			writeWSError(w, http.StatusConflict, ErrSimulationNode.Error())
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

		// 终端是长连接：每条命令执行前与长命令心跳期均复核管理员会话，
		// 仅在明确吊销/过期或持续不可恢复故障时强断，对数据库瞬时繁忙宽容重试。
		verifySession := func(ctx context.Context) (bool, error) {
			return authSvc.VerifySessionHash(ctx, sessionHash)
		}
		svc.serveRegisteredTerminal(req.Context(), conn, node, sessionHash, verifySession)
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

// terminalSessionChecker 封装长连接周期会话复核：明确失效立即强断，瞬时数据库繁忙按上限宽容。
type terminalSessionChecker struct {
	verify          func(context.Context) (bool, error)
	maxTransient    int
	consecutiveErrs int
}

func newTerminalSessionChecker(verify func(context.Context) (bool, error)) *terminalSessionChecker {
	if verify == nil {
		return nil
	}
	return &terminalSessionChecker{
		verify:       verify,
		maxTransient: terminalMaxTransientSessionErrors,
	}
}

func (c *terminalSessionChecker) check(ctx context.Context) bool {
	if c == nil || c.verify == nil {
		return true
	}
	checkCtx, cancel := context.WithTimeout(ctx, terminalSessionVerifyTimeout)
	ok, err := c.verify(checkCtx)
	cancel()
	if err == nil {
		c.consecutiveErrs = 0
		return ok
	}
	if ctx.Err() != nil {
		return false
	}
	if isTransientSessionDBError(err) {
		c.consecutiveErrs++
		if c.consecutiveErrs <= c.maxTransient {
			// 数据库瞬时写锁繁忙不等于会话被吊销：宽容放行本次，下次心跳或命令再复核。
			return true
		}
	}
	return false
}

// checkBeforeExec 发起新命令前的会话复核：对超时失效关闭（不放行吊销会话继续下发新命令），仅对明确锁忙短重试一次。
func (c *terminalSessionChecker) checkBeforeExec(ctx context.Context) bool {
	if c == nil || c.verify == nil {
		return true
	}
	for attempt := 0; attempt < 2; attempt++ {
		checkCtx, cancel := context.WithTimeout(ctx, terminalSessionVerifyTimeout)
		ok, err := c.verify(checkCtx)
		cancel()
		if err == nil {
			c.consecutiveErrs = 0
			return ok
		}
		if ctx.Err() != nil || errors.Is(err, context.DeadlineExceeded) {
			return false
		}
		if !isTransientSessionDBError(err) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(120 * time.Millisecond):
		}
	}
	return false
}

func isTransientSessionDBError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "locked") ||
		strings.Contains(lower, "busy") ||
		strings.Contains(lower, "sqlite_busy") ||
		strings.Contains(lower, "sqlite_locked") ||
		strings.Contains(lower, "40p01") ||
		strings.Contains(lower, "40001") ||
		strings.Contains(lower, "deadlock") ||
		strings.Contains(lower, "could not serialize access") ||
		strings.Contains(lower, "too many connections") ||
		strings.Contains(lower, "try again")
}

// isAuxiliaryWSFrame 判断帧类型是否属于不产生命令执行的辅助控制帧（如心跳回包、窗口尺寸调整等）。
func isAuxiliaryWSFrame(frameType string) bool {
	switch frameType {
	case "", "exec", "input", "command", "cmd":
		return false
	default:
		return true
	}
}

// isExecutableWSFrame 判断解析后的终端输入是否属于需要入队或执行的有效命令帧。
func isExecutableWSFrame(cmd, frameType string) bool {
	return !isAuxiliaryWSFrame(frameType) && strings.TrimSpace(cmd) != ""
}

func serveTerminalLoop(ctx context.Context, conn *websocket.Conn, svc *Service, node NodeTarget, verifySession func(context.Context) (bool, error)) {
	serveTerminalSession(ctx, conn, svc, node, verifySession, nil)
}

func serveTerminalSession(ctx context.Context, conn *websocket.Conn, svc *Service, node NodeTarget, verifySession func(context.Context) (bool, error), revoked <-chan struct{}) {
	if !svc.acquireBgTask() {
		_ = conn.Close(websocket.StatusGoingAway, "服务正在优雅停机")
		return
	}
	defer svc.releaseBgTask()

	loopCtx, loopCancel := context.WithCancel(ctx)
	var bgWG sync.WaitGroup
	defer func() {
		loopCancel()
		bgWG.Wait()
	}()
	sessionChecker := newTerminalSessionChecker(verifySession)

	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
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

	expired := func() {
		_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效，终端已断开，请重新登录"})
		_ = conn.Close(websocket.StatusPolicyViolation, "会话已失效")
	}
	cwd := "/content"
	if strings.EqualFold(node.SourceType, "ssh") {
		cwd = ""
	}
	welcome := fmt.Sprintf("已接入节点「%s」（%s · %s），支持会话级目录保持；输入 help 查看内置指令，输入 exit 断开连接。", node.Name, node.GPUType, node.ID)
	if err := sendFrame(wsServerFrame{Type: "system", NodeID: node.ID, Message: welcome}); err != nil {
		return
	}

	// 只有一个读取协程。执行中仍接收取消、断开和心跳，有效命令有界排队并按接收顺序返回。
	incoming := make(chan []byte, 1)
	bgWG.Add(1)
	go func() {
		defer bgWG.Done()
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
	idleCheckInterval := terminalIdleSessionCheckInterval
	if idleCheckInterval <= 0 {
		idleCheckInterval = 30 * time.Second
	}
	idleSessionTicker := time.NewTicker(idleCheckInterval)
	defer idleSessionTicker.Stop()

	var pending [][]byte
	for {
		var data []byte
		if len(pending) > 0 {
			data, pending = pending[0], pending[1:]
		} else {
			select {
			case <-revoked:
				expired()
				return
			case data = <-incoming:
			case <-idleSessionTicker.C:
				if sessionChecker != nil && !sessionChecker.check(loopCtx) {
					_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），终端已断开，请重新登录"})
					_ = conn.Close(websocket.StatusPolicyViolation, "会话已失效")
					return
				}
				continue
			case <-loopCtx.Done():
				return
			}
		}
		if loopCtx.Err() != nil {
			return
		}
		cmd, lang, frameType := parseWSInput(data)
		if frameType == "cancel" {
			// 空闲态或迟到取消帧同样清空待执行队列，避免残留命令意外触发。
			pending = nil
			continue
		}
		if frameType == "invalid_json" {
			if sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "终端控制帧格式无效，已忽略"}) != nil {
				return
			}
			continue
		}
		if frameType == "ping" {
			if sessionChecker != nil && !sessionChecker.check(loopCtx) {
				_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），终端已断开，请重新登录"})
				_ = conn.Close(websocket.StatusPolicyViolation, "会话已失效")
				return
			}
			if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
				return
			}
			continue
		}
		if !isExecutableWSFrame(cmd, frameType) {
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

		if sessionChecker != nil && !sessionChecker.checkBeforeExec(loopCtx) {
			_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），终端已断开，请重新登录"})
			_ = conn.Close(websocket.StatusPolicyViolation, "会话已失效")
			return
		}

		select {
		case <-revoked:
			expired()
			return
		default:
		}
		// 处理纯 cd 目录切换并维护本终端会话的当前工作目录状态。
		execCode := cmd
		isPureCD := lang == "bash" && (cmd == "cd" || strings.HasPrefix(cmd, "cd ")) && !strings.ContainsAny(cmd, "\r\n;|&<>$()`")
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
		} else if lang == "python" && cwd != "" {
			execCode = fmt.Sprintf("import os as _nexus_os\n_nexus_os.chdir(%q)\n%s", cwd, cmd)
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
		// 一条命令对应一个取消上下文，收到回执后才调度下一条，且纳入服务与会话级 bgWG 优雅停机排水。
		type result struct {
			rec ExecutionRecord
			err error
		}
		if !svc.acquireBgTask() {
			_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "服务正在停机排水，请稍后重连终端"})
			return
		}
		finished := make(chan result, 1)
		runCtx, stop := context.WithCancel(loopCtx)
		bgWG.Add(1)
		go func(req ExecRequest) {
			defer bgWG.Done()
			defer svc.releaseBgTask()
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
		drainExec := func() {
			stop()
			ticker.Stop()
			drainWait := terminalExecDrainTimeout
			if drainWait <= 0 {
				drainWait = 3 * time.Second
			}
			timer := time.NewTimer(drainWait)
			defer timer.Stop()
			select {
			case <-finished:
			case <-timer.C:
			}
		}
		cancelled := false
	executing:
		for {
			select {
			case <-revoked:
				stop()
				ticker.Stop()
				expired()
				drainExec()
				return
			case <-loopCtx.Done():
				drainExec()
				return
			case <-ticker.C:
				if sessionChecker != nil && !sessionChecker.check(loopCtx) {
					stop()
					ticker.Stop()
					_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），运行中命令已停止，终端已断开"})
					_ = conn.Close(websocket.StatusPolicyViolation, "会话已失效")
					drainExec()
					return
				}
				if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
					drainExec()
					return
				}
			case msg := <-incoming:
				nextCmd, _, kind := parseWSInput(msg)
				switch kind {
				case "cancel":
					// 取消当前命令时同步清空等待队列，绝不自动误执行已排队的后续危险命令。
					cancelled = true
					pending = nil
					stop()
				case "ping":
					if sessionChecker != nil && !sessionChecker.check(loopCtx) {
						stop()
						ticker.Stop()
						_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "管理员会话已失效（已登出、改密或过期），运行中命令已停止，终端已断开"})
						_ = conn.Close(websocket.StatusPolicyViolation, "会话已失效")
						drainExec()
						return
					}
					if sendFrame(wsServerFrame{Type: "pong", NodeID: node.ID}) != nil {
						drainExec()
						return
					}
				default:
					// 过滤空帧、心跳回包、窗口尺寸调整与损坏控制帧，绝不计入 8 帧排队上限误杀长命令。
					if !isExecutableWSFrame(nextCmd, kind) {
						continue
					}
					if len(pending) >= terminalMaxPendingCommands {
						stop()
						ticker.Stop()
						_ = sendFrame(wsServerFrame{Type: "error", NodeID: node.ID, Message: "等待命令过多，终端已断开"})
						_ = conn.Close(websocket.StatusPolicyViolation, "等待命令过多")
						drainExec()
						return
					}
					pending = append(pending, msg)
				}
			case result := <-finished:
				select {
				case <-revoked:
					stop()
					ticker.Stop()
					expired()
					return
				default:
				}
				rec, execErr = result.rec, result.err
				wasCancelled := cancelled
				stop()
				ticker.Stop()
				// 若 execErr == nil，说明远端命令已真实执行成功并落库，严禁因 stop() 使 runCtx.Err()!=nil 而吞掉真实输出与 cwd 切换。
				if wasCancelled && execErr != nil && (errors.Is(execErr, context.Canceled) || runCtx.Err() != nil) {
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
			lines := strings.Split(strings.TrimSuffix(rec.Stdout, "\n"), "\n")
			if last := strings.TrimSuffix(lines[len(lines)-1], "\r"); strings.HasPrefix(last, "/") && !strings.ContainsAny(last, "\x00\r") {
				cwd = last
			}
		}

		outMsg := ""
		if cancelled {
			outMsg = "命令在取消前已完成执行，已清空后续排队命令"
		}
		if sendFrame(wsServerFrame{
			Type:       "output",
			NodeID:     node.ID,
			ExitCode:   &rec.ExitCode,
			Stdout:     rec.Stdout,
			Stderr:     rec.Stderr,
			Message:    outMsg,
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
		// 明显以 JSON 对象键形式开头但语法损坏的控制帧（如被截断的 resize/ping），绝不降级当作 bash 命令执行。
		rest := strings.TrimLeft(trimmed[1:], " \t\r\n")
		if strings.HasPrefix(rest, "\"") {
			return "", "bash", "invalid_json"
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

type terminalRegistration struct {
	once    sync.Once
	revoked chan struct{}
}

// DisconnectSessionTerminals 断开指定会话，或除保留会话之外的所有终端。
func (s *Service) DisconnectSessionTerminals(hash string, others bool) {
	s.terminals.Range(func(k, v any) bool {
		if (v.(string) == hash) != others {
			reg := k.(*terminalRegistration)
			reg.once.Do(func() { close(reg.revoked) })
		}
		return true
	})
}

func (svc *Service) serveRegisteredTerminal(ctx context.Context, conn *websocket.Conn, node NodeTarget, sessionHash string, verifySession func(context.Context) (bool, error)) {
	reg := &terminalRegistration{revoked: make(chan struct{})}
	svc.terminals.Store(reg, sessionHash)
	defer svc.terminals.Delete(reg)
	// 读协程依赖连接上下文。吊销只发信号，先完成错误帧和关闭握手，再结束读协程。
	check, cancel := context.WithTimeout(ctx, terminalSessionVerifyTimeout)
	ok, err := verifySession(check)
	cancel()
	select {
	case <-reg.revoked:
		ok, err = false, nil
	default:
	}
	if !ok || err != nil {
		code, message := websocket.StatusPolicyViolation, "管理员会话已失效，请重新登录"
		if err != nil {
			code, message = websocket.StatusTryAgainLater, "会话校验暂时不可用，请稍后重试"
		}
		data, _ := json.Marshal(wsServerFrame{Type: "error", NodeID: node.ID, Message: message, Timestamp: core.UTCNowISO()})
		writeCtx, done := context.WithTimeout(ctx, terminalSessionVerifyTimeout)
		_ = conn.Write(writeCtx, websocket.MessageText, data)
		done()
		_ = conn.Close(code, message)
		return
	}
	serveTerminalSession(ctx, conn, svc, node, verifySession, reg.revoked)
}
