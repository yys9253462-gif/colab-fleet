// 包 gateway 的视频长任务异步队列、SSE 实时进度推送、远端显卡取消转发与 MP4 落盘直链服务实现。
package gateway

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	defaultVideoFileCacheMaxBytes  int64 = 512 << 20 // 512 MiB 磁盘落盘视频暂存配额上限（不占进程堆内存）
	defaultVideoSingleFileMaxBytes int64 = 128 << 20 // 128 MiB 单段视频文件上限
	defaultVideoFileTTL                  = 30 * time.Minute
	defaultVideoQueuedBytes        int64 = 64 << 20 // 64 MiB 排队请求参数内存上限（适配首尾双帧内联参考图异步队列）
	defaultVideoJobRetainedBytes   int64 = 8 << 20  // 8 MiB 轻量化元信息结果上限（不含 Base64，零内存膨胀）
	defaultVideoJobQueueMax              = 16
	defaultVideoJobWorkers               = 2
	defaultVideoJobRetainMax             = 128
	defaultVideoJobRetainTTL             = 30 * time.Minute
	defaultVideoMaxTimeoutSeconds        = 3600
)

var (
	// safeVideoFileTokenRe 仅放行 32 位十六进制随机标识 + 安全视频扩展名，彻底拦截路径穿越与非预期扩展名。
	safeVideoFileTokenRe = regexp.MustCompile(`^[a-f0-9]{32}\.(mp4|webm|ogg)$`)
	// ErrVideoQueueFull 表示视频异步队列或保留配额已满。
	ErrVideoQueueFull = errors.New("视频异步任务队列已满，请稍后重试")
	// videoShutdownLogBudget 控制停机取消未派发排队视频任务时写入 499 计量日志的总预算上限。
	videoShutdownLogBudget = 2 * time.Second
)

type cachedVideoFile struct {
	filename    string
	contentType string
	path        string
	size        int64
	createdAt   time.Time
	lastUsedAt  time.Time
}

// videoFileStore 将生成的视频二进制流原子落盘至受控临时目录，按容量配额与 TTL 自动清理，
// 避免高帧率 MP4 的 Base64 膨胀撑爆进程堆内存及 16 MiB 归档上限。
type videoFileStore struct {
	mu       sync.Mutex
	dir      string
	closed   bool
	maxBytes int64
	ttl      time.Duration
	total    int64
	files    map[string]*cachedVideoFile
}

func newVideoFileStore(maxBytes int64, ttl time.Duration) *videoFileStore {
	if maxBytes <= 0 {
		maxBytes = defaultVideoFileCacheMaxBytes
	}
	if ttl <= 0 {
		ttl = defaultVideoFileTTL
	}
	return &videoFileStore{
		maxBytes: maxBytes,
		ttl:      ttl,
		files:    make(map[string]*cachedVideoFile),
	}
}

func detectSafeVideoFormat(raw []byte) (ext, mime string, ok bool) {
	if len(raw) < 16 || looksLikeExecutableMarkup(raw) {
		return "", "", false
	}
	if isValidMP4FTYPHeader(raw) {
		return "mp4", "video/mp4", true
	}
	sniffed := strings.ToLower(strings.TrimSpace(strings.SplitN(http.DetectContentType(raw[:min(len(raw), 512)]), ";", 2)[0]))
	if sniffed == "video/webm" {
		return "webm", "video/webm", true
	}
	if isValidOggBOSHeader(raw) {
		return "ogg", "video/ogg", true
	}
	return "", "", false
}

func (st *videoFileStore) ensureDirLocked() (string, error) {
	if st.closed {
		return "", errors.New("视频文件暂存库已关闭")
	}
	if st.dir != "" {
		return st.dir, nil
	}
	dir, err := os.MkdirTemp("", "nexus-video-files-*")
	if err != nil {
		return "", fmt.Errorf("创建视频暂存目录失败: %w", err)
	}
	st.dir = dir
	return dir, nil
}

func (st *videoFileStore) put(raw []byte) (filename, contentType string, err error) {
	ext, mime, ok := detectSafeVideoFormat(raw)
	if !ok {
		return "", "", errors.New("上游返回的视频数据不是受支持的安全视频容器（MP4/WebM/Ogg）")
	}
	size := int64(len(raw))
	if size <= 0 {
		return "", "", errors.New("上游返回的视频文件为空")
	}
	if size > defaultVideoSingleFileMaxBytes || size > st.maxBytes {
		return "", "", errors.New("单段生成视频超过暂存体积上限")
	}
	var rnd [16]byte
	if _, err := rand.Read(rnd[:]); err != nil {
		return "", "", err
	}
	name := hex.EncodeToString(rnd[:]) + "." + ext

	st.mu.Lock()
	dir, err := st.ensureDirLocked()
	if err != nil {
		st.mu.Unlock()
		return "", "", err
	}
	st.mu.Unlock()

	finalPath := filepath.Join(dir, name)
	tmpPath := finalPath + ".tmp"
	if err := os.WriteFile(tmpPath, raw, 0o600); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("落盘写入视频文件失败: %w", err)
	}
	if err := os.Rename(tmpPath, finalPath); err != nil {
		_ = os.Remove(tmpPath)
		return "", "", fmt.Errorf("原子提交视频文件失败: %w", err)
	}

	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		_ = os.Remove(finalPath)
		return "", "", errors.New("视频文件暂存库已关闭")
	}
	st.pruneLocked(now)
	for st.total+size > st.maxBytes && len(st.files) > 0 {
		st.evictOldestLocked()
	}
	st.files[name] = &cachedVideoFile{
		filename:    name,
		contentType: mime,
		path:        finalPath,
		size:        size,
		createdAt:   now,
		lastUsedAt:  now,
	}
	st.total += size
	return name, mime, nil
}

func (st *videoFileStore) get(filename string) (*cachedVideoFile, bool) {
	if !safeVideoFileTokenRe.MatchString(filename) {
		return nil, false
	}
	now := time.Now()
	st.mu.Lock()
	defer st.mu.Unlock()
	st.pruneLocked(now)
	f, ok := st.files[filename]
	if !ok {
		return nil, false
	}
	if now.Sub(f.createdAt) > st.ttl {
		st.removeFileLocked(filename, f)
		return nil, false
	}
	if _, err := os.Stat(f.path); err != nil {
		st.removeFileLocked(filename, f)
		return nil, false
	}
	f.lastUsedAt = now
	cp := *f
	return &cp, true
}

func (st *videoFileStore) pruneLocked(now time.Time) {
	for k, f := range st.files {
		if now.Sub(f.createdAt) > st.ttl {
			st.removeFileLocked(k, f)
		}
	}
}

func (st *videoFileStore) evictOldestLocked() {
	var oldestKey string
	var oldestAt time.Time
	for k, f := range st.files {
		if oldestKey == "" || f.lastUsedAt.Before(oldestAt) {
			oldestKey = k
			oldestAt = f.lastUsedAt
		}
	}
	if oldestKey != "" {
		st.removeFileLocked(oldestKey, st.files[oldestKey])
	}
}

func (st *videoFileStore) removeFileLocked(key string, f *cachedVideoFile) {
	if f != nil {
		st.total -= f.size
		if f.path != "" {
			_ = os.Remove(f.path)
		}
	}
	delete(st.files, key)
	if st.total < 0 {
		st.total = 0
	}
}

func (st *videoFileStore) close() {
	if st == nil {
		return
	}
	st.mu.Lock()
	st.closed = true
	dir := st.dir
	st.dir = ""
	st.files = make(map[string]*cachedVideoFile)
	st.total = 0
	st.mu.Unlock()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
}

// VideoJobSnapshot 表示对外暴露的视频异步长任务实时状态快照（供轮询与 SSE 推送共用）。
type VideoJobSnapshot struct {
	JobID             string          `json:"job_id"`
	Model             string          `json:"model"`
	Status            string          `json:"status"` // queued | running | cancelling | completed | failed | cancelled | uncertain
	Stage             string          `json:"stage"`
	Progress          int             `json:"progress"`
	QueuePosition     int             `json:"queue_position"`
	NodeID            string          `json:"node_id,omitempty"`
	VideoURL          string          `json:"video_url,omitempty"`
	OriginalPrompt    string          `json:"original_prompt,omitempty"`
	EnhancedPrompt    string          `json:"enhanced_prompt,omitempty"`
	PromptRewriteMode string          `json:"prompt_rewrite_mode,omitempty"`
	Error             string          `json:"error,omitempty"`
	ErrorCode         string          `json:"error_code,omitempty"`
	ElapsedMS         int64           `json:"elapsed_ms"`
	CreatedAt         string          `json:"created_at"`
	UpdatedAt         string          `json:"updated_at"`
	StatusURL         string          `json:"status_url"`
	EventsURL         string          `json:"events_url"`
	CancelURL         string          `json:"cancel_url"`
	Result            json.RawMessage `json:"result,omitempty"`
}

type videoJobRecord struct {
	mu                sync.Mutex
	id                    string
	keyID                 string
	keyHash               string
	strategy              string
	requestedDeploymentID string
	payloadBytes      int64
	resultBytes       int64
	dispatchTarget    *RouteTarget
	videoFiles        *videoFileStore
	model             string
	mode              core.RuntimeMode
	payload           map[string]any
	hasFirstFrame     bool
	hasLastFrame      bool
	timeout           time.Duration
	status            string
	stage             string
	progress          int
	queuePosition     int
	nodeID            string
	videoURL          string
	originalPrompt    string
	enhancedPrompt    string
	promptRewriteMode string
	errText           string
	errCode           string
	resultBody        []byte
	createdAt         time.Time
	updatedAt         time.Time
	cancel            context.CancelFunc
	subs              map[chan VideoJobSnapshot]struct{}
}

func videoJobTerminalStatus(status string) bool {
	return status == "completed" || status == "failed" || status == "cancelled" || status == "uncertain"
}

func (j *videoJobRecord) isTerminalLocked() bool {
	return videoJobTerminalStatus(j.status)
}

func videoJobAccessAllowed(key GatewayKey, j *videoJobRecord) bool {
	if j == nil || key.ID == "" || j.keyID == "" || key.ID != j.keyID {
		return false
	}
	if key.FixedMode != "" && j.mode != "" && key.FixedMode != string(j.mode) {
		return false
	}
	if model := key.restrictedModel(); model != "" && j.model != "" {
		return model == j.model
	}
	return len(key.AllowedModels) == 0 || keyAllowsModelName(key.AllowedModels, j.model)
}

func videoFileReferencePresent(files *videoFileStore, videoURL string) bool {
	if files == nil || videoURL == "" {
		return true
	}
	name, found := strings.CutPrefix(videoURL, "/v1/videos/files/")
	if !found {
		return true
	}
	_, ok := files.get(name)
	return ok
}

func (j *videoJobRecord) snapshotLocked() VideoJobSnapshot {
	snap := VideoJobSnapshot{
		JobID:             j.id,
		Model:             j.model,
		Status:            j.status,
		Stage:             j.stage,
		Progress:          j.progress,
		QueuePosition:     j.queuePosition,
		NodeID:            j.nodeID,
		VideoURL:          j.videoURL,
		OriginalPrompt:    j.originalPrompt,
		EnhancedPrompt:    j.enhancedPrompt,
		PromptRewriteMode: j.promptRewriteMode,
		Error:             j.errText,
		ErrorCode:         j.errCode,
		ElapsedMS:         max(int64(0), time.Since(j.createdAt).Milliseconds()),
		CreatedAt:         j.createdAt.UTC().Format(time.RFC3339),
		UpdatedAt:         j.updatedAt.UTC().Format(time.RFC3339),
		StatusURL:         "/v1/videos/jobs/" + j.id,
		EventsURL:         "/v1/videos/jobs/" + j.id + "/events",
		CancelURL:         "/v1/videos/jobs/" + j.id + "/cancel",
	}
	if j.status == "completed" {
		if j.videoURL != "" && j.videoFiles != nil && !videoFileReferencePresent(j.videoFiles, j.videoURL) {
			snap.VideoURL = ""
			snap.Result = nil
			snap.ErrorCode = "result_expired"
			snap.Stage = "生成的视频文件已过期并自动清理"
			snap.Error = "生成的视频文件已过期并自动清理，请重新发起生成"
		} else if len(j.resultBody) > 0 {
			snap.Result = json.RawMessage(j.resultBody)
		}
	}
	return snap
}

func (j *videoJobRecord) notifyLocked() {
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

func (j *videoJobRecord) subscribe() (VideoJobSnapshot, chan VideoJobSnapshot, func()) {
	ch := make(chan VideoJobSnapshot, 8)
	j.mu.Lock()
	snap := j.snapshotLocked()
	if !j.isTerminalLocked() {
		if j.subs == nil {
			j.subs = make(map[chan VideoJobSnapshot]struct{})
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

type videoJobManager struct {
	svc           *Service
	mu            sync.Mutex
	jobs          map[string]*videoJobRecord
	queueMax      int
	pending       []*videoJobRecord
	wakeCh        chan struct{}
	maxWorkers    int
	started       bool
	closed        bool
	closeOnce     sync.Once
	closedDone    chan struct{}
	stopCh        chan struct{}
	wg            sync.WaitGroup
	budgetMu      sync.Mutex
	queuedBytes   int64
	retainedBytes int64
}

func newVideoJobManager(svc *Service, queueMax, workers int) *videoJobManager {
	if queueMax <= 0 {
		queueMax = defaultVideoJobQueueMax
	}
	if workers <= 0 {
		workers = defaultVideoJobWorkers
	}
	return &videoJobManager{
		svc:        svc,
		jobs:       make(map[string]*videoJobRecord),
		queueMax:   queueMax,
		pending:    make([]*videoJobRecord, 0, queueMax),
		wakeCh:     make(chan struct{}, 1),
		maxWorkers: workers,
		closedDone: make(chan struct{}),
		stopCh:     make(chan struct{}),
	}
}

func (m *videoJobManager) signalWorkerLocked() {
	if m.wakeCh == nil {
		return
	}
	select {
	case m.wakeCh <- struct{}{}:
	default:
	}
}

// removePendingLocked 从有界待执行切片中移除指定排队任务，释放真实队列名额（调用方须持有 m.mu）。
func (m *videoJobManager) removePendingLocked(target *videoJobRecord) bool {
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

// refreshQueuePositionsLocked 按当前有效等待顺序刷新剩余排队项位次（调用方须持有 m.mu 且不得持有任意任务锁）。
func (m *videoJobManager) refreshQueuePositionsLocked() {
	for idx, item := range m.pending {
		item.mu.Lock()
		if item.status == "queued" {
			item.queuePosition = idx + 1
		}
		item.mu.Unlock()
	}
}

func (m *videoJobManager) ensureStartedLocked() {
	if m.started || m.closed {
		return
	}
	m.started = true
	for i := 0; i < m.maxWorkers; i++ {
		m.wg.Add(1)
		go m.workerLoop()
	}
}

func (m *videoJobManager) reservePayload(j *videoJobRecord) bool {
	b, err := json.Marshal(j.payload)
	if err != nil {
		return false
	}
	n := int64(len(b))
	m.budgetMu.Lock()
	defer m.budgetMu.Unlock()
	if m.queuedBytes+n > defaultVideoQueuedBytes {
		return false
	}
	m.queuedBytes += n
	j.payloadBytes = n
	return true
}

func (m *videoJobManager) releasePayload(j *videoJobRecord) {
	m.budgetMu.Lock()
	defer m.budgetMu.Unlock()
	m.queuedBytes -= j.payloadBytes
	if m.queuedBytes < 0 {
		m.queuedBytes = 0
	}
	j.payloadBytes = 0
	j.payload = nil
	j.keyHash = ""
}

func (m *videoJobManager) reserveResult(j *videoJobRecord, body []byte) bool {
	m.budgetMu.Lock()
	defer m.budgetMu.Unlock()
	n := int64(len(body))
	if m.retainedBytes+n > defaultVideoJobRetainedBytes {
		return false
	}
	m.retainedBytes += n
	j.resultBytes = n
	j.resultBody = body
	return true
}

func (m *videoJobManager) releaseResult(j *videoJobRecord) {
	m.budgetMu.Lock()
	defer m.budgetMu.Unlock()
	m.retainedBytes -= j.resultBytes
	if m.retainedBytes < 0 {
		m.retainedBytes = 0
	}
	j.resultBytes = 0
	j.resultBody = nil
}

// logShutdownRequestWithBudget 在停机预算上下文内为关机取消的未派发视频任务写入 499 计量日志：
// 若异步批写队列活跃则非阻塞入队（由停机刷盘阶段统一落库）；否则受控于 ctx 预算同步写库；
// 预算耗尽或写库失败时明确计入丢弃日志统计，绝不阻塞关闭或伪造成功。
func (s *Service) logShutdownRequestWithBudget(ctx context.Context, entry GatewayRequestLog) {
	if s == nil || s.store == nil || s.store.SQL == nil {
		return
	}
	if ctx != nil && ctx.Err() != nil {
		s.recordDroppedRequestLogs(1)
		slog.Warn("停机日志写入预算已耗尽，已统计丢弃排队视频取消日志", "protocol", entry.Protocol, "error", ctx.Err())
		return
	}
	if entry.ID == "" {
		entry.ID = "gwr-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12]
	}
	if entry.CreatedAt == "" {
		entry.CreatedAt = core.UTCNowISO()
	}
	entry = sanitizeRequestLogEntry(entry)
	if entry.StatusCode != 200 || (entry.Mode != "" && entry.Mode != string(core.ModeLive)) {
		entry.timings = nativeTimings{}
	}
	if s.logWriter != nil && s.logWriter.enqueue(entry) {
		return
	}
	writeCtx := ctx
	if writeCtx == nil {
		budget := videoShutdownLogBudget
		if budget <= 0 {
			budget = 2 * time.Second
		}
		var cancel context.CancelFunc
		writeCtx, cancel = context.WithTimeout(context.Background(), budget)
		defer cancel()
	}
	if entry.Mode == "" {
		entry.Mode = string(s.RuntimeMode(writeCtx))
	}
	if entry.StatusCode != 200 || entry.Mode != string(core.ModeLive) {
		entry.timings = nativeTimings{}
	}
	if err := db.RunWithRetry(writeCtx, 3, func() error {
		_, execErr := s.store.SQL.ExecContext(writeCtx, insertRequestLogSQL, entry.insertArgs()...)
		return execErr
	}); err != nil {
		s.recordDroppedRequestLogs(1)
		slog.Warn("停机同步写入视频排队取消日志失败已统计丢弃", "log_id", entry.ID, "protocol", entry.Protocol, "error", RedactSecretText(err.Error()))
	}
}

func (m *videoJobManager) closeWithContext(ctx context.Context) error {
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
		type shutdownQueuedVideoLog struct {
			model     string
			keyID     string
			strategy  string
			mode      core.RuntimeMode
			latencyMS int64
			errCode   string
		}
		var queuedLogs []shutdownQueuedVideoLog
		now := time.Now()
		for _, j := range m.jobs {
			j.mu.Lock()
			if j.status == "queued" {
				j.status = "cancelled"
				j.stage = "网关停机前已取消排队任务"
				j.errCode = "gateway_shutdown"
				j.queuePosition = 0
				j.updatedAt = now
				m.releasePayload(j)
				j.notifyLocked()
				strategy := j.strategy
				if strategy == "" {
					strategy = DefaultRoutingStrategy
				}
				queuedLogs = append(queuedLogs, shutdownQueuedVideoLog{
					model:     j.model,
					keyID:     j.keyID,
					strategy:  strategy,
					mode:      j.mode,
					latencyMS: max(int64(0), now.Sub(j.createdAt).Milliseconds()),
					errCode:   j.errCode,
				})
			} else if !j.isTerminalLocked() {
				j.status = "cancelling"
				j.stage = "网关停机中，正在通知远端中止推理"
				j.errCode = "gateway_shutdown"
				j.updatedAt = now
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
			if len(queuedLogs) > 0 && m.svc != nil {
				budget := videoShutdownLogBudget
				if budget <= 0 {
					budget = 2 * time.Second
				}
				logCtx, cancel := context.WithTimeout(context.Background(), budget)
				defer cancel()
				for i, item := range queuedLogs {
					if logCtx.Err() != nil {
						remaining := int64(len(queuedLogs) - i)
						m.svc.recordDroppedRequestLogs(remaining)
						slog.Warn("停机日志写入预算耗尽，剩余排队视频取消日志已统计丢弃", "dropped", remaining, "error", logCtx.Err())
						break
					}
					m.svc.logShutdownRequestWithBudget(logCtx, GatewayRequestLog{
						Protocol:        "openai-video",
						Model:           item.model,
						KeyID:           item.keyID,
						RoutingStrategy: item.strategy,
						StatusCode:      499,
						Mode:            string(item.mode),
						LatencyMS:       item.latencyMS,
						ErrorMessage:    item.errCode,
					})
				}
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

func (m *videoJobManager) pruneLocked(now time.Time) {
	for id, j := range m.jobs {
		j.mu.Lock()
		if j.isTerminalLocked() && now.Sub(j.updatedAt) > defaultVideoJobRetainTTL {
			m.releaseResult(j)
			delete(m.jobs, id)
		}
		j.mu.Unlock()
	}
	for len(m.jobs) >= defaultVideoJobRetainMax {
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

func (m *videoJobManager) submit(j *videoJobRecord) (VideoJobSnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.closed || len(m.pending) >= m.queueMax {
		return VideoJobSnapshot{}, ErrVideoQueueFull
	}
	m.pruneLocked(time.Now())
	if len(m.jobs) >= defaultVideoJobRetainMax || !m.reservePayload(j) {
		return VideoJobSnapshot{}, ErrVideoQueueFull
	}
	j.videoFiles = m.svc.videoFiles
	j.queuePosition = len(m.pending) + 1
	snap := j.snapshotLocked()
	m.jobs[j.id] = j
	m.pending = append(m.pending, j)
	m.ensureStartedLocked()
	m.signalWorkerLocked()
	return snap, nil
}

func (m *videoJobManager) get(id string) (*videoJobRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	j, ok := m.jobs[strings.TrimSpace(id)]
	return j, ok
}

func (m *videoJobManager) cancelJob(id string, key GatewayKey) (VideoJobSnapshot, core.RuntimeMode, int, string) {
	m.mu.Lock()
	j, ok := m.jobs[strings.TrimSpace(id)]
	if !ok || j == nil {
		m.mu.Unlock()
		return VideoJobSnapshot{}, "", http.StatusNotFound, "视频任务不存在或已过期"
	}
	j.mu.Lock()
	if !videoJobAccessAllowed(key, j) {
		j.mu.Unlock()
		m.mu.Unlock()
		return VideoJobSnapshot{}, "", http.StatusForbidden, "无权取消其他密钥创建的视频任务"
	}
	jobMode := j.mode
	if j.isTerminalLocked() {
		snap := j.snapshotLocked()
		j.mu.Unlock()
		m.mu.Unlock()
		return snap, jobMode, http.StatusOK, ""
	}
	now := time.Now()
	if j.status == "queued" {
		// 排队中取消：先在 m.mu -> j.mu 统一锁序下立即从待执行队列移除并归还排队名额，杜绝僵尸占位触发 429。
		m.removePendingLocked(j)
		j.status = "cancelled"
		j.stage = "任务派发前已取消"
		j.errCode = "job_cancelled"
		j.errText = "视频任务在排队阶段已取消"
		j.updatedAt = now
		j.queuePosition = 0
		m.releasePayload(j)
		j.notifyLocked()
		snap := j.snapshotLocked()
		model := j.model
		keyID := j.keyID
		strategy := j.strategy
		mode := j.mode
		createdAt := j.createdAt
		errCode := j.errCode
		j.mu.Unlock()
		m.refreshQueuePositionsLocked()
		m.mu.Unlock()
		m.svc.LogRequest(context.Background(), GatewayRequestLog{
			Protocol: "openai-video", Model: model, KeyID: keyID,
			RoutingStrategy: strategy, StatusCode: 499, Mode: string(mode),
			LatencyMS: now.Sub(createdAt).Milliseconds(), ErrorMessage: errCode,
		})
		return snap, jobMode, http.StatusOK, ""
	}
	// 非排队状态不再改动 pending 切片，立即释放全局管理锁 m.mu。
	m.mu.Unlock()
	j.status = "cancelling"
	j.stage = "正在通知远端节点中断显卡推理"
	j.errCode = "job_cancel_requested"
	j.updatedAt = now
	cancelFn := j.cancel
	var targetCopy *RouteTarget
	if j.dispatchTarget != nil {
		cp := *j.dispatchTarget
		targetCopy = &cp
	}
	jobID := j.id
	j.notifyLocked()
	snap := j.snapshotLocked()
	j.mu.Unlock()

	if cancelFn != nil {
		cancelFn()
	}
	// 异步立即转发远端取消指令，尽早打断远端显卡推理进程，无需等待同步响应超时。
	if targetCopy != nil {
		go func(t RouteTarget, fullJobID string) {
			defer func() {
				if rv := recover(); rv != nil {
					slog.Error("异步转发远端视频取消指令发生异常并已恢复", "job_id", fullJobID, "panic", rv)
				}
			}()
			m.svc.notifyVideoRuntimeCancellation(t, fullJobID)
		}(*targetCopy, jobID)
	}
	return snap, jobMode, http.StatusOK, ""
}

func (m *videoJobManager) dequeueAndClaim() (*videoJobRecord, context.Context, context.CancelFunc) {
	for {
		m.mu.Lock()
		if m.closed {
			m.mu.Unlock()
			return nil, nil, nil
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
			if job.isTerminalLocked() {
				job.mu.Unlock()
				m.refreshQueuePositionsLocked()
				m.mu.Unlock()
				continue
			}
			runCtx, cancel := context.WithDeadline(withRequestedDeploymentID(withSampledMode(context.Background(), job.mode), job.requestedDeploymentID), job.createdAt.Add(job.timeout))
			job.cancel = cancel
			job.status = "running"
			job.stage = "正在调度显卡节点生成视频"
			job.progress = 10
			job.queuePosition = 0
			job.updatedAt = time.Now()
			job.notifyLocked()
			job.mu.Unlock()
			m.refreshQueuePositionsLocked()
			m.mu.Unlock()
			return job, runCtx, cancel
		}
		m.mu.Unlock()
		select {
		case <-m.stopCh:
			return nil, nil, nil
		case <-m.wakeCh:
		}
	}
}

func (m *videoJobManager) workerLoop() {
	defer m.wg.Done()
	for {
		job, runCtx, cancel := m.dequeueAndClaim()
		if job == nil {
			return
		}
		m.runClaimedJob(job, runCtx, cancel)
	}
}

func (m *videoJobManager) runClaimedJob(j *videoJobRecord, runCtx context.Context, cancel context.CancelFunc) {
	defer cancel()

	progressDone := make(chan struct{})
	go func() {
		ticker := time.NewTicker(3 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-progressDone:
				return
			case <-runCtx.Done():
				return
			case <-ticker.C:
				j.mu.Lock()
				if j.status == "running" {
					if j.progress < 90 {
						j.progress += 4
					}
					j.stage = "远端显卡正在渲染视频帧"
					j.updatedAt = time.Now()
					j.notifyLocked()
				}
				j.mu.Unlock()
			}
		}
	}()

	out := m.svc.executeVideoGeneration(runCtx, j)
	close(progressDone)

	now := time.Now()
	j.mu.Lock()
	if out.errCode != "" && j.dispatchTarget == nil && runCtx.Err() != nil {
		if errors.Is(runCtx.Err(), context.DeadlineExceeded) {
			out = videoExecutionResult{errCode: "video_job_timeout", errMsg: "视频任务在派发前已超时", code: http.StatusGatewayTimeout}
		} else {
			out = videoExecutionResult{errCode: "job_cancelled", errMsg: "视频任务在派发前已取消", code: 499}
		}
	}
	m.releasePayload(j)
	j.nodeID = out.nodeID
	j.videoURL = out.videoURL
	j.originalPrompt = out.originalPrompt
	j.enhancedPrompt = out.enhancedPrompt
	j.promptRewriteMode = out.promptRewriteMode
	j.updatedAt = now
	j.errCode = out.errCode
	j.errText = out.errMsg
	statusCode := out.code
	switch {
	case out.uncertain:
		j.status = "uncertain"
		j.stage = "远端视频任务状态未确认，请勿盲目重复提交"
	case out.errCode == "":
		j.status = "completed"
		j.stage = "视频生成完成"
		j.progress = 100
		statusCode = http.StatusOK
		if !m.reserveResult(j, out.body) {
			j.errCode = "result_retention_full"
			j.errText = "视频生成已完成，但结果元信息保留配额已满"
			j.stage = "视频已生成，结果元信息未保留"
		}
	case out.errCode == "job_cancelled":
		j.status = "cancelled"
		j.stage = "已确认中断远端视频推理"
	default:
		j.status = "failed"
		j.stage = "视频生成失败"
	}
	j.notifyLocked()
	model := j.model
	keyID := j.keyID
	strategy := j.strategy
	mode := j.mode
	errMsg := j.errText
	if errMsg == "" {
		errMsg = j.errCode
	}
	latencyMS := max(int64(1), now.Sub(j.createdAt).Milliseconds())
	j.mu.Unlock()

	if strategy == "" {
		strategy = DefaultRoutingStrategy
	}
	m.svc.LogRequest(context.Background(), GatewayRequestLog{
		Protocol: "openai-video", Model: model, NodeID: out.nodeID, KeyID: keyID,
		RoutingStrategy: strategy, StatusCode: statusCode, Mode: string(mode),
		LatencyMS: latencyMS, ErrorMessage: errMsg,
	})
}

type videoExecutionResult struct {
	body              []byte
	videoURL          string
	originalPrompt    string
	enhancedPrompt    string
	promptRewriteMode string
	nodeID            string
	errCode           string
	errMsg            string
	code              int
	uncertain         bool
}

// sanitizeVideoPromptMetaField 清洗并校验视频提示词改写元数据文本，杜绝任何内联 data: 媒体 Base64 意外泄漏至任务快照。
func sanitizeVideoPromptMetaField(raw any) string {
	s, ok := raw.(string)
	if !ok {
		return ""
	}
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return ""
	}
	low := strings.ToLower(trimmed)
	if strings.Contains(low, "data:image/") || strings.Contains(low, "data:video/") || strings.Contains(low, "data:audio/") {
		return ""
	}
	return trimmed
}

// extractVideoPromptRewriteMeta 从上游视频 JSON 响应顶层提取原始提示词、改写后提示词与改写模式元数据。
func extractVideoPromptRewriteMeta(rawBody []byte) (originalPrompt, enhancedPrompt, rewriteMode string) {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return "", "", ""
	}
	var doc map[string]any
	if err := json.Unmarshal(trimmed, &doc); err != nil || doc == nil {
		return "", "", ""
	}
	originalPrompt = sanitizeVideoPromptMetaField(doc["original_prompt"])
	enhancedPrompt = sanitizeVideoPromptMetaField(doc["enhanced_prompt"])
	rewriteMode = sanitizeVideoPromptMetaField(doc["prompt_rewrite_mode"])
	return originalPrompt, enhancedPrompt, rewriteMode
}

func prepareVideoForward(payload map[string]any, target RouteTarget) map[string]any {
	forward := cloneShallowMap(payload)
	for _, k := range []string{"async", "timeout_seconds", "delivery", "nexus_job_id", "nexus_timeout_seconds"} {
		delete(forward, k)
	}
	if strings.TrimSpace(target.ModelName) != "" {
		forward["model"] = target.ModelName
	}
	ApplyTuningToVideoPayload(forward, target.Tuning)
	return forward
}

// rewriteVideoBodyToFileURL 将上游视频生成响应中的 MP4/WebM/Ogg 二进制或 Base64 落盘为受控文件直链，
// 剥离大体积 b64_json，彻底消除网关内存膨胀与 16 MiB 归档上限问题。
func (s *Service) rewriteVideoBodyToFileURL(rawBody []byte, respCT string) ([]byte, string, bool) {
	trimmed := bytes.TrimSpace(rawBody)
	if len(trimmed) == 0 {
		return rawBody, "", false
	}
	// 场景一：上游直接返回裸视频二进制流（如 video/mp4）
	if trimmed[0] != '{' {
		fname, mime, err := s.videoFiles.put(rawBody)
		if err != nil {
			return rawBody, "", false
		}
		videoURL := "/v1/videos/files/" + fname
		wrapped, err := json.Marshal(map[string]any{
			"created": time.Now().Unix(),
			"data": []any{
				map[string]any{
					"url":       videoURL,
					"mime_type": mime,
				},
			},
		})
		if err != nil {
			return rawBody, "", false
		}
		return wrapped, videoURL, true
	}

	// 场景二：标准 JSON 响应，提取 b64_json 或 data:video/...;base64,... 并替换为 /v1/videos/files/<filename>
	var doc map[string]any
	if err := json.Unmarshal(trimmed, &doc); err != nil {
		return rawBody, "", false
	}
	// 纵深防泄漏：若上游意外回显输入参考图字段（可能含原始图片 Base64），在落入任务快照 result 前强制剥离。
	strippedRef := false
	for _, refKey := range []string{"image_url", "image", "last_image_url", "last_image"} {
		if _, exists := doc[refKey]; exists {
			delete(doc, refKey)
			strippedRef = true
		}
	}
	dataList, ok := doc["data"].([]any)
	if !ok || len(dataList) == 0 {
		return rawBody, "", false
	}
	firstURL := ""
	rewrittenAny := false
	for idx, item := range dataList {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		for _, refKey := range []string{"image_url", "image", "last_image_url", "last_image"} {
			if _, exists := m[refKey]; exists {
				delete(m, refKey)
				strippedRef = true
			}
		}
		var b64Raw string
		if sVal, ok := m["b64_json"].(string); ok && strings.TrimSpace(sVal) != "" {
			b64Raw = strings.TrimSpace(sVal)
		} else if uVal, ok := m["url"].(string); ok && strings.HasPrefix(strings.ToLower(strings.TrimSpace(uVal)), "data:video/") {
			if _, after, found := strings.Cut(uVal, ","); found {
				b64Raw = strings.TrimSpace(after)
			}
		}
		if b64Raw == "" {
			if uVal, ok := m["url"].(string); ok && strings.HasPrefix(strings.TrimSpace(uVal), "/v1/videos/files/") && firstURL == "" {
				firstURL = strings.TrimSpace(uVal)
			}
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(b64Raw)
		if err != nil {
			continue
		}
		fname, mime, err := s.videoFiles.put(decoded)
		if err != nil {
			continue
		}
		fileURL := "/v1/videos/files/" + fname
		m["url"] = fileURL
		m["mime_type"] = mime
		delete(m, "b64_json")
		dataList[idx] = m
		if firstURL == "" {
			firstURL = fileURL
		}
		rewrittenAny = true
	}
	if !rewrittenAny && !strippedRef {
		return rawBody, firstURL, firstURL != ""
	}
	doc["data"] = dataList
	out, err := json.Marshal(doc)
	if err != nil {
		return rawBody, "", false
	}
	return out, firstURL, firstURL != "" || rewrittenAny
}

func (s *Service) executeVideoGeneration(ctx context.Context, j *videoJobRecord) videoExecutionResult {
	fail := func(code int, errCode, msg, node string) videoExecutionResult {
		if errCode == "" {
			errCode = "video_job_failed"
		}
		return videoExecutionResult{nodeID: node, errCode: errCode, errMsg: msg, code: code}
	}
	cancelled := func(target *RouteTarget) videoExecutionResult {
		node := ""
		if target != nil {
			node = target.NodeID
		}
		if target != nil && !s.confirmVideoRuntimeCancellation(*target, j.id) {
			code := 499
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				code = http.StatusGatewayTimeout
			}
			return videoExecutionResult{
				nodeID:    node,
				errCode:   "job_cancel_unconfirmed",
				errMsg:    "无法确认远端显卡视频推理是否已停止，请勿盲目重复提交",
				code:      code,
				uncertain: true,
			}
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fail(http.StatusGatewayTimeout, "video_job_timeout", "视频生成任务已超时", node)
		}
		return fail(499, "job_cancelled", "已确认中断远端视频推理", node)
	}

	if ctx.Err() != nil {
		return cancelled(nil)
	}
	key, kErr := s.verifyGatewayKeyHash(ctx, j.keyHash, []string{"videos"}, false)
	if kErr != nil || !videoJobAccessAllowed(key, j) {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		if errors.Is(kErr, ErrKeyVerifyUnavailable) {
			return fail(http.StatusServiceUnavailable, "job_auth_unavailable", "视频任务鉴权服务暂不可用", "")
		}
		return fail(http.StatusForbidden, "job_auth_changed", "视频任务密钥权限已变更，已取消派发", "")
	}
	mode, mErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
	if mErr != nil {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		return fail(http.StatusServiceUnavailable, "job_mode_unavailable", "无法读取当前运行模式", "")
	}
	if mode != j.mode {
		return fail(http.StatusConflict, "job_mode_changed", "提交后系统运行模式发生切换，任务已中止", "")
	}
	ctx = context.WithValue(ctx, fixedBindingContextKey{}, fixedBinding{model: j.model, mode: string(j.mode)})
	cfg, cErr := s.GetConfig(ctx)
	if cErr != nil {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		return fail(http.StatusServiceUnavailable, "job_config_unavailable", "无法读取网关配置", "")
	}
	targets, _, rErr := s.resolveModelTargetsWithConfig(ctx, cfg, j.model, "video", key.AllowedModels)
	if rErr != nil {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		return fail(http.StatusServiceUnavailable, "route_error", rErr.Error(), "")
	}
	targets, cErr = compatibleVideoTargets(targets, j.hasFirstFrame, j.hasLastFrame)
	if cErr != nil {
		errCode := "video_image_unsupported"
		var ve *videoValidationError
		if errors.As(cErr, &ve) && ve.Code != "" {
			errCode = ve.Code
		}
		return fail(http.StatusUnprocessableEntity, errCode, cErr.Error(), "")
	}

	if j.mode == core.ModeSimulation {
		target := targets[0]
		forward := prepareVideoForward(j.payload, target)
		if err := validateVideoSteps(target.ModelName, forward); err != nil {
			return fail(http.StatusUnprocessableEntity, "invalid_video_steps", err.Error(), target.NodeID)
		}
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		raw, _ := json.Marshal(map[string]any{
			"created":      time.Now().Unix(),
			"data":         []any{simulationMediaItem("video", j.model)},
			"x_nexus_meta": map[string]any{"node_id": target.NodeID, "mode": string(core.ModeSimulation), "modality": "video"},
		})
		rewritten, videoURL, ok := s.rewriteVideoBodyToFileURL(raw, "application/json")
		if !ok {
			return fail(http.StatusInternalServerError, "video_file_store_failed", "演练视频落盘失败", target.NodeID)
		}
		return videoExecutionResult{body: rewritten, videoURL: videoURL, nodeID: target.NodeID, code: http.StatusOK}
	}

	releaseBudget, ok := s.acquireMediaResponseBudget(mediaVideoReserveBytes)
	if !ok {
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		return fail(http.StatusServiceUnavailable, "media_backpressure", "视频响应内存背压保护已触发，请稍后重试", "")
	}
	defer releaseBudget()

	maxAttempts := min(len(targets), max(1, cfg.MaxRetries+1))
	var lastNode string
	attempted := 0
	for _, target := range targets {
		if attempted >= maxAttempts {
			break
		}
		if ctx.Err() != nil {
			return cancelled(nil)
		}
		currentKey, kErr := s.verifyGatewayKeyHash(ctx, j.keyHash, []string{"videos"}, false)
		currentMode, modeErr := core.ReadRuntimeMode(ctx, s.store.Reader(), s.defaultMode)
		if kErr != nil || !videoJobAccessAllowed(currentKey, j) || modeErr != nil || currentMode != j.mode {
			if ctx.Err() != nil {
				return cancelled(nil)
			}
			return fail(http.StatusForbidden, "job_auth_or_mode_changed", "视频任务派发前密钥权限或运行模式已变更", lastNode)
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
		forward := prepareVideoForward(j.payload, target)
		if err := validateVideoSteps(target.ModelName, forward); err != nil {
			s.releaseCircuitProbe(cbTok)
			return fail(http.StatusUnprocessableEntity, "invalid_video_steps", err.Error(), target.NodeID)
		}
		forward["nexus_job_id"] = strings.TrimPrefix(j.id, "vidjob-")
		forward["nexus_timeout_seconds"] = min(defaultVideoMaxTimeoutSeconds, max(1, int((remaining+time.Second-1)/time.Second)))

		j.mu.Lock()
		if ctx.Err() != nil || j.status == "cancelling" {
			j.mu.Unlock()
			s.releaseCircuitProbe(cbTok)
			return cancelled(nil)
		}
		targetCopy := target
		j.nodeID = target.NodeID
		j.dispatchTarget = &targetCopy
		j.stage = "已派发至显卡节点开始推理"
		j.progress = 20
		j.updatedAt = time.Now()
		j.notifyLocked()
		j.mu.Unlock()

		body, respHeaders, callErr := func() ([]byte, http.Header, error) {
			rel := s.beginNodeInFlight(target.NodeID)
			defer rel()
			return s.postJSONToTarget(ctx, target, "/v1/videos/generations", "视频生成引擎", forward, remaining)
		}()
		if callErr == nil {
			s.recordNodeSuccessWithToken(cbTok)
			s.recordDeploymentSuccess(deploymentCircuitKey(target))
			respCT := ""
			if respHeaders != nil {
				respCT = respHeaders.Get("Content-Type")
			}
			rewritten, videoURL, stored := s.rewriteVideoBodyToFileURL(body, respCT)
			if !stored {
				return fail(http.StatusBadGateway, "invalid_video_artifact", "上游返回的视频数据无法解析为安全视频文件", target.NodeID)
			}
			origPrompt, enhPrompt, rwMode := extractVideoPromptRewriteMeta(rewritten)
			return videoExecutionResult{
				body:              rewritten,
				videoURL:          videoURL,
				originalPrompt:    origPrompt,
				enhancedPrompt:    enhPrompt,
				promptRewriteMode: rwMode,
				nodeID:            target.NodeID,
				code:              http.StatusOK,
			}
		}
		var upErr *UpstreamStatusError
		if errors.As(callErr, &upErr) && upErr.ErrorCode == videoTerminationUnconfirmedCode {
			s.releaseCircuitProbe(cbTok)
			return videoExecutionResult{
				nodeID:    target.NodeID,
				errCode:   upErr.ErrorCode,
				errMsg:    upErr.Message,
				code:      upErr.StatusCode,
				uncertain: true,
			}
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
			if upErr.ShouldFailover {
				if !s.confirmVideoRuntimeCancellation(target, j.id) {
					return videoExecutionResult{
						nodeID:    target.NodeID,
						errCode:   "job_upstream_unconfirmed",
						errMsg:    "远端视频任务结束状态未确认，已中止自动重试以防重复消耗算力",
						code:      upErr.StatusCode,
						uncertain: true,
					}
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
		if !s.confirmVideoRuntimeCancellation(target, j.id) {
			return videoExecutionResult{
				nodeID:    target.NodeID,
				errCode:   "job_upstream_unconfirmed",
				errMsg:    "上游视频推理连接中断且无法确认远端停止，已禁止自动重发",
				code:      http.StatusBadGateway,
				uncertain: true,
			}
		}
		j.mu.Lock()
		j.dispatchTarget = nil
		j.mu.Unlock()
	}
	if ctx.Err() != nil {
		return cancelled(nil)
	}
	return fail(http.StatusServiceUnavailable, "no_healthy_nodes", "当前没有健康可用的视频生成节点", lastNode)
}

// notifyVideoRuntimeCancellation 异步单次向远端节点发送取消视频推理指令，尽早打断显卡计算。
func (s *Service) notifyVideoRuntimeCancellation(target RouteTarget, fullJobID string) {
	id := strings.TrimPrefix(strings.TrimSpace(fullJobID), "vidjob-")
	if id == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	base, err := s.resolveEndpoint(ctx, target)
	if err != nil {
		return
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/videos/jobs/"+id+"/cancel", nil)
	if err != nil {
		return
	}
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	resp.Body.Close()
}

// confirmVideoRuntimeCancellation 向远端节点 POST /v1/videos/jobs/{job_id}/cancel 轮询确认指定视频任务已真正中断释放显卡。
func (s *Service) confirmVideoRuntimeCancellation(target RouteTarget, fullJobID string) bool {
	id := strings.TrimPrefix(strings.TrimSpace(fullJobID), "vidjob-")
	if id == "" {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	base, err := s.resolveEndpoint(ctx, target)
	if err != nil {
		return false
	}
	for ctx.Err() == nil {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/v1/videos/jobs/"+id+"/cancel", nil)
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

func newRandomVideoJobID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "vidjob-" + hex.EncodeToString(b[:])
}

func (s *Service) handleCreateVideoJob(w http.ResponseWriter, r *http.Request) {
	started := time.Now()
	key, r := s.authenticateV1(w, r, "videos", "openai-video")
	if r == nil {
		return
	}
	payload, err := readVideoJSONMap(w, r)
	if err != nil {
		writeJSONBodyReadError(w, "openai", err)
		return
	}
	s.submitAsyncVideoJob(w, r, key, payload, started)
}

func (s *Service) submitAsyncVideoJob(w http.ResponseWriter, r *http.Request, key GatewayKey, payload map[string]any, started time.Time) {
	modelName, modelErrCode, modelErrMsg := validateRequestModelName(payload["model"])
	if modelErrMsg != "" {
		writeOpenAIError(w, http.StatusBadRequest, modelErrMsg, "invalid_request_error", modelErrCode)
		return
	}
	if !s.enforceKeyModelAccess(w, r, key, modelName, "openai-video", started) {
		return
	}
	cfg, err := s.GetConfig(r.Context())
	if err != nil {
		writeOpenAIError(w, http.StatusServiceUnavailable, "视频任务配置暂不可用，请稍后重试", "server_error", "job_config_unavailable")
		return
	}
	mode, err := core.ReadRuntimeMode(r.Context(), s.store.Reader(), s.defaultMode)
	if err != nil || (key.FixedMode != "" && key.FixedMode != string(mode)) {
		writeOpenAIError(w, http.StatusServiceUnavailable, "当前运行模式暂不可用或与密钥绑定模式不一致", "server_error", "job_mode_unavailable")
		return
	}
	reqDepID, depErr := extractRequestedDeploymentID(r)
	if depErr != nil {
		writeOpenAIError(w, http.StatusBadRequest, depErr.Error(), "invalid_request_error", "invalid_deployment_id")
		return
	}
	r = r.WithContext(withRequestedDeploymentID(withSampledMode(r.Context(), mode), reqDepID))
	videoMedia, vErr := normalizeAndValidateVideoPayload(payload)
	if vErr != nil {
		code := writeVideoValidationError(w, vErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-video", Model: modelName, KeyID: key.ID, RoutingStrategy: cfg.RoutingStrategy,
			StatusCode: code, Mode: string(mode), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: vErr.Error(),
		})
		return
	}
	targets, strategy, rErr := s.resolveModelTargetsWithConfig(r.Context(), cfg, modelName, "video", key.AllowedModels)
	if rErr != nil {
		if rErr == ErrModelNotAllowed {
			s.rejectModelNotAllowed(w, r, key, modelName, "openai-video", started)
			return
		}
		code := writeRouteError(w, rErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-video", Model: modelName, KeyID: key.ID, RoutingStrategy: strategy,
			StatusCode: code, Mode: string(mode), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: rErr.Error(),
		})
		return
	}
	targets, cErr := compatibleVideoTargets(targets, videoMedia.HasFirstFrame, videoMedia.HasLastFrame)
	if cErr != nil {
		code := writeVideoValidationError(w, cErr)
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-video", Model: modelName, KeyID: key.ID, RoutingStrategy: strategy,
			StatusCode: code, Mode: string(mode), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: cErr.Error(),
		})
		return
	}
	target := targets[0]
	preForward := prepareVideoForward(payload, target)
	if err := validateVideoSteps(target.ModelName, preForward); err != nil {
		s.LogRequest(context.WithoutCancel(r.Context()), GatewayRequestLog{
			Protocol: "openai-video", Model: canonicalLoggedModelName(target.ModelName, modelName), NodeID: target.NodeID, KeyID: key.ID, RoutingStrategy: strategy,
			StatusCode: http.StatusUnprocessableEntity, Mode: string(mode), LatencyMS: time.Since(started).Milliseconds(), ErrorMessage: err.Error(),
		})
		setGatewayAttemptHeaders(w, target.NodeID, string(mode))
		writeOpenAIError(w, http.StatusUnprocessableEntity, err.Error(), "invalid_request_error", "invalid_video_steps")
		return
	}

	timeout := min(EffectiveUpstreamTimeout(cfg.TimeoutSeconds, "video"), time.Duration(defaultVideoMaxTimeoutSeconds)*time.Second)
	if rawTO, ok := payload["timeout_seconds"]; ok && rawTO != nil {
		if sec, valid := extractStrictInt64(rawTO); valid && sec >= 1 && sec <= defaultVideoMaxTimeoutSeconds {
			timeout = min(timeout, time.Duration(sec)*time.Second)
		}
	}
	now := time.Now()
	j := &videoJobRecord{
		id:            newRandomVideoJobID(),
		keyID:         key.ID,
		keyHash:       core.HashToken(strings.TrimSpace(extractGatewayAPIKeyForProtocol(r, "openai-video"))),
		model:         target.ModelName,
		mode:          mode,
		strategy:              strategy,
		requestedDeploymentID: reqDepID,
		payload:               cloneShallowMap(payload),
		hasFirstFrame: videoMedia.HasFirstFrame,
		hasLastFrame:  videoMedia.HasLastFrame,
		timeout:       timeout,
		status:        "queued",
		stage:         "视频任务已入队等待调度",
		progress:      5,
		createdAt:     now,
		updatedAt:     now,
	}
	snap, submitErr := s.videoJobs.submit(j)
	if submitErr != nil {
		w.Header().Set("Retry-After", "5")
		writeOpenAIError(w, http.StatusTooManyRequests, ErrVideoQueueFull.Error(), "rate_limit_error", "video_queue_full")
		return
	}
	w.Header().Set("X-Nexus-Mode", string(mode))
	w.Header().Set("X-Nexus-Video-Delivery", "file_url")
	writeJSON(w, http.StatusAccepted, snap)
}

func (s *Service) handleGetVideoJob(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1VideoJobControl(w, r)
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	job, ok := s.videoJobs.get(jobID)
	if !ok || job == nil {
		writeOpenAIError(w, http.StatusNotFound, "视频任务不存在或已过期", "not_found_error", "video_job_not_found")
		return
	}
	job.mu.Lock()
	if !videoJobAccessAllowed(key, job) {
		job.mu.Unlock()
		writeOpenAIError(w, http.StatusForbidden, "无权访问其他密钥创建的视频任务", "permission_error", "video_job_forbidden")
		return
	}
	snap := job.snapshotLocked()
	jobMode := job.mode
	job.mu.Unlock()
	w.Header().Set("X-Nexus-Mode", string(jobMode))
	writeJSON(w, http.StatusOK, snap)
}

func (s *Service) handleCancelVideoJob(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1VideoJobControl(w, r)
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	snap, jobMode, code, errMsg := s.videoJobs.cancelJob(jobID, key)
	if errMsg != "" {
		errType := "invalid_request_error"
		errCode := "video_job_cancel_failed"
		switch code {
		case http.StatusNotFound:
			errType = "not_found_error"
			errCode = "video_job_not_found"
		case http.StatusForbidden:
			errType = "permission_error"
			errCode = "video_job_forbidden"
		}
		writeOpenAIError(w, code, errMsg, errType, errCode)
		return
	}
	w.Header().Set("X-Nexus-Mode", string(jobMode))
	writeJSON(w, http.StatusOK, snap)
}

func (s *Service) handleVideoJobSSE(w http.ResponseWriter, r *http.Request) {
	key, r := s.authenticateV1VideoJobControl(w, r)
	if r == nil {
		return
	}
	jobID := strings.TrimSpace(chi.URLParam(r, "id"))
	job, ok := s.videoJobs.get(jobID)
	if !ok || job == nil {
		writeOpenAIError(w, http.StatusNotFound, "视频任务不存在或已过期", "not_found_error", "video_job_not_found")
		return
	}
	job.mu.Lock()
	if !videoJobAccessAllowed(key, job) {
		job.mu.Unlock()
		writeOpenAIError(w, http.StatusForbidden, "无权订阅其他密钥创建的视频任务", "permission_error", "video_job_forbidden")
		return
	}
	jobMode := job.mode
	job.mu.Unlock()

	flusher, ok := w.(http.Flusher)
	if !ok {
		writeOpenAIError(w, http.StatusInternalServerError, "当前连接不支持流式事件推送", "server_error", "sse_unsupported")
		return
	}
	w.Header().Set("X-Nexus-Mode", string(jobMode))
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("X-Accel-Buffering", "no")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.WriteHeader(http.StatusOK)
	defer func() {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	}()

	writeEvt := func(snap VideoJobSnapshot) bool {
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
	if !writeEvt(initSnap) || videoJobTerminalStatus(initSnap.Status) {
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
			if videoJobTerminalStatus(snap.Status) {
				return
			}
		}
	}
}

func (s *Service) handleServeVideoFile(w http.ResponseWriter, r *http.Request) {
	filename := strings.TrimSpace(chi.URLParam(r, "filename"))
	if !safeVideoFileTokenRe.MatchString(filename) {
		writeOpenAIError(w, http.StatusBadRequest, "视频文件标识格式不合法", "invalid_request_error", "invalid_video_file_token")
		return
	}
	f, ok := s.videoFiles.get(filename)
	if !ok {
		writeOpenAIError(w, http.StatusNotFound, "视频文件不存在或已过期自动清理", "not_found_error", "video_file_not_found")
		return
	}
	file, err := os.Open(f.path)
	if err != nil {
		writeOpenAIError(w, http.StatusNotFound, "视频文件不存在或已过期自动清理", "not_found_error", "video_file_not_found")
		return
	}
	defer file.Close()

	w.Header().Set("Content-Type", f.contentType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Disposition", "inline")
	w.Header().Set("Cache-Control", "private, max-age=1800")
	http.ServeContent(w, r, f.filename, f.createdAt, file)
}
