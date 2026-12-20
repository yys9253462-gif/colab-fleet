package gateway

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
)

const (
	voiceMinSeconds            = 3.0
	voiceMaxSeconds            = 30.0
	voiceMaxBytes              = 3 << 20 // 30 秒 48kHz 单声道 16 位约 2.8 MB（克隆参考录音上限）
	trainedVoiceSampleMaxBytes = 8 << 20 // 与训练域及远端导出脚本试听上限（8 MiB）保持单一事实源对齐
	voiceMaxAudioB64Bytes      = 4_300_000
	voiceMaxRefText            = 600
	voiceMaxNoteRunes          = 120
	voiceCacheMaxEntries       = 32
)

var (
	ErrVoiceNotFound = errors.New("音色不存在")
	voiceIDRe        = regexp.MustCompile(`^voice-[a-f0-9]{12}$`)
	voiceNameRe      = regexp.MustCompile(`^[\p{Han}A-Za-z0-9_\-]{1,40}$`)
	kokoroLikeRe     = regexp.MustCompile(`^[a-z]{2}_[a-z0-9]+$`)
	reservedVoices   = []string{"default", "alloy", "nova", "shimmer", "echo", "onyx", "fable",
		"vivian", "serena", "uncle_fu", "dylan", "eric", "ryan", "aiden", "ono_anna", "sohee"}
)

// VoiceProfile 「我的音色」条目（列表不含录音字节）。
type VoiceProfile struct {
	ID          string  `json:"id"`
	Name        string  `json:"name" doc:"调用语音接口时填入 voice 参数的音色名"`
	Kind        string  `json:"kind" doc:"clone=参考录音克隆；lora=训练得到的专属音色"`
	TrainModel  string  `json:"train_model" doc:"训练音色所属模型：voxcpm2 / omnivoice / qwen3tts"`
	RefText     string  `json:"ref_text" doc:"参考录音对应的文字（可为空）"`
	SampleRate  int     `json:"sample_rate"`
	DurationSec float64 `json:"duration_sec"`
	SizeBytes   int     `json:"size_bytes"`
	Note        string  `json:"note"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
}

// VoiceCreateInput 上传参考录音创建克隆音色。音频须为 PCM 16 位 WAV（网页会自动转换）。
type VoiceCreateInput struct {
	Name     string `json:"name" minLength:"1" maxLength:"40" doc:"音色名：中英文、数字、下划线或短横线"`
	RefText  string `json:"ref_text,omitempty" maxLength:"600" doc:"录音里说的文字，填写后克隆更像（可选）"`
	AudioB64 string `json:"audio_b64" minLength:"1" maxLength:"4300000" doc:"WAV 录音的 base64（3～30 秒）"`
	Note     string `json:"note,omitempty" maxLength:"120"`
}

type wavInfo struct {
	sampleRate int
	channels   int
	duration   float64
}

// parseWAV 严格校验 RIFF/WAVE 容器头、PCM 16 位编码、字节率/块对齐与采样帧对齐并计算时长。
func parseWAV(b []byte) (wavInfo, error) {
	if len(b) < 44 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		return wavInfo{}, errors.New("录音必须是 WAV 文件")
	}
	totalLen := uint64(len(b))
	riffSize := uint64(binary.LittleEndian.Uint32(b[4:8]))
	if riffSize < 36 || riffSize == math.MaxUint32 || riffSize > totalLen-8 {
		return wavInfo{}, errors.New("WAV 文件头长度无效或已损坏")
	}
	end := riffSize + 8
	if totalLen > end && (totalLen-end > 1 || b[end] != 0) {
		return wavInfo{}, errors.New("WAV 文件包含未声明的尾随数据")
	}

	var info wavInfo
	var bits, format, blockAlign uint16
	var byteRate uint32
	var gotFmt, gotData bool
	var dataLen uint64
	for off := uint64(12); off < end; {
		if end-off < 8 {
			return wavInfo{}, errors.New("WAV 文件已损坏")
		}
		id := string(b[off : off+4])
		size := uint64(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		body := off + 8
		if size > end-body {
			return wavInfo{}, errors.New("WAV 文件已损坏")
		}
		switch id {
		case "fmt ":
			if gotFmt {
				return wavInfo{}, errors.New("WAV 包含重复的格式块")
			}
			if size < 16 {
				return wavInfo{}, errors.New("WAV 格式块无效")
			}
			format = binary.LittleEndian.Uint16(b[body : body+2])
			info.channels = int(binary.LittleEndian.Uint16(b[body+2 : body+4]))
			info.sampleRate = int(binary.LittleEndian.Uint32(b[body+4 : body+8]))
			byteRate = binary.LittleEndian.Uint32(b[body+8 : body+12])
			blockAlign = binary.LittleEndian.Uint16(b[body+12 : body+14])
			bits = binary.LittleEndian.Uint16(b[body+14 : body+16])
			gotFmt = true
		case "data":
			if gotData {
				return wavInfo{}, errors.New("WAV 包含重复的数据块")
			}
			dataLen = size
			gotData = true
		}
		off = body + size
		if size%2 != 0 && off < end {
			off++
		}
	}
	if !gotFmt || format != 1 || bits != 16 {
		return wavInfo{}, errors.New("仅支持 16 位 PCM WAV（网页上传会自动转换）")
	}
	if info.channels < 1 || info.channels > 2 || info.sampleRate < 16000 || info.sampleRate > 48000 || !gotData || dataLen == 0 {
		return wavInfo{}, errors.New("WAV 需为单声道或双声道、采样率 16k～48kHz")
	}
	expectedAlign := uint16(info.channels * 2)
	expectedByteRate := uint32(info.sampleRate * int(expectedAlign))
	if blockAlign != expectedAlign || byteRate != expectedByteRate {
		return wavInfo{}, errors.New("WAV 格式块对齐参数或字节率不合法")
	}
	if dataLen%uint64(expectedAlign) != 0 {
		return wavInfo{}, errors.New("WAV 音频数据未按采样帧对齐")
	}
	info.duration = float64(dataLen) / float64(info.sampleRate*info.channels*2)
	return info, nil
}

func normalizeVoiceName(raw string) (name, key string, err error) {
	name = strings.TrimSpace(raw)
	if !voiceNameRe.MatchString(name) {
		return "", "", errors.New("音色名只能包含中英文、数字、下划线或短横线，最长 40 个字符")
	}
	key = strings.ToLower(name)
	if slices.Contains(reservedVoices, key) || kokoroLikeRe.MatchString(key) {
		return "", "", errors.New("该名称与模型内置音色重名，请换一个")
	}
	return name, key, nil
}

func (s *Service) ListVoices(ctx context.Context) ([]VoiceProfile, error) {
	rows, err := s.store.Reader().QueryContext(ctx, `SELECT id, name, kind, train_model, ref_text, sample_rate, duration_sec, size_bytes, note, created_at, updated_at
		FROM voice_profiles ORDER BY created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []VoiceProfile{}
	for rows.Next() {
		var v VoiceProfile
		if err := rows.Scan(&v.ID, &v.Name, &v.Kind, &v.TrainModel, &v.RefText, &v.SampleRate, &v.DurationSec, &v.SizeBytes, &v.Note, &v.CreatedAt, &v.UpdatedAt); err != nil {
			return nil, err
		}
		out = append(out, v)
	}
	return out, rows.Err()
}

func (s *Service) CreateVoice(ctx context.Context, in VoiceCreateInput) (VoiceProfile, error) {
	name, key, err := normalizeVoiceName(in.Name)
	if err != nil {
		return VoiceProfile{}, fmt.Errorf("%w: %s", ErrInvalidRequest, err.Error())
	}
	b64 := strings.TrimSpace(in.AudioB64)
	if b64 == "" || len(b64) > voiceMaxAudioB64Bytes {
		return VoiceProfile{}, fmt.Errorf("%w: 录音数据为空或超出上限", ErrInvalidRequest)
	}
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		return VoiceProfile{}, fmt.Errorf("%w: 录音数据不是有效的 base64", ErrInvalidRequest)
	}
	if len(raw) > voiceMaxBytes {
		return VoiceProfile{}, fmt.Errorf("%w: 录音过大（上限 3 MB）", ErrInvalidRequest)
	}
	info, err := parseWAV(raw)
	if err != nil {
		return VoiceProfile{}, fmt.Errorf("%w: %s", ErrInvalidRequest, err.Error())
	}
	if info.duration < voiceMinSeconds || info.duration > voiceMaxSeconds+0.5 {
		return VoiceProfile{}, fmt.Errorf("%w: 录音时长需在 %.0f～%.0f 秒之间，当前 %.1f 秒", ErrInvalidRequest, voiceMinSeconds, voiceMaxSeconds, info.duration)
	}
	refText := strings.TrimSpace(in.RefText)
	if len([]rune(refText)) > voiceMaxRefText {
		return VoiceProfile{}, fmt.Errorf("%w: 录音文字过长", ErrInvalidRequest)
	}
	note := strings.TrimSpace(in.Note)
	if len([]rune(note)) > voiceMaxNoteRunes {
		return VoiceProfile{}, fmt.Errorf("%w: 音色备注长度不能超过 %d 字符", ErrInvalidRequest, voiceMaxNoteRunes)
	}
	now := core.UTCNowISO()
	v := VoiceProfile{ID: NewVoiceID(), Name: name, Kind: "clone", RefText: refText,
		SampleRate: info.sampleRate, DurationSec: float64(int(info.duration*10+0.5)) / 10, SizeBytes: len(raw), Note: note,
		CreatedAt: now, UpdatedAt: now}
	err = db.RunWithRetry(ctx, 3, func() error {
		_, e := s.store.SQL.ExecContext(ctx, `INSERT INTO voice_profiles (id, name, name_key, kind, ref_text, ref_audio, sample_rate, duration_sec, size_bytes, note, created_at, updated_at)
			VALUES (?, ?, ?, 'clone', ?, ?, ?, ?, ?, ?, ?, ?)`, v.ID, v.Name, key, v.RefText, raw, v.SampleRate, v.DurationSec, v.SizeBytes, v.Note, now, now)
		return e
	})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return VoiceProfile{}, fmt.Errorf("%w: 已存在同名音色「%s」", ErrInvalidRequest, name)
		}
		return VoiceProfile{}, err
	}
	s.voiceCache.drop()
	return v, nil
}

func (s *Service) DeleteVoice(ctx context.Context, id string) error {
	var res sql.Result
	err := db.RunWithRetry(ctx, 3, func() error {
		var e error
		res, e = s.store.SQL.ExecContext(ctx, `DELETE FROM voice_profiles WHERE id = ?`, strings.TrimSpace(id))
		return e
	})
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrVoiceNotFound
	}
	if dir := s.VoiceLoraDir(strings.TrimSpace(id)); dir != "" {
		_ = os.RemoveAll(dir)
	}
	s.voiceCache.drop()
	return nil
}

// VoiceAudio 返回参考录音（供网页试听）。
func (s *Service) VoiceAudio(ctx context.Context, id string) ([]byte, error) {
	var raw []byte
	err := s.store.Reader().QueryRowContext(ctx, `SELECT ref_audio FROM voice_profiles WHERE id = ?`, strings.TrimSpace(id)).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && len(raw) == 0) {
		return nil, ErrVoiceNotFound
	}
	return raw, err
}

type resolvedVoice struct {
	id, name, kind, refText, trainModel string
	audio                               []byte
}

// LoraPusher 把训练音色的 LoRA 文件推送到指定节点的 /tmp/nexus_voice_loras/<id>/ 下。
type LoraPusher func(ctx context.Context, nodeID, voiceID, localDir string) error

// WithVoiceLoras 配置训练音色的本地存放目录与按需推送到节点的方法。
func WithVoiceLoras(dir string, push LoraPusher) Option {
	return func(s *Service) {
		s.voiceLoraDir = dir
		s.loraPusher = push
	}
}

// VoiceLoraDir 返回训练音色的本地目录（未配置时为空）。
func (s *Service) VoiceLoraDir(voiceID string) string {
	if s.voiceLoraDir == "" || !voiceIDRe.MatchString(voiceID) {
		return ""
	}
	return filepath.Join(s.voiceLoraDir, voiceID)
}

// NewVoiceID 生成音色编号（voice- + 12 位十六进制）。
func NewVoiceID() string { return "voice-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:12] }

// ValidateVoiceName 校验音色名是否可用（格式、保留名与重名）。
func (s *Service) ValidateVoiceName(ctx context.Context, raw string) (string, error) {
	name, key, err := normalizeVoiceName(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %s", ErrInvalidRequest, err.Error())
	}
	var n int
	if err := s.store.Reader().QueryRowContext(ctx, `SELECT COUNT(*) FROM voice_profiles WHERE name_key = ?`, key).Scan(&n); err != nil {
		return "", err
	}
	if n > 0 {
		return "", fmt.Errorf("%w: 已存在同名音色「%s」", ErrInvalidRequest, name)
	}
	return name, nil
}

// RegisterTrainedVoice 登记训练得到的专属音色（LoRA 文件须已放在 VoiceLoraDir(id) 下）；sample 为训练后试听录音。
func (s *Service) RegisterTrainedVoice(ctx context.Context, id, rawName, note, trainModel string, sample []byte) (VoiceProfile, error) {
	switch trainModel {
	case "voxcpm2", "omnivoice", "qwen3tts":
	default:
		return VoiceProfile{}, fmt.Errorf("%w: 未知的训练模型", ErrInvalidRequest)
	}
	name, key, err := normalizeVoiceName(rawName)
	if err != nil {
		return VoiceProfile{}, fmt.Errorf("%w: %s", ErrInvalidRequest, err.Error())
	}
	if !voiceIDRe.MatchString(id) {
		return VoiceProfile{}, fmt.Errorf("%w: 音色编号无效", ErrInvalidRequest)
	}
	cleanNote := strings.TrimSpace(note)
	if len([]rune(cleanNote)) > voiceMaxNoteRunes {
		return VoiceProfile{}, fmt.Errorf("%w: 音色备注长度不能超过 %d 字符", ErrInvalidRequest, voiceMaxNoteRunes)
	}
	if len(sample) > trainedVoiceSampleMaxBytes {
		return VoiceProfile{}, fmt.Errorf("%w: 试听录音过大（上限 8 MB）", ErrInvalidRequest)
	}
	var rate int
	var dur float64
	if info, perr := parseWAV(sample); perr == nil {
		rate, dur = info.sampleRate, float64(int(info.duration*10+0.5))/10
	} else {
		sample = nil
	}
	now := core.UTCNowISO()
	v := VoiceProfile{ID: id, Name: name, Kind: "lora", TrainModel: trainModel, SampleRate: rate, DurationSec: dur, SizeBytes: len(sample), Note: cleanNote, CreatedAt: now, UpdatedAt: now}
	err = db.RunWithRetry(ctx, 3, func() error {
		_, e := s.store.SQL.ExecContext(ctx, `INSERT INTO voice_profiles (id, name, name_key, kind, train_model, ref_text, ref_audio, sample_rate, duration_sec, size_bytes, note, created_at, updated_at)
		VALUES (?, ?, ?, 'lora', ?, '', ?, ?, ?, ?, ?, ?, ?)`, id, name, key, trainModel, sample, rate, dur, len(sample), cleanNote, now, now)
		return e
	})
	if err != nil {
		if strings.Contains(strings.ToLower(err.Error()), "unique") {
			return VoiceProfile{}, fmt.Errorf("%w: 已存在同名音色「%s」", ErrInvalidRequest, name)
		}
		return VoiceProfile{}, err
	}
	s.voiceCache.drop()
	return v, nil
}

// 只缓存不可变的参考录音。音色增删可能来自另一个控制面，名称和编号的对应关系每次都须确认。
type voiceCache struct {
	mu      sync.Mutex
	entries map[string]voiceCacheEntry
}

type voiceCacheEntry struct {
	id      string
	audio   []byte
	expires time.Time
}

func (c *voiceCache) drop() {
	c.mu.Lock()
	c.entries = nil
	c.mu.Unlock()
}

func (c *voiceCache) get(key string) voiceCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if e, ok := c.entries[key]; ok {
		if time.Now().Before(e.expires) {
			return e
		}
		delete(c.entries, key)
	}
	return voiceCacheEntry{}
}

func (c *voiceCache) put(key string, v *resolvedVoice) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if v == nil || len(v.audio) == 0 {
		delete(c.entries, key)
		return
	}
	now := time.Now()
	if c.entries == nil {
		c.entries = make(map[string]voiceCacheEntry, voiceCacheMaxEntries)
	}
	if _, exists := c.entries[key]; !exists && len(c.entries) >= voiceCacheMaxEntries {
		// 优先回收已过期条目；若仍满则仅逐出最早过期单条，防止满额时全量清空引发读库雪崩。
		var oldestKey string
		var oldestExp time.Time
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
				continue
			}
			if oldestKey == "" || e.expires.Before(oldestExp) {
				oldestKey = k
				oldestExp = e.expires
			}
		}
		if len(c.entries) >= voiceCacheMaxEntries && oldestKey != "" {
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = voiceCacheEntry{id: v.id, audio: v.audio, expires: now.Add(time.Minute)}
}

// lookupVoice 按音色名（不区分大小写）查找克隆或训练音色；不存在返回 nil。
func (s *Service) lookupVoice(ctx context.Context, name string) (*resolvedVoice, error) {
	_, key, err := normalizeVoiceName(name)
	if err != nil {
		return nil, nil // 内置音色和自由描述不可能是已登记的自定义音色。
	}
	cached := s.voiceCache.get(key)
	var v resolvedVoice
	// 同一条查询内核对编号并按需返回录音，避免重建同名音色时混用新旧数据。
	// 训练音色只向模型传 lora_id，合成时不需要读取它的试听文件。
	err = s.store.Reader().QueryRowContext(ctx, `SELECT id, name, kind, ref_text, train_model,
		CASE WHEN id <> ? AND kind <> 'lora' THEN ref_audio END
		FROM voice_profiles WHERE name_key = ?`, cached.id, key).Scan(
		&v.id, &v.name, &v.kind, &v.refText, &v.trainModel, &v.audio)
	if errors.Is(err, sql.ErrNoRows) {
		if cached.id != "" {
			s.voiceCache.put(key, nil)
		}
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if v.id == cached.id {
		v.audio = cached.audio
	} else {
		s.voiceCache.put(key, &v)
	}
	if v.kind != "lora" && len(v.audio) == 0 {
		return nil, nil
	}
	return &v, nil
}
