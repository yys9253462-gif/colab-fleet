// 包 gateway 的生图长任务异步队列、SSE/WebSocket 进度推送、确定性结果缓存、超时取消与安全文件链接回传实现。
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
	"github.com/go-chi/chi/v5"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

const (
	defaultImageFileCacheMaxBytes   int64 = 128 << 20 // 128 MiB 图片文件回传缓存上限
	defaultImageFileTTL                   = 30 * time.Minute
	defaultImageResultCacheMax            = 64
	defaultImageResultCacheMaxBytes int64 = 128 << 20
	defaultImageJobRetainedBytes    int64 = 128 << 20
	defaultImageQueuedBytes         int64 = 32 << 20
	defaultImageResultCacheTTL            = 30 * time.Minute
	defaultImageJobQueueMax               = 32
	defaultImageJobWorkers                = 2
	defaultImageJobRetainMax              = 128
	defaultImageJobRetainTTL              = 30 * time.Minute
)

var (
	safeImageFileTokenRe   = regexp.MustCompile(`^[a-f0-9]{32}\.(png|jpg|jpeg|webp|gif)$`)
	imageJobWSPingInterval = 20 * time.Second
)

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
	if len(raw) >= 6 && (bytes.Equal(raw[:6], []byte("GIF87a")) || bytes.Equal(raw[:6], []byte("GIF89a"))) {
		return "gif", "image/gif", true
	}
	return "", "", false
}

func (st *imageFileStore) put(raw []byte) (filename, contentType string, err error) {
	ext, mime, ok := detectSafeRasterFormat(raw)
	if !ok {
		return "", "", errors.New("上游返回的图片数据不是受支持的安全栅格格式（PNG/JPEG/WebP/GIF）")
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
	key         string
	body        []byte
	contentType string
	nodeID      string
	mode        string
	delivery    string
	createdAt   time.Time
	lastUsedAt  time.Time
}

type imageResultCache struct {
	mu         sync.Mutex
	max        int
	ttl        time.Duration
	entries    map[string]*cachedImageResult
	maxBytes   int64
	totalBytes int64
}

func newImageResultCache(maxEntries int, ttl time.Duration) *imageResultCache {
	if maxEntries <= 0 {
		maxEntries = defaultImageResultCacheMax
	}
	if ttl <= 0 {
		ttl = defaultImageResultCacheTTL
	}
	return &imageResultCache{
		max:      maxEntries,
		ttl:      ttl,
		maxBytes: defaultImageResultCacheMaxBytes,
		entries:  make(map[string]*cachedImageResult),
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
		c.removeLocked(key)
		return nil, false
	}
	ent.lastUsedAt = now
	cp := *ent
	// Cached body is immutable; readers must not mutate it. Avoid allocating a
	// second full-size response for each hit.
	return &cp, true
}

func (c *imageResultCache) removeLocked(key string) {
	if ent, ok := c.entries[key]; ok {
		c.totalBytes -= int64(len(ent.body))
		delete(c.entries, key)
	}
}

func (c *imageResultCache) remove(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.removeLocked(key)
}

func (c *imageResultCache) put(key string, ent cachedImageResult) {
	if key == "" || len(ent.body) == 0 || int64(len(ent.body)) > c.maxBytes {
		return
	}
	now := time.Now()
	ent.key = key
	ent.createdAt = now
	ent.lastUsedAt = now
	c.mu.Lock()
	defer c.mu.Unlock()
	for k, v := range c.entries {
		if now.Sub(v.createdAt) > c.ttl {
			c.removeLocked(k)
		}
	}
	c.removeLocked(key)
	for len(c.entries) >= c.max || c.totalBytes+int64(len(ent.body)) > c.maxBytes {
		var oldestKey string
		var oldestAt time.Time
		for k, v := range c.entries {
			if oldestKey == "" || v.lastUsedAt.Before(oldestAt) {
				oldestKey, oldestAt = k, v.lastUsedAt
			}
		}
		if oldestKey == "" {
			return
		}
		c.removeLocked(oldestKey)
	}
	ent.body = append([]byte(nil), ent.body...)
	c.entries[key] = &ent
	c.totalBytes += int64(len(ent.body))
}

// prepareImageForward 保留有效上游生图字段，并大小写不敏感剥离内部网关控制键与客户端伪造的作业标识。
func prepareImageForward(payload map[string]any, target RouteTarget) map[string]any {
	forward := cloneShallowMap(payload)
	for k := range forward {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "async", "timeout_seconds", "no_cache", "cache_control", "delivery", "nexus_job_id", "nexus_timeout_seconds":
			delete(forward, k)
		}
	}
	forward["model"] = target.ModelName
	ApplyTuningToImagePayload(forward, target.Tuning)
	return forward
}

// buildImageCacheKey 按运行模式、密钥、规范模型名、热调参数、交付方式与有效上游载荷构造确定性生图缓存键，
// 解除对单一 node_id / deployment_id 的绑定，使多卡负载均衡池内同模型副本可共享确定性 seed 缓存；
// 开启提示词扩词时可能产生非确定性结果，即使携带 seed 也禁止缓存。
func buildImageCacheKey(mode core.RuntimeMode, keyID string, target RouteTarget, payload map[string]any, delivery string) string {
	if keyID == "" || target.DeploymentID == "" || strings.TrimSpace(target.ModelName) == "" {
		return ""
	}
	if noCache, ok := payload["no_cache"].(bool); ok && noCache {
		return ""
	}
	if cc, ok := payload["cache_control"].(string); ok && strings.Contains(strings.ToLower(cc), "no-store") {
		return ""
	}
	if payload["seed"] == nil {
		return ""
	}
	forward := prepareImageForward(payload, target)
	if forward["seed"] == nil {
		return ""
	}
	if b, ok := forward["enhance_prompt"].(bool); ok && b {
		return ""
	}
	if m, ok := forward["prompt_enhancer_model"].(string); ok && strings.TrimSpace(m) != "" {
		return ""
	}
	norm := map[string]any{
		"mode": string(mode), "key_id": keyID,
		"model": target.ModelName, "delivery": delivery, "tuning": target.Tuning, "payload": forward,
	}
	raw, err := json.Marshal(norm)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// getImageCache rejects a cached file response if any linked artifact has
// expired or has been evicted by the independent byte-bounded file store.
func imageFileReferencesPresent(files *imageFileStore, body []byte) bool {
	var doc struct {
		Data []struct {
			URL string `json:"url"`
		} `json:"data"`
	}
	if json.Unmarshal(body, &doc) != nil {
		return false
	}
	for _, item := range doc.Data {
		if name, found := strings.CutPrefix(item.URL, "/v1/images/files/"); found {
			if _, ok := files.get(name); !ok {
				return false
			}
		}
	}
	return true
}
func (s *Service) getImageCache(key string) (*cachedImageResult, bool) {
	hit, ok := s.imageCache.get(key)
	if !ok {
		return nil, false
	}
	if hit.delivery == "file_url" && !imageFileReferencesPresent(s.imageFiles, hit.body) {
		s.imageCache.remove(key)
		return nil, false
	}
	return hit, true
}

// storeRawRasterAsFileURLJSON 校验上游返回的原始安全栅格图二进制（PNG/JPEG/WebP/GIF），
// 存入受限本地文件缓存并构造标准 JSON 文件链接包裹（/v1/images/files/...），供同步与异步生图路径共用。
func (s *Service) storeRawRasterAsFileURLJSON(rawBody []byte, respCT string) ([]byte, string, string) {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil, "invalid_image_artifact", "上游返回了空的图像生成响应"
	}
	mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(respCT, ";", 2)[0]))
	if isForbiddenMarkupMIME(mediaType) {
		return nil, "invalid_image_artifact", "上游返回了被禁止的可执行标记文档类型"
	}
	if looksLikeExecutableMarkup(trimmed) {
		return nil, "invalid_image_artifact", "上游返回的裸响应内容包含被禁止的标记文档"
	}
	if mediaType != "" && mediaType != "application/octet-stream" && !isSafeMediaMIME(mediaType, "image") {
		return nil, "invalid_image_artifact", "上游返回的裸图像 Content-Type 不在安全白名单内"
	}
	if _, _, ok := detectSafeRasterFormat(rawBody); !ok {
		return nil, "invalid_image_artifact", "上游返回的裸图像字节未通过安全栅格格式校验"
	}
	fname, storedMIME, err := s.imageFiles.put(rawBody)
	if err != nil {
		return nil, "image_file_store_failed", "生成图像落盘至文件缓存失败：" + err.Error()
	}
	wrapped, err := json.Marshal(map[string]any{
		"created": time.Now().Unix(),
		"data": []any{
			map[string]any{
				"url":       "/v1/images/files/" + fname,
				"mime_type": storedMIME,
			},
		},
	})
	if err != nil {
		return nil, "image_result_encode_failed", "构造图像文件链接响应失败"
	}
	return wrapped, "", ""
}

// normalizeAsyncImageResult 在异步生图发布终态前，将上游合法 JSON 或安全裸栅格图二进制
// 统一规范化为可序列化的标准 JSON 信封：
// - delivery=file_url：裸图与内联 b64_json/data:image 均写入受限文件缓存并返回有效 /v1/images/files/<name> 链接；
// - delivery=b64_json：裸图自动封装为 {"created":...,"data":[{"b64_json":...,"mime_type":...}]}，杜绝裸字节进入 json.RawMessage；
// - 若格式非法、被禁止 MIME 或文件存储写入失败，返回明确错误码，绝不伪造 completed 或误报 result_expired。
func (s *Service) normalizeAsyncImageResult(rawBody []byte, respCT, delivery string) ([]byte, string, string) {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil, "invalid_image_artifact", "上游返回了空的图像生成响应"
	}
	mediaType := strings.ToLower(strings.TrimSpace(strings.SplitN(respCT, ";", 2)[0]))
	if isForbiddenMarkupMIME(mediaType) {
		return nil, "invalid_image_artifact", "上游返回了被禁止的可执行标记文档类型"
	}

	// 场景一：上游直接返回安全裸栅格图二进制流（如 image/png）
	if trimmed[0] != '{' {
		if delivery == "file_url" {
			return s.storeRawRasterAsFileURLJSON(rawBody, respCT)
		}
		if looksLikeExecutableMarkup(trimmed) {
			return nil, "invalid_image_artifact", "上游返回的裸响应内容包含被禁止的标记文档"
		}
		if mediaType != "" && mediaType != "application/octet-stream" && !isSafeMediaMIME(mediaType, "image") {
			return nil, "invalid_image_artifact", "上游返回的裸图像 Content-Type 不在安全白名单内"
		}
		_, mime, ok := detectSafeRasterFormat(rawBody)
		if !ok {
			return nil, "invalid_image_artifact", "上游返回的裸图像字节未通过安全栅格格式校验"
		}
		wrapped, err := json.Marshal(map[string]any{
			"created": time.Now().Unix(),
			"data": []any{
				map[string]any{
					"b64_json":  base64.StdEncoding.EncodeToString(rawBody),
					"mime_type": mime,
				},
			},
		})
		if err != nil {
			return nil, "image_result_encode_failed", "构造图像 Base64 响应失败"
		}
		return wrapped, "", ""
	}

	// 场景二：标准 JSON 响应
	if !json.Valid(trimmed) {
		return nil, "invalid_image_artifact", "上游返回的图像 JSON 响应格式非法"
	}
	if delivery != "file_url" {
		return trimmed, "", ""
	}
	out, _, errCode, errMsg := s.normalizeSyncImageToFileURL(trimmed, respCT)
	if errCode != "" {
		return nil, errCode, errMsg
	}
	return out, "", ""
}

// normalizeSyncImageToFileURL 将同步生图显式请求 file_url/url 时的上游响应统一规范化为文件链接 JSON：
// 1）上游返回安全裸栅格图（PNG/JPEG/WebP/GIF）时，复用 storeRawRasterAsFileURLJSON 落盘并包裹为 JSON URL；
// 2）上游返回 JSON 内联 b64_json / data:image 时，转存至本地文件缓存并替换为 /v1/images/files/...；
// 3）上游返回 JSON 已有外部 URL 时，保持原样透传（不下载外部链接）；
// 4）本地文件缓存写入失败时返回明确错误码，绝不静默透传裸图或伪造有效链接。
func (s *Service) normalizeSyncImageToFileURL(rawBody []byte, respCT string) (out []byte, rewritten bool, errCode, errMsg string) {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return nil, false, "invalid_image_artifact", "上游返回了空的图像生成响应"
	}
	if trimmed[0] != '{' {
		wrapped, code, msg := s.storeRawRasterAsFileURLJSON(rawBody, respCT)
		if code != "" {
			return nil, false, code, msg
		}
		return wrapped, true, "", ""
	}
	var doc map[string]any
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return nil, false, "invalid_image_artifact", "上游返回的图像 JSON 响应无法解析"
	}
	dataList, ok := doc["data"].([]any)
	if !ok || len(dataList) == 0 {
		return nil, false, "invalid_image_artifact", "上游返回的图像 JSON 缺少有效 data 条目"
	}
	sawInline := false
	rewrittenAny := false
	storeFailed := false
	var firstStoreErr error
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
		sawInline = true
		decoded, err := base64.StdEncoding.DecodeString(b64Raw)
		if err != nil {
			storeFailed = true
			if firstStoreErr == nil {
				firstStoreErr = err
			}
			continue
		}
		fname, storedMIME, err := s.imageFiles.put(decoded)
		if err != nil {
			storeFailed = true
			if firstStoreErr == nil {
				firstStoreErr = err
			}
			continue
		}
		m["url"] = "/v1/images/files/" + fname
		m["mime_type"] = storedMIME
		delete(m, "b64_json")
		dataList[idx] = m
		rewrittenAny = true
	}
	if storeFailed && !rewrittenAny {
		msg := "生成图像转存至文件缓存失败"
		if firstStoreErr != nil {
			msg += "：" + firstStoreErr.Error()
		}
		return nil, false, "image_file_store_failed", msg
	}
	if sawInline && rewrittenAny {
		doc["data"] = dataList
		encoded, err := json.Marshal(doc)
		if err != nil {
			return nil, false, "image_result_encode_failed", "序列化图像文件链接结果失败"
		}
		return encoded, true, "", ""
	}
	return trimmed, false, "", ""
}

// rewriteImageBodyToFileURLs 将上游生图响应中的 base64 图像或安全裸栅格图转存至安全文件缓存并替换为轻量文件链接。
func (s *Service) rewriteImageBodyToFileURLs(rawBody []byte) ([]byte, bool) {
	out, rewritten, errCode, _ := s.normalizeSyncImageToFileURL(rawBody, "")
	if errCode != "" || !rewritten {
		return rawBody, false
	}
	return out, true
}

// ImageJobSnapshot 表示对外暴露的生图异步任务进度快照（供轮询、SSE 与 WebSocket 共用）。
type ImageJobSnapshot struct {
	JobID         string          `json:"job_id"`
	Model         string          `json:"model"`
	Status        string          `json:"status"` // queued | running | cancelling | completed | failed | cancelled | uncertain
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
	mu             sync.Mutex
	receiptMu      sync.Mutex // 单任务回执持久化顺序锁；严格位于 mu 之外，避免持内存锁执行同步写库阻塞查询与订阅
	receiptSeq     uint64
	finalizing     bool // 内部态：正在落盘终态回执，期间对外快照保持非终态且绝不暴露结果，确保单调可见
	id                    string
	keyID                 string
	keyHash               string
	strategy              string
	requestedDeploymentID string
	payloadBytes   int64
	resultBytes    int64
	dispatchTarget *RouteTarget
	imageFiles     *imageFileStore
	model          string
	mode           core.RuntimeMode
	payload        map[string]any
	delivery       string
	timeout        time.Duration
	status         string
	stage          string
	progress       int
	queuePosition  int
	nodeID         string
	cached         bool
	errText        string
	errCode        string
	resultBody     []byte
	createdAt      time.Time
	updatedAt      time.Time
	cancel         context.CancelFunc
	subs           map[chan ImageJobSnapshot]struct{}
}

func imageJobTerminalStatus(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled" || status == "uncertain"
}
func (j *imageJobRecord) isTerminalLocked() bool { return imageJobTerminalStatus(j.status) }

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
	if j.status == "completed" && len(j.resultBody) > 0 {
		if j.delivery == "file_url" && j.imageFiles != nil && !imageFileReferencesPresent(j.imageFiles, j.resultBody) {
			snap.ErrorCode = "result_expired"
			snap.Stage = "Result artifact expired"
		} else {
			// Results are immutable after publication.
			snap.Result = json.RawMessage(j.resultBody)
		}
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
	svc            *Service
	mu             sync.Mutex
	jobs           map[string]*imageJobRecord
	queueMax       int
	pending        []*imageJobRecord
	wakeCh         chan struct{}
	maxWorkers     int
	started        bool
	closed         bool
	closeOnce      sync.Once
	closedDone     chan struct{}
	stopCh         chan struct{}
	wg             sync.WaitGroup
	budgetMu       sync.Mutex // 保护 queuedBytes、retainedBytes 与 receiptPruneAt（严禁在其他互斥锁下读写 receiptPruneAt）
	queuedBytes    int64
	retainedBytes  int64
	receiptPruneAt time.Time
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
		queueMax:   queueMax,
		pending:    make([]*imageJobRecord, 0, queueMax),
		wakeCh:     make(chan struct{}, 1),
		maxWorkers: workers,
		closedDone: make(chan struct{}),
		stopCh:     make(chan struct{}),
	}
}

func (m *imageJobManager) signalWorkerLocked() {
	if m.wakeCh == nil {
		return
	}
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

// removePendingLocked 从有界待执行队列中移除指定任务，立即释放真实等待名额（调用方须持有 m.mu）。
func (m *imageJobManager) removePendingLocked(target *imageJobRecord) bool {
	for idx, item := range m.pending {
		if item == target {
			copy(m.pending[idx:], m.pending[idx+1:])
			m.pending[len(m.pending)-1] = nil
			m.pending = m.pending[:len(m.pending)-1]
			return true
		}
	}
	return false
}

// refreshQueuePositionsLocked 按有效等待顺序刷新全部排队中任务的队列位次（调用方须持有 m.mu 且不得持有任意任务锁）。
func (m *imageJobManager) refreshQueuePositionsLocked() {
	for idx, item := range m.pending {
		item.mu.Lock()
		if item.status == "queued" {
			item.queuePosition = idx + 1
		}
		item.mu.Unlock()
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

func (m *imageJobManager) reservePayload(j *imageJobRecord) bool {
	b, err := json.Marshal(j.payload)
	if err != nil {
		return false
	}
	n := int64(len(b))
	m.budgetMu.Lock()
	defer m.budgetMu.Unlock()
	if m.queuedBytes+n > defaultImageQueuedBytes {
		return false
	}
	m.queuedBytes += n
	j.payloadBytes = n
	return true
}

// Caller holds the job lock (or job is not yet published).
func (m *imageJobManager) releasePayload(j *imageJobRecord) {
	m.budgetMu.Lock()
	defer m.budgetMu.Unlock()
	m.queuedBytes -= j.payloadBytes
	j.payloadBytes = 0
	j.payload = nil
	j.keyHash = ""
}

func (m *imageJobManager) reserveResult(j *imageJobRecord, body []byte) bool {
	m.budgetMu.Lock()
	defer m.budgetMu.Unlock()
	n := int64(len(body))
	if m.retainedBytes+n > defaultImageJobRetainedBytes {
		return false
	}
	m.retainedBytes += n
	j.resultBytes = n
	j.resultBody = body
	return true
}

func (m *imageJobManager) releaseResult(j *imageJobRecord) {
	m.budgetMu.Lock()
	defer m.budgetMu.Unlock()
	m.retainedBytes -= j.resultBytes
	j.resultBytes = 0
	j.resultBody = nil
}

func (m *imageJobManager) close() {
	_ = m.closeWithContext(context.Background())
}

// closeWithContext 关闭异步生图队列、向在途任务发出取消信号，并在 ctx 预算内等待全部工作协程收敛退出。
// 重复调用同样会在各自 ctx 预算内等待同一 closedDone 通道，杜绝阶段一超时后二次调用误判已退出。
func (m *imageJobManager) closeWithContext(ctx context.Context) error {
	if m == nil {
		return nil
	}
	m.closeOnce.Do(func() {
		m.mu.Lock()
		m.closed = true
		for i := range m.pending {
			m.pending[i] = nil
		}
		m.pending = nil
		if m.stopCh != nil {
			close(m.stopCh)
		}
		if m.closedDone == nil {
			m.closedDone = make(chan struct{})
		}
		type shutdownQueuedItem struct {
			job  *imageJobRecord
			data imageJobReceiptData
		}
		var queued []shutdownQueuedItem
		now := time.Now()
		// 先向全部在途工作协程发出取消信号；对排队中任务先置 cancelling + finalizing，
		// 仅在停机回执成功落库后再对外发布 cancelled，落库失败则发布 uncertain，严守单调可见性契约。
		for _, j := range m.jobs {
			j.mu.Lock()
			if j.status == "queued" && !j.finalizing {
				j.status = "cancelling"
				j.stage = "网关停机中，正在持久化取消回执"
				j.errCode = "gateway_shutdown"
				j.queuePosition = 0
				j.updatedAt = now
				j.finalizing = true
				j.receiptSeq++
				m.releasePayload(j)
				receiptData := j.receiptSnapshotLocked()
				receiptData.status = "cancelled"
				receiptData.errCode = "gateway_shutdown"
				receiptData.updatedAt = now
				queued = append(queued, shutdownQueuedItem{job: j, data: receiptData})
			} else if !j.isTerminalLocked() && !j.finalizing {
				j.status = "cancelling"
				j.stage = "Confirming remote cancellation"
				j.errCode = "gateway_shutdown"
				j.updatedAt = now
				j.receiptSeq++
				if j.cancel != nil {
					j.cancel()
				}
				j.notifyLocked()
			}
			j.mu.Unlock()
		}
		m.mu.Unlock()

		go func() {
			defer close(m.closedDone)
			// 统一约束全部未派发排队任务的停机取消回执写库总预算（最长 2 秒）。
			receiptCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			for _, item := range queued {
				m.finishPreparedTerminal(
					item.job, receiptCtx, item.data,
					"Gateway shutdown before dispatch", "gateway_shutdown", "", 0, 499,
					"Shutdown receipt unavailable",
				)
			}
			m.wg.Wait()
		}()
	})
	if ctx == nil {
		<-m.closedDone
		return nil
	}
	select {
	case <-m.closedDone:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (m *imageJobManager) pruneLocked(now time.Time) {
	for id, j := range m.jobs {
		j.mu.Lock()
		if j.isTerminalLocked() && now.Sub(j.updatedAt) > defaultImageJobRetainTTL {
			m.releaseResult(j)
			delete(m.jobs, id)
		}
		j.mu.Unlock()
	}
	for len(m.jobs) >= defaultImageJobRetainMax {
		oldestID := ""
		var oldestAt time.Time
		for id, j := range m.jobs {
			j.mu.Lock()
			if j.isTerminalLocked() && (oldestID == "" || j.updatedAt.Before(oldestAt)) {
				oldestID = id
				oldestAt = j.updatedAt
			}
			j.mu.Unlock()
		}
		if oldestID == "" {
			break
		}
		j := m.jobs[oldestID]
		j.mu.Lock()
		m.releaseResult(j)
		j.mu.Unlock()
		delete(m.jobs, oldestID)
	}
}

func (m *imageJobManager) submit(j *imageJobRecord) (ImageJobSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || len(m.pending) >= m.queueMax {
		return ImageJobSnapshot{}, ErrImageQueueFull
	}
	m.pruneLocked(time.Now())
	if len(m.jobs) >= defaultImageJobRetainMax || !m.reservePayload(j) {
		return ImageJobSnapshot{}, ErrImageQueueFull
	}
	if err := m.svc.saveImageJobReceipt(j, 0); err != nil {
		m.releasePayload(j)
		return ImageJobSnapshot{}, err
	}
	j.imageFiles = m.svc.imageFiles
	j.queuePosition = len(m.pending) + 1
	snap := j.snapshotLocked()
	m.jobs[j.id] = j
	m.pending = append(m.pending, j)
	m.ensureStartedLocked()
	m.signalWorkerLocked()
	return snap, nil
}

var ErrImageQueueFull = errors.New("image job queue or retention budget full")

func (m *imageJobManager) storeCompleted(j *imageJobRecord, body []byte) (ImageJobSnapshot, error) {
	now := time.Now()
	m.mu.Lock()
	m.pruneLocked(now)
	if m.closed || len(m.jobs) >= defaultImageJobRetainMax || !m.reserveResult(j, body) {
		m.mu.Unlock()
		return ImageJobSnapshot{}, ErrImageQueueFull
	}
	j.imageFiles = m.svc.imageFiles
	if err := m.svc.saveImageJobReceipt(j, 200); err != nil {
		m.releaseResult(j)
		m.mu.Unlock()
		return ImageJobSnapshot{}, err
	}
	m.jobs[j.id] = j
	snap := j.snapshotLocked()
	m.mu.Unlock()
	// 覆盖纯缓存命中场景的定期终态回执裁剪，严格在释放全局锁 m.mu 之后执行。
	m.maybePruneReceipts(now)
	return snap, nil
}

func (m *imageJobManager) get(id string) (*imageJobRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[strings.TrimSpace(id)]
	return j, ok
}

func (m *imageJobManager) cancelJob(ctx context.Context, id string, key GatewayKey) (ImageJobSnapshot, int, string) {
	cleanID := strings.TrimSpace(id)
	m.mu.Lock()
	j, inMem := m.jobs[cleanID]
	if inMem && j != nil {
		j.mu.Lock()
		if !imageJobAccessAllowed(key, j) {
			j.mu.Unlock()
			m.mu.Unlock()
			return ImageJobSnapshot{}, http.StatusForbidden, "Image job access denied"
		}
		if j.isTerminalLocked() || j.finalizing {
			// 已达终态或正在原子落盘终态回执：严禁重复覆盖或提前暴露未落盘终态，直接返回当前单调快照。
			snap := j.snapshotLocked()
			j.mu.Unlock()
			m.mu.Unlock()
			return snap, http.StatusOK, ""
		}
		if j.status == "queued" {
			// 先在 m.mu -> j.mu 统一锁序下立即从待执行队列移除并归还排队名额，
			// 再将对外可见态保持为非终态 cancelling + finalizing=true，直到回执成功落库才发布 cancelled。
			now := time.Now()
			m.removePendingLocked(j)
			j.status = "cancelling"
			j.stage = "正在持久化取消回执"
			j.errCode = "job_cancel_requested"
			j.queuePosition = 0
			j.updatedAt = now
			j.finalizing = true
			j.receiptSeq++
			m.releasePayload(j)
			receiptData := j.receiptSnapshotLocked()
			receiptData.status = "cancelled"
			receiptData.errCode = "job_cancelled"
			receiptData.updatedAt = now
			j.mu.Unlock()
			m.refreshQueuePositionsLocked()
			m.mu.Unlock()

			m.finishPreparedTerminal(
				j, context.Background(), receiptData,
				"Cancelled before dispatch", "job_cancelled", "", 0, 499,
				"Terminal receipt unavailable",
			)
			j.mu.Lock()
			snap := j.snapshotLocked()
			j.mu.Unlock()
			return snap, http.StatusOK, ""
		}
		// 非排队态不再修改 pending 队列，立即释放全局锁 m.mu。
		m.mu.Unlock()
		j.status = "cancelling"
		j.stage = "Confirming remote cancellation"
		j.errCode = "job_cancel_requested"
		j.updatedAt = time.Now()
		j.receiptSeq++
		seq := j.receiptSeq
		receiptData := j.receiptSnapshotLocked()
		cancelFn := j.cancel
		j.notifyLocked()
		snap := j.snapshotLocked()
		j.mu.Unlock()

		if cancelFn != nil {
			cancelFn()
		}
		j.receiptMu.Lock()
		j.mu.Lock()
		stillCurrent := j.receiptSeq == seq && !j.finalizing && !j.isTerminalLocked()
		j.mu.Unlock()
		if stillCurrent {
			if err := m.svc.saveImageJobReceiptDataWithContext(context.Background(), receiptData, 0); err != nil {
				slog.Warn("生图任务取消中回执落盘失败", "job_id", receiptData.id, "error", err)
			}
		}
		j.receiptMu.Unlock()
		return snap, http.StatusOK, ""
	}
	m.mu.Unlock()

	j, err := m.svc.readImageJobReceipt(ctx, cleanID)
	if errors.Is(err, sql.ErrNoRows) {
		return ImageJobSnapshot{}, http.StatusNotFound, "Image job not found"
	}
	if err != nil {
		return ImageJobSnapshot{}, http.StatusServiceUnavailable, "Image job receipt unavailable"
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if !imageJobAccessAllowed(key, j) {
		return ImageJobSnapshot{}, http.StatusForbidden, "Image job access denied"
	}
	return j.snapshotLocked(), http.StatusOK, ""
}

func (m *imageJobManager) dequeueAndClaim() (*imageJobRecord, context.Context, context.CancelFunc, uint64, imageJobReceiptData) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, nil, nil, 0, imageJobReceiptData{}
		}
		if len(m.pending) > 0 {
			job := m.pending[0]
			copy(m.pending[0:], m.pending[1:])
			m.pending[len(m.pending)-1] = nil
			m.pending = m.pending[:len(m.pending)-1]
			if len(m.pending) > 0 {
				m.signalWorkerLocked()
			}
			job.mu.Lock()
			if job.isTerminalLocked() || job.finalizing {
				job.mu.Unlock()
				m.refreshQueuePositionsLocked()
				m.mu.Unlock()
				continue
			}
			runCtx, cancel := context.WithDeadline(withRequestedDeploymentID(withSampledMode(context.Background(), job.mode), job.requestedDeploymentID), job.createdAt.Add(job.timeout))
			job.cancel = cancel
			job.status = "running"
			job.stage = "Scheduling image generation"
			job.progress = 15
			job.queuePosition = 0
			job.updatedAt = time.Now()
			job.receiptSeq++
			startSeq := job.receiptSeq
			startReceipt := job.receiptSnapshotLocked()
			job.mu.Unlock()
			m.refreshQueuePositionsLocked()
			m.mu.Unlock()
			return job, runCtx, cancel, startSeq, startReceipt
		}
		m.mu.Unlock()
		select {
		case <-m.stopCh:
			return nil, nil, nil, 0, imageJobReceiptData{}
		case <-m.wakeCh:
		}
	}
}

func (m *imageJobManager) workerLoop() {
	defer m.wg.Done()
	for {
		job, runCtx, cancel, startSeq, startReceipt := m.dequeueAndClaim()
		if job == nil {
			return
		}
		m.runClaimedJob(job, runCtx, cancel, startSeq, startReceipt)
	}
}

func (m *imageJobManager) runClaimedJob(j *imageJobRecord, runCtx context.Context, cancel context.CancelFunc, startSeq uint64, startReceipt imageJobReceiptData) {
	// 在释放任务内存锁后持久化运行态回执，保证查询与取消不被数据库锁忙阻塞。
	j.receiptMu.Lock()
	startErr := m.svc.saveImageJobReceiptDataWithContext(context.Background(), startReceipt, 0)
	j.receiptMu.Unlock()
	if startErr != nil {
		j.mu.Lock()
		if !j.isTerminalLocked() && !j.finalizing {
			j.status = "uncertain"
			j.errCode = "job_receipt_unavailable"
			j.stage = "Dispatch refused: receipt unavailable"
			j.receiptSeq++
			m.releasePayload(j)
			j.notifyLocked()
		}
		j.mu.Unlock()
		cancel()
		return
	}
	j.mu.Lock()
	if j.receiptSeq == startSeq && j.status == "running" && !j.finalizing {
		j.notifyLocked()
	}
	j.mu.Unlock()
	defer cancel()

	progressDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-progressDone:
				return
			case <-runCtx.Done():
				return
			case <-ticker.C:
				j.mu.Lock()
				if j.status == "running" && !j.finalizing {
					if j.progress < 90 {
						j.progress += 5
					}
					j.updatedAt = time.Now()
					j.notifyLocked()
				}
				j.mu.Unlock()
			}
		}
	}()
	out := m.svc.executeImageGeneration(runCtx, j)
	close(progressDone)

	// 先在锁内计算目标终态与回执副本并置 finalizing=true，但对外保持非终态且绝不暴露结果；
	// 仅在锁外数据库终态回执持久化成功后，才原子对外发布 completed/failed/cancelled/uncertain 与结果，
	// 持久化失败则直接单调发布 uncertain，彻底消除 GET/SSE/WS 提前观测未落盘终态的竞态。
	j.mu.Lock()
	if out.errCode != "" && j.dispatchTarget == nil && runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			out = imageExecutionResult{errCode: "image_job_timeout", errMsg: "Image job timed out before dispatch", code: 504}
		} else {
			out = imageExecutionResult{errCode: "job_cancelled", errMsg: "Image job cancelled before dispatch", code: 499}
		}
	}
	m.releasePayload(j)
	now := time.Now()
	targetStatus := "failed"
	targetStage := "Image generation failed"
	targetProgress := j.progress
	targetErrCode := out.errCode
	targetErrText := out.errMsg
	statusCode := out.code
	switch {
	case out.uncertain:
		targetStatus = "uncertain"
		targetStage = "Remote image generation outcome unconfirmed"
	case out.errCode == "":
		targetStatus = "completed"
		targetStage = "Completed"
		targetProgress = 100
		statusCode = 200
		// 预先扣占结果内存配额；由于此时 j.status 仍为非终态，snapshotLocked 绝不会提前暴露 resultBody。
		if !m.reserveResult(j, out.body) {
			targetErrCode = "result_retention_full"
			targetErrText = "The generation completed but its result cannot be retained."
			targetStage = "Completed; result not retained"
		}
	case out.errCode == "job_cancelled":
		targetStatus = "cancelled"
		targetStage = "Cancellation confirmed"
	default:
		targetStatus = "failed"
		targetStage = "Image generation failed"
	}
	j.finalizing = true
	j.stage = "正在持久化终态回执"
	if j.progress < 95 && targetStatus == "completed" {
		j.progress = 95
	}
	j.updatedAt = now
	j.receiptSeq++
	receiptData := j.receiptSnapshotLocked()
	receiptData.status = targetStatus
	receiptData.nodeID = out.nodeID
	receiptData.errCode = targetErrCode
	receiptData.updatedAt = now
	j.mu.Unlock()

	committed := m.finishPreparedTerminal(
		j, context.Background(), receiptData,
		targetStage, targetErrCode, targetErrText, targetProgress, statusCode,
		"Terminal receipt unavailable",
	)

	if committed && out.cacheKey != "" {
		j.mu.Lock()
		canCache := j.status == "completed" && len(j.resultBody) > 0
		cachedEntry := cachedImageResult{body: j.resultBody, contentType: "application/json; charset=utf-8", nodeID: j.nodeID, mode: string(j.mode), delivery: j.delivery}
		j.mu.Unlock()
		if canCache {
			m.svc.imageCache.put(out.cacheKey, cachedEntry)
		}
	}
}

type imageExecutionResult struct {
	body                              []byte
	nodeID, errCode, errMsg, cacheKey string
	code                              int
	uncertain                         bool
}

// A queued job must revalidate the exact accepted hash and original canonical
// model. It cannot silently broaden to another model or switch live/simulation.
func (s *Service) executeImageGeneration(ctx context.Context, j *imageJobRecord) imageExecutionResult {
	fail := func(code int, errCode, msg, node string) imageExecutionResult {
		if errCode == "" {
			errCode = "image_job_failed"
		}
		return imageExecutionResult{nodeID: node, errCode: errCode, errMsg: msg, code: code}
	}
	cancelled := func(target *RouteTarget) imageExecutionResult {
		node := ""
		if target != nil {
			node = target.NodeID
		}
		if target != nil && !s.confirmImageRuntimeCancellation(*target, j.id) {
			code := 499
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				code = 504
			}
			return imageExecutionResult{nodeID: node, errCode: "job_cancel_unconfirmed", errMsg: "Remote cancellation could not be confirmed; do not automatically resubmit.", code: code, uncertain: true}
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fail(504, "image_job_timeout", "Image job timed out", node)
		}
		return fail(499, "job_cancelled", "Image job cancellation confirmed", node)
	}
	if ctx.Err() != nil {
		return cancelled(nil)
	}
	key, kErr := s.verifyGatewayKeyHash(ctx, j.keyHash, []string{"images"}, false)
	if kErr != nil || !imageJobAccessAllowed(key, j) {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		if errors.Is(kErr, ErrKeyVerifyUnavailable) {
			return fail(503, "job_auth_unavailable", "Image job authorization unavailable", "")
		}
		return fail(403, "job_auth_changed", "Image job authorization no longer permits dispatch", "")
	}
	mode, mErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
	if mErr != nil {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		return fail(503, "job_mode_unavailable", "Image job mode unavailable", "")
	}
	if mode != j.mode {
		return fail(409, "job_mode_changed", "Image job mode changed after submission", "")
	}
	enhanceCtx := ctx
	if model := key.restrictedModel(); model != "" {
		enhanceCtx = context.WithValue(ctx, fixedBindingContextKey{}, fixedBinding{model: model, mode: key.FixedMode})
	}
	ctx = context.WithValue(ctx, fixedBindingContextKey{}, fixedBinding{model: j.model, mode: string(j.mode)})
	cfg, cErr := s.GetConfig(ctx)
	if cErr != nil {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		return fail(503, "job_config_unavailable", "Image job configuration unavailable", "")
	}
	targets, _, rErr := s.resolveModelTargetsWithConfig(ctx, cfg, j.model, "image", key.AllowedModels)
	if rErr != nil {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		return fail(503, "route_error", rErr.Error(), "")
	}
	if j.mode == core.ModeSimulation {
		target := targets[0]
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		raw, _ := json.Marshal(map[string]any{
			"created": time.Now().Unix(), "data": []any{simulationMediaItem("image", j.model)},
			"x_nexus_meta": map[string]any{"node_id": target.NodeID, "mode": string(core.ModeSimulation), "modality": "image"},
		})
		if j.delivery == "file_url" {
			raw, _ = s.rewriteImageBodyToFileURLs(raw)
		}
		return imageExecutionResult{body: raw, nodeID: target.NodeID, code: 200,
			cacheKey: buildImageCacheKey(j.mode, key.ID, target, j.payload, j.delivery)}
	}
	releaseBudget, ok := s.acquireMediaResponseBudget(mediaImageAudioReserveBytes)
	if !ok {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		return fail(503, "media_backpressure", "Image response memory backpressure", "")
	}
	defer releaseBudget()
	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	var lastNode string
	attempted := 0
	var enhanceMemo imagePromptEnhanceMemo
	for _, target := range targets {
		if attempted >= maxAttempts {
			break
		}
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		// A queued request may have waited while this key was changed.
		// Check before each actual dispatch, not merely at admission.
		current, kErr := s.verifyGatewayKeyHash(ctx, j.keyHash, []string{"images"}, false)
		currentMode, modeErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
		if kErr != nil || !imageJobAccessAllowed(current, j) || modeErr != nil || currentMode != j.mode {
			if ctx.Err() != nil {
				return cancelled(nil)
			}
			return fail(403, "job_auth_or_mode_changed", "Image job authorization or mode changed before dispatch", lastNode)
		}
		deadline, hasDeadline := ctx.Deadline()
		remaining := j.timeout
		if hasDeadline {
			remaining = time.Until(deadline)
		}
		if remaining <= 0 {
			return cancelled(nil)
		}
		cbTok, cbOK := s.tryAcquireCircuitAttempt(target.NodeID, remaining)
		if !cbOK {
			continue
		}
		attempted++
		lastNode = target.NodeID
		forward := prepareImageForward(j.payload, target)
		origPrompt, expandedPrompt, enhancerModel := s.maybeEnhanceImagePromptCached(enhanceCtx, cfg, current, target, forward, &enhanceMemo)
		postEnhanceKey, authErr := s.verifyGatewayKeyHash(ctx, j.keyHash, []string{"images"}, false)
		postMode, modeErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
		if authErr != nil || !imageJobAccessAllowed(postEnhanceKey, j) || modeErr != nil || postMode != j.mode {
			s.releaseCircuitProbe(cbTok)
			if ctx.Err() != nil {
				return cancelled(nil)
			}
			return fail(403, "job_auth_or_mode_changed", "Image job authorization or mode changed before dispatch", lastNode)
		}
		if hasDeadline {
			remaining = time.Until(deadline)
		}
		if remaining <= 0 {
			s.releaseCircuitProbe(cbTok)
			return cancelled(nil)
		}
		forward["nexus_job_id"] = strings.TrimPrefix(j.id, "imgjob-")
		forward["nexus_timeout_seconds"] = min(1800, max(1, int((remaining+time.Second-1)/time.Second)))
		j.mu.Lock()
		if ctx.Err() != nil || j.status == "cancelling" {
			j.mu.Unlock()
			s.releaseCircuitProbe(cbTok)
			return cancelled(nil)
		}
		j.nodeID = target.NodeID
		j.updatedAt = time.Now()
		j.receiptSeq++
		dispatchReceipt := j.receiptSnapshotLocked()
		j.mu.Unlock()

		// 释放任务内存锁后持久化派发节点回执，防写库期间阻塞查询与取消请求。
		j.receiptMu.Lock()
		dispatchReceiptErr := s.saveImageJobReceiptDataWithContext(context.Background(), dispatchReceipt, 0)
		j.receiptMu.Unlock()
		if dispatchReceiptErr != nil {
			j.mu.Lock()
			j.dispatchTarget = nil
			j.mu.Unlock()
			s.releaseCircuitProbe(cbTok)
			return fail(503, "job_receipt_unavailable", "Image dispatch refused: receipt unavailable", target.NodeID)
		}
		// Receipt writes can block; check current authorization one final time
		// before handing a request to the upstream transport.
		finalKey, finalAuthErr := s.verifyGatewayKeyHash(ctx, j.keyHash, []string{"images"}, false)
		finalMode, finalModeErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
		if finalAuthErr != nil || !imageJobAccessAllowed(finalKey, j) || finalModeErr != nil || finalMode != j.mode {
			s.releaseCircuitProbe(cbTok)
			if ctx.Err() != nil {
				return cancelled(nil)
			}
			return fail(403, "job_auth_or_mode_changed", "Image job authorization or mode changed before dispatch", lastNode)
		}
		j.mu.Lock()
		if ctx.Err() != nil || j.status == "cancelling" {
			j.mu.Unlock()
			s.releaseCircuitProbe(cbTok)
			return cancelled(nil)
		}
		j.dispatchTarget = &target
		j.mu.Unlock()
		body, respHeaders, callErr := func() ([]byte, http.Header, error) {
			rel := s.beginNodeInFlight(target.NodeID)
			defer rel()
			return s.postJSONToTarget(ctx, target, "/v1/images/generations", "Image generation engine", forward, remaining)
		}()
		if callErr == nil {
			s.recordNodeSuccessWithToken(cbTok)
			s.recordDeploymentSuccess(deploymentCircuitKey(target))
			respCT := ""
			if respHeaders != nil {
				respCT = respHeaders.Get("Content-Type")
			}
			normBody, normErrCode, normErrMsg := s.normalizeAsyncImageResult(body, respCT, j.delivery)
			if normErrCode != "" {
				return fail(http.StatusBadGateway, normErrCode, normErrMsg, target.NodeID)
			}
			if expandedPrompt != "" {
				normBody = patchEnhancedRevisedPrompt(normBody, origPrompt, expandedPrompt, enhancerModel)
			}
			return imageExecutionResult{body: normBody, nodeID: target.NodeID, code: 200,
				cacheKey: buildImageCacheKey(j.mode, key.ID, target, j.payload, j.delivery)}
		}
		var upErr *UpstreamStatusError
		if errors.As(callErr, &upErr) && upErr.ErrorCode == imageTerminationUnconfirmedCode {
			s.releaseCircuitProbe(cbTok)
			return imageExecutionResult{nodeID: target.NodeID, errCode: upErr.ErrorCode, errMsg: upErr.Message, code: upErr.StatusCode, uncertain: true}
		}
		if ctx.Err() != nil {
			s.releaseCircuitProbe(cbTok)
			return cancelled(&target)
		}
		if errors.As(callErr, &upErr) && !upErr.ShouldTripCircuit {
			s.releaseCircuitProbe(cbTok)
			if upErr.ShouldTripDeployment {
				s.recordDeploymentEngineFailure(ctx, deploymentCircuitKey(target), target.NodeID, upErr.Message)
			}
			// Explicit application failure is not an ambiguous transport
			// failure. Only retry a declared engine error after cancellation
			// has confirmed there is no outstanding GPU job.
			if upErr.ShouldFailover {
				if !s.confirmImageRuntimeCancellation(target, j.id) {
					return imageExecutionResult{nodeID: target.NodeID, errCode: "job_upstream_unconfirmed", errMsg: "Remote generation outcome unconfirmed; do not automatically resubmit.", code: upErr.StatusCode, uncertain: true}
				}
				if attempted < maxAttempts {
					j.mu.Lock()
					j.dispatchTarget = nil
					j.mu.Unlock()
					continue
				}
			}
			return fail(upErr.StatusCode, upErr.ErrorCode, upErr.Message, target.NodeID)
		}
		s.recordNodeFailureWithToken(ctx, cbTok, callErr.Error())
		if !s.confirmImageRuntimeCancellation(target, j.id) {
			return imageExecutionResult{nodeID: target.NodeID, errCode: "job_upstream_unconfirmed",
				errMsg: "Upstream generation outcome unconfirmed; do not automatically resubmit.", code: 502, uncertain: true}
		}
		// Runtime confirmed termination; only now is another candidate safe.
		j.mu.Lock()
		j.dispatchTarget = nil
		j.mu.Unlock()
	}
	if ctx.Err() != nil {
		return cancelled(nil)
	}
	return fail(503, "no_healthy_nodes", "No healthy image generation candidate", lastNode)
}

// Confirm cancellation of precisely the runtime job that was dispatched.
// An HTTP disconnect alone, unsupported endpoint, malformed reply, or unknown
// status is not evidence that GPU work has stopped.
func (s *Service) confirmImageRuntimeCancellation(target RouteTarget, id string) bool {
	id = strings.TrimPrefix(id, "imgjob-")
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	base, err := s.resolveEndpoint(ctx, target)
	if err != nil {
		return false
	}
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/images/jobs/"+id+"/cancel", nil)
		if err != nil {
			return false
		}
		resp, err := s.httpClient.Do(req)
		if err != nil {
			return false
		}
		var result struct {
			JobID   string `json:"job_id"`
			Status  string `json:"status"`
			Stopped bool   `json:"stopped"`
		}
		decErr := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&result)
		resp.Body.Close()
		if resp.StatusCode != http.StatusOK || decErr != nil || result.JobID != id {
			return false
		}
		if result.Status == "cancelled" && result.Stopped {
			return true
		}
		if result.Status != "cancelling" && result.Status != "not_found" {
			return false
		}
		timer := time.NewTimer(150 * time.Millisecond)
		select {
		case <-ctx.Done():
			timer.Stop()
			return false
		case <-timer.C:
		}
	}
	return false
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
	payload, err := readJSONMapUseNumber(w, r)
	if err != nil {
		writeJSONBodyReadError(w, "openai", err)
		return
	}
	s.submitAsyncImageJob(w, r, key, payload, started)
}

func imageJobAdmissionError(w http.ResponseWriter, err error) {
	if errors.Is(err, ErrImageQueueFull) {
		w.Header().Set("Retry-After", "5")
		writeOpenAIError(w, http.StatusTooManyRequests, "Image job queue or retention budget full", "rate_limit_error", "image_queue_full")
		return
	}
	writeOpenAIError(w, http.StatusServiceUnavailable, "Image job receipt unavailable; request not dispatched", "server_error", "job_receipt_unavailable")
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
	cfg, err := s.GetConfig(r.Context())
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "Image job configuration unavailable", "server_error", "job_config_unavailable")
		return
	}
	mode, err := core.ReadRuntimeMode(r.Context(), s.store.Reader(), s.defaultMode)
	if err != nil || (key.FixedMode != "" && key.FixedMode != string(mode)) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "Image job mode unavailable or changed", "server_error", "job_mode_unavailable")
		return
	}
	reqDepID, depErr := extractRequestedDeploymentID(r)
	if depErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, depErr.Error(), "invalid_request_error", "invalid_deployment_id")
		return
	}
	r = r.WithContext(withRequestedDeploymentID(withSampledMode(r.Context(), mode), reqDepID))
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "image", key.AllowedModels)
	if rErr != nil {
		if rErr == ErrModelNotAllowed {
			s.rejectModelNotAllowed(w, r, key, modelName, "openai-image", started)
			return
		}
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{Protocol: "openai-image", Model: modelName, KeyID: key.ID, RoutingStrategy: strategy, StatusCode: code, Mode: string(mode),
			LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error()})
		return
	}
	target := targets[0]
	delivery := resolveImageDeliveryMode(payload, true)
	cacheKey := buildImageCacheKey(mode, key.ID, target, payload, delivery)
	now := time.Now()
	if hit, ok := s.getImageCache(cacheKey); ok {
		j := &imageJobRecord{id: newRandomJobID(), keyID: key.ID, model: target.ModelName, mode: mode, strategy: strategy, delivery: delivery,
			status: "completed", stage: "Result cache hit", progress: 100, nodeID: hit.nodeID, cached: true, createdAt: now, updatedAt: now}
		snap, err := s.imageJobs.storeCompleted(j, hit.body)
		if err != nil {
			imageJobAdmissionError(w, err)
			return
		}
		w.Header().Set("X-Nexus-Cache", "HIT")
		w.Header().Set("X-Nexus-Image-Delivery", delivery)
		writeJSON(w, http.StatusOK, snap)
		return
	}
	timeout := min(EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "image"), 1800*time.Second)
	if rawTO, ok := payload["timeout_seconds"]; ok && rawTO != nil {
		if sec, valid := extractStrictInt64(rawTO); valid && sec >= 1 && sec <= 1800 {
			timeout = min(timeout, time.Duration(sec)*time.Second)
		}
	}
	j := &imageJobRecord{id: newRandomJobID(), keyID: key.ID, keyHash: core.HashToken(strings.TrimSpace(extractGatewayAPIKeyForProtocol(r, "openai-image"))),
		model: target.ModelName, mode: mode, strategy: strategy, requestedDeploymentID: reqDepID, payload: cloneShallowMap(payload), delivery: delivery, timeout: timeout,
		status: "queued", stage: "Queued", progress: 5, createdAt: now, updatedAt: now}
	snap, err := s.imageJobs.submit(j)
	if err != nil {
		imageJobAdmissionError(w, err)
		return
	}
	w.Header().Set("X-Nexus-Cache", "MISS")
	w.Header().Set("X-Nexus-Image-Delivery", delivery)
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Service) handleGetImageJob(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1JobControl(w, r)
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	job, lookupErr := s.imageJobs.lookup(r.Context(), jobID)
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "Image job receipt unavailable", "server_error", "job_receipt_unavailable")
		return
	}
	if job == nil {
		writeOpenAIError(w, http.StatusNotFound, "生图任务不存在或已过期", "not_found_error", "image_job_not_found")
		return
	}
	job.mu.Lock()
	if !imageJobAccessAllowed(key, job) {
		job.mu.Unlock()
		writeOpenAIError(w, http.StatusForbidden, "无权访问其他密钥创建的生图任务", "permission_error", "image_job_forbidden")
		return
	}
	snap := job.snapshotLocked()
	job.mu.Unlock()
	writeJSON(w, http.StatusOK, snap)
}

func (s *Service) handleCancelImageJob(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1JobControl(w, r)
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	snap, code, errMsg := s.imageJobs.cancelJob(r.Context(), jobID, key)
	if errMsg != "" {
		writeOpenAIError(w, code, errMsg, "invalid_request_error", "image_job_cancel_failed")
		return
	}
	writeJSON(w, http.StatusOK, snap)
}

func (s *Service) handleImageJobSSE(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1JobControl(w, r)
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	job, lookupErr := s.imageJobs.lookup(r.Context(), jobID)
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "Image job receipt unavailable", "server_error", "job_receipt_unavailable")
		return
	}
	if job == nil {
		writeOpenAIError(w, http.StatusNotFound, "生图任务不存在或已过期", "not_found_error", "image_job_not_found")
		return
	}
	job.mu.Lock()
	if !imageJobAccessAllowed(key, job) {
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
	defer func() {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	}()

	writeEvt := func(snap ImageJobSnapshot) bool {
		raw, err := json.Marshal(snap)
		if err != nil {
			return false
		}
		refreshStreamDeadline(w)
		if _, err := fmt.Fprintf(w, "event: progress\ndata: %s\n\n", raw); err != nil {
			return false
		}
		flusher.Flush()
		return true
	}

	initSnap, ch, unsub := job.subscribe()
	defer unsub()
	if !writeEvt(initSnap) || imageJobTerminalStatus(initSnap.Status) {
		return
	}
	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()
	for {
		select {
		case <-r.Context().Done():
			return
		case <-heartbeat.C:
			refreshStreamDeadline(w)
			if _, err := w.Write([]byte(": keepalive\n\n")); err != nil {
				return
			}
			flusher.Flush()
		case snap := <-ch:
			if !writeEvt(snap) {
				return
			}
			if imageJobTerminalStatus(snap.Status) {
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
	key, r := s.authenticateV1JobControl(w, r)
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	job, lookupErr := s.imageJobs.lookup(r.Context(), jobID)
	if lookupErr != nil && !errors.Is(lookupErr, sql.ErrNoRows) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "Image job receipt unavailable", "server_error", "job_receipt_unavailable")
		return
	}
	if job == nil {
		writeOpenAIError(w, http.StatusNotFound, "生图任务不存在或已过期", "not_found_error", "image_job_not_found")
		return
	}
	job.mu.Lock()
	if !imageJobAccessAllowed(key, job) {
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

	// 启用只读控制帧泵，使对端关闭帧与异常断连能够即时取消上下文并释放订阅句柄，防止长排队任务期间连接与协程泄漏。
	ctx := conn.CloseRead(r.Context())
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
	if imageJobTerminalStatus(initSnap.Status) {
		_ = conn.Close(websocket.StatusNormalClosure, initSnap.Status)
		return
	}
	pingInterval := imageJobWSPingInterval
	if pingInterval <= 0 {
		pingInterval = 20 * time.Second
	}
	pingTicker := time.NewTicker(pingInterval)
	defer pingTicker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-pingTicker.C:
			pingCtx, pingCancel := context.WithTimeout(ctx, 10*time.Second)
			pingErr := conn.Ping(pingCtx)
			pingCancel()
			if pingErr != nil {
				return
			}
		case snap := <-ch:
			if err := sendSnap(snap); err != nil {
				return
			}
			if imageJobTerminalStatus(snap.Status) {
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
