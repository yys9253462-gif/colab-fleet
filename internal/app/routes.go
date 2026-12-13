package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"reflect"
	"runtime/debug"
	"strings"
	"time"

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

	// 4. 全角色统一未知路径处理：/api/*、/v1/* 及非控制面角色统一返回标准 JSON 404，控制面非接口路径回退内嵌单页应用。
	var spa http.Handler
	if a.Settings.HasControl() {
		spa = web.NewSPAHandler()
	}
	r.NotFound(func(w http.ResponseWriter, req *http.Request) {
		if spa == nil || strings.HasPrefix(req.URL.Path, "/api/") || strings.HasPrefix(req.URL.Path, "/v1/") {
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
		Fingerprint string `json:"fingerprint,omitempty" doc:"已钉扎的公开主机指纹"`
		KeyType     string `json:"key_type,omitempty" doc:"已钉扎的公钥算法类型"`
		PinnedAt    string `json:"pinned_at,omitempty" doc:"首次钉扎时间"`
	}
	type sshHostPinOutput struct {
		Body sshHostPinBody
	}
	type sshHostPinResetBody struct {
		OK      bool   `json:"ok" doc:"是否重置成功"`
		NodeID  string `json:"node_id" doc:"算力节点编号"`
		Host    string `json:"host" doc:"规范化后的目标主机与端口"`
		Cleared bool   `json:"cleared" doc:"是否实际清除了历史已钉扎指纹"`
		Message string `json:"message" doc:"中文操作回执"`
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
		cleared, resetErr := ResetSSHHostPin(ctx, a.Store, host, port)
		if resetErr != nil {
			return nil, huma.Error500InternalServerError("重置主机公钥指纹失败")
		}
		// 同步失效本机与集群其他副本的节点隧道与路由缓存，确保下次连接立即按最新主机公钥重新握手钉扎。
		if a.bridge != nil {
			a.bridge.routeCache.dropNode(node.ID)
		}
		if a.Tunnels != nil {
			a.Tunnels.InvalidateNode(node.ID)
		}
		a.publishClusterControl(bus.ControlInvalidateNodeTunnel, node.ID)

		detail := fmt.Sprintf("管理员重置自有安全外壳节点主机指纹（目标=%s，历史记录已清除=%v）", target, cleared)
		metaRaw, _ := json.Marshal(map[string]any{"host": target, "cleared": cleared})
		auditID := "aud-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
		_ = db.RunWithRetry(ctx, 3, func() error {
			_, execErr := a.Store.SQL.ExecContext(ctx,
				`INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
				 VALUES (?, 'admin', 'pool.ssh_host_pin_reset', ?, 'ok', ?, ?, ?)`,
				auditID, node.ID, detail, string(metaRaw), core.UTCNowISO(),
			)
			return execErr
		})

		msg := "已清除该主机历史指纹，下次连接将自动重新钉扎新公钥指纹"
		if !cleared {
			msg = "该主机当前尚无已钉扎的历史指纹，下次连接将自动执行首次信任钉扎"
		}
		return &sshHostPinResetOutput{
			Body: sshHostPinResetBody{
				OK:      true,
				NodeID:  node.ID,
				Host:    target,
				Cleared: cleared,
				Message: msg,
			},
		}, nil
	})
}

type panicGuardResponseWriter struct {
	http.ResponseWriter
	wroteHeader bool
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

// recoverPanicMiddleware 捕获业务处理器未预期异常，记录带请求标识的脱敏日志并返回标准 JSON 500；
// 对协议升级连接直接透传原始写入器以保护连接劫持能力，且严格重新抛出 http.ErrAbortHandler 哨兵异常。
func (a *Application) recoverPanicMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		isUpgrade := strings.TrimSpace(r.Header.Get("Upgrade")) != "" ||
			strings.HasPrefix(r.URL.Path, "/api/workbench/ws/")
		var pw *panicGuardResponseWriter
		target := w
		if !isUpgrade {
			pw = &panicGuardResponseWriter{ResponseWriter: w}
			target = pw
		}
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
			log.Printf("[星穹二代] HTTP 请求触发未捕获异常：request_id=%s method=%s path=%s err=%v\n%s",
				reqID, r.Method, r.URL.Path, rec, string(debug.Stack()))
			if pw == nil || pw.wroteHeader {
				return
			}
			w.Header().Del("Content-Encoding")
			w.Header().Del("Content-Length")
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(http.StatusInternalServerError)
			body, _ := json.Marshal(map[string]string{
				"detail":     "服务器内部异常，请稍后重试",
				"request_id": reqID,
			})
			_, _ = w.Write(body)
		}()
		next.ServeHTTP(target, r)
	})
}

// ExportOpenAPIJSON 导出格式化后的完整 OpenAPI 3.1 契约 JSON，供前端自动生成强类型。
func (a *Application) ExportOpenAPIJSON() ([]byte, error) {
	return json.MarshalIndent(a.API.OpenAPI(), "", "  ")
}

// isPublicDocsEnabled 判定是否显式开启公网 /api/docs 与 /api/openapi.json 接口文档暴露（默认关闭）。
func (a *Application) isPublicDocsEnabled() bool {
	if a.Settings.EnablePublicDocs {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(os.Getenv("COLAB_NEXUS_ENABLE_PUBLIC_DOCS"))) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}
