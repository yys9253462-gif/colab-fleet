package recipes

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS55M2106HubASRTagFallbackRespectsExplicitPipelineTag 验证 M21-06：
// isHubASRModel 仅在 pipeline_tag 为空时才以 tags 中的 automatic-speech-recognition 与仓库名兜底；
// 明确标注 text-generation 或 text-to-speech 的模型即使附带 automatic-speech-recognition 辅标签，
// 也不得被误判为语音转写（whisper_asr）。
func TestS55M2106HubASRTagFallbackRespectsExplicitPipelineTag(t *testing.T) {
	t.Run("明确主任务pipeline_tag阻断tags附带automatic-speech-recognition误判", func(t *testing.T) {
		if isHubASRModel("org/Omni-Chat-7B", "text-generation", []string{"text-generation", "automatic-speech-recognition"}) {
			t.Errorf("pipeline_tag=text-generation 时不应被辅标签判为 ASR")
		}
		if got := inferHubCategory("org/Omni-Chat-7B", "text-generation", []string{"text-generation", "automatic-speech-recognition"}, ""); got != "llm" {
			t.Errorf("多模态对话模型附带 ASR 辅标签时分类期望 llm，实际 %q", got)
		}
		if isHubASRModel("org/Duplex-TTS-2B", "text-to-speech", []string{"text-to-speech", "automatic-speech-recognition"}) {
			t.Errorf("pipeline_tag=text-to-speech 时不应被辅标签判为 ASR")
		}
		// 对照：空 pipeline_tag 时仍按 tags 与仓库名兜底识别 ASR
		if !isHubASRModel("org/custom-asr", "", []string{"automatic-speech-recognition"}) {
			t.Errorf("pipeline_tag 为空且 tags 含 automatic-speech-recognition 时应识别为 ASR")
		}
		if !isHubASRModel("openai/whisper-small", "", nil) {
			t.Errorf("pipeline_tag 为空且仓库名含 whisper 时应识别为 ASR")
		}
	})

	t.Run("社区端到端导入多模态对话与双工TTS均生成正确工作流", func(t *testing.T) {
		svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/org/Omni-Chat-7B"):
				_, _ = w.Write([]byte(`{"id":"org/Omni-Chat-7B","pipeline_tag":"text-generation","tags":["text-generation","automatic-speech-recognition","license:apache-2.0"]}`))
			case strings.HasSuffix(r.URL.Path, "/org/Duplex-TTS-2B"):
				_, _ = w.Write([]byte(`{"id":"org/Duplex-TTS-2B","pipeline_tag":"text-to-speech","tags":["text-to-speech","automatic-speech-recognition","license:apache-2.0"]}`))
			default:
				_, _ = w.Write([]byte(`{"id":"org/Fallback-ASR","pipeline_tag":"","tags":["automatic-speech-recognition","license:mit"]}`))
			}
		}))
		defer srv.Close()
		svc.hubBaseURL = srv.URL
		svc.hubMirrorURL = srv.URL
		svc.hubClient = srv.Client()

		chatRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "org/Omni-Chat-7B"}, "admin")
		if err != nil {
			t.Fatalf("导入多模态对话模型失败: %v", err)
		}
		if chatRec.Category != "llm" || toString(chatRec.WorkflowJSON["engine"]) != "vllm" {
			t.Errorf("主任务 text-generation 期望 category=llm, engine=vllm，实际 category=%q engine=%q", chatRec.Category, toString(chatRec.WorkflowJSON["engine"]))
		}

		ttsRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "org/Duplex-TTS-2B"}, "admin")
		if err != nil {
			t.Fatalf("导入双工语音合成模型失败: %v", err)
		}
		if ttsRec.Category != "audio" || toString(ttsRec.WorkflowJSON["engine"]) != "tts-server" {
			t.Errorf("主任务 text-to-speech 期望 category=audio, engine=tts-server，实际 category=%q engine=%q", ttsRec.Category, toString(ttsRec.WorkflowJSON["engine"]))
		}
		if proto, _ := resolveProtocolAndScopes(ttsRec); proto != string(catalog.ProtocolAudioSpeech) {
			t.Errorf("主任务 text-to-speech 网关协议期望 audio-speech，实际 %q", proto)
		}

		asrRec, err := svc.ImportHubModel(t.Context(), HubImportRequest{RepoID: "org/Fallback-ASR"}, "admin")
		if err != nil {
			t.Fatalf("导入无 pipeline_tag 的 ASR 模型失败: %v", err)
		}
		if asrRec.Category != "audio" || toString(asrRec.WorkflowJSON["engine"]) != "transformers-audio" {
			t.Errorf("空 pipeline_tag 且含 ASR 标签期望 transformers-audio，实际 category=%q engine=%q", asrRec.Category, toString(asrRec.WorkflowJSON["engine"]))
		}
	})
}
