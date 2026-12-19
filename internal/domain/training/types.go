// 包 training 负责「模型训练」页：上传录音、在用户的显卡上整理与训练 VoxCPM2 专属音色（LoRA），
// 并按用户选择把结果保存到服务器（登记为可调用的音色）和/或该账号的谷歌云盘。
package training

import (
	"context"
	"errors"
	"io"
	"time"
)

var (
	ErrInvalid  = errors.New("请求参数无效")
	ErrNotFound = errors.New("训练任务不存在")
	ErrConflict = errors.New("任务当前状态不允许该操作")
)

// 任务状态。
const (
	StatusPreparing = "preparing" // 上传录音到显卡、切句并识别文字
	StatusReview    = "review"    // 等用户检查修改文字
	StatusTraining  = "training"
	StatusSaving    = "saving"
	StatusDone      = "done"
	StatusFailed    = "failed"
	StatusCancelled = "cancelled"
)

// Segment 切好的一句录音及其文字。
type Segment struct {
	Idx     int     `json:"idx"`
	Start   float64 `json:"start"`
	End     float64 `json:"end"`
	Text    string  `json:"text"`
	Enabled bool    `json:"enabled"`
}

// Job 训练任务。
type Job struct {
	ID            string    `json:"id"`
	Kind          string    `json:"kind"`
	Model         string    `json:"model" doc:"训练模型：voxcpm2 / omnivoice / qwen3tts"`
	Language      string    `json:"language"`
	Name          string    `json:"name" doc:"训练出的音色名"`
	NodeID        string    `json:"node_id"`
	NodeName      string    `json:"node_name"`
	Status        string    `json:"status"`
	Message       string    `json:"message"`
	SourceSeconds float64   `json:"source_seconds"`
	Segments      []Segment `json:"segments,omitempty"`
	SegmentCount  int       `json:"segment_count"`
	Steps         int       `json:"steps" doc:"训练步数（Qwen3-TTS 为训练轮数）"`
	SaveServer    bool      `json:"save_server"`
	SaveDrive     bool      `json:"save_drive"`
	DriveDataset  bool      `json:"drive_dataset"`
	ProgressStep  int       `json:"progress_step"`
	ProgressTotal int       `json:"progress_total"`
	Loss          float64   `json:"loss"`
	Error         string    `json:"error"`
	VoiceID       string    `json:"voice_id"`
	DrivePath     string    `json:"drive_path"`
	LoraBytes     int64     `json:"lora_bytes"`
	HasSample     bool      `json:"has_sample"`
	StartedAt     string    `json:"started_at"`
	FinishedAt    string    `json:"finished_at"`
	CreatedAt     string    `json:"created_at"`
	UpdatedAt     string    `json:"updated_at"`

	lease           ownerLease
	samplePublished *bool // nil 表示旧版归档没有记录试听发布结果。
}

// CreateInput 新建训练任务：录音须为 16 位 PCM WAV（网页会自动转成 16kHz 单声道）。
type CreateInput struct {
	Name     string `json:"name" minLength:"1" maxLength:"40" doc:"训练出的音色名"`
	Model    string `json:"model,omitempty" enum:"voxcpm2,omnivoice,qwen3tts" doc:"训练哪个模型，默认 voxcpm2"`
	NodeID   string `json:"node_id" minLength:"1" maxLength:"80" doc:"在哪张卡上训练（需已部署所选模型）"`
	AudioB64 string `json:"audio_b64" minLength:"1" maxLength:"62000000" doc:"录音 WAV 的 base64，1～15 分钟"`
	Language string `json:"language,omitempty" enum:"auto,zh,en,yue,ja,ko" doc:"录音语言，默认自动识别"`
}

// SegmentEdit 用户对某一句的修改。
type SegmentEdit struct {
	Idx     int    `json:"idx" minimum:"0"`
	Text    string `json:"text" maxLength:"300"`
	Enabled bool   `json:"enabled"`
}

// StartInput 开始训练。
type StartInput struct {
	Segments     []SegmentEdit `json:"segments,omitempty" maxItems:"2000" doc:"修改过的句子；未列出的句子保持原样"`
	Steps        int           `json:"steps,omitempty" minimum:"1" maximum:"8000" doc:"训练步数（Qwen3-TTS 为训练轮数），不填用该模型的推荐值"`
	SaveServer   bool          `json:"save_server,omitempty" doc:"保存到服务器并登记为可调用的音色"`
	SaveDrive    bool          `json:"save_drive,omitempty" doc:"同时保存到该账号的谷歌云盘（需先完成云盘授权）"`
	DriveDataset bool          `json:"drive_dataset,omitempty" doc:"把切好的录音与文字也存到云盘"`
}

// DriveStatus 谷歌云盘挂载状态。
type DriveStatus struct {
	Mounted bool   `json:"mounted"`
	AuthURL string `json:"auth_url,omitempty" doc:"需要在浏览器打开并同意授权的谷歌链接"`
	Pending bool   `json:"pending" doc:"正在等待用户完成授权"`
	Message string `json:"message"`
}

// NodeOps 在显卡节点上执行命令与传输文件（由 app 层基于 Colab 隧道或自有 SSH 实现）。
type NodeOps interface {
	ExecNodeCommand(ctx context.Context, nodeID, command string, timeout time.Duration) (string, string, int, error)
	UploadToNode(ctx context.Context, nodeID, remotePath string, r io.Reader) error
	DownloadFromNode(ctx context.Context, nodeID, remotePath string, w io.Writer) error
}

// DriveMounter 在节点上挂载对应账号的谷歌云盘（官方 colab drivemount，需要用户在浏览器授权一次）。
type DriveMounter interface {
	BeginDriveMount(ctx context.Context, nodeID string) (authURL string, err error)
	FinishDriveMount(ctx context.Context, nodeID string) error
}

// VoiceRegistry 音色库（gateway.Service 实现）。
type VoiceRegistry interface {
	ValidateVoiceName(ctx context.Context, name string) (string, error)
	RegisterTrainedVoice(ctx context.Context, id, name, note, model string, sample []byte) (VoiceProfileRef, error)
	VoiceLoraDir(voiceID string) string
}

// VoiceProfileRef 登记成功的音色。
type VoiceProfileRef struct{ ID, Name string }

// ModelSpec 各训练模型的固定参数。
type ModelSpec struct {
	ID, Label, Env, DeployLike, WeightFile, ConfigFile string
	DeployLikes                                        []string
	RepoDir                                            string
	DefaultSteps, MinSteps, MaxSteps                   int
}

// Models 支持训练的模型（均为官方训练方案）。
var Models = map[string]ModelSpec{
	"voxcpm2": {
		ID: "voxcpm2", Label: "VoxCPM2", Env: "voxcpm",
		DeployLike: "%voxcpm2%", DeployLikes: []string{"%voxcpm2%"}, RepoDir: "_voxcpm_src",
		WeightFile: "lora_weights.safetensors", ConfigFile: "lora_config.json",
		DefaultSteps: 1000, MinSteps: 100, MaxSteps: 4000,
	},
	"omnivoice": {
		ID: "omnivoice", Label: "OmniVoice", Env: "omnivoice",
		DeployLike: "%omnivoice%", DeployLikes: []string{"%omnivoice%"}, RepoDir: "_omnivoice_src",
		WeightFile: "adapter_model.safetensors", ConfigFile: "adapter_config.json",
		DefaultSteps: 2000, MinSteps: 200, MaxSteps: 8000,
	},
	"qwen3tts": {
		ID: "qwen3tts", Label: "Qwen3-TTS", Env: "qwen-tts",
		// 仅匹配支持 LoRA/单说话人训练与试听的 CustomVoice / VoiceDesign 变体，严格排除 1.7B-Base。
		DeployLike:  "%qwen3-tts-12hz-1.7b-customvoice%",
		DeployLikes: []string{"%qwen3-tts-12hz-1.7b-customvoice%", "%qwen3-tts-12hz-1.7b-voicedesign%"},
		RepoDir:     "_qwen3tts_src",
		WeightFile:  "model.safetensors", ConfigFile: "config.json",
		DefaultSteps: 3, MinSteps: 1, MaxSteps: 10,
	},
}
