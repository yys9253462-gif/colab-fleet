package recipes

import (
	"strings"
	"testing"
)

func TestS69GGUFAdapterPassesAndValidatesKVCacheAndDFlashParams(t *testing.T) {
	rec := RecipeOut{
		ID:           "model-muse-glimmer-15-30b-uncensored-gguf",
		Category:     "uncensored",
		ModelRepo:    "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
		WorkflowJSON: map[string]any{"engine": "llama-server", "model_id": "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF", "port": 8000, "quant_tag": "Q4_K_M", "ctx_size": 16384},
	}

	script, err := RenderDeployScript(rec, map[string]any{
		"kv_cache_type": "q8_0",
		"spec_dflash":   "off",
	}, "")
	if err != nil {
		t.Fatalf("合法 kv_cache_type 与 spec_dflash 渲染失败: %v", err)
	}
	if !strings.Contains(script, `_NEXUS_CFG_KV_CACHE_TYPE="q8_0"`) || !strings.Contains(script, `_NEXUS_CFG_SPEC_DFLASH="off"`) {
		t.Errorf("渲染脚本未正确写入 _NEXUS_CFG_KV_CACHE_TYPE / _NEXUS_CFG_SPEC_DFLASH")
	}

	for _, bad := range []map[string]any{
		{"kv_cache_type": "int2"},
		{"kv_cache_type": "q8_0;id"},
		{"spec_dflash": "always"},
		{"spec_dflash": "on$(id)"},
	} {
		if err := validateMediaNumericParams(bad); err == nil {
			t.Errorf("validateMediaNumericParams 应拦截非法参数 %+v", bad)
		}
		if _, err := RenderDeployScript(rec, bad, ""); err == nil {
			t.Errorf("GGUFAdapter 应拦截非法参数 %+v", bad)
		}
	}
}
