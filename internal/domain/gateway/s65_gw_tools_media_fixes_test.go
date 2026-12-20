package gateway

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS65_P1_044_TrailingNoiseAfterClosedToolNotSplit(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:       true,
		allowedNames:   map[string]struct{}{"trigger_job": {}, "create_order": {}},
		zeroParamTools: map[string]struct{}{"trigger_job": {}},
		toolSchemas: map[string]map[string]any{
			"trigger_job":  {"type": "object", "properties": map[string]any{}},
			"create_order": {"type": "object", "properties": map[string]any{"id": map[string]any{"type": "integer"}}},
		},
	}

	t.Run("零参工具闭合后收到DSML尾噪绝不拆出重复调用", func(t *testing.T) {
		names, args, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c1", "type": "function", "function": map[string]any{"name": "trigger_job", "arguments": "{}"}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c1", "function": map[string]any{"name": "trigger_job", "arguments": "</｜DSML｜invoke>"}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || names[0] != "trigger_job" || args[0] != "{}" || fr != "tool_calls" {
			t.Fatalf("零参尾噪被误放大或破坏：names=%v args=%v finish_reason=%q", names, args, fr)
		}
	})

	t.Run("有参工具闭合后收到闭合标签尾噪绝不拆槽也不污染JSON", func(t *testing.T) {
		names, args, _, _ := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c2", "type": "function", "function": map[string]any{"name": "create_order", "arguments": `{"id":42}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c2", "function": map[string]any{"name": "create_order", "arguments": "</tool_call>"}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if len(names) != 1 || args[0] != `{"id":42}` {
			t.Fatalf("有参尾噪被误拆槽或污染参数：names=%v args=%v", names, args)
		}
	})
}

func TestS65_P1_045_QwenXMLAnchorPreservesPrefixAndIgnoresProse(t *testing.T) {
	allowed := map[string]struct{}{"get_weather": {}}
	schemas := map[string]map[string]any{
		"get_weather": {"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}},
	}

	text := "下面按照 <tool_call> 格式说明先查北京天气：\n<tool_call>\n<function=get_weather>\n<parameter=city>北京</parameter>\n</function>\n</tool_call>"
	rem, calls := extractToolCallTagsFromText(text, allowed, schemas)
	if len(calls) != 1 || calls[0].name != "get_weather" {
		t.Fatalf("预期提取 1 条 get_weather 调用，实际 calls=%+v", calls)
	}
	if !strings.Contains(rem, "格式说明先查北京天气") {
		t.Fatalf("前置字面 <tool_call> 至内层 XML 调用间的正文被静默吞噬：rem=%q", rem)
	}

	// 教学示例前后夹杂自然语言时不得被误提取为真实工具调用
	prose := "<tool_call>示例代码说明：<function=get_weather><parameter=city>上海</parameter></function>以上为示例</tool_call>"
	remProse, callsProse := extractToolCallTagsFromText(prose, allowed, schemas)
	if len(callsProse) != 0 || remProse != prose {
		t.Fatalf("自然语言夹杂的 XML 示例不应被误提取：calls=%+v rem=%q", callsProse, remProse)
	}
}

func TestS65_P1_046_StreamRepeatedFunctionNamePrefixFragments(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:     true,
		allowedNames: map[string]struct{}{"tts_speak": {}, "get_get_status": {}},
		toolSchemas: map[string]map[string]any{
			"tts_speak":      {"type": "object", "properties": map[string]any{"text": map[string]any{"type": "string"}}},
			"get_get_status": {"type": "object", "properties": map[string]any{}},
		},
	}

	t.Run("OpenAI流式重复首分片t加t加s_speak完整还原", func(t *testing.T) {
		names, args, _, fr := collectOpenAINormalizerSlots(t, policy, []map[string]any{
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "id": "c1", "function": map[string]any{"name": "t", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "t", "arguments": ""}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
				map[string]any{"index": 0, "function": map[string]any{"name": "s_speak", "arguments": `{"text":"你好"}`}},
			}}}}},
			{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
		})
		if names[0] != "tts_speak" || args[0] != `{"text":"你好"}` || fr != "tool_calls" {
			t.Fatalf("重复首分片工具名丢失：names=%v args=%v finish_reason=%q", names, args, fr)
		}
	})

	t.Run("Anthropic流式重复首分片get_加get_加status完整还原", func(t *testing.T) {
		toolsJSON := `[{"name":"get_get_status","input_schema":{"type":"object","properties":{}}}]`
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"get_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"get_","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"status","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`,
		})
		if got.stopReason != "tool_use" || len(got.blocks) != 1 || got.blocks[0].name != "get_get_status" {
			t.Fatalf("Anthropic 重复首分片函数名丢失：stopReason=%q blocks=%+v", got.stopReason, got.blocks)
		}
	})
}

func TestS65_P1_048_A18_02_AnthropicClosedSlotNoZombieOrGhost(t *testing.T) {
	t.Run("路径一_零参工具夹杂换行后延迟参数不产僵尸槽也不误判max_tokens", func(t *testing.T) {
		toolsJSON := `[{"name":"get_time","input_schema":{"type":"object","properties":{}}}]`
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"call_1","function":{"name":"get_time","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"content":"\n"}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"arguments":"{}"}}]}}]}`,
			`{"choices":[{"delta":{"content":"随后正文输出"},"finish_reason":"length"}]}`,
		})
		if got.stopReason == "max_tokens" {
			t.Fatalf("零参工具遇换行与延迟空参误生僵尸槽导致 stop_reason 被篡改为 max_tokens：blocks=%+v", got.blocks)
		}
		toolCount := 0
		for _, b := range got.blocks {
			if b.kind == "tool_use" {
				toolCount++
			}
		}
		if toolCount != 1 {
			t.Fatalf("预期仅输出 1 个 get_time 工具块，实际 toolCount=%d blocks=%+v", toolCount, got.blocks)
		}
	})

	t.Run("路径二_切槽闭合后同槽无id空参尾帧与空白尾帧不生成幽灵块", func(t *testing.T) {
		toolsJSON := `[{"name":"read","input_schema":{"type":"object","properties":{"n":{"type":"integer"}}}}]`
		got := runAnthropicStreamFixture(t, toolsJSON, []string{
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read","arguments":"{\"n\":1}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":1,"id":"c2","function":{"name":"read","arguments":"{\"n\":2}"}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{"name":"read","arguments":""}}]}}]}`,
			`{"choices":[{"delta":{"tool_calls":[{"index":0,"id":"c1","function":{"name":"read","arguments":" "}}]},"finish_reason":"tool_calls"}]}`,
		})
		if len(got.blocks) != 2 {
			t.Fatalf("预期仅 2 个 read 工具块，切槽闭合后尾帧产生了幽灵块：blocks=%d (%+v)", len(got.blocks), got.blocks)
		}
	})
}

func TestS65_P2_039_FallbackExtractedToolCallsRespectMaxSlots(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:               true,
		allowFallbackTextParse: true,
		allowedNames:           map[string]struct{}{"ping": {}},
		zeroParamTools:         map[string]struct{}{"ping": {}},
		toolSchemas:            map[string]map[string]any{"ping": {"type": "object", "properties": map[string]any{}}},
	}
	norm := newOpenAIStreamToolNormalizer(policy)
	for i := 0; i < maxStreamToolSlots+20; i++ {
		chunk := map[string]any{
			"choices": []any{map[string]any{
				"index": 0,
				"delta": map[string]any{"content": `<tool_call>{"name":"ping","arguments":{}}</tool_call>`},
			}},
		}
		_, _, _ = norm.processChunk(chunk)
		if norm.streamError() != nil {
			break
		}
	}
	if norm.streamError() == nil {
		t.Fatalf("文本兜底提取超过 %d 个工具槽位后未触发超限错误", maxStreamToolSlots)
	}
}

func TestS65_P2_040_StreamUsageDoneFlushAndTotalDerivation(t *testing.T) {
	t.Run("早期小completion_tokens不得锁死尾帧total_tokens反推", func(t *testing.T) {
		tr := newStreamUsageTracker(-1)
		tr.observe(map[string]any{"prompt_tokens": 100, "completion_tokens": 1}, 1)
		tr.observe(map[string]any{"prompt_tokens": 100, "total_tokens": 250}, 5)
		p, c := tr.resolve(nil, 300)
		if p != 100 || c != 150 {
			t.Fatalf("预期反推 prompt=100, comp=150，实际 prompt=%d comp=%d", p, c)
		}
	})

	t.Run("DONE刷出暂存工具调用时帧号递增避免输出词元归零", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeLive)
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/event-stream")
			// 帧1：思考流内暂存 tool_call（本帧被抑制不发射）
			_, _ = fmt.Fprint(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"<tool_call>{\\\"name\\\":\\\"ping\\\",\\\"arguments\\\":{}}</tool_call>\"}}]}\n\n")
			// 帧2：携带占位 completion_tokens=0 的 usage 帧
			_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":50,\"completion_tokens\":0}}\n\n")
			// 帧3：[DONE] 触发 flushBeforeDone 输出暂存工具调用
			_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
		}))
		defer upstream.Close()
		seedR29NodeAndDep(t, svc, "node-done-usage", upstream.URL, "org/done-usage", "openai-chat", "live", "", "", false)

		body := `{"model":"org/done-usage","stream":true,"messages":[{"role":"user","content":"测一下"}],"tools":[{"type":"function","function":{"name":"ping","parameters":{"type":"object","properties":{}}}}]}`
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("预期 200，实际 %d body=%s", rec.Code, rec.Body.String())
		}
		svc.FlushRequestLogs(0)
		logs, err := svc.ListRequests(t.Context(), 10)
		if err != nil || len(logs) == 0 {
			t.Fatalf("查询请求日志失败：err=%v len=%d", err, len(logs))
		}
		if logs[0].CompletionTokens <= 0 {
			t.Fatalf("DONE 刷出暂存内容后输出词元不应归零：actual=%d", logs[0].CompletionTokens)
		}
	})
}

func TestS65_P2_041_LateUpstreamIDOnSameIndexDoesNotSplitSlot(t *testing.T) {
	policy := chatToolPolicy{
		hasTools:     true,
		allowedNames: map[string]struct{}{"get_weather": {}},
		toolSchemas:  map[string]map[string]any{"get_weather": {"type": "object", "properties": map[string]any{"city": map[string]any{"type": "string"}}}},
	}
	names, args, _, _ := collectOpenAINormalizerSlots(t, policy, []map[string]any{
		{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
			map[string]any{"index": 0, "function": map[string]any{"name": "get_weather", "arguments": `{"city":`}},
		}}}}},
		{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"tool_calls": []any{
			map[string]any{"index": 0, "id": "up_call_1", "function": map[string]any{"arguments": `"北京"}`}},
		}}}}},
		{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": "tool_calls"}}},
	})
	if len(names) != 1 || names[0] != "get_weather" || args[0] != `{"city":"北京"}` {
		t.Fatalf("首帧无 id、续帧迟到带上游 id 时参数被腰斩：names=%v args=%v", names, args)
	}
}

func TestS65_P2_042_046_AudioInstructionsTuningAndValidation(t *testing.T) {
	t.Run("A18-04_网关热调正确反序列化并注入instructions", func(t *testing.T) {
		var rt RuntimeTuning
		if err := json.Unmarshal([]byte(`{"instructions":"请用粤语自然播报","override_client":true}`), &rt); err != nil {
			t.Fatalf("反序列化失败: %v", err)
		}
		if isNeutralTuning(&rt) {
			t.Fatalf("仅配置 instructions 时不应判定为全中性态")
		}
		payload := map[string]any{"model": "FunAudioLLM/Fun-CosyVoice3-0.5B-2512", "input": "你好"}
		ApplyTuningToAudioPayload(payload, &rt)
		if payload["instructions"] != "请用粤语自然播报" {
			t.Fatalf("音频热调 instructions 未注入载荷：payload=%+v", payload)
		}
		// 对不支持指令的内置模型应通过 compatibleAudioTuning 自动剥离 instructions
		kokoroTarget := RouteTarget{ModelName: "hexgrad/Kokoro-82M", builtinAudio: true, Tuning: &rt}
		compat := compatibleAudioTuning(kokoroTarget)
		kokoroPayload := map[string]any{"model": "hexgrad/Kokoro-82M", "input": "你好"}
		ApplyTuningToAudioPayload(kokoroPayload, compat)
		if _, hasInst := kokoroPayload["instructions"]; hasInst {
			t.Fatalf("不支持 instructions 的内置模型应清理不兼容热调 instructions，实际=%+v", kokoroPayload)
		}
	})

	t.Run("A19-04_不支持指令的内置音频模型前置返回422", func(t *testing.T) {
		svc, _, router, _, apiKey := openPhase2GatewayEnv(t, core.ModeSimulation)
		seedR29NodeAndDep(t, svc, "node-kokoro", "http://127.0.0.1:1", "hexgrad/Kokoro-82M", "openai-audio", "simulation", "", "", true)
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"hexgrad/Kokoro-82M","input":"测试","instructions":"请用四川话温柔朗读"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("Kokoro-82M 不支持 instructions 必须前置返回 422，实际 %d body=%s", rec.Code, rec.Body.String())
		}
	})
}

func TestS65_P2_043_A18_05_ClientPriorityThinkingNoContradiction(t *testing.T) {
	payload := map[string]any{
		"model": "Qwen/Qwen3-32B",
		"chat_template_kwargs": map[string]any{
			"enable_thinking": false,
		},
	}
	ApplyTuningToChatPayload(payload, &RuntimeTuning{
		ThinkingMode:   "on",
		OverrideClient: false,
	})
	ctk := payload["chat_template_kwargs"].(map[string]any)
	if ctk["enable_thinking"] != false {
		t.Fatalf("客户端显式关思考被改写：ctk=%+v", ctk)
	}
	if _, injected := ctk["reasoning_effort"]; injected {
		t.Fatalf("客户端优先模式下强塞了自相矛盾的 reasoning_effort：ctk=%+v", ctk)
	}

	// 客户端仅传顶层 reasoning_effort 时同样不应被强塞相反开关
	payload2 := map[string]any{
		"model":            "Qwen/Qwen3-32B",
		"reasoning_effort": "low",
	}
	ApplyTuningToChatPayload(payload2, &RuntimeTuning{
		ThinkingMode:   "off",
		OverrideClient: false,
	})
	if _, hasCTK := payload2["chat_template_kwargs"]; hasCTK {
		t.Fatalf("客户端已传顶层 reasoning_effort 且客户端优先时不应强塞 chat_template_kwargs：%v", payload2)
	}
}

func TestS65_P2_045_A19_03_CleanExpandedImagePromptUnicodeSafe(t *testing.T) {
	// 1. 字节膨胀字符 U+023A (Ⱥ) 绝不能 panic 或切坏 UTF-8
	got1 := cleanExpandedImagePrompt("\u023A</think>")
	if got1 != "" {
		t.Fatalf("期望空串，实际 %q", got1)
	}
	got2 := cleanExpandedImagePrompt("\u023A</think>伊斯坦布尔夜景")
	if got2 != "伊斯坦布尔夜景" || !utf8.ValidString(got2) {
		t.Fatalf("字节膨胀字符导致切偏或损坏 UTF-8：got=%q valid=%v", got2, utf8.ValidString(got2))
	}
	// 2. 字节收缩字符 İstanbul / 5500K 绝不残留标签片段
	got3 := cleanExpandedImagePrompt("用户想画İstanbul夜景</think>伊斯坦布尔夜景")
	if got3 != "伊斯坦布尔夜景" {
		t.Fatalf("İstanbul 触发偏移残留：got=%q", got3)
	}
	got4 := cleanExpandedImagePrompt("色温5500\u212A</THINK>暖光人像")
	if got4 != "暖光人像" {
		t.Fatalf("5500K 触发偏移残留：got=%q", got4)
	}
}

func TestS65_P2_047_A19_05_SanitizeUploadFilenameUTF8AndExt(t *testing.T) {
	raw := "a" + strings.Repeat("录", 90) + ".wav"
	got := sanitizeUploadFilename(raw)
	if len(got) > maxTranscriptionFilenameBytes {
		t.Fatalf("截断后长度超 255 字节：%d", len(got))
	}
	if !utf8.ValidString(got) {
		t.Fatalf("截断后破坏了多字节 UTF-8 编码：%q", got)
	}
	if !strings.HasSuffix(got, ".wav") {
		t.Fatalf("截断后丢失了原始文件扩展名 .wav：%q", got)
	}
}

func TestS65_P1_073_T02_RegisterTrainedVoiceAcceptsUpTo8MiBSample(t *testing.T) {
	svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeLive)
	// 构造 38 秒 48kHz 单声道 16-bit PCM WAV（约 3.48 MiB，位于 3 MiB ~ 8 MiB 区间）
	pcmLen := 38 * 48000 * 2
	wav := make([]byte, 44+pcmLen)
	copy(wav[0:4], "RIFF")
	binary.LittleEndian.PutUint32(wav[4:8], uint32(36+pcmLen))
	copy(wav[8:12], "WAVE")
	copy(wav[12:16], "fmt ")
	binary.LittleEndian.PutUint32(wav[16:20], 16)
	binary.LittleEndian.PutUint16(wav[20:22], 1)
	binary.LittleEndian.PutUint16(wav[22:24], 1)
	binary.LittleEndian.PutUint32(wav[24:28], 48000)
	binary.LittleEndian.PutUint32(wav[28:32], 48000*2)
	binary.LittleEndian.PutUint16(wav[32:34], 2)
	binary.LittleEndian.PutUint16(wav[34:36], 16)
	copy(wav[36:40], "data")
	binary.LittleEndian.PutUint32(wav[40:44], uint32(pcmLen))

	vp, err := svc.RegisterTrainedVoice(t.Context(), NewVoiceID(), "长试听训练音色", "3.5MiB试听", "voxcpm2", wav)
	if err != nil {
		t.Fatalf("3~8 MiB 训练试听登记失败（T-02 未修）：%v", err)
	}
	if vp.SizeBytes != len(wav) || vp.SampleRate != 48000 {
		t.Fatalf("登记结果元信息异常：%+v", vp)
	}
}

func TestS65_SE_OPS_12_SimulationWAVPassesCloneVoiceValidation(t *testing.T) {
	svc, _, _, _, _ := openPhase2GatewayEnv(t, core.ModeSimulation)
	wav := simulationAudio
	info, err := parseWAV(wav)
	if err != nil {
		t.Fatalf("simulation.wav 未通过本站 parseWAV 校验：%v", err)
	}
	if info.sampleRate < 16000 || info.duration < voiceMinSeconds {
		t.Fatalf("simulation.wav 规格不足以自举克隆音色：sampleRate=%d duration=%.2fs（需 >=16000Hz 且 >=%.1fs）", info.sampleRate, info.duration, voiceMinSeconds)
	}
	if _, err := svc.CreateVoice(t.Context(), VoiceCreateInput{
		Name:     "演练自举音色",
		AudioB64: base64.StdEncoding.EncodeToString(wav),
	}); err != nil {
		t.Fatalf("simulation.wav 无法通过 CreateVoice 克隆音色自举校验：%v", err)
	}
}
