// 包 recipes 的核心领域服务与配方增删改查、脱敏导出及克隆逻辑。
package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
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
	store             *db.Store
	settings          core.Settings
	vault             *core.Vault
	cat               *catalog.Catalog
	nodeLocks         bus.DistLock
	executor          RemoteExecutor
	onCatalogChanged  func()
	hasActiveTraining func(ctx context.Context, nodeID string) (bool, error)
	onNodeReset       func(nodeID string)
	nowFunc           func() time.Time

	probeMu           sync.Mutex
	probeFails        map[string]int
	semanticFails     map[string]int
	watcherLastProbed map[string]time.Time

	nodeEpochMu sync.Mutex
	nodeEpochs  map[string]uint64

	hubClient    *http.Client
	hubBaseURL   string
	hubMirrorURL string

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

// InvalidateCatalog 供本地写入和其他副本提交的配方恢复共同失效目录版本。
// 注意：直接调用本方法仅递增本地版本号，不会触发 onCatalogChanged，防止跨副本广播回环。
func (s *Service) InvalidateCatalog() {
	s.catalogRev.Add(1)
}

// notifyCatalogChanged 在本地完成配方增删改、克隆或目录同步后递增版本并触发跨副本失效广播回调。
func (s *Service) notifyCatalogChanged() {
	s.InvalidateCatalog()
	if s.onCatalogChanged != nil {
		s.onCatalogChanged()
	}
}

// SetOnCatalogChanged 注入本地配方目录变更回调（仅本地增删改/克隆/同步触发，外部直接调用 InvalidateCatalog 不触发以防广播回环）。
func (s *Service) SetOnCatalogChanged(fn func()) {
	s.onCatalogChanged = fn
}

// SetHasActiveTraining 注入节点活跃训练检测回调（例如 training.Service.HasActiveTrainingOnNode），用于防止重置或自动部署误伤正在训练的节点。
func (s *Service) SetHasActiveTraining(fn func(ctx context.Context, nodeID string) (bool, error)) {
	s.hasActiveTraining = fn
}

// SetOnNodeReset 注入节点重置成功后的联动清理回调（例如清除算力池 5 分钟远端显存/模型观测缓存）。
func (s *Service) SetOnNodeReset(fn func(nodeID string)) {
	s.onNodeReset = fn
}

// LastListDeploymentsSQLCountForTest 返回最近一次 ListDeployments 实际执行的 SQL 语句条数（恒定 <= 3）。
func (s *Service) LastListDeploymentsSQLCountForTest() int64 {
	return s.lastListDeploySQLCount.Load()
}

// NewService 构造配方领域服务实例（若未传入目录清单则自动加载内嵌 83 款模型清单）。
func NewService(store *db.Store, settings core.Settings, cat *catalog.Catalog, evBus bus.EventBus, executor RemoteExecutor) *Service {
	if cat == nil {
		cat = catalog.MustLoad()
	}
	nodeLocks, ok := evBus.(bus.DistLock)
	if !ok {
		nodeLocks = bus.NewMemoryBus()
	}
	svc := &Service{
		store:             store,
		settings:          settings,
		cat:               cat,
		nodeLocks:         nodeLocks,
		executor:          executor,
		probeFails:        make(map[string]int),
		semanticFails:     make(map[string]int),
		watcherLastProbed: make(map[string]time.Time),
		nodeEpochs:        make(map[string]uint64),
		hubClient:         newSafeHubHTTPClient(15 * time.Second),
		hubBaseURL:        "https://huggingface.co",
		hubMirrorURL:      "https://hf-mirror.com",
	}
	// 进程重启后不能让旧浏览器的条件请求命中同一个初始编号。
	svc.catalogRev.Store(uint64(time.Now().UnixNano()))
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

// nodeEpoch 返回节点当前操作代际号，供无锁探针回写显存前检测在途是否发生过重置、停服或替换。
func (s *Service) nodeEpoch(nodeID string) uint64 {
	s.nodeEpochMu.Lock()
	defer s.nodeEpochMu.Unlock()
	if s.nodeEpochs == nil {
		return 0
	}
	return s.nodeEpochs[strings.TrimSpace(nodeID)]
}

// bumpNodeEpoch 在节点重置、停服、部署或重载后递增操作代际号，作废所有在途旧探针的陈旧显存快照。
func (s *Service) bumpNodeEpoch(nodeID string) uint64 {
	id := strings.TrimSpace(nodeID)
	if id == "" {
		return 0
	}
	s.nodeEpochMu.Lock()
	defer s.nodeEpochMu.Unlock()
	if s.nodeEpochs == nil {
		s.nodeEpochs = make(map[string]uint64)
	}
	s.nodeEpochs[id]++
	return s.nodeEpochs[id]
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

// EnsureCatalogSynced 将内嵌 83 款内置模型幂等同步至数据库，并在同步后刷新目录缓存版本号。
func (s *Service) EnsureCatalogSynced(ctx context.Context) error {
	if err := s.cat.SyncToDB(ctx, s.store); err != nil {
		return err
	}
	s.notifyCatalogChanged()
	return nil
}

// Catalog 返回内存只读内置模型清单实例。
func (s *Service) Catalog() *catalog.Catalog {
	return s.cat
}

// attachRecipeGuide 为官方内置配方从编译期只读目录深拷贝挂载选型导购信息，自定义与克隆配方保持 nil。
func (s *Service) attachRecipeGuide(rec *RecipeOut) {
	if rec == nil {
		return
	}
	if !rec.Builtin || s == nil || s.cat == nil {
		rec.Guide = nil
		return
	}
	spec, ok := s.cat.Get(rec.ID)
	if !ok || spec.Guide == nil {
		rec.Guide = nil
		return
	}
	rec.Guide = spec.Guide.Clone()
}

// ListRecipes 按分类查询全部内置与自定义模型配方（若数据库尚空则自动补齐 136 款内置模型）。
func (s *Service) ListRecipes(ctx context.Context, category string) ([]RecipeOut, error) {
	var cnt int
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM recipes WHERE builtin = 1`).Scan(&cnt); err == nil && cnt < catalog.ExpectedBuiltinCount {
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

	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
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
		s.attachRecipeGuide(&item)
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
	s.attachRecipeGuide(&item)
	return item, nil
}

// ImportCustomRecipe 校验并导入用户自定义工作流 JSON 为新配方（兼容导出信封自动拆包），自动抽取可调表单参数。
func (s *Service) ImportCustomRecipe(ctx context.Context, req RecipeImportRequest, actor string) (RecipeOut, error) {
	req = unwrapRecipeImportEnvelope(req)
	if err := validateParamsB(req.ParamsB); err != nil {
		return RecipeOut{}, err
	}
	name := strings.TrimSpace(req.Name)
	if !validRecipeName(name) {
		return RecipeOut{}, fmt.Errorf("%w: 配方名称需为 1~100 字单行非空文本", ErrBadRequest)
	}
	if len(req.WorkflowJSON) == 0 {
		return RecipeOut{}, fmt.Errorf("%w: workflow_json 不能为空对象", ErrBadRequest)
	}
	wf, err := validatedWorkflow(req.WorkflowJSON)
	if err != nil {
		return RecipeOut{}, err
	}
	req.WorkflowJSON = wf
	if math.IsNaN(req.EstimatedVRAMGB) || math.IsInf(req.EstimatedVRAMGB, 0) ||
		math.IsNaN(req.EstimatedDiskGB) || math.IsInf(req.EstimatedDiskGB, 0) ||
		req.EstimatedVRAMGB < 0 || req.EstimatedVRAMGB > 512 || req.EstimatedDiskGB < 0 || req.EstimatedDiskGB > 2000 ||
		hasDisallowedControl(strings.TrimSpace(req.DefaultGPU), false) {
		return RecipeOut{}, fmt.Errorf("%w: 预计显存、磁盘或显卡型号非法", ErrBadRequest)
	}
	cat := strings.ToLower(strings.TrimSpace(req.Category))
	if cat == "" {
		cat = "custom"
	}
	if err := validateRecipeCategory(cat); err != nil {
		return RecipeOut{}, err
	}
	releaseLabel := strings.TrimSpace(req.ReleaseLabel)
	if releaseLabel == "" {
		releaseLabel = "自定义导入"
	} else if len([]rune(releaseLabel)) > 80 || hasDisallowedControl(releaseLabel, false) {
		return RecipeOut{}, fmt.Errorf("%w: release_label 须为不超过 80 字的单行合法文本", ErrBadRequest)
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
	if err := validateRecipeDefaultQuant(defaultQuant); err != nil {
		return RecipeOut{}, err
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
	if modelRepo == "" {
		modelRepo = strings.TrimSpace(toString(req.WorkflowJSON["model_name"]))
	}
	if err := validateRecipeModelRepo(modelRepo); err != nil {
		return RecipeOut{}, err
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
) VALUES (?, ?, ?, ?, 0, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			id, name, cat, desc, defaultGPU, estVRAM, estDisk, modelRepo,
			strings.TrimSpace(req.LicenseName), req.ParamsB, defaultQuant, releaseLabel,
			strings.TrimSpace(req.SourceURL), string(wfBytes), string(epBytes), now, now,
		)
		return execErr
	})
	if err != nil {
		return RecipeOut{}, fmt.Errorf("写入自定义配方失败: %w", err)
	}
	s.notifyCatalogChanged()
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
		Name:            redactSecrets(rec.Name),
		Category:        rec.Category,
		Description:     redactSecrets(rec.Description),
		DefaultGPU:      redactSecrets(rec.DefaultGPU),
		EstimatedVRAMGB: rec.EstimatedVRAMGB,
		EstimatedDiskGB: rec.EstimatedDiskGB,
		ModelRepo:       rec.ModelRepo,
		LicenseName:     redactSecrets(rec.LicenseName),
		ParamsB:         rec.ParamsB,
		DefaultQuant:    rec.DefaultQuant,
		ReleaseLabel:    redactSecrets(rec.ReleaseLabel),
		SourceURL:       redactSecrets(rec.SourceURL),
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
	baseName := strings.TrimSpace(customName)
	if baseName == "" {
		baseName = cloneNameWithSuffix(src.Name, "（自定义副本）")
	} else if !validRecipeName(baseName) {
		return RecipeCloneResponse{}, fmt.Errorf("%w: 自定义副本名称需为 1~100 字单行有效文本", ErrBadRequest)
	}
	var cloneName string
	clonedWF := cloneParamsMap(src.WorkflowJSON)
	if asrEng, _, managed := resolveManagedASREngine(src); managed {
		if strings.TrimSpace(toString(clonedWF["pipeline_kind"])) == "" {
			switch asrEng {
			case "sensevoice":
				clonedWF["pipeline_kind"] = "sensevoice_asr"
			case "qwen3_asr":
				clonedWF["pipeline_kind"] = "qwen3_asr"
			default:
				clonedWF["pipeline_kind"] = "whisper_asr"
			}
		}
	}
	wfBytes, _ := json.Marshal(clonedWF)
	epBytes, _ := json.Marshal(src.ExtractedParams)
	newID := "recipe-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	now := core.UTCNowISO()

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(ctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		// SQLite 使用即时写事务。PostgreSQL 在选名时与其他克隆、导入及改名互斥。
		if s.store.Dialect == db.DialectPostgres {
			if _, err := tx.ExecContext(ctx, "LOCK TABLE recipes IN SHARE ROW EXCLUSIVE MODE"); err != nil {
				return err
			}
		}
		cloneName, err = availableCloneName(ctx, tx, baseName)
		if err != nil {
			return err
		}
		_, execErr := tx.ExecContext(ctx, `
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
		if execErr != nil {
			return execErr
		}
		return tx.Commit()
	})
	if err != nil {
		return RecipeCloneResponse{}, fmt.Errorf("克隆模型配方失败: %w", err)
	}
	s.notifyCatalogChanged()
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

// UpdateCustomRecipe 安全局部更新自定义配方（加自定义配方互斥锁、事务读改写并校验影响行数，官方内置配方铁血拒绝）。
func (s *Service) UpdateCustomRecipe(ctx context.Context, recipeID string, req RecipePatchRequest, actor string) (RecipeOut, error) {
	cleanID := strings.TrimSpace(recipeID)
	preRec, err := s.GetRecipe(ctx, cleanID)
	if err != nil {
		return RecipeOut{}, err
	}
	if preRec.Builtin {
		return RecipeOut{}, ErrBuiltinProtected
	}

	if req.DefaultGPU != nil && req.RecommendedGPU != nil && strings.TrimSpace(*req.DefaultGPU) != strings.TrimSpace(*req.RecommendedGPU) {
		return RecipeOut{}, fmt.Errorf("%w: default_gpu 与 recommended_gpu 传值冲突", ErrBadRequest)
	}
	if req.ServicePort != nil && req.DefaultPort != nil && *req.ServicePort != *req.DefaultPort {
		return RecipeOut{}, fmt.Errorf("%w: service_port 与 default_port 传值冲突", ErrBadRequest)
	}

	release, err := s.lockCustomRecipe(ctx, preRec.ID)
	if err != nil {
		return RecipeOut{}, err
	}
	defer release()

	var updatedName string
	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		query := `
SELECT id, name, category, description, builtin, default_gpu,
       estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
       params_b, default_quant, release_label, source_url,
       workflow_json, extracted_params_json, created_at, updated_at
FROM recipes WHERE id = ?`
		if s.store.Dialect == db.DialectPostgres {
			query += " FOR UPDATE"
		}
		rec, scanErr := scanRecipeRow(tx.QueryRowContext(ctx, query, cleanID))
		if scanErr != nil {
			if scanErr == sql.ErrNoRows {
				return ErrNotFound
			}
			return scanErr
		}
		if rec.Builtin {
			return ErrBuiltinProtected
		}

		changed := false
		if req.Name != nil {
			v := strings.TrimSpace(*req.Name)
			if !validRecipeName(v) {
				return fmt.Errorf("%w: 配方名称非法", ErrBadRequest)
			}
			rec.Name = v
			changed = true
		}
		if req.Description != nil {
			rec.Description = strings.TrimSpace(*req.Description)
			changed = true
		}
		if req.Category != nil {
			cat := strings.ToLower(strings.TrimSpace(*req.Category))
			if err := validateRecipeCategory(cat); err != nil {
				return err
			}
			rec.Category = cat
			changed = true
		}
		gpuPtr := req.DefaultGPU
		if gpuPtr == nil {
			gpuPtr = req.RecommendedGPU
		}
		if gpuPtr != nil {
			v := strings.TrimSpace(*gpuPtr)
			if v == "" || hasDisallowedControl(v, false) {
				return fmt.Errorf("%w: 显卡型号非法", ErrBadRequest)
			}
			rec.DefaultGPU = v
			changed = true
		}
		if req.EstimatedVRAMGB != nil {
			if math.IsNaN(*req.EstimatedVRAMGB) || math.IsInf(*req.EstimatedVRAMGB, 0) || *req.EstimatedVRAMGB <= 0 || *req.EstimatedVRAMGB > 512 {
				return fmt.Errorf("%w: 预计显存越界", ErrBadRequest)
			}
			rec.EstimatedVRAMGB = *req.EstimatedVRAMGB
			changed = true
		}
		if req.EstimatedDiskGB != nil {
			if math.IsNaN(*req.EstimatedDiskGB) || math.IsInf(*req.EstimatedDiskGB, 0) || *req.EstimatedDiskGB <= 0 || *req.EstimatedDiskGB > 2000 {
				return fmt.Errorf("%w: 预计磁盘越界", ErrBadRequest)
			}
			rec.EstimatedDiskGB = *req.EstimatedDiskGB
			changed = true
		}
		oldRepo, oldQuant := rec.ModelRepo, rec.DefaultQuant
		if req.ModelRepo != nil {
			v := strings.TrimSpace(*req.ModelRepo)
			if err := validateRecipeModelRepo(v); err != nil {
				return err
			}
			rec.ModelRepo = v
			changed = true
		}
		if req.LicenseName != nil {
			rec.LicenseName = strings.TrimSpace(*req.LicenseName)
			changed = true
		}
		if req.ParamsB != nil {
			if err := validateParamsB(*req.ParamsB); err != nil {
				return err
			}
			rec.ParamsB = *req.ParamsB
			changed = true
		}
		if req.DefaultQuant != nil {
			v := strings.TrimSpace(*req.DefaultQuant)
			if err := validateRecipeDefaultQuant(v); err != nil {
				return err
			}
			rec.DefaultQuant = v
			changed = true
		}
		if req.ReleaseLabel != nil {
			v := strings.TrimSpace(*req.ReleaseLabel)
			if len([]rune(v)) > 80 || hasDisallowedControl(v, false) {
				return fmt.Errorf("%w: release_label 非法", ErrBadRequest)
			}
			rec.ReleaseLabel = v
			changed = true
		}
		if req.SourceURL != nil {
			u := strings.TrimSpace(*req.SourceURL)
			if u != "" {
				if err := validateHTTPURL(u); err != nil {
					return fmt.Errorf("%w: %v", ErrBadRequest, err)
				}
			}
			rec.SourceURL = u
			changed = true
		}
		if req.WorkflowJSON != nil {
			nextWF, err := validatedWorkflow(req.WorkflowJSON)
			if err != nil {
				return err
			}
			rec.WorkflowJSON = nextWF
			rec.ExtractedParams = extractTunableParams(rec.WorkflowJSON)
			changed = true
		}
		if rec.WorkflowJSON == nil {
			rec.WorkflowJSON = map[string]any{}
		}
		if req.StartCommand != nil {
			cleanCmd := strings.ReplaceAll(strings.ReplaceAll(*req.StartCommand, "\r\n", "\n"), "\r", "\n")
			if hasDisallowedControl(cleanCmd, true) {
				return fmt.Errorf("%w: start_command 包含非法控制字符", ErrBadRequest)
			}
			rec.WorkflowJSON["start_command"] = cleanCmd
			rec.WorkflowJSON["use_custom_start_command"] = strings.TrimSpace(cleanCmd) != ""
			if err := validateAudioStartCommand(rec.WorkflowJSON); err != nil {
				return err
			}
			changed = true
		}
		if req.WorkflowJSON == nil {
			// 须在写入 start_command 之后再同步仓库与量化，确保自定义启动命令中的 {quant_tag}/{quantization} 键判定准确。
			syncRecipeRepoAndQuant(&rec, oldRepo, oldQuant)
		}
		portPtr := req.ServicePort
		if portPtr == nil {
			portPtr = req.DefaultPort
		}
		if portPtr != nil {
			if *portPtr < 1 || *portPtr > 65535 {
				return fmt.Errorf("%w: 服务端口越界", ErrBadRequest)
			}
			rec.WorkflowJSON["service_port"] = *portPtr
			rec.WorkflowJSON["port"] = *portPtr
			// 只改端口的默认值，保留其他参数的枚举、顺序和标签。
			foundPort := false
			for _, p := range rec.ExtractedParams {
				if p["key"] == "port" {
					p["default"] = *portPtr
					p["type"] = "number"
					foundPort = true
				}
			}
			if !foundPort {
				rec.ExtractedParams = append(rec.ExtractedParams, extractTunableParams(map[string]any{"port": *portPtr})...)
			}
			changed = true
		}
		if !changed {
			return fmt.Errorf("%w: 请至少提供一项待更新字段", ErrBadRequest)
		}

		wfBytes, marshalErr := json.Marshal(rec.WorkflowJSON)
		if marshalErr != nil || len(wfBytes) > 256*1024 {
			return fmt.Errorf("%w: workflow_json 必须是合法且不超过 256 KiB 的 JSON 对象", ErrBadRequest)
		}
		epBytes, _ := json.Marshal(rec.ExtractedParams)
		now := core.UTCNowISO()
		res, execErr := tx.ExecContext(ctx, `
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
		if execErr != nil {
			return execErr
		}
		if affected, aErr := res.RowsAffected(); aErr != nil {
			return aErr
		} else if affected != 1 {
			return ErrNotFound
		}
		updatedName = rec.Name
		return tx.Commit()
	})
	if err != nil {
		return RecipeOut{}, err
	}
	s.notifyCatalogChanged()
	s.writeAudit(ctx, actor, "recipe.update", preRec.ID, "ok", "更新自定义配方: "+updatedName)
	return s.GetRecipe(ctx, preRec.ID)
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

	release, err := s.lockCustomRecipe(ctx, rec.ID)
	if err != nil {
		return RecipeDeleteResponse{}, err
	}
	defer release()

	rec.Name, err = s.deleteUnusedRecipe(ctx, rec.ID)
	if err != nil {
		return RecipeDeleteResponse{}, fmt.Errorf("删除自定义配方失败: %w", err)
	}
	s.notifyCatalogChanged()
	s.writeAudit(ctx, actor, "recipe.delete", rec.ID, "ok", "安全删除自定义配方: "+rec.Name)
	return RecipeDeleteResponse{
		OK:         true,
		RecipeID:   rec.ID,
		RecipeName: rec.Name,
		Message:    fmt.Sprintf("已安全删除自定义配方「%s」", rec.Name),
	}, nil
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

func validateParamsB(value float64) error {
	if value < 0 || math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("%w: 模型参数量必须是非负有限数字", ErrBadRequest)
	}
	return nil
}

func validateRecipeCategory(cat string) error {
	switch strings.ToLower(strings.TrimSpace(cat)) {
	case string(catalog.CategoryLLM),
		string(catalog.CategoryUncensored),
		string(catalog.CategoryImage),
		string(catalog.CategoryVideo),
		string(catalog.CategoryAudio),
		string(catalog.CategoryCustom):
		return nil
	default:
		return fmt.Errorf("%w: 非法配方分类 %q（允许 llm/uncensored/image/video/audio/custom）", ErrBadRequest, strings.TrimSpace(cat))
	}
}

func validatedWorkflow(wf map[string]any) (map[string]any, error) {
	if len(wf) == 0 {
		return nil, fmt.Errorf("%w: workflow_json 不能为空对象", ErrBadRequest)
	}
	rawWF, mErr := json.Marshal(wf)
	if mErr != nil || len(rawWF) > 256*1024 {
		return nil, fmt.Errorf("%w: workflow_json 必须是合法且不超过 256 KiB 的 JSON 对象", ErrBadRequest)
	}
	var nextWF map[string]any
	if uErr := json.Unmarshal(rawWF, &nextWF); uErr != nil || len(nextWF) == 0 {
		return nil, fmt.Errorf("%w: workflow_json 格式非法", ErrBadRequest)
	}
	if rawCmd, hasCmd := nextWF["start_command"]; hasCmd && rawCmd != nil {
		cmdStr, isStr := rawCmd.(string)
		if !isStr {
			return nil, fmt.Errorf("%w: workflow_json.start_command 必须是字符串", ErrBadRequest)
		}
		cleanCmd := strings.ReplaceAll(strings.ReplaceAll(cmdStr, "\r\n", "\n"), "\r", "\n")
		if hasDisallowedControl(cleanCmd, true) {
			return nil, fmt.Errorf("%w: workflow_json.start_command 包含非法控制字符", ErrBadRequest)
		}
		nextWF["start_command"] = cleanCmd
	}
	if err := validatePorts(nextWF); err != nil {
		return nil, err
	}
	if err := validateAudioStartCommand(nextWF); err != nil {
		return nil, err
	}
	return nextWF, nil
}

func validateRecipeModelRepo(v string) error {
	if len(v) > 200 || hasDisallowedControl(v, false) {
		return fmt.Errorf("%w: 模型仓库标识非法", ErrBadRequest)
	}
	return nil
}

func validateRecipeDefaultQuant(v string) error {
	if len(v) > 64 || hasDisallowedControl(v, false) {
		return fmt.Errorf("%w: 默认精度非法", ErrBadRequest)
	}
	return nil
}

func validatePorts(nextWF map[string]any) error {
	var parsedPort, parsedSvcPort int
	var hasPort, hasSvcPort bool
	for _, pk := range []string{"port", "service_port"} {
		if rawP, exists := nextWF[pk]; exists && rawP != nil {
			f, ok := toFloat(rawP)
			if !ok || f < 1 || f > 65535 || f != float64(int(f)) {
				return fmt.Errorf("%w: %s 必须是 1~65535 的合法端口整数", ErrBadRequest, pk)
			}
			if pk == "port" {
				parsedPort, hasPort = int(f), true
			} else {
				parsedSvcPort, hasSvcPort = int(f), true
			}
		}
	}
	if hasPort && hasSvcPort && parsedPort != parsedSvcPort {
		return fmt.Errorf("%w: port(%d) 与 service_port(%d) 不能同时指定不同端口", ErrBadRequest, parsedPort, parsedSvcPort)
	}
	return nil
}

// syncExplicitServicePort 实现 port 与 service_port 单侧变更时的双向对齐：
// - 仅传入 service_port（未传 port）时同步覆盖 merged["port"]，防止配方默认 port 抢占覆盖；
// - 仅传入 port（未传 service_port）且 merged 中遗留旧 service_port 时同步覆写，防止重配报 400 端口冲突（P1-059）。
func syncExplicitServicePort(reqParams, merged map[string]any) {
	if reqParams == nil || merged == nil {
		return
	}
	rawPort, hasPort := reqParams["port"]
	rawSvc, hasSvc := reqParams["service_port"]
	portExplicit := hasPort && rawPort != nil
	svcExplicit := hasSvc && rawSvc != nil
	if portExplicit && !svcExplicit {
		if _, exists := merged["service_port"]; exists {
			if n := toInt(rawPort); n >= 1 && n <= 65535 {
				merged["service_port"] = n
			}
		}
		return
	}
	if svcExplicit && !portExplicit {
		if n := toInt(rawSvc); n >= 1 && n <= 65535 {
			merged["port"] = n
			merged["service_port"] = n
		}
	}
}

// 引擎量化参数与表列精度标签词汇不同（如 int4 对应 bitsandbytes），按可选项映射，无法映射时保留原值。
var quantLabelAliases = map[string][]string{
	"int4": {"bitsandbytes"}, "bnb": {"bitsandbytes"}, "nf4": {"bitsandbytes"},
	"fp16": {"fp16", "bf16"}, "bf16": {"bf16"},
}

// normalizeVLLMQuantValue 将表列 default_quant 映射为 vLLM 工作流可识别的标准量化名；
// 无选项列表时保持 fp16 不降格为 bf16，标准预量化名（awq/gptq/fp8/nvfp4 等）原样保留。
func normalizeVLLMQuantValue(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "int4", "bnb", "nf4", "bitsandbytes":
		return "bitsandbytes"
	case "fp16":
		return "fp16"
	case "bf16":
		return "bf16"
	case "fp8":
		return "fp8"
	case "nvfp4":
		return "nvfp4"
	case "mxfp4":
		return "mxfp4"
	case "awq":
		return "awq"
	case "gptq":
		return "gptq"
	case "int8":
		return "int8"
	case "bf16_nvfp4_kv":
		return "bf16_nvfp4_kv"
	default:
		return ""
	}
}

// normalizeGGUFQuantTag 校验并返回 GGUF 量化档位标签（去除首尾空白并确保不含内部空白）。
func normalizeGGUFQuantTag(raw string) string {
	clean := strings.TrimSpace(raw)
	if clean == "" || strings.ContainsAny(clean, " \t\r\n") {
		return ""
	}
	return clean
}

func syncRecipeRepoAndQuant(rec *RecipeOut, oldRepo, oldQuant string) {
	if rec.WorkflowJSON == nil {
		rec.WorkflowJSON = map[string]any{}
	}
	repoChanged := rec.ModelRepo != "" && rec.ModelRepo != oldRepo
	if repoChanged {
		repo := rec.ModelRepo
		_, hasWFModelID := rec.WorkflowJSON["model_id"]
		hasParamModelID := false
		for _, p := range rec.ExtractedParams {
			if p["key"] == "model_id" {
				p["default"] = repo
				hasParamModelID = true
			}
		}
		if hasWFModelID {
			rec.WorkflowJSON["model_id"] = repo
		} else if _, hasWFModelName := rec.WorkflowJSON["model_name"]; hasWFModelName {
			rec.WorkflowJSON["model_name"] = repo
		}
		if !hasWFModelID && !hasParamModelID {
			for _, p := range rec.ExtractedParams {
				if p["key"] == "model_name" {
					p["default"] = repo
				}
			}
		}
		if isPrequantizedRepo(rec.ModelRepo, rec.DefaultQuant) {
			// 换仓为原生预量化仓库时，无论 default_quant 是否变更或是否命中旧枚举，均主动删除 quantization 的陈旧动态量化选项。
			nonBNBINT4 := isNativeNonBNBINT4Repo(rec.ModelRepo)
			keepExplicitBNB := strings.EqualFold(strings.TrimSpace(rec.DefaultQuant), "bitsandbytes") || strings.EqualFold(strings.TrimSpace(rec.DefaultQuant), "bnb")
			for _, p := range rec.ExtractedParams {
				if p["key"] == "quantization" {
					delete(p, "options")
					if nonBNBINT4 && !keepExplicitBNB {
						p["default"] = ""
					}
				}
			}
			if nonBNBINT4 && !keepExplicitBNB {
				// 克隆带 bitsandbytes 的动态量化配方换仓为非 bnb 原生 INT4 仓时，清除残留动态量化配置，交由 vLLM 自动识别。
				delete(rec.WorkflowJSON, "quantization")
			}
		}
	}
	quant := strings.TrimSpace(rec.DefaultQuant)
	if quant == "" {
		return
	}
	_, quantKey := memoryParamKeys(*rec)
	var param map[string]any
	for _, p := range rec.ExtractedParams {
		if p["key"] == quantKey {
			param = p
		}
	}
	_, inWorkflow := rec.WorkflowJSON[quantKey]
	customPlaceholder := ResolveAdapter(*rec).EngineKind() == "custom" &&
		strings.Contains(toString(rec.WorkflowJSON["start_command"]), "{"+quantKey+"}")
	if strings.EqualFold(quant, oldQuant) && !(customPlaceholder && param == nil && !inWorkflow) {
		return
	}
	if param == nil && !inWorkflow && !customPlaceholder {
		return
	}
	lowerQuant := strings.ToLower(quant)
	candidates := append([]string{lowerQuant}, quantLabelAliases[lowerQuant]...)
	value := ""
	var options []any
	if param != nil {
		switch v := param["options"].(type) {
		case []any:
			options = v
		case []string:
			for _, o := range v {
				options = append(options, o)
			}
		}
	}
	if len(options) > 0 {
		matchCandidates := candidates
		if repoChanged {
			// 换仓后旧选项可能已过时，仅接受精确命中（或 int4->bitsandbytes 等确定别名），
			// 不将新仓库的 fp16 强行降格为旧选项里的 bf16。
			matchCandidates = []string{lowerQuant}
			if quantKey == "quantization" {
				if norm := normalizeVLLMQuantValue(quant); norm != "" && norm != lowerQuant {
					matchCandidates = append(matchCandidates, norm)
				}
			}
		}
		for _, c := range matchCandidates {
			for _, o := range options {
				if strings.EqualFold(toString(o), c) {
					value = toString(o)
					break
				}
			}
			if value != "" {
				break
			}
		}
		if value == "" {
			switch quantKey {
			case "quantization":
				if isNativeNonBNBINT4Repo(rec.ModelRepo) && strings.EqualFold(quant, "int4") {
					value = "int4"
				} else {
					value = normalizeVLLMQuantValue(quant)
				}
			case "quant_tag":
				value = normalizeGGUFQuantTag(quant)
			}
			if value != "" && param != nil {
				if repoChanged {
					// 同步换仓且新量化超出旧选项时清理陈旧静态枚举，避免后续部署界面锁死旧选项。
					delete(param, "options")
				} else {
					param["options"] = append(options, value)
				}
			}
		}
	} else {
		switch quantKey {
		case "quantization":
			if isNativeNonBNBINT4Repo(rec.ModelRepo) && strings.EqualFold(quant, "int4") {
				value = "int4"
			} else {
				value = normalizeVLLMQuantValue(quant)
			}
		case "quant_tag":
			value = normalizeGGUFQuantTag(quant)
		}
	}
	if value == "" {
		return
	}
	if inWorkflow || customPlaceholder {
		rec.WorkflowJSON[quantKey] = value
	}
	if param != nil {
		param["default"] = value
	} else if customPlaceholder {
		rec.ExtractedParams = append(rec.ExtractedParams, extractTunableParams(map[string]any{quantKey: value})...)
	}
}
