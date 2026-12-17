package recipes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS54S53P249HubImportASRBuildsManagedTranscriptionWorkflow 验证从社区一键导入
// automatic-speech-recognition（语音识别转写）模型时，根据 pipeline_tag 构建托管转写工作流
// （transformers-audio + audio-transcriptions），而非一律落入 tts-server 语音合成。
func TestS54S53P249HubImportASRBuildsManagedTranscriptionWorkflow(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/openai/whisper-medium"):
			_, _ = w.Write([]byte(`{"id":"openai/whisper-medium","pipeline_tag":"automatic-speech-recognition","tags":["whisper","automatic-speech-recognition","license:mit"]}`))
		case strings.HasSuffix(r.URL.Path, "/FunAudioLLM/SenseVoiceLarge"):
			_, _ = w.Write([]byte(`{"id":"FunAudioLLM/SenseVoiceLarge","pipeline_tag":"automatic-speech-recognition","tags":["funasr","license:mit"]}`))
		default:
			_, _ = w.Write([]byte(`{"id":"org/Demo-TTS","pipeline_tag":"text-to-speech","tags":["text-to-speech","license:apache-2.0"]}`))
		}
	}))
	defer srv.Close()
	svc.hubBaseURL = srv.URL
	svc.hubMirrorURL = srv.URL
	svc.hubClient = srv.Client()

	// 1. 导入 Whisper ASR 模型
	whisperRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "openai/whisper-medium"}, "admin")
	if err != nil {
		t.Fatalf("导入 Whisper 失败: %v", err)
	}
	if whisperRec.Category != "audio" {
		t.Errorf("Whisper 分类期望 audio，实际 %q", whisperRec.Category)
	}
	if eng := toString(whisperRec.WorkflowJSON["engine"]); eng != "transformers-audio" {
		t.Errorf("Whisper engine 期望 transformers-audio，实际 %q", eng)
	}
	if proto, _ := resolveProtocolAndScopes(whisperRec); proto != string(catalog.ProtocolAudioTranscriptions) {
		t.Errorf("Whisper 网关协议期望 audio-transcriptions，实际 %q", proto)
	}
	script, err := RenderDeployScript(whisperRec, mergeRecipeParams(whisperRec, nil), "https://huggingface.co")
	if err != nil {
		t.Fatalf("Whisper 渲染启动脚本失败: %v", err)
	}
	if !strings.Contains(script, "NEXUS_ASR=whisper") {
		t.Errorf("Whisper 启动脚本应走托管转写服务 NEXUS_ASR=whisper")
	}

	// 2. 导入 SenseVoice ASR 模型
	svRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "FunAudioLLM/SenseVoiceLarge"}, "admin")
	if err != nil {
		t.Fatalf("导入 SenseVoice 失败: %v", err)
	}
	if eng := toString(svRec.WorkflowJSON["engine"]); eng != "transformers-audio" {
		t.Errorf("SenseVoice engine 期望 transformers-audio，实际 %q", eng)
	}
	svScript, err := RenderDeployScript(svRec, mergeRecipeParams(svRec, nil), "https://huggingface.co")
	if err != nil {
		t.Fatalf("SenseVoice 渲染启动脚本失败: %v", err)
	}
	if !strings.Contains(svScript, "NEXUS_ASR=sensevoice") {
		t.Errorf("SenseVoice 启动脚本应走托管转写服务 NEXUS_ASR=sensevoice")
	}

	// 3. 对照：text-to-speech 仍应保持 tts-server 与 audio-speech 协议
	ttsRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "org/Demo-TTS"}, "admin")
	if err != nil {
		t.Fatalf("导入 TTS 失败: %v", err)
	}
	if eng := toString(ttsRec.WorkflowJSON["engine"]); eng != "tts-server" {
		t.Errorf("TTS engine 期望 tts-server，实际 %q", eng)
	}
	if proto, _ := resolveProtocolAndScopes(ttsRec); proto != string(catalog.ProtocolAudioSpeech) {
		t.Errorf("TTS 网关协议期望 audio-speech，实际 %q", proto)
	}
}

// TestS54REV3F04InferHubCategoryCoversASRTagAndRepoFallback 验证 REV3-F04：
// 省略 Category（自动推导）导入社区语音转写模型时，inferHubCategory 复用 isHubASRModel：
// 1) pipeline_tag 为空但 tags 含 automatic-speech-recognition 时，自动归类 audio 并生成托管转写工作流；
// 2) 元数据接口失败（500/超时）时，按仓库名 whisper/sensevoice/funasr 兜底归类 audio 并生成对应托管转写工作流；
// 3) 显式标注 text-generation 的文本模型（即使仓库名含 whisper）不被误判为 audio。
func TestS54REV3F04InferHubCategoryCoversASRTagAndRepoFallback(t *testing.T) {
	// 1. 直接核验 inferHubCategory 边界规则
	if got := inferHubCategory("org/custom-speech-2b", "", []string{"automatic-speech-recognition", "pytorch"}, ""); got != "audio" {
		t.Errorf("tags 含 automatic-speech-recognition 时应推导为 audio，实际 %q", got)
	}
	if got := inferHubCategory("openai/whisper-small", "", nil, ""); got != "audio" {
		t.Errorf("无元数据时 openai/whisper-small 应按仓库名兜底为 audio，实际 %q", got)
	}
	if got := inferHubCategory("FunAudioLLM/SenseVoiceSmall", "", nil, ""); got != "audio" {
		t.Errorf("无元数据时 FunAudioLLM/SenseVoiceSmall 应按仓库名兜底为 audio，实际 %q", got)
	}
	if got := inferHubCategory("org/funasr-paraformer", "", nil, ""); got != "audio" {
		t.Errorf("无元数据时 funasr 仓库应按仓库名兜底为 audio，实际 %q", got)
	}
	if got := inferHubCategory("org/whisper-chat-7b", "text-generation", []string{"text-generation"}, ""); got != "llm" {
		t.Errorf("显式 text-generation 模型不应被仓库名兜底误判为 audio，实际 %q", got)
	}
	if got := inferHubCategory("org/uncensored-whisper-chat", "text-generation", []string{"uncensored"}, ""); got != "uncensored" {
		t.Errorf("显式 text-generation 无审查模型应保持 uncensored，实际 %q", got)
	}

	// 2. 端到端验证 ImportHubModel 省略 Category 导入路径
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/org/custom-asr-tag-only"):
			// 模型卡缺失 pipeline_tag，但 tags 带有 automatic-speech-recognition
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"org/custom-asr-tag-only","pipeline_tag":"","tags":["automatic-speech-recognition","license:apache-2.0"]}`))
		case strings.HasSuffix(r.URL.Path, "/openai/whisper-small"), strings.HasSuffix(r.URL.Path, "/FunAudioLLM/SenseVoiceSmall"):
			// 模拟社区元数据接口 500 失败（fetchSingleHubModel 返回空 meta）
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"error":"upstream timeout"}`))
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"org/whisper-chat-7b","pipeline_tag":"text-generation","tags":["text-generation","license:mit"]}`))
		}
	}))
	defer srv.Close()
	svc.hubBaseURL = srv.URL
	svc.hubMirrorURL = srv.URL
	svc.hubClient = srv.Client()

	// 2a. 仅靠 tags 标注 automatic-speech-recognition，不传 Category
	tagRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "org/custom-asr-tag-only"}, "admin")
	if err != nil {
		t.Fatalf("导入仅标签 ASR 模型失败: %v", err)
	}
	if tagRec.Category != "audio" {
		t.Errorf("仅标签 ASR 分类期望 audio，实际 %q", tagRec.Category)
	}
	if eng := toString(tagRec.WorkflowJSON["engine"]); eng != "transformers-audio" {
		t.Errorf("仅标签 ASR engine 期望 transformers-audio，实际 %q", eng)
	}
	if proto, _ := resolveProtocolAndScopes(tagRec); proto != string(catalog.ProtocolAudioTranscriptions) {
		t.Errorf("仅标签 ASR 协议期望 audio-transcriptions，实际 %q", proto)
	}

	// 2b. 元数据接口失败时省略 Category 导入 Whisper
	whisperRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "openai/whisper-small"}, "admin")
	if err != nil {
		t.Fatalf("元数据失败时导入 Whisper 失败: %v", err)
	}
	if whisperRec.Category != "audio" {
		t.Errorf("元数据失败时 Whisper 分类期望 audio，实际 %q", whisperRec.Category)
	}
	if eng := toString(whisperRec.WorkflowJSON["engine"]); eng != "transformers-audio" {
		t.Errorf("元数据失败时 Whisper engine 期望 transformers-audio，实际 %q", eng)
	}
	if proto, _ := resolveProtocolAndScopes(whisperRec); proto != string(catalog.ProtocolAudioTranscriptions) {
		t.Errorf("元数据失败时 Whisper 协议期望 audio-transcriptions，实际 %q", proto)
	}
	wScript, err := RenderDeployScript(whisperRec, mergeRecipeParams(whisperRec, nil), "https://huggingface.co")
	if err != nil {
		t.Fatalf("渲染 Whisper 启动脚本失败: %v", err)
	}
	if !strings.Contains(wScript, "NEXUS_ASR=whisper") {
		t.Errorf("元数据失败时 Whisper 启动脚本应含 NEXUS_ASR=whisper")
	}

	// 2c. 元数据接口失败时省略 Category 导入 SenseVoice
	svRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "FunAudioLLM/SenseVoiceSmall"}, "admin")
	if err != nil {
		t.Fatalf("元数据失败时导入 SenseVoice 失败: %v", err)
	}
	if svRec.Category != "audio" {
		t.Errorf("元数据失败时 SenseVoice 分类期望 audio，实际 %q", svRec.Category)
	}
	if eng := toString(svRec.WorkflowJSON["engine"]); eng != "transformers-audio" {
		t.Errorf("元数据失败时 SenseVoice engine 期望 transformers-audio，实际 %q", eng)
	}
	svScript, err := RenderDeployScript(svRec, mergeRecipeParams(svRec, nil), "https://huggingface.co")
	if err != nil {
		t.Fatalf("渲染 SenseVoice 启动脚本失败: %v", err)
	}
	if !strings.Contains(svScript, "NEXUS_ASR=sensevoice") {
		t.Errorf("元数据失败时 SenseVoice 启动脚本应含 NEXUS_ASR=sensevoice")
	}

	// 2d. 对照：显式 text-generation 即使仓库名含 whisper，也必须保持 llm / vllm
	llmRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "org/whisper-chat-7b"}, "admin")
	if err != nil {
		t.Fatalf("导入显式文本对照模型失败: %v", err)
	}
	if llmRec.Category != "llm" {
		t.Errorf("显式文本对照模型分类期望 llm，实际 %q", llmRec.Category)
	}
	if eng := toString(llmRec.WorkflowJSON["engine"]); eng != "vllm" {
		t.Errorf("显式文本对照模型 engine 期望 vllm，实际 %q", eng)
	}
}
