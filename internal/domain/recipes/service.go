// 包 recipes 的核心领域服务与配方增删改查、脱敏导出及克隆逻辑。
package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

// Service 持有配方广场与部署全生命周期管理所需的仓储、清单、事件总线与远端执行器。
type Service struct {
	store           *db.Store
	settings        core.Settings
	vault           *core.Vault
	cat             *catalog.Catalog
	nodeLocks       bus.DistLock
	executor        RemoteExecutor
	OnNodeTelemetry func(nodeID string, tempC *float64)
	nowFunc         func() time.Time

	probeMu    sync.Mutex
	probeFails map[string]int

	hubClient     *http.Client
	hubBaseURL    string
	hubMirrorURL  string

	lastListDeploySQLCount atomic.Int64
	catalogRev             atomic.Uint64
}

// CatalogRevision 返回当前模型配方目录版本号（配方增删改与同步均会递增，供 GET /api/recipes 生成弱 ETag）。
func (s *Service) CatalogRevision() uint64 {
	if v := s.catalogRev.Load(); v > 0 {
		return v
	}
	return 1
}

func (s *Service) bumpCatalogRevision() uint64 {
	return s.catalogRev.Add(1)
}

// LastListDeploymentsSQLCountForTest 返回最近一次 ListDeployments 实际执行的 SQL 语句条数（恒定 <= 3）。
func (s *Service) LastListDeploymentsSQLCountForTest() int64 {
	return s.lastListDeploySQLCount.Load()
}

// NewService 构造配方领域服务实例（若未传入目录清单则自动加载内嵌 54 款模型清单）。
func NewService(store *db.Store, settings core.Settings, cat *catalog.Catalog, evBus bus.EventBus, executor RemoteExecutor) *Service {
	if cat == nil {
		cat = catalog.MustLoad()
	}
	nodeLocks, ok := evBus.(bus.DistLock)
	if !ok {
		nodeLocks = bus.NewMemoryBus()
	}
	svc := &Service{
		store:        store,
		settings:     settings,
		cat:          cat,
		nodeLocks:    nodeLocks,
		executor:     executor,
		probeFails:   make(map[string]int),
		hubClient:    newSafeHubHTTPClient(15 * time.Second),
		hubBaseURL:   "https://huggingface.co",
		hubMirrorURL: "https://hf-mirror.com",
	}
	svc.catalogRev.Store(1)
	return svc
}

// SetVault 注入全局静态加解密保险库，用于部署专属网关密钥的 AES-256-GCM 密文落盘与管理态明文回显。
func (s *Service) SetVault(v *core.Vault) {
	s.vault = v
}

// SetNowFuncForTest 允许单元测试注入自定义 UTC 时钟精确验证部署耗时冻结逻辑。
func (s *Service) SetNowFuncForTest(fn func() time.Time) {
	s.nowFunc = fn
}

func (s *Service) nowUTC() time.Time {
	if s.nowFunc != nil {
		return s.nowFunc().UTC()
	}
	return time.Now().UTC()
}

func (s *Service) nowISO() string {
	return s.nowUTC().Format("2006-01-02T15:04:05Z")
}

func (s *Service) encryptGatewayKey(rawKey string) (string, error) {
	clean := strings.TrimSpace(rawKey)
	if clean == "" || s.vault == nil {
		return "", nil
	}
	return s.vault.Encrypt(clean)
}

// decryptGatewayKey 解密专属密钥明文并校验与入库哈希一致，不一致（密文被替换为其他凭据）时不回显。
func (s *Service) decryptGatewayKey(enc, keyHash string) string {
	clean := strings.TrimSpace(enc)
	if clean == "" || s.vault == nil {
		return ""
	}
	plain, err := s.vault.Decrypt(clean)
	if err != nil {
		return ""
	}
	plain = strings.TrimSpace(plain)
	if plain == "" || core.HashToken(plain) != strings.TrimSpace(keyHash) {
		return ""
	}
	return plain
}

func parseDeploymentTimeUTC(raw string) (time.Time, bool) {
	clean := strings.TrimSpace(raw)
	if clean == "" {
		return time.Time{}, false
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05Z", "2006-01-02 15:04:05"} {
		if t, err := time.Parse(layout, clean); err == nil {
			return t.UTC(), true
		}
	}
	return time.Time{}, false
}

// computeDeploymentElapsedSeconds 计算部署耗时（秒）：已有 ready_at 时严格冻结为 ready_at - created_at；
// 否则对启动中部署实时计算 now - created_at；已在线或已停服且无 ready_at 的历史部署返回 0。
func computeDeploymentElapsedSeconds(createdAt, readyAt, status string, now time.Time) int {
	created, ok := parseDeploymentTimeUTC(createdAt)
	if !ok {
		return 0
	}
	if strings.TrimSpace(readyAt) != "" {
		if ready, rOK := parseDeploymentTimeUTC(readyAt); rOK {
			sec := int(ready.Sub(created).Seconds())
			if sec < 0 {
				return 0
			}
			return sec
		}
	}
	// 已在线（running/deployed）却无 ready_at 的只可能是升级前的历史记录，真实启动耗时未知，返回 0 由前端隐藏。
	if st := strings.ToLower(strings.TrimSpace(status)); st == "running" || st == "deployed" {
		return 0
	}
	if core.IsActiveDeploymentStatus(status) {
		sec := int(now.UTC().Sub(created).Seconds())
		if sec < 0 {
			return 0
		}
		return sec
	}
	return 0
}

// SetHubEndpointsForTest 允许测试注入社区检索测试桩地址与自定义客户端（自动补齐禁重定向安全策略）。
func (s *Service) SetHubEndpointsForTest(baseURL, mirrorURL string, client *http.Client) {
	if strings.TrimSpace(baseURL) != "" {
		s.hubBaseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	}
	if strings.TrimSpace(mirrorURL) != "" {
		s.hubMirrorURL = strings.TrimRight(strings.TrimSpace(mirrorURL), "/")
	}
	if client != nil {
		cp := *client
		if cp.CheckRedirect == nil {
			cp.CheckRedirect = rejectHubRedirect
		}
		s.hubClient = &cp
	}
}

// EnsureCatalogSynced 将内嵌 54 款内置模型幂等同步至数据库，并在同步后刷新目录缓存版本号。
func (s *Service) EnsureCatalogSynced(ctx context.Context) error {
	if err := s.cat.SyncToDB(ctx, s.store); err != nil {
		return err
	}
	s.bumpCatalogRevision()
	return nil
}

// Catalog 返回内存只读内置模型清单实例。
func (s *Service) Catalog() *catalog.Catalog {
	return s.cat
}

// ListRecipes 按分类查询全部内置与自定义模型配方（若数据库尚空则自动补齐 54 款内置模型）。
func (s *Service) ListRecipes(ctx context.Context, category string) ([]RecipeOut, error) {
	var cnt int
	if err := s.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipes WHERE builtin = 1`).Scan(&cnt); err == nil && cnt < catalog.ExpectedBuiltinCount {
		if syncErr := s.EnsureCatalogSynced(ctx); syncErr != nil {
			return nil, syncErr
		}
	}

	cat := strings.ToLower(strings.TrimSpace(category))
	query := `
SELECT id, name, category, description, builtin, default_gpu,
       estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
       params_b, default_quant, release_label, source_url,
       workflow_json, extracted_params_json, created_at, updated_at
FROM recipes`
	var args []any
	if cat != "" && cat != "all" {
		query += ` WHERE lower(category) = ?`
		args = append(args, cat)
	}
	query += ` ORDER BY builtin DESC, created_at ASC, id ASC`

	rows, err := s.store.SQL.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("查询模型配方列表失败: %w", err)
	}
	defer rows.Close()

	items := make([]RecipeOut, 0, catalog.ExpectedBuiltinCount)
	for rows.Next() {
		item, scanErr := scanRecipeRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		items = append(items, item)
	}
	return items, rows.Err()
}

// GetRecipe 按编号查询单个模型配方详情。
func (s *Service) GetRecipe(ctx context.Context, recipeID string) (RecipeOut, error) {
	row := s.store.Reader().QueryRowContext(ctx, `
SELECT id, name, category, description, builtin, default_gpu,
       estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
       params_b, default_quant, release_label, source_url,
       workflow_json, extracted_params_json, created_at, updated_at
FROM recipes WHERE id = ?`, strings.TrimSpace(recipeID))
	item, err := scanRecipeRow(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return RecipeOut{}, ErrNotFound
		}
		return RecipeOut{}, fmt.Errorf("查询模型配方失败: %w", err)
	}
	return item, nil
}

// ImportCustomRecipe 校验并导入用户自定义工作流 JSON 为新配方（兼容导出信封自动拆包），自动抽取可调表单参数。
func (s *Service) ImportCustomRecipe(ctx context.Context, req RecipeImportRequest, actor string) (RecipeOut, error) {
	req = unwrapRecipeImportEnvelope(req)
	name := strings.TrimSpace(req.Name)
	if name == "" || len(name) > 100 || hasDisallowedControl(name, false) {
		return RecipeOut{}, fmt.Errorf("%w: 配方名称需为 1~100 字单行非空文本", ErrBadRequest)
	}
	if len(req.WorkflowJSON) == 0 {
		return RecipeOut{}, fmt.Errorf("%w: workflow_json 不能为空对象", ErrBadRequest)
	}
	if err := validateAudioStartCommand(req.WorkflowJSON); err != nil {
		return RecipeOut{}, err
	}
	cat := strings.ToLower(strings.TrimSpace(req.Category))
	if cat == "" {
		cat = "custom"
	}
	desc := strings.TrimSpace(req.Description)
	if desc == "" {
		desc = "用户自定义导入工作流"
	}
	defaultGPU := strings.TrimSpace(req.DefaultGPU)
	if defaultGPU == "" {
		defaultGPU = "L4"
	}
	estVRAM := req.EstimatedVRAMGB
	if estVRAM <= 0 {
		estVRAM = 14.0
	}
	estDisk := req.EstimatedDiskGB
	if estDisk <= 0 {
		estDisk = 28.0
	}
	defaultQuant := strings.TrimSpace(req.DefaultQuant)
	if defaultQuant == "" {
		defaultQuant = "bf16"
	}
	if req.SourceURL != "" {
		if err := validateHTTPURL(req.SourceURL); err != nil {
			return RecipeOut{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
		}
	}

	modelRepo := strings.TrimSpace(req.ModelRepo)
	if modelRepo == "" {
		modelRepo = strings.TrimSpace(toString(req.WorkflowJSON["model_id"]))
	}
	extracted := extractTunableParams(req.WorkflowJSON)
	wfBytes, err := json.Marshal(req.WorkflowJSON)
	if err != nil {
		return RecipeOut{}, fmt.Errorf("序列化工作流配置失败: %w", err)
	}
	epBytes, err := json.Marshal(extracted)
	if err != nil {
		return RecipeOut{}, fmt.Errorf("序列化可调参数失败: %w", err)
	}

	id := "recipe-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	now := core.UTCNowISO()
	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(ctx, `
INSERT INTO recipes (
	id, name, category, description, builtin, default_gpu,
	estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
	params_b, default_quant, release_label, source_url,
	workflow_json, extracted_params_json, created_at, updated_at
) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, '自定义导入', ?, ?, ?, ?, ?)`,
			id, name, cat, desc, defaultGPU, estVRAM, estDisk, modelRepo,
			strings.TrimSpace(req.LicenseName), req.ParamsB, defaultQuant,
			strings.TrimSpace(req.SourceURL), string(wfBytes), string(epBytes), now, now,
		)
		return execErr
	})
	if err != nil {
		return RecipeOut{}, fmt.Errorf("写入自定义配方失败: %w", err)
	}
	s.bumpCatalogRevision()
	s.writeAudit(ctx, actor, "recipe.import", id, "ok", "导入自定义模型配方: "+name)
	return s.GetRecipe(ctx, id)
}

// ExportRecipeTemplate 导出脱敏后的可分享配方 JSON 模板（自动剔除任何潜在敏感字段）。
func (s *Service) ExportRecipeTemplate(ctx context.Context, recipeID string) (RecipeExportResponse, error) {
	rec, err := s.GetRecipe(ctx, recipeID)
	if err != nil {
		return RecipeExportResponse{}, err
	}
	sanitizedWF, _ := sanitizeExportAny(rec.WorkflowJSON, "").(map[string]any)
	if sanitizedWF == nil {
		sanitizedWF = map[string]any{}
	}
	sanitizedParams := sanitizeExportParams(rec.ExtractedParams)
	return RecipeExportResponse{
		SchemaVersion:   "colab-nexus.recipe.v1",
		ExportedAt:      core.UTCNowISO(),
		Redacted:        true,
		SourceRecipeID:  rec.ID,
		Builtin:         rec.Builtin,
		Name:            rec.Name,
		Category:        rec.Category,
		Description:     rec.Description,
		DefaultGPU:      rec.DefaultGPU,
		EstimatedVRAMGB: rec.EstimatedVRAMGB,
		EstimatedDiskGB: rec.EstimatedDiskGB,
		ModelRepo:       rec.ModelRepo,
		LicenseName:     rec.LicenseName,
		ParamsB:         rec.ParamsB,
		DefaultQuant:    rec.DefaultQuant,
		ReleaseLabel:    rec.ReleaseLabel,
		SourceURL:       rec.SourceURL,
		WorkflowJSON:    sanitizedWF,
		ExtractedParams: sanitizedParams,
	}, nil
}

// CloneRecipe 一键无损克隆内置或自定义配方为独立自定义副本（自动防重名，绝不改动源配方）。
func (s *Service) CloneRecipe(ctx context.Context, recipeID, actor string) (RecipeCloneResponse, error) {
	return s.CloneRecipeWithName(ctx, recipeID, "", actor)
}

// CloneRecipeWithName 无损克隆配方为独立自定义副本：若传入非空 customName 则优先采用，留空则自动拼接「（自定义副本）」。
func (s *Service) CloneRecipeWithName(ctx context.Context, recipeID, customName, actor string) (RecipeCloneResponse, error) {
	src, err := s.GetRecipe(ctx, recipeID)
	if err != nil {
		return RecipeCloneResponse{}, err
	}
	cleanCustom := strings.TrimSpace(customName)
	var cloneName string
	if cleanCustom != "" {
		if len([]rune(cleanCustom)) > 100 || hasDisallowedControl(cleanCustom, false) {
			return RecipeCloneResponse{}, fmt.Errorf("%w: 自定义副本名称需为 1~100 字单行有效文本", ErrBadRequest)
		}
		cloneName = s.buildUniqueExplicitCloneName(ctx, cleanCustom)
	} else {
		cloneName = s.buildUniqueCloneName(ctx, src.Name)
	}
	wfBytes, _ := json.Marshal(src.WorkflowJSON)
	epBytes, _ := json.Marshal(src.ExtractedParams)
	newID := "recipe-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	now := core.UTCNowISO()

	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(ctx, `
INSERT INTO recipes (
	id, name, category, description, builtin, default_gpu,
	estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
	params_b, default_quant, release_label, source_url,
	workflow_json, extracted_params_json, created_at, updated_at
) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, '自定义副本', ?, ?, ?, ?, ?)`,
			newID, cloneName, src.Category, src.Description, src.DefaultGPU,
			src.EstimatedVRAMGB, src.EstimatedDiskGB, src.ModelRepo, src.LicenseName,
			src.ParamsB, src.DefaultQuant, src.SourceURL, string(wfBytes), string(epBytes), now, now,
		)
		return execErr
	})
	if err != nil {
		return RecipeCloneResponse{}, fmt.Errorf("克隆模型配方失败: %w", err)
	}
	s.bumpCatalogRevision()
	cloned, err := s.GetRecipe(ctx, newID)
	if err != nil {
		return RecipeCloneResponse{}, err
	}
	s.writeAudit(ctx, actor, "recipe.clone", newID, "ok", fmt.Sprintf("克隆配方 %s 为 %s", src.ID, cloneName))
	return RecipeCloneResponse{
		OK:             true,
		SourceRecipeID: src.ID,
		Recipe:         cloned,
		Message:        fmt.Sprintf("已无损克隆为自定义配方「%s」", cloneName),
	}, nil
}

// UpdateCustomRecipe 安全局部更新自定义配方（官方内置配方铁血拒绝）。
func (s *Service) UpdateCustomRecipe(ctx context.Context, recipeID string, req RecipePatchRequest, actor string) (RecipeOut, error) {
	rec, err := s.GetRecipe(ctx, recipeID)
	if err != nil {
		return RecipeOut{}, err
	}
	if rec.Builtin {
		return RecipeOut{}, ErrBuiltinProtected
	}

	if req.DefaultGPU != nil && req.RecommendedGPU != nil && strings.TrimSpace(*req.DefaultGPU) != strings.TrimSpace(*req.RecommendedGPU) {
		return RecipeOut{}, fmt.Errorf("%w: default_gpu 与 recommended_gpu 传值冲突", ErrBadRequest)
	}
	if req.ServicePort != nil && req.DefaultPort != nil && *req.ServicePort != *req.DefaultPort {
		return RecipeOut{}, fmt.Errorf("%w: service_port 与 default_port 传值冲突", ErrBadRequest)
	}

	changed := false
	if req.Name != nil {
		v := strings.TrimSpace(*req.Name)
		if v == "" || len(v) > 100 || hasDisallowedControl(v, false) {
			return RecipeOut{}, fmt.Errorf("%w: 配方名称非法", ErrBadRequest)
		}
		rec.Name = v
		changed = true
	}
	if req.Description != nil {
		rec.Description = strings.TrimSpace(*req.Description)
		changed = true
	}
	if req.Category != nil {
		rec.Category = strings.ToLower(strings.TrimSpace(*req.Category))
		changed = true
	}
	gpuPtr := req.DefaultGPU
	if gpuPtr == nil {
		gpuPtr = req.RecommendedGPU
	}
	if gpuPtr != nil {
		v := strings.TrimSpace(*gpuPtr)
		if v == "" || hasDisallowedControl(v, false) {
			return RecipeOut{}, fmt.Errorf("%w: 显卡型号非法", ErrBadRequest)
		}
		rec.DefaultGPU = v
		changed = true
	}
	if req.EstimatedVRAMGB != nil {
		if *req.EstimatedVRAMGB <= 0 || *req.EstimatedVRAMGB > 512 {
			return RecipeOut{}, fmt.Errorf("%w: 预计显存越界", ErrBadRequest)
		}
		rec.EstimatedVRAMGB = *req.EstimatedVRAMGB
		changed = true
	}
	if req.EstimatedDiskGB != nil {
		if *req.EstimatedDiskGB <= 0 || *req.EstimatedDiskGB > 2000 {
			return RecipeOut{}, fmt.Errorf("%w: 预计磁盘越界", ErrBadRequest)
		}
		rec.EstimatedDiskGB = *req.EstimatedDiskGB
		changed = true
	}
	if req.ModelRepo != nil {
		rec.ModelRepo = strings.TrimSpace(*req.ModelRepo)
		changed = true
	}
	if req.LicenseName != nil {
		rec.LicenseName = strings.TrimSpace(*req.LicenseName)
		changed = true
	}
	if req.ParamsB != nil {
		rec.ParamsB = *req.ParamsB
		changed = true
	}
	if req.DefaultQuant != nil {
		rec.DefaultQuant = strings.TrimSpace(*req.DefaultQuant)
		changed = true
	}
	if req.ReleaseLabel != nil {
		rec.ReleaseLabel = strings.TrimSpace(*req.ReleaseLabel)
		changed = true
	}
	if req.SourceURL != nil {
		u := strings.TrimSpace(*req.SourceURL)
		if u != "" {
			if err := validateHTTPURL(u); err != nil {
				return RecipeOut{}, fmt.Errorf("%w: %v", ErrBadRequest, err)
			}
		}
		rec.SourceURL = u
		changed = true
	}
	if req.WorkflowJSON != nil {
		if len(req.WorkflowJSON) == 0 {
			return RecipeOut{}, fmt.Errorf("%w: workflow_json 不能为空对象", ErrBadRequest)
		}
		rawWF, mErr := json.Marshal(req.WorkflowJSON)
		if mErr != nil || len(rawWF) > 256*1024 {
			return RecipeOut{}, fmt.Errorf("%w: workflow_json 必须是合法且不超过 256 KiB 的 JSON 对象", ErrBadRequest)
		}
		var nextWF map[string]any
		if uErr := json.Unmarshal(rawWF, &nextWF); uErr != nil || len(nextWF) == 0 {
			return RecipeOut{}, fmt.Errorf("%w: workflow_json 格式非法", ErrBadRequest)
		}
		if rawCmd, hasCmd := nextWF["start_command"]; hasCmd && rawCmd != nil {
			cmdStr, isStr := rawCmd.(string)
			if !isStr {
				return RecipeOut{}, fmt.Errorf("%w: workflow_json.start_command 必须是字符串", ErrBadRequest)
			}
			cleanCmd := strings.ReplaceAll(strings.ReplaceAll(cmdStr, "\r\n", "\n"), "\r", "\n")
			if hasDisallowedControl(cleanCmd, true) {
				return RecipeOut{}, fmt.Errorf("%w: workflow_json.start_command 包含非法控制字符", ErrBadRequest)
			}
			nextWF["start_command"] = cleanCmd
		}
		for _, pk := range []string{"port", "service_port"} {
			if rawP, exists := nextWF[pk]; exists && rawP != nil {
				if f, ok := toFloat(rawP); !ok || f < 1 || f > 65535 || f != float64(int(f)) {
					return RecipeOut{}, fmt.Errorf("%w: workflow_json.%s 必须是 1~65535 的合法端口整数", ErrBadRequest, pk)
				}
			}
		}
		if err := validateAudioStartCommand(nextWF); err != nil {
			return RecipeOut{}, err
		}
		rec.WorkflowJSON = nextWF
		rec.ExtractedParams = extractTunableParams(rec.WorkflowJSON)
		changed = true
	}
	if req.StartCommand != nil {
		cleanCmd := strings.ReplaceAll(strings.ReplaceAll(*req.StartCommand, "\r\n", "\n"), "\r", "\n")
		if hasDisallowedControl(cleanCmd, true) {
			return RecipeOut{}, fmt.Errorf("%w: start_command 包含非法控制字符", ErrBadRequest)
		}
		rec.WorkflowJSON["start_command"] = cleanCmd
		if err := validateAudioStartCommand(rec.WorkflowJSON); err != nil {
			return RecipeOut{}, err
		}
		rec.WorkflowJSON["use_custom_start_command"] = strings.TrimSpace(cleanCmd) != ""
		changed = true
	}
	portPtr := req.ServicePort
	if portPtr == nil {
		portPtr = req.DefaultPort
	}
	if portPtr != nil {
		if *portPtr < 1 || *portPtr > 65535 {
			return RecipeOut{}, fmt.Errorf("%w: 服务端口越界", ErrBadRequest)
		}
		rec.WorkflowJSON["service_port"] = *portPtr
		rec.WorkflowJSON["port"] = *portPtr
		changed = true
	}
	if !changed {
		return RecipeOut{}, fmt.Errorf("%w: 请至少提供一项待更新字段", ErrBadRequest)
	}

	wfBytes, _ := json.Marshal(rec.WorkflowJSON)
	epBytes, _ := json.Marshal(rec.ExtractedParams)
	now := core.UTCNowISO()
	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(ctx, `
UPDATE recipes SET
	name = ?, category = ?, description = ?, default_gpu = ?,
	estimated_vram_gb = ?, estimated_disk_gb = ?, model_repo = ?,
	license_name = ?, params_b = ?, default_quant = ?, release_label = ?,
	source_url = ?, workflow_json = ?, extracted_params_json = ?, updated_at = ?
WHERE id = ? AND builtin = 0`,
			rec.Name, rec.Category, rec.Description, rec.DefaultGPU,
			rec.EstimatedVRAMGB, rec.EstimatedDiskGB, rec.ModelRepo,
			rec.LicenseName, rec.ParamsB, rec.DefaultQuant, rec.ReleaseLabel,
			rec.SourceURL, string(wfBytes), string(epBytes), now, rec.ID,
		)
		return execErr
	})
	if err != nil {
		return RecipeOut{}, fmt.Errorf("更新自定义配方失败: %w", err)
	}
	s.bumpCatalogRevision()
	s.writeAudit(ctx, actor, "recipe.update", rec.ID, "ok", "更新自定义配方: "+rec.Name)
	return s.GetRecipe(ctx, rec.ID)
}

// DeleteCustomRecipe 安全删除自定义配方（内置配方拒 400、存在活跃部署拒 409）。
func (s *Service) DeleteCustomRecipe(ctx context.Context, recipeID, actor string) (RecipeDeleteResponse, error) {
	rec, err := s.GetRecipe(ctx, recipeID)
	if err != nil {
		return RecipeDeleteResponse{}, err
	}
	if rec.Builtin {
		return RecipeDeleteResponse{}, ErrBuiltinProtected
	}

	var activeCount int
	activeQuery := fmt.Sprintf(`
SELECT COUNT(*) FROM recipe_deployments
WHERE recipe_id = ? AND status IN (%s)`, core.ActiveDeploymentStatusSQLIn)
	if err := s.store.SQL.QueryRowContext(ctx, activeQuery, rec.ID).Scan(&activeCount); err != nil {
		return RecipeDeleteResponse{}, fmt.Errorf("检查关联活跃部署失败: %w", err)
	}
	if activeCount > 0 {
		return RecipeDeleteResponse{}, fmt.Errorf("%w: 该配方仍有 %d 个活跃部署运行中，请先停止部署后再删除", ErrConflict, activeCount)
	}

	err = db.RunWithRetry(ctx, 5, func() error {
		_, execErr := s.store.SQL.ExecContext(ctx, `DELETE FROM recipes WHERE id = ? AND builtin = 0`, rec.ID)
		return execErr
	})
	if err != nil {
		return RecipeDeleteResponse{}, fmt.Errorf("删除自定义配方失败: %w", err)
	}
	s.bumpCatalogRevision()
	s.writeAudit(ctx, actor, "recipe.delete", rec.ID, "ok", "安全删除自定义配方: "+rec.Name)
	return RecipeDeleteResponse{
		OK:         true,
		RecipeID:   rec.ID,
		RecipeName: rec.Name,
		Message:    fmt.Sprintf("已安全删除自定义配方「%s」", rec.Name),
	}, nil
}

func (s *Service) buildUniqueCloneName(ctx context.Context, baseName string) string {
	candidate := baseName + "（自定义副本）"
	if len([]rune(candidate)) > 95 {
		candidate = string([]rune(baseName)[:80]) + "（自定义副本）"
	}
	return s.buildUniqueExplicitCloneName(ctx, candidate)
}

func (s *Service) buildUniqueExplicitCloneName(ctx context.Context, candidate string) string {
	for i := 0; i < 50; i++ {
		tryName := candidate
		if i > 0 {
			tryName = fmt.Sprintf("%s #%d", candidate, i+1)
		}
		var cnt int
		_ = s.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipes WHERE name = ?`, tryName).Scan(&cnt)
		if cnt == 0 {
			return tryName
		}
	}
	return candidate + "-" + uuid.NewString()[:4]
}

func (s *Service) writeAudit(ctx context.Context, actor, action, resource, status, detail string) {
	if actor == "" {
		actor = "admin"
	}
	id := "aud-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	_ = db.RunWithRetry(ctx, 3, func() error {
		_, err := s.store.SQL.ExecContext(ctx, `
INSERT INTO audit_logs (id, actor, action, resource, status, detail, metadata_json, created_at)
VALUES (?, ?, ?, ?, ?, ?, '{}', ?)`, id, actor, action, resource, status, detail, core.UTCNowISO())
		return err
	})
}
