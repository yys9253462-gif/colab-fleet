// 包 recipes 的开源模型社区（Hugging Face / 国内镜像源）联网检索、安全一键导入与导出信封拆包实现。
package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

// ErrHubUpstream 表示联网访问开源模型社区接口失败（供路由映射为 502 Bad Gateway）。
var ErrHubUpstream = errors.New("连接开源模型社区失败")

var (
	validHubRepoIDRe  = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,95}/[A-Za-z0-9][A-Za-z0-9_.-]{0,120}$`)
	paramsBGuessRe    = regexp.MustCompile(`(?i)(?:^|[-_./\s])(\d{1,3}(?:\.\d{1,2})?)b(?:$|[-_./\s])`)
	nativeNVFP4RepoRe = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])NVFP4(?:$|[^A-Z0-9])`)
)

func isNativeNVFP4Repo(repoID string) bool {
	return nativeNVFP4RepoRe.MatchString(strings.TrimSpace(repoID))
}

// unwrapRecipeImportEnvelope 兼容直接粘贴导出信封 JSON（或含嵌套 recipe 字段的对象）导入为自定义配方。
func unwrapRecipeImportEnvelope(req RecipeImportRequest) RecipeImportRequest {
	if len(req.Recipe) == 0 {
		return req
	}
	sub := req.Recipe
	if strings.TrimSpace(req.Name) == "" {
		req.Name = strings.TrimSpace(toString(sub["name"]))
	}
	if strings.TrimSpace(req.Category) == "" {
		req.Category = strings.TrimSpace(toString(sub["category"]))
	}
	if strings.TrimSpace(req.Description) == "" {
		req.Description = strings.TrimSpace(toString(sub["description"]))
	}
	if strings.TrimSpace(req.DefaultGPU) == "" {
		req.DefaultGPU = strings.TrimSpace(toString(sub["default_gpu"]))
	}
	if req.EstimatedVRAMGB <= 0 {
		if v, ok := toFloat(sub["estimated_vram_gb"]); ok && v > 0 {
			req.EstimatedVRAMGB = v
		}
	}
	if req.EstimatedDiskGB <= 0 {
		if v, ok := toFloat(sub["estimated_disk_gb"]); ok && v > 0 {
			req.EstimatedDiskGB = v
		}
	}
	if strings.TrimSpace(req.ModelRepo) == "" {
		req.ModelRepo = strings.TrimSpace(toString(sub["model_repo"]))
	}
	if strings.TrimSpace(req.LicenseName) == "" {
		req.LicenseName = strings.TrimSpace(toString(sub["license_name"]))
	}
	if req.ParamsB <= 0 {
		if v, ok := toFloat(sub["params_b"]); ok && v > 0 {
			req.ParamsB = v
		}
	}
	if strings.TrimSpace(req.DefaultQuant) == "" {
		req.DefaultQuant = strings.TrimSpace(toString(sub["default_quant"]))
	}
	if strings.TrimSpace(req.ReleaseLabel) == "" {
		req.ReleaseLabel = strings.TrimSpace(toString(sub["release_label"]))
	}
	if strings.TrimSpace(req.SourceURL) == "" {
		req.SourceURL = strings.TrimSpace(toString(sub["source_url"]))
	}
	if len(req.WorkflowJSON) == 0 {
		if wf, ok := sub["workflow_json"].(map[string]any); ok && len(wf) > 0 {
			req.WorkflowJSON = wf
		}
	}
	return req
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case float32:
		return float64(x), true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		return f, err == nil
	default:
		return 0, false
	}
}

type hfModelPayload struct {
	ID           string   `json:"id"`
	ModelID      string   `json:"modelId"`
	Author       string   `json:"author"`
	Downloads    int64    `json:"downloads"`
	Likes        int64    `json:"likes"`
	PipelineTag  string   `json:"pipeline_tag"`
	LibraryName  string   `json:"library_name"`
	Tags         []string `json:"tags"`
	LastModified string   `json:"lastModified"`
	Gated        any      `json:"gated"`
}

var (
	errHubRepoNotFound = errors.New("开源社区未找到该模型仓库（HTTP 404）")
	errHubRepoGated    = errors.New("开源社区模型仓库需要授权访问（HTTP 401/403）")
)

func isHubGatedPayload(raw any) bool {
	switch v := raw.(type) {
	case bool:
		return v
	case string:
		clean := strings.ToLower(strings.TrimSpace(v))
		return clean != "" && clean != "false" && clean != "0" && clean != "no"
	default:
		return false
	}
}

// rejectHubRedirect 严格禁止模型社区 HTTP 请求跟随 301/302/307/308 重定向，防止上游或中间人诱导访问云元数据或内网。
func rejectHubRedirect(_ *http.Request, _ []*http.Request) error {
	return fmt.Errorf("%w: 出于防内网探测安全策略，已禁止开源模型社区请求自动重定向", ErrHubUpstream)
}

func newSafeHubHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout:       timeout,
		CheckRedirect: rejectHubRedirect,
	}
}

func (s *Service) resolveHubOrigin(mirror bool) string {
	if mirror {
		if strings.TrimSpace(s.hubMirrorURL) != "" {
			return strings.TrimRight(s.hubMirrorURL, "/")
		}
		return "https://hf-mirror.com"
	}
	if strings.TrimSpace(s.hubBaseURL) != "" {
		return strings.TrimRight(s.hubBaseURL, "/")
	}
	return "https://huggingface.co"
}

// SearchHubModels 实时联网检索 Hugging Face（或 hf-mirror 国内镜像源）开源模型并自动分类与过滤非 CUDA 噪声仓。
func (s *Service) SearchHubModels(ctx context.Context, query, category, sortBy string, limit int, mirror bool) (HubSearchResponse, error) {
	if limit <= 0 {
		limit = 12
	}
	if limit > 50 {
		limit = 50
	}
	cleanCat := strings.ToLower(strings.TrimSpace(category))
	switch cleanCat {
	case "", "all", "llm", "uncensored", "image", "video", "audio":
		if cleanCat == "" {
			cleanCat = "all"
		}
	default:
		cleanCat = "all"
	}
	cleanQuery := strings.TrimSpace(query)
	if hasDisallowedControl(cleanQuery, false) || len(cleanQuery) > 120 {
		return HubSearchResponse{}, fmt.Errorf("%w: 搜索关键词包含非法控制字符或超过 120 字节", ErrBadRequest)
	}

	apiSort := "downloads"
	switch strings.ToLower(strings.TrimSpace(sortBy)) {
	case "trending", "trendingscore":
		apiSort = "trendingScore"
	case "likes":
		apiSort = "likes"
	case "lastmodified", "recent":
		apiSort = "lastModified"
	default:
		apiSort = "downloads"
	}

	base := s.resolveHubOrigin(mirror)
	qVals := url.Values{}
	qVals.Set("sort", apiSort)
	qVals.Set("direction", "-1")
	fetchLimit := limit * 2
	if fetchLimit > 50 {
		fetchLimit = 50
	}
	qVals.Set("limit", strconv.Itoa(fetchLimit))

	searchTerm := cleanQuery
	switch cleanCat {
	case "llm":
		qVals.Set("pipeline_tag", "text-generation")
	case "image":
		qVals.Set("pipeline_tag", "text-to-image")
	case "video":
		qVals.Set("pipeline_tag", "text-to-video")
	case "audio":
		lowQ := strings.ToLower(searchTerm)
		switch {
		case strings.Contains(lowQ, "asr") || strings.Contains(lowQ, "whisper") || strings.Contains(lowQ, "sensevoice") || strings.Contains(lowQ, "transcrib"):
			qVals.Set("pipeline_tag", "automatic-speech-recognition")
		case strings.Contains(lowQ, "music") || strings.Contains(lowQ, "song") || strings.Contains(lowQ, "yue") || strings.Contains(lowQ, "ace-step"):
			qVals.Set("pipeline_tag", "text-to-audio")
		default:
			qVals.Set("pipeline_tag", "text-to-speech")
		}
	case "uncensored":
		lowQ := strings.ToLower(searchTerm)
		if !strings.Contains(lowQ, "uncensored") && !strings.Contains(lowQ, "abliterated") && !strings.Contains(lowQ, "heretic") {
			if searchTerm == "" {
				searchTerm = "uncensored"
			} else {
				searchTerm = searchTerm + " uncensored"
			}
		}
	}
	if searchTerm != "" {
		qVals.Set("search", searchTerm)
	}

	endpoint := base + "/api/models?" + qVals.Encode()
	reqCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return HubSearchResponse{}, fmt.Errorf("%w: 构造社区请求失败: %s", ErrHubUpstream, redactSecrets(err.Error()))
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", "colab-nexus-v2/1.0")
	if _, tok := s.resolveHFEnv(ctx, ""); tok != "" && httpReq.URL.Scheme == "https" && strings.EqualFold(httpReq.URL.Host, "huggingface.co") {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}

	client := s.hubClient
	if client == nil {
		client = newSafeHubHTTPClient(15 * time.Second)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		hint := "建议勾选国内镜像源（mirror=true）后重试"
		if mirror {
			hint = "请检查当前主机网络连接或出口代理设置"
		}
		return HubSearchResponse{}, fmt.Errorf("%w: 请求 %s 超时或网络不可达（%s），%s", ErrHubUpstream, base, redactSecrets(err.Error()), hint)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return HubSearchResponse{}, fmt.Errorf("%w: 读取社区响应体失败: %s", ErrHubUpstream, redactSecrets(err.Error()))
	}
	if resp.StatusCode != http.StatusOK {
		return HubSearchResponse{}, fmt.Errorf("%w: 开源社区返回状态码 %d（%s）", ErrHubUpstream, resp.StatusCode, trimSnippet(string(body), 160))
	}

	var entries []hfModelPayload
	if err := json.Unmarshal(body, &entries); err != nil {
		return HubSearchResponse{}, fmt.Errorf("%w: 解析开源社区返回格式失败: %s", ErrHubUpstream, redactSecrets(err.Error()))
	}

	items := make([]HubModelItem, 0, limit)
	fallbackItems := make([]HubModelItem, 0, limit)
	for _, entry := range entries {
		repoID := strings.TrimSpace(entry.ID)
		if repoID == "" {
			repoID = strings.TrimSpace(entry.ModelID)
		}
		if !validHubRepoIDRe.MatchString(repoID) {
			continue
		}
		item := buildHubModelItem(entry, repoID, base, cleanCat)
		if isNoisyNonCUDAHubRepo(repoID, entry.Tags, entry.LibraryName, cleanQuery) {
			if len(fallbackItems) < limit {
				fallbackItems = append(fallbackItems, item)
			}
			continue
		}
		items = append(items, item)
		if len(items) >= limit {
			break
		}
	}
	if len(items) == 0 && len(fallbackItems) > 0 {
		items = fallbackItems
	}

	diag := fmt.Sprintf("已从 %s 检索到 %d 款开源模型（分类：%s，排序：%s）", base, len(items), cleanCat, apiSort)
	return HubSearchResponse{
		Items:        items,
		Total:        len(items),
		SourceMirror: base,
		Diagnostic:   diag,
	}, nil
}

// ImportHubModel 校验开源模型仓库标识并自动组装可执行推理工作流，一键导入为自定义模型配方。
func (s *Service) ImportHubModel(ctx context.Context, req HubImportRequest, actor string) (RecipeOut, error) {
	repoID := strings.TrimSpace(req.RepoID)
	if strings.Contains(repoID, "..") || !validHubRepoIDRe.MatchString(repoID) {
		return RecipeOut{}, fmt.Errorf("%w: 非法模型仓库标识 %q，仅支持 标准「作者/仓库名」格式（字母、数字、点、横线与下划线）", ErrBadRequest, repoID)
	}

	base := s.resolveHubOrigin(req.Mirror)
	meta, metaErr := s.fetchSingleHubModel(ctx, base, repoID)
	if errors.Is(metaErr, errHubRepoNotFound) {
		return RecipeOut{}, fmt.Errorf("%w: 模型仓库 %q 不存在或无访问权限（HTTP 404），请核对仓库标识", ErrHubUpstream, repoID)
	}

	cat := strings.ToLower(strings.TrimSpace(req.Category))
	if cat == "" || cat == "all" {
		cat = inferHubCategory(repoID, meta.PipelineTag, meta.Tags, "")
	}
	if cat != "llm" && cat != "uncensored" && cat != "image" && cat != "video" && cat != "audio" {
		cat = "llm"
	}

	isGGUF := isHubGGUFRepo(repoID, meta.Tags, req.Quantization)
	paramsB := guessParamsBFromRepo(repoID)
	quant := strings.TrimSpace(req.Quantization)
	if quant == "" {
		switch {
		case isGGUF:
			quant = "Q4_K_M"
		default:
			if preq := detectNativePrequantQuant(repoID); preq != "" {
				quant = preq
			} else {
				quant = "bf16"
			}
		}
	}

	workflow := buildHubWorkflowWithMeta(repoID, cat, quant, isGGUF, meta.PipelineTag, meta.Tags)
	if isHubGatedPayload(meta.Gated) || errors.Is(metaErr, errHubRepoGated) {
		workflow["gated_access"] = true
	}
	estVRAM, estDisk, defaultGPU := estimateHubResources(cat, repoID, paramsB, quant, isGGUF)

	displayName := strings.TrimSpace(req.Name)
	if displayName == "" {
		parts := strings.SplitN(repoID, "/", 2)
		displayName = parts[1] + "（社区导入）"
		if len([]rune(displayName)) > 96 {
			displayName = string([]rune(displayName)[:90])
		}
	}
	license := extractLicenseFromTags(meta.Tags)
	if license == "" {
		license = "开源社区协议（详见模型主页）"
	}

	desc := fmt.Sprintf("来自开源模型社区 %s 的一键导入配方（仓库：%s，引擎：%s）。", base, repoID, toString(workflow["engine"]))
	importReq := RecipeImportRequest{
		Name:            displayName,
		Category:        cat,
		Description:     desc,
		DefaultGPU:      defaultGPU,
		EstimatedVRAMGB: estVRAM,
		EstimatedDiskGB: estDisk,
		ModelRepo:       repoID,
		LicenseName:     license,
		ParamsB:         paramsB,
		DefaultQuant:    quant,
		SourceURL:       base + "/" + repoID,
		WorkflowJSON:    workflow,
	}
	return s.ImportCustomRecipe(ctx, importReq, actor)
}

func (s *Service) fetchSingleHubModel(ctx context.Context, base, repoID string) (hfModelPayload, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	httpReq, err := http.NewRequestWithContext(reqCtx, http.MethodGet, base+"/api/models/"+repoID, nil)
	if err != nil {
		return hfModelPayload{}, err
	}
	httpReq.Header.Set("Accept", "application/json")
	httpReq.Header.Set("User-Agent", "colab-nexus-v2/1.0")
	if _, tok := s.resolveHFEnv(ctx, ""); tok != "" && httpReq.URL.Scheme == "https" && strings.EqualFold(httpReq.URL.Host, "huggingface.co") {
		httpReq.Header.Set("Authorization", "Bearer "+tok)
	}
	client := s.hubClient
	if client == nil {
		client = newSafeHubHTTPClient(8 * time.Second)
	}
	resp, err := client.Do(httpReq)
	if err != nil {
		return hfModelPayload{}, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return hfModelPayload{}, errHubRepoNotFound
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return hfModelPayload{}, errHubRepoGated
	}
	if resp.StatusCode != http.StatusOK {
		return hfModelPayload{}, fmt.Errorf("status=%d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 1024*1024))
	if err != nil {
		return hfModelPayload{}, err
	}
	var payload hfModelPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return hfModelPayload{}, err
	}
	return payload, nil
}

func buildHubModelItem(entry hfModelPayload, repoID, base, catHint string) HubModelItem {
	parts := strings.SplitN(repoID, "/", 2)
	author := strings.TrimSpace(entry.Author)
	modelName := repoID
	if len(parts) == 2 {
		if author == "" {
			author = parts[0]
		}
		modelName = parts[1]
	}
	tags := entry.Tags
	if tags == nil {
		tags = []string{}
	}
	if len(tags) > 12 {
		tags = tags[:12]
	}
	return HubModelItem{
		RepoID:       repoID,
		Author:       author,
		ModelName:    modelName,
		Category:     inferHubCategory(repoID, entry.PipelineTag, entry.Tags, catHint),
		Downloads:    entry.Downloads,
		Likes:        entry.Likes,
		PipelineTag:  strings.TrimSpace(entry.PipelineTag),
		LicenseName:  extractLicenseFromTags(entry.Tags),
		ParamsBGuess: guessParamsBFromRepo(repoID),
		Tags:         tags,
		LastModified: strings.TrimSpace(entry.LastModified),
		SourceURL:    base + "/" + repoID,
		IsGGUF:       isHubGGUFRepo(repoID, entry.Tags, ""),
	}
}

func inferHubCategory(repoID, pipelineTag string, tags []string, hint string) string {
	lowRepo := strings.ToLower(repoID)
	lowPipe := strings.ToLower(strings.TrimSpace(pipelineTag))
	switch {
	case strings.Contains(lowPipe, "video"):
		return "video"
	case strings.Contains(lowPipe, "image") && !strings.Contains(lowPipe, "image-text"):
		return "image"
	case strings.Contains(lowPipe, "audio") || strings.Contains(lowPipe, "speech"):
		return "audio"
	}
	if isHubASRModel(repoID, pipelineTag, tags) {
		return "audio"
	}
	if strings.Contains(lowRepo, "uncensored") || strings.Contains(lowRepo, "abliterated") || strings.Contains(lowRepo, "heretic") {
		return "uncensored"
	}
	for _, t := range tags {
		lt := strings.ToLower(t)
		if lt == "uncensored" || lt == "abliterated" {
			return "uncensored"
		}
	}
	if hint == "uncensored" || hint == "image" || hint == "video" || hint == "audio" || hint == "llm" {
		return hint
	}
	return "llm"
}

func isHubGGUFRepo(repoID string, tags []string, quant string) bool {
	if strings.Contains(strings.ToLower(repoID), "gguf") {
		return true
	}
	q := strings.ToUpper(strings.TrimSpace(quant))
	if strings.HasPrefix(q, "Q") || strings.HasPrefix(q, "IQ") || strings.Contains(q, "GGUF") {
		return true
	}
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), "gguf") {
			return true
		}
	}
	return false
}

func isNoisyNonCUDAHubRepo(repoID string, tags []string, libraryName, query string) bool {
	lowQ := strings.ToLower(query)
	lowRepo := strings.ToLower(repoID)
	lowLib := strings.ToLower(libraryName)
	for _, marker := range []string{"mlx", "onnx", "openvino", "tenstorrent", "coreml", "lora"} {
		if strings.Contains(lowQ, marker) {
			continue
		}
		if strings.Contains(lowRepo, "-"+marker) || strings.Contains(lowRepo, "_"+marker) || strings.HasPrefix(lowRepo, marker+"/") || lowLib == marker {
			return true
		}
		for _, t := range tags {
			if strings.EqualFold(strings.TrimSpace(t), marker) {
				return true
			}
		}
	}
	return false
}

func guessParamsBFromRepo(repoID string) float64 {
	m := paramsBGuessRe.FindStringSubmatch(repoID)
	if len(m) < 2 {
		return 0
	}
	v, err := strconv.ParseFloat(m[1], 64)
	if err != nil || v <= 0 || v > 1000 {
		return 0
	}
	return v
}

func extractLicenseFromTags(tags []string) string {
	for _, t := range tags {
		if strings.HasPrefix(strings.ToLower(t), "license:") {
			return strings.TrimSpace(t[len("license:"):])
		}
	}
	return ""
}

func isQwen3ASRRepo(repoID string) bool {
	low := strings.ToLower(strings.TrimSpace(repoID))
	return strings.Contains(low, "qwen3-asr") || strings.Contains(low, "qwen3_asr") || strings.Contains(low, "qwen_asr")
}

func isFunASRNanoRepo(repoID string) bool {
	low := strings.ToLower(strings.TrimSpace(repoID))
	return strings.Contains(low, "fun-asr-nano") || strings.Contains(low, "fun_asr_nano")
}

// managedASRSpecForRepo 按模型仓库名统一推导托管语音转写流水线、引擎名与依赖列表，
// 供社区导入、配方克隆与部署适配器共用，避免三处口径漂移。
func managedASRSpecForRepo(repoID string) (pipeKind, engine, deps string, pkgs []string) {
	low := strings.ToLower(strings.TrimSpace(repoID))
	switch {
	case strings.Contains(low, "faster-whisper") || strings.Contains(low, "faster_whisper") || strings.Contains(low, "-ct2"):
		return "faster_whisper_asr", "faster_whisper", "faster-whisper ctranslate2 huggingface_hub",
			[]string{"huggingface_hub", "faster-whisper", "ctranslate2", "soundfile", "fastapi", "uvicorn", "python-multipart"}
	case isFunASRNanoRepo(low):
		return "fun_asr_nano", "fun_asr_nano", "huggingface_hub 'transformers>=5.17.0' accelerate soundfile",
			[]string{"huggingface_hub", "transformers>=5.17.0", "accelerate", "soundfile", "fastapi", "uvicorn", "python-multipart"}
	case isQwen3ASRRepo(low):
		return "qwen3_asr", "qwen3_asr", "huggingface_hub 'transformers>=5.13.0' accelerate",
			[]string{"huggingface_hub", "transformers>=5.13.0", "accelerate", "soundfile", "fastapi", "uvicorn", "python-multipart"}
	case strings.Contains(low, "sensevoice") || strings.Contains(low, "funasr"):
		return "sensevoice_asr", "sensevoice", "funasr modelscope huggingface_hub",
			[]string{"huggingface_hub", "funasr", "modelscope", "soundfile", "fastapi", "uvicorn", "python-multipart"}
	default:
		return "whisper_asr", "whisper", "huggingface_hub transformers accelerate",
			[]string{"huggingface_hub", "transformers", "accelerate", "soundfile", "fastapi", "uvicorn", "python-multipart"}
	}
}

func isHubASRModel(repoID, pipelineTag string, tags []string) bool {
	lowPipe := strings.ToLower(strings.TrimSpace(pipelineTag))
	if lowPipe == "automatic-speech-recognition" {
		return true
	}
	if lowPipe != "" {
		return false
	}
	for _, t := range tags {
		if strings.EqualFold(strings.TrimSpace(t), "automatic-speech-recognition") {
			return true
		}
	}
	lowRepo := strings.ToLower(strings.TrimSpace(repoID))
	return strings.Contains(lowRepo, "whisper") || strings.Contains(lowRepo, "sensevoice") || strings.Contains(lowRepo, "funasr") || isQwen3ASRRepo(lowRepo) || isFunASRNanoRepo(lowRepo)
}

func buildHubWorkflowWithMeta(repoID, category, quant string, isGGUF bool, pipelineTag string, tags []string) map[string]any {
	switch category {
	case "image":
		return map[string]any{
			"engine":       "diffusers-image",
			"model_id":     repoID,
			"port":         8188,
			"service_port": 8188,
			"health_path":  "/health",
			"steps":        24,
			"resolution":   "1024x1024",
			"packages":     []string{"diffusers", "transformers", "accelerate", "safetensors"},
		}
	case "video":
		return map[string]any{
			"engine":       "diffusers-video",
			"model_id":     repoID,
			"port":         8200,
			"service_port": 8200,
			"health_path":  "/health",
			"steps":        24,
			"frames":       49,
			"fps":          24,
			"resolution":   "768x512",
			"packages":     []string{"diffusers", "transformers", "accelerate", "imageio", "imageio-ffmpeg"},
		}
	case "audio":
		if isHubASRModel(repoID, pipelineTag, tags) {
			pipeKind, _, _, pkgs := managedASRSpecForRepo(repoID)
			return map[string]any{
				"engine":           "transformers-audio",
				"gateway_protocol": "audio-transcriptions",
				"pipeline_kind":    pipeKind,
				"model_id":         repoID,
				"port":             8090,
				"service_port":     8090,
				"health_path":      "/health",
				"packages":         pkgs,
			}
		}
		pipeKind, audioPkgs := runtimes.InferAudioHubSpec(repoID)
		wf := map[string]any{
			"engine":       "tts-server",
			"model_id":     repoID,
			"port":         8090,
			"service_port": 8090,
			"health_path":  "/health",
			"packages":     audioPkgs,
		}
		if pipeKind != "" {
			wf["pipeline_kind"] = pipeKind
		}
		return wf
	default:
		if isGGUF {
			return map[string]any{
				"engine":       "llama-server",
				"model_id":     repoID,
				"port":         8000,
				"service_port": 8000,
				"health_path":  "/v1/models",
				"quant_tag":    quant,
				"ctx_size":     16384,
				"gpu_layers":   99,
				"packages":     []string{"huggingface_hub"},
			}
		}
		wf := map[string]any{
			"engine":        "vllm",
			"model_id":      repoID,
			"port":          8000,
			"service_port":  8000,
			"health_path":   "/v1/models",
			"max_model_len": 16384,
			"packages":      []string{"vllm"},
		}
		// 非 bitsandbytes 的原生 INT4/4bit 仓库保留 default_quant="int4" 用于显存估算，
		// 不向 workflow_json 写入 "quantization":"int4"，避免 vLLM 强注冲突的 bitsandbytes 参数。
		if !(isNativeNonBNBINT4Repo(repoID) && strings.EqualFold(quant, "int4")) {
			wf["quantization"] = quant
		}
		return wf
	}
}

func estimateHubResources(category, repoID string, paramsB float64, quant string, isGGUF bool) (vramGB, diskGB float64, defaultGPU string) {
	pickGPU := func(needVRAM float64, isVLLM bool) string {
		for _, tier := range DefaultGPUTiers() {
			usable := tier.UsableVRAMGB
			if usable <= 0 {
				usable = tier.VRAMGB
			}
			ratio := VRAMHardLimitRatio
			if isVLLM {
				ratio = VLLMDefaultMemUtil
			}
			if needVRAM <= usable*ratio {
				return tier.GPUType
			}
		}
		return "G4-Blackwell-96GB"
	}
	switch category {
	case "image":
		switch {
		case paramsB >= 20:
			return 36.0, 48.0, "A100-40GB"
		case paramsB >= 10:
			return 24.0, 36.0, "A100-40GB"
		case paramsB >= 6:
			return 16.0, 28.0, "L4-24GB"
		case paramsB > 0:
			return 10.0, 18.0, "T4-16GB"
		default:
			return 16.0, 28.0, "L4-24GB"
		}
	case "video":
		switch {
		case paramsB >= 25:
			return 64.0, 80.0, "A100-80GB"
		case paramsB >= 12:
			return 36.0, 55.0, "A100-40GB"
		case paramsB >= 4:
			return 20.0, 32.0, "L4-24GB"
		case paramsB > 0:
			return 15.0, 22.0, "L4-24GB"
		default:
			return 36.0, 55.0, "A100-40GB"
		}
	case "audio":
		lowRepo := strings.ToLower(strings.TrimSpace(repoID))
		switch {
		case strings.Contains(lowRepo, "drama-3"):
			return 64.0, 28.0, "A100-80GB"
		case strings.Contains(lowRepo, "minimax-music"):
			return 28.0, 31.0, "A100-40GB"
		case strings.Contains(lowRepo, "moss-tts"):
			return 25.0, 22.0, "A100-40GB"
		case strings.Contains(lowRepo, "yue2"):
			return 18.0, 11.0, "L4-24GB"
		case strings.Contains(lowRepo, "ace-step"):
			return 15.5, 13.0, "L4-24GB"
		case paramsB >= 20:
			return 48.0, 42.0, "A100-80GB"
		case paramsB >= 6:
			return 25.0, 22.0, "A100-40GB"
		case paramsB >= 3:
			return 15.5, 16.0, "L4-24GB"
		default:
			return 8.0, 14.0, "T4-16GB"
		}
	default:
		if paramsB <= 0 {
			if isGGUF {
				return 10.0, 14.0, "T4-16GB"
			}
			return 18.0, 32.0, "L4-24GB"
		}
		factor, _ := resolveQuantBytesFactor(quant)
		est := genericMemory(paramsB, factor, 16384, 1, defaultExtraVRAMGB).totalGB()
		vramGB = roundTo(maxFloat(4.0, est), 1)
		diskGB = roundTo(maxFloat(6.0, paramsB*factor*1.15+3.0), 1)
		return vramGB, diskGB, pickGPU(vramGB, !isGGUF)
	}
}
