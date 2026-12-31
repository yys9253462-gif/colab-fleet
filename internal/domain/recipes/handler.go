// 包 recipes 向 Huma 注册配方广场、六档显存矩阵、部署与全模态生命周期 OpenAPI 3.1 路由。
package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"regexp"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/auth"
)

type authOnlyInput struct {
	Authorization string `header:"Authorization" doc:"管理员会话令牌（Bearer）"`
}

// Huma 的数值默认标签会同时覆盖传入的零，由 JSON 解码区分省略与手动指定 0 GiB。
func (r *VRAMMatrixRequest) UnmarshalJSON(data []byte) error {
	type fields VRAMMatrixRequest
	value := fields{ExtraOverheadGB: defaultExtraVRAMGB}
	if err := json.Unmarshal(data, &value); err != nil {
		return err
	}
	*r = VRAMMatrixRequest(value)
	return nil
}

func (VRAMMatrixRequest) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	schema.Properties["extra_overhead_gb"].Default = defaultExtraVRAMGB
	return schema
}

// 旧版缺省此字段，新版显式 null 表示没有可报告的进度。引用对象需用联合类型声明。
func (DeploymentLiveStatusResponse) TransformSchema(_ huma.Registry, schema *huma.Schema) *huma.Schema {
	p := schema.Properties["startup_progress"]
	schema.Properties["startup_progress"] = &huma.Schema{Description: p.Description, AnyOf: []*huma.Schema{p, {Type: huma.TypeNull}}}
	return schema
}

func mapServiceError(err error) error {
	if err == nil {
		return nil
	}
	var launch *deploymentLaunchError
	switch {
	case errors.As(err, &launch):
		// 对外只展示固定的诊断文案；服务端内部日志须记录经脱敏后的完整错误链（含被合并的清理/回写失败明细），严禁吞错。
		log.Printf("[recipes] 启动下发失败详情（已脱敏）: %s", redactSecrets(err.Error()))
		return huma.Error500InternalServerError(launch.Error())
	case errors.Is(err, errReloadWriteFailed):
		log.Printf("[recipes] 重载状态回写失败详情（已脱敏）: %s", redactSecrets(err.Error()))
		return huma.Error500InternalServerError(errReloadWriteFailed.Error())
	case errors.Is(err, ErrNotFound), errors.Is(err, sql.ErrNoRows):
		return huma.Error404NotFound("请求的模型配方或部署记录不存在")
	case errors.Is(err, ErrBuiltinProtected), errors.Is(err, ErrBadRequest), errors.Is(err, ErrVRAMBlocked):
		return huma.Error400BadRequest(err.Error())
	case errors.Is(err, ErrConflict):
		return huma.Error409Conflict(err.Error())
	case errors.Is(err, ErrNoAvailableNode):
		return huma.Error503ServiceUnavailable(err.Error())
	case errors.Is(err, ErrHubUpstream):
		return huma.Error502BadGateway(err.Error())
	default:
		// 严禁把原始内部错误、SQL 报错或堆栈直接透传给客户端：先脱敏记内部日志，再返回清晰中文提示
		raw := redactSecrets(err.Error())
		low := strings.ToLower(raw)
		if strings.Contains(low, "unique constraint") || strings.Contains(low, "duplicate key") {
			return huma.Error409Conflict("已存在同名或冲突的模型配方记录，请修改后重试")
		}
		if strings.Contains(low, "database is locked") || strings.Contains(low, "sqlite_busy") {
			return huma.Error503ServiceUnavailable("系统数据存储正忙，请稍后重试")
		}
		log.Printf("[recipes] 内部服务异常（已脱敏）: %s", raw)
		return huma.Error500InternalServerError("模型配方与部署服务暂时异常，请稍后重试")
	}
}

func buildRecipesWeakETag(rev uint64, category string) string {
	normCat := strings.ToLower(strings.TrimSpace(category))
	if normCat == "" {
		normCat = "all"
	}
	return fmt.Sprintf(`W/"recipes-g1-r%d-%s"`, rev, normCat)
}

func etagMatchesIfNoneMatch(headerVal, currentETag string) bool {
	cleanHeader := strings.TrimSpace(headerVal)
	if cleanHeader == "" || currentETag == "" {
		return false
	}
	if cleanHeader == "*" {
		return true
	}
	normCurrent := strings.TrimPrefix(strings.TrimSpace(currentETag), "W/")
	for _, part := range strings.Split(cleanHeader, ",") {
		cand := strings.TrimSpace(part)
		if cand == "" {
			continue
		}
		if cand == "*" || strings.TrimPrefix(cand, "W/") == normCurrent {
			return true
		}
	}
	return false
}

func deriveOrigin(host, proto string) string {
	return core.ResolveOriginFromHeaders(host, proto)
}

// DeploymentOriginInput 保留原有请求头契约，使用连接信息判断部署的对外地址。
type DeploymentOriginInput struct {
	Host           string `header:"Host"`
	ForwardedProto string `header:"X-Forwarded-Proto"`
	peer           string
	tls            bool
}

func (in *DeploymentOriginInput) Resolve(ctx huma.Context) []error {
	// net/http 将主机和端口放在 Request.Host，普通 Header 中通常没有 Host。
	in.Host = ctx.Host()
	in.tls = ctx.TLS() != nil
	in.peer = ctx.RemoteAddr()
	if ip, _, err := net.SplitHostPort(in.peer); err == nil {
		in.peer = ip
	}
	return nil
}

// 接口地址也用于生成命令行示例，只允许主机名、IP 及可选的数字端口。
var gatewayHostname = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func validGatewayHost(host string) bool {
	name := host
	if h, port, err := net.SplitHostPort(host); err == nil {
		n, err := strconv.ParseUint(port, 10, 16)
		if err != nil || n == 0 {
			return false
		}
		name = h
	} else if strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		name = host[1 : len(host)-1]
	}
	if strings.HasPrefix(host, "[") {
		ip, err := netip.ParseAddr(name)
		return err == nil && ip.Is6() && ip.Zone() == ""
	}
	return gatewayHostname.MatchString(name)
}

func (in *DeploymentOriginInput) origin(settings core.Settings) string {
	if explicit := strings.TrimRight(strings.TrimSpace(settings.PublicBaseURL), "/"); explicit != "" {
		return explicit
	}
	if !validGatewayHost(in.Host) {
		return ""
	}
	proto := "http"
	if in.tls {
		proto = "https"
	} else if settings.TrustProxyHeaders && settings.IsTrustedProxyAddr(in.peer) {
		proto = in.ForwardedProto
	}
	return deriveOrigin(in.Host, proto)
}

// RegisterRoutes 向 Huma 注册全部模型配方、显存预检、部署、热调、原地重建与遥测接口。
func RegisterRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	registerRecipeCatalogRoutes(api, svc, authSvc)
	registerDeploymentRoutes(api, svc, authSvc)
}

func registerRecipeCatalogRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	type listRecipesInput struct {
		Authorization string `header:"Authorization"`
		IfNoneMatch   string `header:"If-None-Match" doc:"可选弱实体标签，命中时直接返回 304 零响应体"`
		Category      string `query:"category" doc:"按分类筛选（llm/uncensored/image/video/audio/custom）"`
	}
	type listRecipesOutput struct {
		Status       int
		ETag         string `header:"ETag" doc:"配方目录弱实体标签（增删改自动递增失效）"`
		CacheControl string `header:"Cache-Control" doc:"客户端条件缓存策略"`
		Body         struct {
			Items []RecipeOut `json:"items" doc:"模型配方列表"`
			Total int         `json:"total" doc:"总数"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-recipes",
		Method:      http.MethodGet,
		Path:        "/api/recipes",
		Summary:     "获取 141 款内置开源模型精选与自定义导入配方列表（支持弱 ETag 304 条件缓存）",
		Tags:        []string{"配方广场"},
	}, func(ctx context.Context, input *listRecipesInput) (*listRecipesOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		preETag := buildRecipesWeakETag(svc.CatalogRevision(), input.Category)
		if etagMatchesIfNoneMatch(input.IfNoneMatch, preETag) {
			return &listRecipesOutput{
				Status:       http.StatusNotModified,
				ETag:         preETag,
				CacheControl: "private, no-cache",
			}, nil
		}
		items, err := svc.ListRecipes(ctx, input.Category)
		if err != nil {
			return nil, mapServiceError(err)
		}
		finalETag := buildRecipesWeakETag(svc.CatalogRevision(), input.Category)
		if etagMatchesIfNoneMatch(input.IfNoneMatch, finalETag) {
			return &listRecipesOutput{
				Status:       http.StatusNotModified,
				ETag:         finalETag,
				CacheControl: "private, no-cache",
			}, nil
		}
		out := &listRecipesOutput{
			Status:       http.StatusOK,
			ETag:         finalETag,
			CacheControl: "private, no-cache",
		}
		out.Body.Items = items
		out.Body.Total = len(items)
		return out, nil
	})

	type importInput struct {
		Authorization string `header:"Authorization"`
		Body          RecipeImportRequest
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-recipes-import",
		Method:        http.MethodPost,
		Path:          "/api/recipes/import",
		DefaultStatus: http.StatusCreated,
		Summary:       "粘贴导入自定义工作流 JSON（兼容导出信封）并抽取可调参数",
		Tags:          []string{"配方广场"},
	}, func(ctx context.Context, input *importInput) (*struct{ Body RecipeOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		item, err := svc.ImportCustomRecipe(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeOut }{Body: item}, nil
	})

	type hubSearchInput struct {
		Authorization string `header:"Authorization"`
		Query         string `query:"query" doc:"可选搜索关键词"`
		Category      string `query:"category" default:"llm" doc:"分类筛选（all/llm/uncensored/image/video/audio）"`
		Sort          string `query:"sort" default:"downloads" doc:"排序方式（downloads/trending/likes/lastModified）"`
		Limit         int    `query:"limit" default:"12" minimum:"1" maximum:"50" doc:"返回数量上限"`
		Mirror        bool   `query:"mirror" default:"false" doc:"是否使用国内镜像源（hf-mirror）"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-recipes-hub-search",
		Method:      http.MethodGet,
		Path:        "/api/recipes/hub/search",
		Summary:     "联网检索开源模型社区（支持国内镜像源切换）",
		Tags:        []string{"配方广场"},
	}, func(ctx context.Context, input *hubSearchInput) (*struct{ Body HubSearchResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.SearchHubModels(ctx, input.Query, input.Category, input.Sort, input.Limit, input.Mirror)
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body HubSearchResponse }{Body: res}, nil
	})

	type hubImportInput struct {
		Authorization string `header:"Authorization"`
		Body          HubImportRequest
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-recipes-hub-import",
		Method:        http.MethodPost,
		Path:          "/api/recipes/hub/import",
		DefaultStatus: http.StatusCreated,
		Summary:       "从开源社区一键导入模型为可执行自定义配方",
		Tags:          []string{"配方广场"},
	}, func(ctx context.Context, input *hubImportInput) (*struct{ Body RecipeOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		item, err := svc.ImportHubModel(ctx, input.Body, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeOut }{Body: item}, nil
	})

	type recipeIDInput struct {
		Authorization string `header:"Authorization"`
		RecipeID      string `path:"recipe_id" doc:"模型配方编号"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-recipe-export",
		Method:      http.MethodGet,
		Path:        "/api/recipes/{recipe_id}/export",
		Summary:     "安全导出脱敏配方模板 JSON",
		Tags:        []string{"配方广场"},
	}, func(ctx context.Context, input *recipeIDInput) (*struct{ Body RecipeExportResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ExportRecipeTemplate(ctx, input.RecipeID)
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeExportResponse }{Body: res}, nil
	})

	type cloneRecipeInput struct {
		Authorization string              `header:"Authorization"`
		RecipeID      string              `path:"recipe_id" doc:"模型配方编号"`
		Body          *RecipeCloneRequest `json:"body,omitempty"`
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-recipe-clone",
		Method:        http.MethodPost,
		Path:          "/api/recipes/{recipe_id}/clone",
		DefaultStatus: http.StatusCreated,
		Summary:       "无损克隆指定配方为自定义副本（支持可选自定义名称）",
		Tags:          []string{"配方广场"},
	}, func(ctx context.Context, input *cloneRecipeInput) (*struct{ Body RecipeCloneResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		customName := ""
		if input.Body != nil {
			customName = input.Body.Name
		}
		res, err := svc.CloneRecipeWithName(ctx, input.RecipeID, customName, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeCloneResponse }{Body: res}, nil
	})

	type patchRecipeInput struct {
		Authorization string `header:"Authorization"`
		RecipeID      string `path:"recipe_id"`
		Body          RecipePatchRequest
	}
	huma.Register(api, huma.Operation{
		OperationID: "patch-recipe",
		Method:      http.MethodPatch,
		Path:        "/api/recipes/{recipe_id}",
		Summary:     "局部编辑自定义配方（官方内置配方拒 400）",
		Tags:        []string{"配方广场"},
	}, func(ctx context.Context, input *patchRecipeInput) (*struct{ Body RecipeOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.UpdateCustomRecipe(ctx, input.RecipeID, input.Body, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeOut }{Body: res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "delete-recipe",
		Method:      http.MethodDelete,
		Path:        "/api/recipes/{recipe_id}",
		Summary:     "安全删除自定义配方（内置拒 400、活跃部署引用拒 409）",
		Tags:        []string{"配方广场"},
	}, func(ctx context.Context, input *recipeIDInput) (*struct{ Body RecipeDeleteResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.DeleteCustomRecipe(ctx, input.RecipeID, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeDeleteResponse }{Body: res}, nil
	})

	type vramQueryInput struct {
		ModelID                 string  `query:"model_id"`
		IncludeNodeCapacity     bool    `query:"include_node_capacity"`
		ReconfigureDeploymentID string  `query:"reconfigure_deployment_id"`
		Authorization           string  `header:"Authorization"`
		RecipeID                string  `query:"recipe_id" doc:"可选配方编号，传入时自动回填对应参数量、量化与磁盘需求"`
		ModelParamsB            float64 `query:"model_params_b" doc:"模型参数量（单位：十亿，留空则自动回填或使用默认 14）"`
		Quantization            string  `query:"quantization" doc:"量化精度（留空则自动回填或使用默认 int8）"`
		QuantTag                string  `query:"quant_tag" doc:"可选量化与加速路线标签（用于视频/图像/音频路线联动）"`
		MaxNumSeqs              int     `query:"max_num_seqs" doc:"可选最大并发流式路数（用于音频并发显存重算）"`
		ContextLength           int     `query:"context_length" doc:"最大上下文长度（留空则自动回填或使用默认 8192）"`
		BatchSize               int     `query:"batch_size" default:"1"`
		ExtraOverheadGB         float64 `query:"extra_overhead_gb" default:"2"`
		EstimatedDiskGB         float64 `query:"estimated_disk_gb" doc:"预计模型权重磁盘占用 GB（留空则自动回填或使用默认 35）"`
		BasaltVariant           string  `query:"basalt_variant" doc:"可选 Basalt 权重档位（NVFP4/MXFP8）"`
		StrataVariant           string  `query:"strata_variant" doc:"可选 Strata 权重量化档位"`
		BasaltDrafter           string  `query:"basalt_drafter" doc:"可选 Basalt 内置投机解码器（dflash2/dmtp/mtp/off）"`
		BasaltPLEIO             string  `query:"basalt_ple_io" doc:"可选 Basalt PLE 词表读取模式（ram/direct）"`
		KVCacheType             string  `query:"kv_cache_type" doc:"可选 KV 缓存量化精度"`
		KVCacheDtype            string  `query:"kv_cache_dtype" doc:"可选 vLLM 键值缓存精度"`
		VisionMode              string  `query:"vision_mode" doc:"可选视觉模式（off/on/dynamic）"`
		LowRAMMode              string  `query:"low_ram_mode" doc:"可选低内存模式（auto/on/off）"`
		ParallelSlots           string  `query:"parallel_slots" doc:"可选并发推理路数"`
		SpecMode                string  `query:"spec_mode" doc:"可选投机解码模式"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-vram-matrix",
		Method:      http.MethodGet,
		Path:        "/api/recipes/vram-matrix",
		Summary:     "查询参数核算六档显卡显存与 195GB 磁盘防爆矩阵",
		Tags:        []string{"配方广场"},
	}, func(ctx context.Context, input *vramQueryInput) (*struct{ Body VRAMMatrixResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			ModelID:                 input.ModelID,
			IncludeNodeCapacity:     input.IncludeNodeCapacity,
			ReconfigureDeploymentID: input.ReconfigureDeploymentID,
			RecipeID:                input.RecipeID,
			ModelParamsB:            input.ModelParamsB,
			Quantization:            input.Quantization,
			QuantTag:                input.QuantTag,
			MaxNumSeqs:              input.MaxNumSeqs,
			ContextLength:           input.ContextLength,
			BatchSize:               input.BatchSize,
			ExtraOverheadGB:         input.ExtraOverheadGB,
			EstimatedDiskGB:         input.EstimatedDiskGB,
			BasaltVariant:           input.BasaltVariant,
			StrataVariant:           input.StrataVariant,
			BasaltDrafter:           input.BasaltDrafter,
			BasaltPLEIO:             input.BasaltPLEIO,
			KVCacheType:             input.KVCacheType,
			KVCacheDtype:            input.KVCacheDtype,
			VisionMode:              input.VisionMode,
			LowRAMMode:              input.LowRAMMode,
			ParallelSlots:           input.ParallelSlots,
			SpecMode:                input.SpecMode,
		})
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body VRAMMatrixResponse }{Body: res}, nil
	})

	type vramPostInput struct {
		Authorization string `header:"Authorization"`
		Body          VRAMMatrixRequest
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-vram-matrix",
		Method:      http.MethodPost,
		Path:        "/api/recipes/vram-matrix",
		Summary:     "请求体核算六档显卡显存与 195GB 磁盘防爆矩阵",
		Tags:        []string{"配方广场"},
	}, func(ctx context.Context, input *vramPostInput) (*struct{ Body VRAMMatrixResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, input.Body)
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body VRAMMatrixResponse }{Body: res}, nil
	})
}

func registerDeploymentRoutes(api huma.API, svc *Service, authSvc *auth.Service) {
	type keyStateInput struct {
		Authorization string `header:"Authorization"`
		ModelName     string `query:"model_name" required:"true" minLength:"1"`
	}
	type keyState struct {
		UnavailableReason string `json:"unavailable_reason,omitempty"`
		Enabled           bool   `json:"enabled"`
	}
	huma.Register(api, huma.Operation{OperationID: "get-recipe-fixed-key", Method: http.MethodGet, Path: "/api/recipes/fixed-key", Summary: "查询当前模式下该模型是否固定密钥", Tags: []string{"模型部署"}}, func(ctx context.Context, input *keyStateInput) (*struct{ Body keyState }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		model := strings.TrimSpace(input.ModelName)
		if model == "" {
			return nil, huma.Error400BadRequest("模型标识不能为空")
		}
		k, err := svc.readModelKey(ctx, svc.store.Reader(), svc.currentMode(ctx), model, "")
		if err != nil {
			return nil, mapServiceError(err)
		}
		state := keyState{Enabled: k.id != ""}
		if state.Enabled {
			state.UnavailableReason = modelKeyBlockReason(k.enabled, k.expires, svc.nowUTC())
			if state.UnavailableReason == "" && svc.decryptGatewayKey(k.encrypted, k.hash) == "" {
				state.UnavailableReason = keyUnreadable
			}
		}
		return &struct{ Body keyState }{Body: state}, nil
	})
	type fixedKeyInput struct {
		ExpectedVersion string `query:"expected_key_version" maxLength:"64" doc:"确认时的密钥版本，已变更时拒绝操作"`
		ExpectedBinding string `query:"expected_binding" enum:"independent,fixed" doc:"确认时的绑定状态，状态有变化则拒绝本次操作"`
		Authorization   string `header:"Authorization"`
		DeploymentOriginInput
		DeploymentID string `path:"deployment_id"`
		Body         struct {
			Enabled bool `json:"enabled"`
		}
	}
	huma.Register(api, huma.Operation{OperationID: "put-recipe-deployment-fixed-key", Method: http.MethodPut, Path: "/api/recipes/deployments/{deployment_id}/fixed-key", Summary: "开启或关闭同模型跨显卡固定密钥", Tags: []string{"模型部署"}}, func(ctx context.Context, input *fixedKeyInput) (*struct{ Body RecipeDeploymentOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.setFixedModelKey(ctx, input.DeploymentID, input.Body.Enabled, input.origin(svc.settings), "admin", input.ExpectedBinding, input.ExpectedVersion)
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeDeploymentOut }{Body: res}, nil
	})
	type deployInput struct {
		Authorization string `header:"Authorization"`
		DeploymentOriginInput
		Body RecipeDeployRequest
	}
	huma.Register(api, huma.Operation{
		OperationID:   "post-recipes-deploy",
		Method:        http.MethodPost,
		Path:          "/api/recipes/deploy",
		DefaultStatus: http.StatusCreated,
		Summary:       "一键部署模型至空闲优先显卡并签发网关三件套",
		Tags:          []string{"模型部署"},
	}, func(ctx context.Context, input *deployInput) (*struct{ Body RecipeDeploymentOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.DeployRecipe(ctx, input.Body, input.origin(svc.settings), "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeDeploymentOut }{Body: res}, nil
	})

	type listDepsInput struct {
		Authorization string `header:"Authorization"`
		DeploymentOriginInput
		Limit    int    `query:"limit" default:"50" minimum:"1" maximum:"200" doc:"返回条数上限（1~200，默认 50）"`
		Offset   int    `query:"offset" default:"0" minimum:"0" maximum:"100000" doc:"分页起始偏移量（0~100000）"`
		Status   string `query:"status" default:"" doc:"可选状态筛选（all/active/running/failed/stopped/ended 或精确活跃子状态）"`
		AllModes bool   `query:"all_modes" default:"false"`
	}
	type listDepsOutput struct {
		Body DeploymentListResponse
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-recipe-deployments",
		Method:      http.MethodGet,
		Path:        "/api/recipes/deployments",
		Summary:     "查询当前模式模型部署列表与库内全量状态统计（支持分页与状态筛选，活跃部署按保险库安全解密展示专属密钥）",
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *listDepsInput) (*listDepsOutput, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ListDeploymentsPage(ctx, DeploymentListQuery{
			Limit:    input.Limit,
			Offset:   input.Offset,
			Status:   input.Status,
			AllModes: input.AllModes,
		}, input.origin(svc.settings))
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &listDepsOutput{Body: res}, nil
	})

	type pruneInput struct {
		Authorization string `header:"Authorization"`
		OlderThanDays int    `query:"older_than_days" default:"30" minimum:"1" maximum:"3650" doc:"清理早于指定天数的历史停用部署（1~3650）"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "delete-recipe-deployments-prune",
		Method:      http.MethodDelete,
		Path:        "/api/recipes/deployments/prune",
		Summary:     "按白名单清理超期停用或失败的历史部署",
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *pruneInput) (*struct{ Body DeploymentsPruneResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.PruneDeployments(ctx, input.OlderThanDays, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body DeploymentsPruneResponse }{Body: res}, nil
	})

	type depIDInput struct {
		Authorization string `header:"Authorization"`
		DeploymentID  string `path:"deployment_id" doc:"部署编号"`
	}
	huma.Register(api, huma.Operation{
		OperationID: "get-deployment-health",
		Method:      http.MethodGet,
		Path:        "/api/recipes/deployments/{deployment_id}/health",
		Summary:     "只读探测单个模型部署的存活健康状态",
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *depIDInput) (*struct{ Body DeploymentHealthResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.CheckDeploymentHealth(ctx, input.DeploymentID)
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body DeploymentHealthResponse }{Body: res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "get-deployment-live-status",
		Method:      http.MethodGet,
		Path:        "/api/recipes/deployments/{deployment_id}/live-status",
		Summary:     "查询部署实时启动阶段、脱敏日志与单卡显卡遥测",
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *depIDInput) (*struct{ Body DeploymentLiveStatusResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.GetDeploymentLiveStatus(ctx, input.DeploymentID)
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body DeploymentLiveStatusResponse }{Body: res}, nil
	})

	huma.Register(api, huma.Operation{
		OperationID: "post-deployment-stop",
		Method:      http.MethodPost,
		Path:        "/api/recipes/deployments/{deployment_id}/stop",
		Summary:     "一键安全下线部署并清理目标端口远端进程",
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *depIDInput) (*struct{ Body DeploymentStopResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.StopDeployment(ctx, input.DeploymentID, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body DeploymentStopResponse }{Body: res}, nil
	})

	type nodeResetInput struct {
		Authorization string `header:"Authorization"`
		NodeID        string `path:"node_id"`
		Body          NodeResetRequest
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-node-reset",
		Method:      http.MethodPost,
		Path:        "/api/recipes/nodes/{node_id}/reset",
		Summary:     "一键把显卡节点重置到纯净状态（下线全部模型、结束推理进程释放显存，可选清理模型缓存）",
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *nodeResetInput) (*struct{ Body NodeResetResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ResetNode(ctx, input.NodeID, input.Body, "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body NodeResetResponse }{Body: res}, nil
	})

	type tuningInput struct {
		Authorization string `header:"Authorization"`
		DeploymentOriginInput
		DeploymentID string `path:"deployment_id"`
		Body         RuntimeTuningConfig
	}
	huma.Register(api, huma.Operation{
		OperationID: "patch-deployment-tuning",
		Method:      http.MethodPatch,
		Path:        "/api/recipes/deployments/{deployment_id}/tuning",
		Summary:     "全四大模态免重启运行期参数热调（保存即生效）",
		Description: "保存到当前活跃部署。部署已停服、被替换或节点正处理其他部署操作时返回 409。",
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusServiceUnavailable},
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *tuningInput) (*struct{ Body RecipeDeploymentOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.UpdateDeploymentTuning(ctx, input.DeploymentID, input.Body, input.origin(svc.settings), "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeDeploymentOut }{Body: res}, nil
	})

	type reconfigInput struct {
		Authorization string `header:"Authorization"`
		DeploymentOriginInput
		DeploymentID string `path:"deployment_id"`
		Body         DeploymentReconfigureRequest
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-deployment-reconfigure",
		Method:      http.MethodPost,
		Path:        "/api/recipes/deployments/{deployment_id}/reconfigure",
		Summary:     "保密钥原地调整精度/上下文或热调参数",
		Description: "基于当前活跃部署调整参数。部署已停服、被替换或节点正处理其他部署操作时返回 409。",
		Errors:      []int{http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound, http.StatusConflict, http.StatusServiceUnavailable},
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *reconfigInput) (*struct{ Body DeploymentReconfigureResponse }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		res, err := svc.ReconfigureDeployment(ctx, input.DeploymentID, input.Body, input.origin(svc.settings), "admin")
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body DeploymentReconfigureResponse }{Body: res}, nil
	})

	type rotateKeyInput struct {
		ExpectedVersion string `query:"expected_key_version" maxLength:"64" doc:"确认时的密钥版本，已变更时拒绝操作"`
		ExpectedBinding string `query:"expected_binding" enum:"independent,fixed" doc:"确认时的绑定状态，状态有变化则拒绝本次操作"`
		Authorization   string `header:"Authorization"`
		DeploymentOriginInput
		DeploymentID string `path:"deployment_id"`
		Body         struct {
			RevokePrevious *bool `json:"revoke_previous,omitempty" doc:"是否吊销旧密钥（默认 true，固定密钥始终使旧值失效）"`
		}
	}
	huma.Register(api, huma.Operation{
		OperationID: "post-deployment-rotate-key",
		Method:      http.MethodPost,
		Path:        "/api/recipes/deployments/{deployment_id}/rotate-key",
		Summary:     "重签部署密钥，启用固定时同步更换同模型全部显卡的密钥",
		Tags:        []string{"模型部署"},
	}, func(ctx context.Context, input *rotateKeyInput) (*struct{ Body RecipeDeploymentOut }, error) {
		if _, err := auth.MustAuth(ctx, authSvc, input.Authorization); err != nil {
			return nil, err
		}
		revoke := true
		if input.Body.RevokePrevious != nil {
			revoke = *input.Body.RevokePrevious
		}
		res, err := svc.rotateDeploymentKey(ctx, input.DeploymentID, revoke, input.origin(svc.settings), "admin", input.ExpectedBinding, input.ExpectedVersion)
		if err != nil {
			return nil, mapServiceError(err)
		}
		return &struct{ Body RecipeDeploymentOut }{Body: res}, nil
	})
}

// RequestOrigin 让部署和 MCP 使用同一套可信连接及公网地址选择规则。
func RequestOrigin(settings core.Settings, host, peer, proto string, tls bool) string {
	if ip, _, err := net.SplitHostPort(peer); err == nil {
		peer = ip
	}
	return (&DeploymentOriginInput{Host: host, peer: peer, ForwardedProto: proto, tls: tls}).origin(settings)
}
