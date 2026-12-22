// 包 gateway 的生图长任务异步队列、SSE/WebSocket 进度推送、确定性结果缓存、超时取消与安全文件链接回传实现。
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	defaultImageFileCacheMaxBytes int64 = 128 << 20 // 128 MiB 图片文件回传缓存上限
	defaultImageFileTTL                 = 30 * time.Minute
	defaultImageResultCacheMax          = 64
	defaultImageResultCacheTTL          = 30 * time.Minute
	defaultImageJobQueueMax             = 32
	defaultImageJobWorkers              = 2
	defaultImageJobRetainMax            = 128
	defaultImageJobRetainTTL            = 30 * time.Minute
)

var safeImageFileTokenRe = regexp.MustCompile(`^[a-f0-9]{32}\.(png|jpg|jpeg|webp)$`)

type cachedImageFile struct {
	filename    string
	contentType string
	data        []byte
	createdAt   time.Time
	lastUsedAt  time.Time
}

type imageFileStore struct {
	mu       sync.Mutex
	maxBytes int64
	ttl      time.Duration
	total    int64
	files    map[string]*cachedImageFile
}

func newImageFileStore(maxBytes int64, ttl time.Duration) *imageFileStore {
	if maxBytes <= 0 {
		maxBytes = defaultImageFileCacheMaxBytes
	}
	if ttl <= 0 {
		ttl = defaultImageFileTTL
	}
	return &imageFileStore{
		maxBytes: maxBytes,
		ttl:      ttl,
		files:    make(map[string]*cachedImageFile),
	}
}

func detectSafeRasterFormat(raw []byte) (ext, mime string, ok bool) {
	if len(raw) >= 8 && bytes.Equal(raw[:8], []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a, 0x1a, 0x0a}) {
		return "png", "image/png", true
	}
	if len(raw) >= 3 && raw[0] == 0xff && raw[1] == 0xd8 && raw[2] == 0xff {
		return "jpg", "image/jpeg", true
	}
	if len(raw) >= 12 && bytes.Equal(raw[:4], []byte("RIFF")) && bytes.Equal(raw[8:12], []byte("WEBP")) {
		return "webp", "image/webp", true
	}
	return "", "", false
}

func (st *imageFileStore) put(raw []byte) (filename, contentType string, err error) {
	ext, mime, ok := detectSafeRasterFormat(raw)
	if !ok {
		return "", "", errors.New("上游返回的图片数据不是受支持的安全栅格格式（PNG/JPEG/WebP）")
	}
	if int64(len(raw)) > st.maxBytes {
		return "", "", errors.New("单张生成图片超过文件缓存体积上限")
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", "", err
	}
	name := hex.EncodeToString(rnd[:]) + "." + ext
	now := time.Now()
	copied := make([]byte, len(raw))
	copy(copied, raw)

	st.mu.Lock()
	defer st.mu.Unlock()
	st.pruneLocked(now)
	for st.total+int64(len(copied)) > st.maxBytes && len(st.files) > 0 {
		st.evictOldestLocked()
	}
	st.files[name] = &cachedImageFile{
		filename:    name,
		contentType: mime,
		data:        copied,
		createdAt:   now,
		lastUsedAt:  now,
	}
	st.total += int64(len(copied))
	return name, mime, nil
}

func (st *imageFileStore) get(filename string) (*cachedImageFile, bool) {
	if !safeImageFileTokenRe.MatchString(filename) {
		return nil, false
	}
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	f, ok := st.files[filename]
	if !ok {
		return nil, false
	}
	if now.Sub(f.createdAt) > st.ttl {
		st.total -= int64(len(f.data))
		delete(st.files, filename)
		return nil, false
	}
	f.lastUsedAt = now
	return f, true
}

func (st *imageFileStore) pruneLocked(now time.Time) {
	for k, f := range st.files {
		if now.Sub(f.createdAt) > st.ttl {
			st.total -= int64(len(f.data))
			delete(st.files, k)
		}
	}
	if st.total < 0 {
		st.total = 0
	}
}

func (st *imageFileStore) evictOldestLocked() {
	var oldestKey string
	var oldestAt time.Time
	for k, f := range st.files {
		if oldestKey == "" || f.lastUsedAt.Before(oldestAt) {
			oldestKey = k
			oldestAt = f.lastUsedAt
		}
	}
	if oldestKey != "" {
		st.total -= int64(len(st.files[oldestKey].data))
		delete(st.files, oldestKey)
		if st.total < 0 {
			st.total = 0
		}
	}
}

// cachedImageResult 记录相同确定性生图参数（携带 seed）的短期复用结果。
type cachedImageResult struct {
	key        string
	body       []byte
	nodeID     string
	mode       string
	delivery   string
	createdAt  time.Time
	lastUsedAt time.Time
}

type imageResultCache struct {
	mu      sync.Mutex
	max     int
	ttl     time.Duration
	entries map[string]*cachedImageResult
}

func newImageResultCache(maxEntries int, ttl time.Duration) *imageResultCache {
	if maxEntries <= 0 {
		maxEntries = defaultImageResultCacheMax
	}
	if ttl <= 0 {
		ttl = defaultImageResultCacheTTL
	}
	return &imageResultCache{
		max:     maxEntries,
		ttl:     ttl,
		entries: make(map[string]*cachedImageResult),
	}
}

func (c *imageResultCache) get(key string) (*cachedImageResult, bool) {
	if key == "" {
		return nil, false
	}
	now := time.Now()
	c.mu.Lock()
	defer c.mu.Unlock()
	ent, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	if now.Sub(ent.createdAt) > c.ttl {
		delete(c.entries, key)
		return nil, false
	}
	ent.lastUsedAt = now
	cp := *ent
	cp.body = append([]byte(nil), ent.body...)
	return &cp, true
}

func (c *imageResultCache) put(key string, ent cachedImageResult) {
	if key == "" || len(ent.body) == 0 {
		return
	}
	now := time.Now()
	ent.key = key
	ent.createdAt = now
	ent.lastUsedAt = now
	ent.body = append([]byte(nil), ent.body...)

	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.entries {
		if now.Sub(v.createdAt) > c.ttl {
			delete(c.entries, k)
		}
	}
	for len(c.entries) >= c.max {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range c.entries {
			if oldestKey == "" || v.lastUsedAt.Before(oldestAt) {
				oldestKey = k
				oldestAt = v.lastUsedAt
			}
		}
		if oldestKey == "" {
			break
		}
		delete(c.entries, oldestKey)
	}
	c.entries[key] = &ent
}

// buildImageCacheKey 仅为携带显式 seed 且未要求禁用缓存的生图请求生成规范化缓存键，避免随机抽卡误复用。
func buildImageCacheKey(mode core.RuntimeMode, modelName string, payload map[string]any, delivery string) string {
	if noCache, ok := payload["no_cache"].(bool); ok && noCache {
		return ""
	}
	if cc, ok := payload["cache_control"].(string); ok && strings.Contains(strings.ToLower(cc), "no-store") {
		return ""
	}
	rawSeed, hasSeed := payload["seed"]
	if !hasSeed || rawSeed == nil {
		return ""
	}
	fields := []string{
		"prompt", "negative_prompt", "size", "width", "height",
		"steps", "num_inference_steps", "guidance_scale", "true_cfg_scale",
		"seed", "n", "response_format", "enhance_prompt",
	}
	sort.Strings(fields)
	norm := map[string]any{
		"_mode":     string(mode),
		"_model":    strings.ToLower(strings.TrimSpace(modelName)),
		"_delivery": delivery,
	}
	for _, k := range fields {
		if v, ok := payload[k]; ok && v != nil {
			norm[k] = v
		}
	}
	raw, err := json.Marshal(norm)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// rewriteImageBodyToFileURLs 将上游生图响应中的 base64 图像转存至安全文件缓存并替换为轻量文件链接。
func (s *Service) rewriteImageBodyToFileURLs(rawBody []byte) ([]byte, bool) {
	var doc map[string]any
	if err := json.Unmarshal(rawBody, &doc); err != nil {
		return rawBody, false
	}
	dataList, ok := doc["data"].([]any)
	if !ok || len(dataList) == 0 {
		return rawBody, false
	}
	rewrittenAny := false
	for idx, item := range dataList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		var b64Raw string
		if sVal, ok := m["b64_json"].(string); ok && strings.TrimSpace(sVal) != "" {
			b64Raw = strings.TrimSpace(sVal)
		} else if uVal, ok := m["url"].(string); ok && strings.HasPrefix(strings.ToLower(strings.TrimSpace(uVal)), "data:image/") {
			if _, after, found := strings.Cut(uVal, ","); found {
				b64Raw = strings.TrimSpace(after)
			}
		}
		if b64Raw == "" {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(b64Raw)
		if err != nil {
			continue
		}
		fname, _, err := s.imageFiles.put(decoded)
		if err != nil {
			continue
		}
		m["url"] = "/v1/images/files/" + fname
		delete(m, "b64_json")
		dataList[idx] = m
		rewrittenAny = true
	}
	if !rewrittenAny {
		return rawBody, false
	}
	doc["data"] = dataList
	out, err := json.Marshal(doc)
	if err != nil {
		return rawBody, false
	}
	return out, true
}

// ImageJobSnapshot 表示对外暴露的生图异步任务进度快照（供轮询、SSE 与 WebSocket 共用）。
type ImageJobSnapshot struct {
	JobID         string          `json:"job_id"`
	Model         string          `json:"model"`
	Status        string          `json:"status"` // queued | running | completed | failed | cancelled
	Stage         string          `json:"stage"`
	Progress      int             `json:"progress"`
	QueuePosition int             `json:"queue_position"`
	NodeID        string          `json:"node_id,omitempty"`
	Cached        bool            `json:"cached,omitempty"`
	Delivery      string          `json:"delivery,omitempty"`
	Error         string          `json:"error,omitempty"`
	ErrorCode     string          `json:"error_code,omitempty"`
	ElapsedMS     int64           `json:"elapsed_ms"`
	CreatedAt     string          `json:"created_at"`
	UpdatedAt     string          `json:"updated_at"`
	StatusURL     string          `json:"status_url"`
	EventsURL     string          `json:"events_url"`
	WSURL         string          `json:"ws_url"`
	CancelURL     string          `json:"cancel_url"`
	Result        json.RawMessage `json:"result,omitempty"`
}

type imageJobRecord struct {
	mu            sync.Mutex
	id            string
	keyID         string
	model         string
	mode          core.RuntimeMode
	payload       map[string]any
	cacheKey      string
	delivery      string
	timeout       time.Duration
	status        string
	stage         string
	progress      int
	queuePosition int
	nodeID        string
	cached        bool
	errText       string
	errCode       string
	resultBody    []byte
	createdAt     time.Time
	updatedAt     time.Time
	cancel        context.CancelFunc
	subs          map[chan ImageJobSnapshot]struct{}
}

func (j *imageJobRecord) isTerminalLocked() bool {
	return j.status == "completed" || j.status == "failed" || j.status == "cancelled"
}

func (j *imageJobRecord) snapshotLocked() ImageJobSnapshot {
	snap := ImageJobSnapshot{
		JobID:         j.id,
		Model:         j.model,
		Status:        j.status,
		Stage:         j.stage,
		Progress:      j.progress,
		QueuePosition: j.queuePosition,
		NodeID:        j.nodeID,
		Cached:        j.cached,
		Delivery:      j.delivery,
		Error:         j.errText,
		ErrorCode:     j.errCode,
		ElapsedMS:     max(int64(0), time.Since(j.createdAt).Milliseconds()),
		CreatedAt:     j.createdAt.UTC().Format(time.RFC3339),
		UpdatedAt:     j.updatedAt.UTC().Format(time.RFC3339),
		StatusURL:     "/v1/images/jobs/" + j.id,
		EventsURL:     "/v1/images/jobs/" + j.id + "/events",
		WSURL:         "/v1/images/jobs/" + j.id + "/ws",
		CancelURL:     "/v1/images/jobs/" + j.id + "/cancel",
	}
	if len(j.resultBody) > 0 {
		snap.Result = append(json.RawMessage(nil), j.resultBody...)
	}
	return snap
}

func (j *imageJobRecord) notifyLocked() {
	snap := j.snapshotLocked()
	for ch := range j.subs {
		select {
		case ch <- snap:
		default:
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- snap:
			default:
			}
		}
	}
}

func (j *imageJobRecord) subscribe() (ImageJobSnapshot, chan ImageJobSnapshot, func()) {
	ch := make(chan ImageJobSnapshot, 8)
	j.mu.Lock()
	snap := j.snapshotLocked()
	if !j.isTerminalLocked() {
		if j.subs == nil {
			j.subs = make(map[chan ImageJobSnapshot]struct{})
		}
		j.subs[ch] = struct{}{}
	}
	j.mu.Unlock()
	unsub := func() {
		j.mu.Lock()
		delete(j.subs, ch)
		j.mu.Unlock()
	}
	return snap, ch, unsub
}

type imageJobManager struct {
	svc        *Service
	mu         sync.Mutex
	jobs       map[string]*imageJobRecord
	queue      chan *imageJobRecord
	maxWorkers int
	started    bool
	closed     bool
	stopCh     chan struct{}
	wg         sync.WaitGroup
}

func newImageJobManager(svc *Service, queueMax, workers int) *imageJobManager {
	if queueMax <= 0 {
		queueMax = defaultImageJobQueueMax
	}
	if workers <= 0 {
		workers = defaultImageJobWorkers
	}
	return &imageJobManager{
		svc:        svc,
		jobs:       make(map[string]*imageJobRecord),
		queue:      make(chan *imageJobRecord, queueMax),
		maxWorkers: workers,
		stopCh:     make(chan struct{}),
	}
}

func (m *imageJobManager) ensureStartedLocked() {
	if m.started || m.closed {
		return
	}
	m.started = true
	for i := 0; i < m.maxWorkers; i++ {
		m.wg.Add(1)
		go m.workerLoop()
	}
}

func (m *imageJobManager) close() {
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		return
	}
	m.closed = true
	close(m.stopCh)
	for _, j := range m.jobs {
		j.mu.Lock()
		if j.cancel != nil {
			j.cancel()
		}
		if !j.isTerminalLocked() {
			j.status = "cancelled"
			j.stage = "网关停机已取消"
			j.errCode = "gateway_shutdown"
			j.errText = "网关正在关闭，生图任务已取消"
			j.updatedAt = time.Now()
			j.notifyLocked()
		}
		j.mu.Unlock()
	}
	m.mu.Unlock()
	m.wg.Wait()
}

func (m *imageJobManager) pruneLocked(now time.Time) {
	for id, j := range m.jobs {
		j.mu.Lock()
		term := j.isTerminalLocked()
		upd := j.updatedAt
		j.mu.Unlock()
		if term && now.Sub(upd) > defaultImageJobRetainTTL {
			delete(m.jobs, id)
		}
	}
	if len(m.jobs) <= defaultImageJobRetainMax {
		return
	}
	var oldestID string
	var oldestAt time.Time
	for id, j := range m.jobs {
		j.mu.Lock()
		term := j.isTerminalLocked()
		upd := j.updatedAt
		j.mu.Unlock()
		if term && (oldestID == "" || upd.Before(oldestAt)) {
			oldestID = id
			oldestAt = upd
		}
	}
	if oldestID != "" {
		delete(m.jobs, oldestID)
	}
}

func (m *imageJobManager) submit(job *imageJobRecord) (ImageJobSnapshot, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed {
		return ImageJobSnapshot{}, false
	}
	m.ensureStartedLocked()
	m.pruneLocked(time.Now())
	select {
	case m.queue <- job:
		job.mu.Lock()
		job.queuePosition = len(m.queue)
		snap := job.snapshotLocked()
		job.mu.Unlock()
		m.jobs[job.id] = job
		return snap, true
	default:
		return ImageJobSnapshot{}, false
	}
}

func (m *imageJobManager) storeCompleted(job *imageJobRecord) ImageJobSnapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneLocked(time.Now())
	m.jobs[job.id] = job
	job.mu.Lock()
	defer job.mu.Unlock()
	return job.snapshotLocked()
}

func (m *imageJobManager) get(id string) (*imageJobRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[strings.TrimSpace(id)]
	return j, ok
}

func (m *imageJobManager) cancelJob(id, keyID string) (ImageJobSnapshot, int, string) {
	j, ok := m.get(id)
	if !ok {
		return ImageJobSnapshot{}, http.StatusNotFound, "生图任务不存在或已过期"
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if keyID != "" && j.keyID != "" && j.keyID != keyID {
		return ImageJobSnapshot{}, http.StatusForbidden, "无权取消其他密钥创建的生图任务"
	}
	if j.isTerminalLocked() {
		return j.snapshotLocked(), http.StatusOK, ""
	}
	j.status = "cancelled"
	j.stage = "已取消"
	j.queuePosition = 0
	j.errCode = "job_cancelled"
	j.errText = "生图任务已由客户端主动取消"
	j.updatedAt = time.Now()
	if j.cancel != nil {
		j.cancel()
	}
	j.notifyLocked()
	return j.snapshotLocked(), http.StatusOK, ""
}

func (m *imageJobManager) workerLoop() {
	defer m.wg.Done()
	for {
		select {
		case <-m.stopCh:
			return
		case job := <-m.queue:
			if job != nil {
				m.runJob(job)
			}
		}
	}
}

func (m *imageJobManager) runJob(job *imageJobRecord) {
	job.mu.Lock()
	if job.status == "cancelled" {
		job.mu.Unlock()
		return
	}
	runCtx, cancel := context.WithTimeout(withSampledMode(context.Background(), job.mode), job.timeout)
	job.cancel = cancel
	job.status = "running"
	job.stage = "正在调度算力节点生成图像"
	job.progress = 15
	job.queuePosition = 0
	job.updatedAt = time.Now()
	job.notifyLocked()
	job.mu.Unlock()
	defer cancel()

	// 定时推进运行态进度心跳，驱动 SSE/WebSocket 及时回显执行耗时与状态
	doneTick := make(chan struct{})
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-doneTick:
				return
			case <-runCtx.Done():
				return
			case <-ticker.C:
				job.mu.Lock()
				if job.status == "running" {
					if job.progress < 90 {
						job.progress += 5
					}
					job.updatedAt = time.Now()
					job.notifyLocked()
				}
				job.mu.Unlock()
			}
		}
	}()

	body, nodeID, errCode, errMsg := m.svc.executeImageGeneration(runCtx, job.keyID, job.model, job.mode, job.payload, job.delivery, job.timeout)
	close(doneTick)

	job.mu.Lock()
	defer job.mu.Unlock()
	if job.status == "cancelled" {
		return
	}
	if errors.Is(runCtx.Err(), context.DeadlineExceeded) && errCode == "" {
		errCode = "image_job_timeout"
		errMsg = "生图异步任务执行超时，已终止释放节点"
	}
	if errMsg != "" {
		job.status = "failed"
		job.stage = "生成失败"
		job.nodeID = nodeID
		job.errCode = errCode
		job.errText = errMsg
		job.updatedAt = time.Now()
		job.notifyLocked()
		return
	}
	job.status = "completed"
	job.stage = "生成完成"
	job.progress = 100
	job.nodeID = nodeID
	job.resultBody = body
	job.updatedAt = time.Now()
	if job.cacheKey != "" {
		m.svc.imageCache.put(job.cacheKey, cachedImageResult{
			body:     body,
			nodeID:   nodeID,
			mode:     string(job.mode),
			delivery: job.delivery,
		})
	}
	job.notifyLocked()
}

// executeImageGeneration 供异步生图任务复用路由、熔断、文件链接回传与演练逻辑。
func (s *Service) executeImageGeneration(
	ctx context.Context,
	keyID, modelName string,
	mode core.RuntimeMode,
	payload map[string]any,
	delivery string,
	timeout time.Duration,
) (body []byte, nodeID, errCode, errMsg string) {
	cfg, _ := s.GetConfig(ctx)
	targets, _, rErr := s.resolveModelTargetsWithConfig(ctx, cfg, modelName, "image", nil)
	if rErr != nil {
		return nil, "", "route_error", rErr.Error()
	}
	if mode == core.ModeSimulation {
		target := targets[0]
		raw, _ := json.Marshal(map[string]any{
			"created":      time.Now().Unix(),
			"data":         []any{simulationMediaItem("image", modelName)},
			"x_nexus_meta": map[string]any{"node_id": target.NodeID, "mode": string(core.ModeSimulation), "modality": "image"},
		})
		if delivery == "file_url" {
			raw, _ = s.rewriteImageBodyToFileURLs(raw)
		}
		return raw, target.NodeID, "", ""
	}

	releaseBudget, ok := s.acquireMediaResponseBudget(mediaImageAudioReserveBytes)
	if !ok {
		return nil, "", "media_backpressure", "媒体生成响应内存背压保护已触发，请稍后重试"
	}
	defer releaseBudget()

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	var lastErr error
	var lastNode string
	attempted := 0
	for i := 0; i < len(targets) && attempted < maxAttempts; i++ {
		if ctx.Err() != nil {
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return nil, lastNode, "image_job_timeout", "生图异步任务执行超时"
			}
			return nil, lastNode, "job_cancelled", "生图异步任务已取消"
		}
		target := targets[i]
		cbTok, cbOK := s.tryAcquireCircuitAttempt(target.NodeID, timeout)
		if !cbOK {
			continue
		}
		attempted++
		lastNode = target.NodeID
		forward := cloneShallowMap(payload)
		delete(forward, "async")
		delete(forward, "timeout_seconds")
		delete(forward, "no_cache")
		delete(forward, "cache_control")
		delete(forward, "delivery")
		if strings.TrimSpace(target.ModelName) != "" {
			forward["model"] = target.ModelName
		}
		ApplyTuningToImagePayload(forward, target.Tuning)
		resBody, _, callErr := func() ([]byte, http.Header, error) {
			rel := s.beginNodeInFlight(target.NodeID)
			defer rel()
			return s.postJSONToTarget(ctx, target, "/v1/images/generations", "图像生成引擎", forward, timeout)
		}()
		if callErr == nil {
			s.recordNodeSuccessWithToken(cbTok)
			s.recordDeploymentSuccess(deploymentCircuitKey(target))
			if delivery == "file_url" {
				resBody, _ = s.rewriteImageBodyToFileURLs(resBody)
			}
			return resBody, target.NodeID, "", ""
		}
		lastErr = callErr
		var upErr *UpstreamStatusError
		if errors.As(callErr, &upErr) && !upErr.ShouldTripCircuit {
			s.releaseCircuitProbe(cbTok)
			if upErr.ShouldTripDeployment {
				s.recordDeploymentEngineFailure(ctx, deploymentCircuitKey(target), target.NodeID, upErr.Message)
				if upErr.ShouldFailover && i+1 < len(targets) && attempted < maxAttempts {
					continue
				}
			}
			return nil, target.NodeID, upErr.ErrorCode, upErr.Message
		}
		s.recordNodeFailureWithToken(ctx, cbTok, callErr.Error())
	}
	if lastErr != nil {
		return nil, lastNode, "upstream_unavailable", lastErr.Error()
	}
	return nil, lastNode, "no_healthy_nodes", "图像生成引擎全部候选节点不可用"
}

func newRandomJobID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "imgjob-" + hex.EncodeToString(b[:])
}

func resolveImageDeliveryMode(payload map[string]any, defaultURL bool) string {
	if rawDel, ok := payload["delivery"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(rawDel)) {
		case "file_url", "url":
			return "file_url"
		case "b64_json", "base64":
			return "b64_json"
		}
	}
	if rf, ok := payload["response_format"].(string); ok {
		switch strings.ToLower(strings.TrimSpace(rf)) {
		case "url":
			return "file_url"
		case "b64_json":
			return "b64_json"
		}
	}
	if defaultURL {
		return "file_url"
	}
	return "b64_json"
}

func (s *Service) handleCreateImageJob(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	key, r := s.authenticateV1(w, r, "images", "openai-image")
	if r == nil {
		return
	}
	payload, err := readJSONMap(w, r)
	if err != nil {
		writeJSONBodyReadError(w, "openai", err)
		return
	}
	s.submitAsyncImageJob(w, r, key, payload, started)
}

func (s *Service) submitAsyncImageJob(w http.ResponseWriter, r *http.Request, key GatewayKey, payload map[string]any, started time.Time) {
	modelName, modelErrCode, modelErrMsg := validateRequestModelName(payload["model"])
	if modelErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, modelErrMsg, "invalid_request_error", modelErrCode)
		return
	}
	if !s.enforceKeyModelAccess(w, r, key, modelName, "openai-image", started) {
		return
	}
	cfg, _ := s.GetConfig(r.Context())
	mode := s.RuntimeMode(r.Context())
	r = r.WithContext(withSampledMode(r.Context(), mode))
	if _, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "image", key.AllowedModels); rErr != nil {
		if rErr == ErrModelNotAllowed {
			s.rejectModelNotAllowed(w, r, key, modelName, "openai-image", started)
			return
		}
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-image", Model: modelName, KeyID: key.ID,
			RoutingStrategy: strategy, StatusCode: code, Mode: string(mode),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}

	delivery := resolveImageDeliveryMode(payload, true)
	cacheKey := buildImageCacheKey(mode, modelName, payload, delivery)
	now := time.Now()
	if hit, ok := s.imageCache.get(cacheKey); ok {
		job := &imageJobRecord{
			id:         newRandomJobID(),
			keyID:      key.ID,
			model:      modelName,
			mode:       mode,
			delivery:   delivery,
			status:     "completed",
			stage:      "命中结果缓存",
			progress:   100,
			nodeID:     hit.nodeID,
			cached:     true,
			resultBody: hit.body,
			createdAt:  now,
			updatedAt:  now,
		}
		snap := s.imageJobs.storeCompleted(job)
		w.Header().Set("X-Nexus-Cache", "HIT")
		w.Header().Set("X-Nexus-Image-Delivery", delivery)
		writeJSON(w, http.StatusOK, snap)
		return
	}

	timeout := EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "image")
	if rawTO, ok := payload["timeout_seconds"]; ok && rawTO != nil {
		if sec, valid := extractStrictInt64(rawTO); valid && sec >= 1 && sec <= 1800 {
			customTO := time.Duration(sec) * time.Second
			if customTO < timeout {
				timeout = customTO
			}
		}
	}
	job := &imageJobRecord{
		id:        newRandomJobID(),
		keyID:     key.ID,
		model:     modelName,
		mode:      mode,
		payload:   cloneShallowMap(payload),
		cacheKey:  cacheKey,
		delivery:  delivery,
		timeout:   timeout,
		status:    "queued",
		stage:     "已进入生图异步队列",
		progress:  5,
		createdAt: now,
		updatedAt: now,
	}
	snap, accepted := s.imageJobs.submit(job)
	if !accepted {
		w.Header().Set("Retry-After", "5")
		writeOpenAIError(w, http.StatusTooManyRequests, "生图异步队列已满，请稍后重试", "rate_limit_error", "image_queue_full")
		return
	}
	w.Header().Set("X-Nexus-Cache", "MISS")
	w.Header().Set("X-Nexus-Image-Delivery", delivery)
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Service) handleGetImageJob(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1(w, r, "images", "openai-image")
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	job, ok := s.imageJobs.get(jobID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "生图任务不存在或已过期", "not_found_error", "image_job_not_found")
		return
	}
	job.mu.Lock()
	if key.ID != "" && job.keyID != "" && job.keyID != key.ID {
		job.mu.Unlock()
		writeOpenAIError(w, http.StatusForbidden, "无权访问其他密钥创建的生图任务", "permission_error", "image_job_forbidden")
		return
	}
	snap := job.snapshotLocked()
	job.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Service) handleCancelImageJob(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1(w, r, "images", "openai-image")
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	snap, code, errMsg := s.imageJobs.cancelJob(jobID, key.ID)
	if errMsg != "" {
		writeOpenAIError(w, code, errMsg, "invalid_request_error", "image_job_cancel_failed")
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Service) handleImageJobSSE(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1(w, r, "images", "openai-image")
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	job, ok := s.imageJobs.get(jobID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "生图任务不存在或已过期", "not_found_error", "image_job_not_found")
		return
	}
	job.mu.Lock()
	if key.ID != "" && job.keyID != "" && job.keyID != key.ID {
		job.mu.Unlock()
		writeOpenAIError(w, http.StatusForbidden, "无权订阅其他密钥创建的生图任务", "permission_error", "image_job_forbidden")
		return
	}
	job.mu.Unlock()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "当前连接不支持流式事件推送", "server_error", "sse_unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)

	writeEvt := func(snap ImageJobSnapshot) bool {
		raw, err := json.Marshal(snap)
		if err != nil {
			return false
		}
		if _, err := fmt.Fprintf(w, "event: progress\ndata: %s\n\n", raw); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	initSnap, ch, unsub := job.subscribe()
	defer unsub()
	if !writeEvt(initSnap) || initSnap.Status == "completed" || initSnap.Status == "failed" || initSnap.Status == "cancelled" {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case snap := <-ch:
			if !writeEvt(snap) {
				return
			}
			if snap.Status == "completed" || snap.Status == "failed" || snap.Status == "cancelled" {
				return
			}
		}
	}
}

func (s *Service) handleImageJobWS(w http.ResponseWriter, r *http.Request) {
	// 允许浏览器 WebSocket 客户端通过 ?token= 传入密钥，统一映射为 Authorization 头后复用 authenticateV1
	if r.Header.Get("Authorization") == "" && r.Header.Get("X-API-Key") == "" {
		if qTok := strings.TrimSpace(r.URL.Query().Get("token")); qTok != "" {
			r = r.Clone(r.Context())
			r.Header.Set("Authorization", "Bearer "+qTok)
		}
	}
	key, r := s.authenticateV1(w, r, "images", "openai-image")
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	job, ok := s.imageJobs.get(jobID)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "生图任务不存在或已过期", "not_found_error", "image_job_not_found")
		return
	}
	job.mu.Lock()
	if key.ID != "" && job.keyID != "" && job.keyID != key.ID {
		job.mu.Unlock()
		writeOpenAIError(w, http.StatusForbidden, "无权订阅其他密钥创建的生图任务", "permission_error", "image_job_forbidden")
		return
	}
	job.mu.Unlock()

	conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{InsecureSkipVerify: true})
	if err != nil {
		return
	}
	defer conn.CloseNow()

	ctx := r.Context()
	sendSnap := func(snap ImageJobSnapshot) error {
		raw, err := json.Marshal(snap)
		if err != nil {
			return err
		}
		writeCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		return conn.Write(writeCtx, websocket.MessageText, raw)
	}

	initSnap, ch, unsub := job.subscribe()
	defer unsub()
	if err := sendSnap(initSnap); err != nil {
		return
	}
	if initSnap.Status == "completed" || initSnap.Status == "failed" || initSnap.Status == "cancelled" {
		_ = conn.Close(websocket.StatusNormalClosure, initSnap.Status)
		return
	}
	for {
		select {
		case <-ctx.Done():
			return
		case snap := <-ch:
			if err := sendSnap(snap); err != nil {
				return
			}
			if snap.Status == "completed" || snap.Status == "failed" || snap.Status == "cancelled" {
				_ = conn.Close(websocket.StatusNormalClosure, snap.Status)
				return
			}
		}
	}
}

func (s *Service) handleServeImageFile(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimSpace(chi.URLParam(r, "filename"))
	if !safeImageFileTokenRe.MatchString(filename) {
		writeOpenAIError(w, http.StatusBadRequest, "图片文件标识格式不合法", "invalid_request_error", "invalid_image_file_token")
		return
	}
	f, ok := s.imageFiles.get(filename)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "图片文件不存在或已过期自动清理", "not_found_error", "image_file_not_found")
		return
	}
	w.Header().Set("Content-Type", f.contentType)
	w.Header().Set("Content-Length", strconv.Itoa(len(f.data)))
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Cache-Control", "private, max-age=1800")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(f.data)
}
