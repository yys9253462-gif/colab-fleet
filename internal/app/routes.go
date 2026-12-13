package app

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"reflect"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humachi"
	"github.com/go-chi/chi/v5"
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
		r.Get(colab.OAuthCallbackPath, a.Accounts.OAuthCallback)
		a.registerPanelUpdateRoutes(api)
		accounts.RegisterRoutes(api, a.Accounts, a.Auth)
		proxies.RegisterRoutes(api, a.Proxies, a.Auth)
		pool.RegisterRoutes(api, a.Pool, a.Auth)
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

		spa := web.NewSPAHandler()
		r.NotFound(func(w http.ResponseWriter, req *http.Request) {
			if strings.HasPrefix(req.URL.Path, "/api/") || strings.HasPrefix(req.URL.Path, "/v1/") {
				w.Header().Set("Content-Type", "application/json; charset=utf-8")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"detail":"接口不存在"}`))
				return
			}
			spa.ServeHTTP(w, req)
		})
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

	a.Router = r
	a.API = api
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
