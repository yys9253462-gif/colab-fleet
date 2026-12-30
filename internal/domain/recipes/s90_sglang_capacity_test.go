// 本文件验证全部 SGLang Omni 显存预留池引擎的识别与 L4 共卡启动期防双 OOM 护栏。
package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS90AllSGLangOmniEnginesReservePoolAndPreventCoresidentOOM(t *testing.T) {
	// 1. 全部 *_sglang_omni 引擎与全部 SGLang 显存池模型均须纳入 isPoolReservingEngine
	positiveCases := []struct {
		name     string
		rec      RecipeOut
		params   map[string]any
		wantFrac float64
	}{
		{
			name:     "drama3_sglang_omni",
			rec:      RecipeOut{ID: "model-drama-3-int4", Category: "audio", ModelRepo: "fishaudio/drama-3-int4", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "drama3_sglang_omni"}},
			wantFrac: Drama3PoolFraction,
		},
		{
			name:     "voxcpm2_sglang_omni",
			rec:      RecipeOut{ID: "model-voxcpm2-l4", Category: "audio", ModelRepo: "openbmb/VoxCPM2", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "voxcpm2_sglang_omni", "audio_backend": "sglang-omni"}},
			wantFrac: 0.45,
		},
		{
			name:     "qwen3_tts_sglang_omni",
			rec:      RecipeOut{ID: "model-qwen3-tts-l4", Category: "audio", ModelRepo: "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "qwen3_tts_sglang_omni", "audio_backend": "sglang-omni"}},
			wantFrac: 0.35,
		},
		{
			name:     "qwen3_tts_06b_sglang_omni",
			rec:      RecipeOut{ID: "model-qwen3-tts-06b-l4", Category: "audio", ModelRepo: "Qwen/Qwen3-TTS-12Hz-0.6B-Base", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "qwen3_tts_06b_sglang_omni", "audio_backend": "sglang-omni"}},
			wantFrac: 0.25,
		},
		{
			name:     "cosyvoice3_sglang_omni",
			rec:      RecipeOut{ID: "model-cosyvoice3-l4", Category: "audio", ModelRepo: "FunAudioLLM/Fun-CosyVoice3-0.5B-2512", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "cosyvoice3_sglang_omni", "audio_backend": "sglang-omni"}},
			wantFrac: 0.35,
		},
		{
			name:     "zonos3_mini",
			rec:      RecipeOut{ID: "model-zonos3-mini", Category: "audio", ModelRepo: "Zyphra/ZONOS3-Mini", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "zonos3_mini", "audio_backend": "sglang-omni"}},
			wantFrac: 0.65,
		},
		{
			name:     "ming3_tts",
			rec:      RecipeOut{ID: "model-ming-30-tts", Category: "audio", ModelRepo: "inclusionAI/Ming-3.0-tts-0.5B", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "ming3_tts", "audio_backend": "sglang-omni"}},
			wantFrac: 0.35,
		},
		{
			name:     "fish_s2_pro",
			rec:      RecipeOut{ID: "model-fish-s2-pro", Category: "audio", ModelRepo: "fishaudio/s2-pro", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "fish_s2_pro", "audio_backend": "sglang-omni"}},
			wantFrac: 0.55,
		},
		{
			name:     "dots_tts_sglang_omni",
			rec:      RecipeOut{ID: "model-dots-tts-mf", Category: "audio", ModelRepo: "dots-studio/dots.tts-mf", WorkflowJSON: map[string]any{"engine": "tts-server", "pipeline_kind": "dots_tts_sglang_omni", "audio_backend": "sglang-omni"}},
			wantFrac: 0.30,
		},
		{
			name:     "fun_asr_nano_sglang_omni",
			rec:      RecipeOut{ID: "model-fun-asr-nano-sglang", Category: "audio", ModelRepo: "FunAudioLLM/Fun-ASR-Nano-2512-hf", WorkflowJSON: map[string]any{"engine": "transformers-audio", "pipeline_kind": "fun_asr_nano_sglang_omni", "audio_backend": "sglang-omni"}},
			wantFrac: 0.30,
		},
		{
			name:     "自定义*_sglang_omni引擎",
			rec:      RecipeOut{ID: "custom-sgl", Category: "audio", ModelRepo: "org/new-tts", WorkflowJSON: map[string]any{"engine": "tts_sglang_omni"}},
			wantFrac: 0.55,
		},
		{
			name:     "params覆写sglang-omni与显式池比例",
			rec:      RecipeOut{ID: "custom-override", Category: "audio", ModelRepo: "org/new-tts", WorkflowJSON: map[string]any{"engine": "tts-server"}},
			params:   map[string]any{"audio_backend": "sglang-omni", "mem_fraction_static": 0.42},
			wantFrac: 0.42,
		},
	}

	const l4Usable = 22.49
	for _, tc := range positiveCases {
		if !isPoolReservingEngine(tc.rec, tc.params) {
			t.Errorf("%s 必须被 isPoolReservingEngine 识别为显存池预留引擎", tc.name)
		}
		gotCap := estimatePoolReserveCapGB(tc.rec, tc.params, 2.0, l4Usable)
		wantCap := roundTo(l4Usable*tc.wantFrac, 2)
		if math.Abs(gotCap-wantCap) > 0.02 {
			t.Errorf("%s 显存预留池上限不符: got=%.2f GiB want=%.2f GiB", tc.name, gotCap, wantCap)
		}
	}

	// 2. 非显存池轻量音频与原生单路配方不应误判为预留池引擎
	negativeCases := []struct {
		name string
		rec  RecipeOut
	}{
		{"kokoro", RecipeOut{ID: "model-kokoro-82m", Category: "audio", ModelRepo: "hexgrad/Kokoro-82M", WorkflowJSON: map[string]any{"engine": "tts-server"}}},
		{"faster_whisper", RecipeOut{ID: "model-faster-whisper-large-v3-turbo", Category: "audio", ModelRepo: "mobiuslabsgmbh/faster-whisper-large-v3-turbo", WorkflowJSON: map[string]any{"engine": "transformers-audio", "pipeline_kind": "faster_whisper_asr"}}},
		{"voxcpm2原生单路", RecipeOut{ID: "model-voxcpm2", Category: "audio", ModelRepo: "openbmb/VoxCPM2", WorkflowJSON: map[string]any{"engine": "tts-server"}}},
		{"自定义轻量音频", RecipeOut{ID: "custom-plain", Category: "audio", ModelRepo: "example/audio", WorkflowJSON: map[string]any{"engine": "custom"}}},
	}
	for _, tc := range negativeCases {
		if isPoolReservingEngine(tc.rec, nil) {
			t.Errorf("非显存池模型 %s 不应被误判为 isPoolReservingEngine", tc.name)
		}
	}

	// 3. 端到端防双 OOM：L4 卡上存在启动期（vram_used_gb=0）SGLang Omni 部署时，共存口径必须立刻计入其预留池上限
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	l4Node := "node-l4-sglang-guard"
	insertTestNode(t, store, l4Node, "L4防双OOM卡", "L4-24GB", 22.49, 200, "simulation", core.UTCNowISO())

	// 导入一个低标称估算（4 GiB）但走 *_sglang_omni 显存池（默认 55% = 12.37 GiB）的自定义语音配方并模拟 starting 状态（遥测 0 GiB）
	sglRec, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "自定义SGLang并发语音",
		EstimatedVRAMGB: 4.0,
		Category:        "audio",
		WorkflowJSON:    map[string]any{"engine": "tts-server", "pipeline_kind": "custom_tts_sglang_omni", "audio_backend": "sglang-omni", "model_id": "org/custom-sgl-tts"},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, status, mode, params_json, created_at
	) VALUES ('dep-sgl-starting', ?, ?, ?, 'starting', 'simulation', '{}', ?)`,
		sglRec.ID, sglRec.Name, l4Node, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}

	occMap, err := svc.NodeOccupiedVRAM(ctx, l4Node)
	if err != nil {
		t.Fatal(err)
	}
	wantPool := roundTo(EffectiveNodeUsableVRAMGB("L4-24GB", "colab", 22.49)*0.55, 2)
	if occMap[l4Node] < wantPool-0.05 {
		t.Fatalf("启动期 SGLang Omni 部署必须按预留池核算显存（>=%.2f GiB）防双 OOM，实际仅核算 %.2f GiB", wantPool, occMap[l4Node])
	}

	// 再试图与一个 10 GiB 重型 ASR 同卡共存部署（12.37 + 10 + 共卡缓冲 > 20.69 安全线），必须触发 ErrVRAMBlocked！
	heavyASR, err := svc.ImportCustomRecipe(ctx, RecipeImportRequest{
		Name:            "重型转写模型",
		EstimatedVRAMGB: 10.0,
		Category:        "audio",
		WorkflowJSON:    map[string]any{"engine": "transformers-audio", "gateway_protocol": "audio-transcriptions", "co_resident_group": "asr", "model_id": "org/heavy-asr"},
	}, "test")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := svc.selectTargetNode(ctx, heavyASR, nil, &l4Node, "simulation", false, false, 10.0, 8091); !errors.Is(err, ErrVRAMBlocked) {
		t.Fatalf("SGLang Omni 启动期预留池与重型 ASR 同卡混部必须被拦截 ErrVRAMBlocked 防双 OOM，实际 %v", err)
	}

	// 而轻量 faster-whisper（3.0 GiB）与封顶后的 qwen3_tts_sglang_omni（0.35 池 + 标称）仍可合法共卡，且原地重配能释放预留池
	pBytes, _ := json.Marshal(map[string]any{"mem_fraction_static": 0.35})
	if _, err := store.SQL.ExecContext(ctx, `UPDATE recipe_deployments SET params_json = ? WHERE id = 'dep-sgl-starting'`, string(pBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `UPDATE pool_nodes SET vram_used_gb = 12.0 WHERE id = ?`, l4Node); err != nil {
		t.Fatal(err)
	}
	reconfNode, err := svc.loadNodeForReconfigureGuard(ctx, l4Node, "simulation", "dep-sgl-starting")
	if err != nil {
		t.Fatal(err)
	}
	if reconfNode.OccupiedVRAMGB != 0 {
		t.Fatalf("原地重配唯一 SGLang Omni 预留池部署应完整回收预留池（0 GiB），实际 %.2f GiB", reconfNode.OccupiedVRAMGB)
	}

	// 4. dots.tts-mf 静态显存池比例提升至 0.30 后，既高于 L4 实测门槛 0.204，又不落入 L4 (20.69, 22.08] 死锁区且允许与 faster-whisper 共卡
	dotsRec, err := svc.GetRecipe(ctx, "model-dots-tts-mf")
	if err != nil {
		t.Fatal(err)
	}
	if frac := resolveSGLangOmniPoolFraction(dotsRec, nil); frac < 0.26 || math.Abs(frac-0.30) > 1e-6 {
		t.Fatalf("dots.tts-mf 静态池比例应为 0.30（且 >= 0.26），实际 %.2f", frac)
	}
	if dotsRec.DefaultVRAMGB > 20.69 && dotsRec.DefaultVRAMGB <= 22.08 {
		t.Fatalf("dots.tts-mf 默认显存 %.2f GiB 不得落入 L4 死锁区 (20.69, 22.08]", dotsRec.DefaultVRAMGB)
	}
	l4DotsNode := "node-l4-dots-co"
	insertTestNode(t, store, l4DotsNode, "L4共卡dots验证卡", "L4-24GB", 22.49, 200, "simulation", core.UTCNowISO())
	fwRec, err := svc.GetRecipe(ctx, "model-faster-whisper-large-v3-turbo")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.SQL.ExecContext(ctx, `INSERT INTO recipe_deployments (
		id, recipe_id, recipe_name, node_id, status, mode, params_json, gateway_protocol, access_url, created_at
	) VALUES ('dep-fw-8090', ?, ?, ?, 'running', 'simulation', '{"port":8090}', 'audio-transcriptions', 'http://127.0.0.1:8090', ?)`,
		fwRec.ID, fwRec.Name, l4DotsNode, core.UTCNowISO()); err != nil {
		t.Fatal(err)
	}
	// 同端口 8090 必须继续被后端 409 安全护栏拦截，切至 8091 同卡共驻放行
	if _, err := svc.selectTargetNode(ctx, dotsRec, map[string]any{"port": 8090}, &l4DotsNode, "simulation", false, false, 0, 8090); !errors.Is(err, ErrConflict) {
		t.Fatalf("后端同卡端口 8090 冲突安全护栏不可削弱，期望 ErrConflict，实际 %v", err)
	}
	if _, err := svc.selectTargetNode(ctx, dotsRec, map[string]any{"port": 8091}, &l4DotsNode, "simulation", false, false, 0, 8091); err != nil {
		t.Fatalf("dots.tts-mf(0.30池/16.0G) 避让至 8091 端口应可与 faster-whisper(3.0G) 安全同卡共驻，实际 %v", err)
	}
}
