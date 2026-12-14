package app

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"reflect"
	"runtime/debug"
	"strings"
	"time"
	"unicode"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/accounts"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/ledger"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/mcp"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/pool"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/proxies"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/racer"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/recipes"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/training"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/workbench"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/colab"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/web"
)

// NewOpenAPIOnly 构造仅用于离线导出完整十大领域 OpenAPI 3.1 契约文档的轻量路由实例（不触盘不占端口）。
func NewOpenAPIOnly() *Application {
	a := &Application{
		Settings:  core.Settings{Role: core.RoleAll, Mode: core.ModeLive},
		// 注入无存储纯内存认证服务占位，确保离线导出契约时完整注册全部管理员鉴权路由与组件定义。
		Auth:      auth.NewService(nil, 168),
		updates:   newPanelUpdateChecker(core.Version, core.BuildTime, ""),
		startedAt: time.Now(),
	}
	a.mountRoutes()
	return a
}

// domainAwareSchemaNamer 为不同领域中可能重名的结构体自动区分 OpenAPI 组件名，防止注册碰撞。
func domainAwareSchemaNamer(t reflect.Type, hint string) string {
	base := huma.DefaultSchemaNamer(t, hint)
	orig := t
	for orig.Kind() == reflect.Pointer {
		orig = orig.Elem()
	}
	pkgPath := orig.PkgPath()
	if pkgPath == "" {
		return base
	}
	parts := strings.Split(pkgPath, "/")
	pkg := parts[len(parts)-1]
	switch base {
	case "NodeOut":
		if pkg == "proxies" {
			return "ProxyNodeOut"
		}
		if pkg == "pool" {
			return "PoolNodeOut"
		}
	}
	return base
}

func (a *Application) mountRoutes() {
	r := chi.NewRouter()
	r.Use(a.requestIDAndSecurityHeadersMiddleware)
	r.Use(a.recoverPanicMiddleware)
	r.Use(a.clientSourceMiddleware)
	r.Use(a.apiGzipMiddleware)
	r.Use(a.sessionRevocationMiddleware)

	cfg := huma.DefaultConfig("星穹算力台二代接口契约", core.Version)
	cfg.Info.Description = "星穹算力台（Go + Vue 3 全原生单二进制二代）十大领域控制面与零拷贝推理数据面标准接口契约。"
	if a.isPublicDocsEnabled() {
		cfg.DocsPath = "/api/docs"
		cfg.OpenAPIPath = "/api/openapi"
		cfg.SchemasPath = "/api/schemas"
	} else {
		// 默认关闭公网接口文档与 OpenAPI 契约暴露，降低公网接口面侦察风险；
		// 同步移除默认 SchemaLink 钩子与转换器，杜绝响应中残留失效 $schema 字段与 Link 死链头（仍保留内存文档供离线导出）。
		cfg.DocsPath = ""
		cfg.OpenAPIPath = ""
		cfg.SchemasPath = ""
		cfg.CreateHooks = nil
		cfg.Transformers = nil
	}
	cfg.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", domainAwareSchemaNamer)

	api := humachi.New(r, cfg)

	// 1. 全角色通用：存活探针、就绪探针（含数据库与 Redis 总线验活），管理鉴权只对控制面注册。
	var busPing func(context.Context) error
	busKind := "memory"
	if a.Bus != nil {
		busPing = a.Bus.Ping
		if _, isRedis := a.Bus.(*bus.RedisBus); isRedis {
			busKind = "redis"
		}
	}
	auth.RegisterRoutes(api, a.Auth, auth.ReadinessProvider{
		InstanceID:     a.instanceID,
		StartedAt:      a.startedAt,
		Settings:       a.Settings,
		Store:          a.Store,
		BusPing:        busPing,
		BusKind:        busKind,
		IsShuttingDown: a.shuttingDown.Load,
	})

	// 2. 控制面角色（all / control）：挂载全部业务管理接口、实时流、交互终端与内嵌前端单页应用。
	if a.Settings.HasControl() {
		if a.Accounts != nil {
			r.Get(colab.OAuthCallbackPath, a.Accounts.OAuthCallback)
		}
		a.registerPanelUpdateRoutes(api)
		accounts.RegisterRoutes(api, a.Accounts, a.Auth)
		proxies.RegisterRoutes(api, a.Proxies, a.Auth)
		pool.RegisterRoutes(api, a.Pool, a.Auth)
		a.registerSSHHostPinRoutes(api)
		racer.RegisterRoutes(api, a.Racer, a.Auth)
		recipes.RegisterRoutes(api, a.Recipes, a.Auth)
		gateway.RegisterRoutes(api, a.Gateway, a.Auth)
		workbench.RegisterRoutes(api, a.Workbench, a.Auth)
		training.RegisterRoutes(api, a.Training, a.Auth)
		ledger.RegisterRoutes(api, a.Ledger, a.Auth)
		mcp.RegisterRoutes(api, a.MCP, a.Auth, a.Settings.PublicBaseURL)

		// SSE 仍由 chi 处理，单独登记契约以免 JSON 包装破坏事件流。
		api.OpenAPI().AddOperation(&huma.Operation{
			OperationID: "stream-racer-events", Method: "GET", Path: "/api/racer/stream", Summary: "订阅抢卡任务事件（使用一次性票据或管理员会话）",
			Parameters: []*huma.Param{
				{Name: "ticket", In: "query", Schema: &huma.Schema{Type: "string"}},
				{Name: "replay", In: "query", Schema: &huma.Schema{Type: "integer"}},
				{Name: "once", In: "query", Schema: &huma.Schema{Type: "boolean"}},
				{Name: "Authorization", In: "header", Schema: &huma.Schema{Type: "string"}},
			},
			Responses: map[string]*huma.Response{"200": {Description: "抢卡事件流", Content: map[string]*huma.MediaType{"text/event-stream": {Schema: &huma.Schema{Type: "string"}}}}, "401": {Description: "会话或票据无效"}, "503": {Description: "服务正在退出"}},
		})
		if a.Racer != nil {
			racer.MountSSE(r, a.Racer, a.Auth)
		}
		if a.Workbench != nil {
			workbench.MountWS(r, a.Workbench, a.Auth)
		}
		if a.Ledger != nil {
			ledger.MountCSVExport(r, a.Ledger, a.Auth)
		}
		if a.Training != nil {
			training.MountDownloads(r, a.Training, a.Auth)
		}
	}

	// 3. 推理数据面角色（all / gateway）：挂载零缓冲 /v1/* 多模态推理转发与 POST /mcp。
	if a.Settings.HasGateway() {
		if a.Gateway != nil {
			gateway.MountV1Routes(r, a.Gateway)
		}
		if a.MCP != nil {
			mcp.MountMCP(r, a.MCP)
		}
	}

	// 4. 全角色统一未知路径处理：/api*、/v1*、/mcp* 及非控制面角色统一返回标准 JSON 404，控制面非接口路径回退内嵌单页应用。
	var spa http.Handler
	if a.Settings.HasControl() {
		spa = web.NewSPAHandler()
	}
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		p := req.URL.Path
		isAPIPath := p == "/api" || strings.HasPrefix(p, "/api/") ||
			p == "/v1" || strings.HasPrefix(p, "/v1/") ||
			p == "/mcp" || strings.HasPrefix(p, "/mcp/")
		if spa == nil || isAPIPath {
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"detail":"接口不存在"}`))
			return
		}
		spa.ServeHTTP(w, req)
	})

	a.Router = r
	a.API = api
}

// registerSSHHostPinRoutes 挂载管理员查看与重置自有安全外壳显卡节点主机指纹的控制面接口。
func (a *Application) registerSSHHostPinRoutes(api huma.API) {
	type sshHostPinInput struct {
		Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
		ID            string `path:"id" doc:"自有安全外壳算力节点编号"`
	}
	type sshHostPinBody struct {
		NodeID      string `json:"node_id" doc:"算力节点编号"`
		Host        string `json:"host" doc:"规范化后的目标主机与端口"`
		Pinned      bool   `json:"pinned" doc:"是否已记录首次握手公钥指纹"`
		Corrupted   bool   `json:"corrupted,omitempty" doc:"已存主机指纹记录是否损坏（损坏时建议核实主机身份后重置指纹）"`
		Fingerprint string `json:"fingerprint,omitempty" doc:"已钉扎的公开主机指纹"`
		KeyType     string `json:"key_type,omitempty" doc:"已钉扎的公钥算法类型"`
		PinnedAt    string `json:"pinned_at,omitempty" doc:"首次钉扎时间"`
		Message     string `json:"message,omitempty" doc:"中文状态说明"`
	}
	type sshHostPinOutput struct {
		Body sshHostPinBody
	}
	type sshHostPinResetBody struct {
		OK              bool     `json:"ok" doc:"是否重置成功"`
		NodeID          string   `json:"node_id" doc:"算力节点编号"`
		Host            string   `json:"host" doc:"规范化后的目标主机与端口"`
		Cleared         bool     `json:"cleared" doc:"是否实际清除了历史已钉扎指纹"`
		AffectedNodeIDs []string `json:"affected_node_ids,omitempty" doc:"共享同一规范化主机与端口、同步失效隧道的全部自有安全外壳节点编号"`
		Message         string   `json:"message" doc:"中文操作回执"`
	}
	type sshHostPinResetOutput struct {
		Body sshHostPinResetBody
	}

	resolveSSHNodeTarget := func(ctx context.Context, nodeID string) (pool.NodeOut, string, int, string, error) {
		if a.Pool == nil || a.Store == nil {
			return pool.NodeOut{}, "", 0, "", huma.Error503ServiceUnavailable("算力池服务尚未就绪")
		}
		node, err := a.Pool.GetNode(ctx, nodeID)
		if err != nil {
			if errors.Is(err, pool.ErrNodeNotFound) {
				return pool.NodeOut{}, "", 0, "", huma.Error404NotFound("未找到指定的算力节点")
			}
			return pool.NodeOut{}, "", 0, "", huma.Error500InternalServerError("读取算力节点信息失败")
		}
		if !strings.EqualFold(node.SourceType, "ssh") || node.SSHHost == nil || strings.TrimSpace(*node.SSHHost) == "" {
			return pool.NodeOut{}, "", 0, "", huma.Error400BadRequest("仅自有安全外壳显卡节点支持主机指纹管理")
		}
		host := strings.TrimSpace(*node.SSHHost)
		port := 22
		if node.SSHPort > 0 {
			port = node.SSHPort
		}
		target, normErr := colab.NormalizeSSHHostTarget(host, port)
		if normErr != nil {
			return pool.NodeOut{}, "", 0, "", huma.Error400BadRequest("节点安全外壳目标地址格式不合法")
		}
		return node, host, port, target, nil
	}

	tags := []string{"显卡池"}
	huma.Register(api, huma.Operation{
		OperationID: "get-pool-node-ssh-host-pin",
		Method:      http.MethodGet,
		Path:        "/api/pool/nodes/{id}/ssh-host-pin",
		Summary:     "查看自有安全外壳显卡节点已钉扎的主机公钥指纹",
		Tags:        tags,
	}, func(ctx context.Context, in *sshHostPinInput) (*sshHostPinOutput, error) {
		if _, err := auth.MustAuth(ctx, a.Auth, in.Authorization); err != nil {
			return nil, err
		}
		node, host, port, target, err := resolveSSHNodeTarget(ctx, in.ID)
		if err != nil {
			return nil, err
		}
		pin, pinErr := GetSSHHostPin(ctx, a.Store, host, port)
		if pinErr != nil {
			if errors.Is(pinErr, ErrSSHHostPinCorrupted) {
				return &sshHostPinOutput{
					Body: sshHostPinBody{
						NodeID:    node.ID,
						Host:      target,
						Pinned:    true,
						Corrupted: true,
						Message:   "已存主机公钥指纹记录已损坏，连接已自动中止；请核实主机身份后重置指纹",
					},
				}, nil
			}
			return nil, huma.Error500InternalServerError("查询主机公钥指纹失败")
		}
		out := &sshHostPinOutput{
			Body: sshHostPinBody{
				NodeID: node.ID,
				Host:   target,
				Pinned: pin != nil,
			},
		}
		if pin != nil {
			out.Body.Fingerprint = pin.Fingerprint
			out.Body.KeyType = pin.KeyType
			out.Body.PinnedAt = pin.PinnedAt
		}
		return out, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "reset-pool-node-ssh-host-pin",
		Method:      http.MethodDelete,
		Path:        "/api/pool/nodes/{id}/ssh-host-pin",
		Summary:     "重置自有安全外壳显卡节点已钉扎的主机公钥指纹（用于主机重装或密钥轮换后重新首次信任）",
		Tags:        tags,
	}, func(ctx context.Context, in *sshHostPinInput) (*sshHostPinResetOutput, error) {
		if _, err := auth.MustAuth(ctx, a.Auth, in.Authorization); err != nil {
			return nil, err
		}
		node, host, port, target, err := resolveSSHNodeTarget(ctx, in.ID)
		if err != nil {
			return nil, err
		}

		// 重置前先记录旧指纹快照与所有共享同一规范化 host:port 的自有 SSH 节点，确保审计可溯源且同主机全节点联动断开重验。
		prevPin, prevErr := GetSSHHostPin(ctx, a.Store, host, port)
		prevCorrupted := errors.Is(prevErr, ErrSSHHostPinCorrupted)
		sharedIDs, listErr := ListSSHNodeIDsForHost(ctx, a.Store, host, port)
		if listErr != nil {
			log.Printf("[星穹二代] 查询共享主机 %s 的关联自有 SSH 节点失败（回退当前节点）：%v", target, listErr)
		}
		affectedIDs := make([]string, 0, len(sharedIDs)+1)
		affectedIDs = append(affectedIDs, node.ID)
		for _, id := range sharedIDs {
			if id != "" && id != node.ID {
				affectedIDs = append(affectedIDs, id)
			}
		}

		cleared, resetErr := ResetSSHHostPin(ctx, a.Store, host, port)
		if resetErr != nil {
			return nil, huma.Error500InternalServerError("重置主机公钥指纹失败")
		}
		// 同步失效本机与集群其他副本上全部共享该主机的节点路由缓存、远端观测缓存与长连接隧道，确保下次连接均重新握手钉扎。
		for _, nid := range affectedIDs {
			if a.bridge != nil {
				a.bridge.routeCache.dropNode(nid)
			}
			if a.Pool != nil {
				a.Pool.InvalidateRemoteNodeLocal(nid)
			}
			a.invalidateNodeTunnelBounded(nid)
			a.publishClusterControl(bus.ControlInvalidateNodeTunnel, nid)
		}

		source := auth.MaskClientSource(appClientSourceFromCtx(ctx))
		meta := map[string]any{
			"host":              target,
			"cleared":           cleared,
			"affected_node_ids": affectedIDs,
			"source":            source,
		}
		if prevPin != nil {
			meta["previous_fingerprint"] = prevPin.Fingerprint
			if prevPin.KeyType != "" {
				meta["previous_key_type"] = prevPin.KeyType
			}
		} else if prevCorrupted {
			meta["previous_corrupted"] = true
		}
		detail := fmt.Sprintf("管理员重置自有安全外壳节点主机指纹（目标=%s，受影响节点数=%d，历史记录已清除=%v）", target, len(affectedIDs), cleared)
		metaRaw, _ := json.Marshal(meta)
		auditID := "aud-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		auditCtx, auditCancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer auditCancel()
		if auditErr := db.RunWithRetry(auditCtx, 3, func() error {
			_, execErr := a.Store.SQL.ExecContext(auditCtx,
				`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
				 VALUES (?, 'admin', 'pool.ssh_host_pin_reset', ?, 'ok', ?, ?, ?)`,
				auditID, node.ID, detail, string(metaRaw), core.UTCNowISO(),
			)
			return execErr
		}); auditErr != nil {
			log.Printf("[星穹二代] 写入 SSH 主机指纹重置安全审计失败（节点=%s，目标=%s，来源=%s）：%v", node.ID, target, source, auditErr)
		}

		msg := "已清除该主机历史指纹并断开关联节点连接，下次连接将自动重新钉扎新公钥指纹"
		if !cleared {
			msg = "该主机当前尚无已钉扎的历史指纹，已刷新关联节点连接状态，下次连接将自动执行首次信任钉扎"
		}
		return &sshHostPinResetOutput{
			Body: sshHostPinResetBody{
				OK:              true,
				NodeID:          node.ID,
				Host:            target,
				Cleared:         cleared,
				AffectedNodeIDs: affectedIDs,
				Message:         msg,
			},
		}, nil
	})
}

type panicGuardResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
	hijacked    bool
}

func (w *panicGuardResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *panicGuardResponseWriter) WriteHeader(code int) {
	w.wroteHeader = true
	w.ResponseWriter.WriteHeader(code)
}

func (w *panicGuardResponseWriter) Write(p []byte) (int, error) {
	w.wroteHeader = true
	return w.ResponseWriter.Write(p)
}

func (w *panicGuardResponseWriter) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *panicGuardResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("底层响应写入器不支持连接劫持")
	}
	conn, rw, err := hj.Hijack()
	if err == nil {
		w.hijacked = true
		w.wroteHeader = true
	}
	return conn, rw, err
}

// sanitizePanicValue 对未捕获异常对象做全量凭据脱敏并清洗控制字符，防止敏感令牌或日志注入落盘。
func sanitizePanicValue(rec any) string {
	raw := fmt.Sprintf("%v", rec)
	redacted := colab.RedactSecrets(gateway.RedactSecretText(raw))
	var b strings.Builder
	b.Grow(len(redacted))
	for _, r := range redacted {
		if r == '\n' || r == '\r' || r == '\t' {
			b.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	out := strings.TrimSpace(b.String())
	if runes := []rune(out); len(runes) > 512 {
		return string(runes[:512]) + "…"
	}
	return out
}

// recoverPanicMiddleware 捕获业务处理器未预期异常，记录带请求标识的脱敏日志并返回标准 JSON 500；
// 始终以实现 Hijacker/Flusher/Unwrap 的安全写入器包装全部请求（不再依据不可信 Upgrade 头跳过包装）；
// 若已向客户端提交响应头但未劫持连接，则在记录日志后重新抛出 http.ErrAbortHandler 迫使底层中断连接，杜绝返回 200 + 损坏响应体。
func (a *Application) recoverPanicMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pw := &panicGuardResponseWriter{ResponseWriter: w}
		defer func() {
			rec := recover()
			if rec == nil {
				return
			}
			// Go 标准库用于静默中止连接的特殊哨兵异常，必须原样上抛。
			if rec == http.ErrAbortHandler {
				panic(rec)
			}
			reqID := strings.TrimSpace(w.Header().Get("X-Request-ID"))
			log.Printf("[星穹二代] HTTP 请求触发未捕获异常：request_id=%q method=%q path=%q err=%q\n%s",
				reqID, r.Method, r.URL.Path, sanitizePanicValue(rec), string(debug.Stack()))
			if pw.hijacked {
				return
			}
			if pw.wroteHeader {
				panic(http.ErrAbortHandler)
			}
			w.Header().Del("Content-Encoding")
			w.Header().Del("Content-Length")
			w.Header().Del("ETag")
			w.Header().Del("Content-Disposition")
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			body, _ := json.Marshal(map[string]string{
				"detail":     "服务器内部异常，请稍后重试",
				"request_id": reqID,
			})
			_, _ = w.Write(body)
		}()
		next.ServeHTTP(pw, r)
	})
}

type statusCaptureWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusCaptureWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *statusCaptureWriter) WriteHeader(code int) {
	if w.status == 0 {
		w.status = code
	}
	w.ResponseWriter.WriteHeader(code)
}

func (w *statusCaptureWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.ResponseWriter.Write(p)
}

func (w *statusCaptureWriter) Flush() {
	if fl, ok := w.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

func (w *statusCaptureWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, errors.New("底层响应写入器不支持连接劫持")
	}
	return hj.Hijack()
}

func isValidHexPrefix(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

// sessionRevocationMiddleware 监听管理员注销、改密与踢出会话的成功响应，立即断开本机及集群各副本对应的在线抢卡 SSE 实时事件流。
func (a *Application) sessionRevocationMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if a == nil || a.Racer == nil {
			next.ServeHTTP(w, r)
			return
		}
		p := r.URL.Path
		var kind string
		var targetHashes []string
		switch {
		case r.Method == http.MethodPost && p == "/api/auth/logout":
			kind = "logout"
		case r.Method == http.MethodPost && p == "/api/auth/change-password":
			kind = "revoke_others"
		case r.Method == http.MethodPost && p == "/api/auth/sessions/revoke-others":
			kind = "revoke_others"
		case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/auth/sessions/"):
			prefix := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(p, "/api/auth/sessions/")))
			if !strings.Contains(prefix, "/") && isValidHexPrefix(prefix) {
				kind = "revoke_prefix"
				if a.Store != nil && a.Store.SQL != nil {
					// 强制走主写库查询待踢会话，防止主从复制延迟导致刚签发的会话被漏查漏踢。
					rows, err := a.Store.SQL.QueryContext(
						r.Context(),
						`SELECT token_hash FROM admin_sessions WHERE revoked = 0 AND token_hash LIKE ?`,
						prefix+"%",
					)
					if err == nil {
						for rows.Next() {
							var h string
							if rows.Scan(&h) == nil && strings.TrimSpace(h) != "" {
								targetHashes = append(targetHashes, strings.TrimSpace(h))
							}
						}
						_ = rows.Close()
					}
				}
			}
		default:
			next.ServeHTTP(w, r)
			return
		}

		rawTok := auth.ExtractBearerToken(r.Header.Get("Authorization"))
		sw := &statusCaptureWriter{ResponseWriter: w}
		next.ServeHTTP(sw, r)
		if sw.status < 200 || sw.status >= 300 {
			return
		}
		switch kind {
		case "logout":
			if rawTok != "" {
				a.disconnectSessionStreamsCluster(core.HashToken(rawTok))
			}
		case "revoke_others":
			keepHash := ""
			if rawTok != "" {
				keepHash = core.HashToken(rawTok)
			}
			a.disconnectOtherSessionStreamsCluster(keepHash)
		case "revoke_prefix":
			for _, h := range targetHashes {
				a.disconnectSessionStreamsCluster(h)
			}
		}
	})
}

// ExportOpenAPIJSON 导出格式化后的完整 OpenAPI 3.1 契约 JSON，供前端自动生成强类型。
func (a *Application) ExportOpenAPIJSON() ([]byte, error) {
	return json.MarshalIndent(a.API.OpenAPI(), "", "  ")
}

// isPublicDocsEnabled 判定是否显式开启公网 /api/docs 与 /api/openapi.json 接口文档暴露（默认关闭，且仅控制面角色开放）。
func (a *Application) isPublicDocsEnabled() bool {
	return a.Settings.EnablePublicDocs && a.Settings.HasControl()
}
