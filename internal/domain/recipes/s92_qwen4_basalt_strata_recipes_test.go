// 本文件为方案 3（L4 + G4 双旗舰大满贯）S92 全链路回归测试：
// 1. Qwen4-35B-A3B UD v3.5 全量精确分片字节与分档 PLE 卸载（10.73G / 14.31G / 20.27G）及 L4/A100 显存估算；
// 2. Strata q4_lite 两款 L4 配方显存/内存/磁盘评估与 StrataAdapter 渲染；
// 3. Basalt v0.12.0 资源画像、BasaltAdapter 渲染（含 vision_mode=on -> dynamic 归一化）与顶层/params DTO 透传；
// 4. EngineBasalt 不可绕过的 Blackwell 架构硬拦截（force_override=true 仍硬拒 L4/T4/A100/H100，仅放行 G4）；
// 5. 节点筛选、部署视图、启动进度（[阶段 1/4..4/4] 与 HTTP 503 等待）、失败诊断（退出码 78 / 驱动低 / 缺 cuBLAS13）与测速映射。
package recipes

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS92Qwen4UD35TieredPLEOffloadAndVRAM(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)

	// 1. 核对 unsloth 与 SC117 双仓库全部 UD v3.5 量化档精确双片总字节与分档 PLE 卸载字节
	wantCases := []struct {
		quant      string
		totalBytes uint64
		pleBytes   uint64
		wantMiB    string
	}{
		{"UD-Q2_K_XL", 27681796384, 11520258240, "10986"},
		{"UD-Q3_K_XL", 30881001760, 11520258240, "10986"},
		{"UD-IQ4_XS", 32036540704, 11520258240, "10986"},
		{"IQ4_XS", 32036540704, 11520258240, "10986"},
		{"UD-Q4_K_M", 35184587040, 11520258240, "10986"},
		{"Q4_K_M", 35184587040, 11520258240, "10986"},
		{"UD-Q4_K_XL", 36616810784, 11520258240, "10986"},
		{"UD-Q5_K_XL", 43198980896, 15360344256, "14648"},
		{"UD-Q6_K", 50947469600, 21760487616, "20752"},
		{"Q6_K", 50947469600, 21760487616, "20752"},
		{"UD-Q6_K_XL", 52211487008, 21760487616, "20752"},
		{"UD-Q8_K_XL", 63411568928, 21760487616, "20752"},
		{"Q8_0", 59993231392, 21760487616, "20752"},
	}

	for _, recipeID := range []string{"model-qwen4-35b-a3b-l4-gguf", "model-qwen4-35b-a3b-uncensored-l4-ud35"} {
		rec, err := svc.GetRecipe(ctx, recipeID)
		if err != nil {
			t.Fatalf("获取配方 %s 失败: %v", recipeID, err)
		}
		if rec.DefaultGPU != "L4-24GB" || rec.DefaultQuant != "UD-Q3_K_XL" {
			t.Fatalf("%s 基础元数据异常: gpu=%q quant=%q", recipeID, rec.DefaultGPU, rec.DefaultQuant)
		}
		if rec.DefaultVRAMGB <= 14.72 || rec.DefaultVRAMGB > 20.69 {
			t.Fatalf("%s 默认 32K UD-Q3_K_XL 显存 %.2f GiB 应稳居 L4 安全区间 (14.72, 20.69]", recipeID, rec.DefaultVRAMGB)
		}
		matL4, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: recipeID})
		if err != nil {
			t.Fatalf("核算 %s 矩阵失败: %v", recipeID, err)
		}
		if matL4.RecommendedGPU == nil || *matL4.RecommendedGPU != "L4-24GB" {
			t.Fatalf("%s 默认参数必须推荐 L4-24GB，实际=%v req=%.2f", recipeID, matL4.RecommendedGPU, matL4.RequiredVRAMGB)
		}

		for _, tc := range wantCases {
			repo, tag, diskBytes, ok := resolveGGUFWeightBytes(rec, nil, tc.quant)
			if !ok || diskBytes != tc.totalBytes {
				t.Fatalf("%s 档位 %s 双片总字节不符: ok=%v got=%d want=%d", recipeID, tc.quant, ok, diskBytes, tc.totalBytes)
			}
			gotPLE := modelGGUFHostOffloadBytes(repo, tag)
			if gotPLE != tc.pleBytes {
				t.Fatalf("%s 档位 %s 分档 PLE 卸载字节不符: got=%d want=%d", recipeID, tc.quant, gotPLE, tc.pleBytes)
			}
			gotWeightGiB, okW := modelGGUFWeightGiB(rec, nil, tc.quant)
			wantWeightGiB := float64(tc.totalBytes-tc.pleBytes) / (1 << 30)
			if !okW || math.Abs(gotWeightGiB-wantWeightGiB) > 1e-6 {
				t.Fatalf("%s 档位 %s GPU 主权重 GiB 不符: got=%.4f want=%.4f", recipeID, tc.quant, gotWeightGiB, wantWeightGiB)
			}
			script, err := RenderDeployScript(rec, map[string]any{"quant_tag": tc.quant}, "")
			if err != nil {
				t.Fatalf("%s 渲染 %s 脚本失败: %v", recipeID, tc.quant, err)
			}
			wantEnv := `NEXUS_LLAMA_HOST_OFFLOAD_MIB="` + tc.wantMiB + `"`
			if !strings.Contains(script, wantEnv) {
				t.Errorf("%s 档位 %s 未透传 %s", recipeID, tc.quant, wantEnv)
			}
		}
	}

	// 2. 验证 A100 版（UD-Q4_K_XL）与高量化档（UD-Q6_K / UD-Q8_K_XL）扣除 20.27 GiB PLE 后不再虚高 9.5 GiB
	a100Rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-gguf")
	if err != nil {
		t.Fatalf("获取 model-qwen4-35b-a3b-gguf 失败: %v", err)
	}
	matQ4XL, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{RecipeID: a100Rec.ID})
	if err != nil {
		t.Fatal(err)
	}
	if matQ4XL.RecommendedGPU == nil || *matQ4XL.RecommendedGPU != "A100-40GB" {
		t.Fatalf("A100 版默认 UD-Q4_K_XL 应推荐 A100-40GB，实际=%v req=%.2f", matQ4XL.RecommendedGPU, matQ4XL.RequiredVRAMGB)
	}
	vramQ6 := EstimateDynamicVRAMGB(a100Rec, map[string]any{"quant_tag": "UD-Q6_K"})
	if vramQ6 < 27.5 || vramQ6 > 31.0 {
		t.Fatalf("UD-Q6_K 扣除 20.27 GiB PLE 后 GPU 显存应在 27.5~31.0 GiB（不再虚高 9.5+ GiB），实际=%.2f GiB", vramQ6)
	}
	vramQ8 := EstimateDynamicVRAMGB(a100Rec, map[string]any{"quant_tag": "UD-Q8_K_XL"})
	if vramQ8 < 39.0 || vramQ8 > 42.0 {
		t.Fatalf("UD-Q8_K_XL 扣除 20.27 GiB PLE 后 GPU 显存应在 39.0~42.0 GiB（若错按 10.73G 扣会虚高到 49+ GiB），实际=%.2f GiB", vramQ8)
	}
}

func TestS92StrataQ4LiteProfilesAndAdapterRender(t *testing.T) {
	ctx := context.Background()
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	bashBin := findLocalBashForTest(t)

	for _, id := range []string{"model-qwen4-35b-a3b-strata", "model-qwen4-35b-a3b-uncensored-strata"} {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("读取 %s 失败: %v", id, err)
		}
		if rec.DefaultGPU != "L4-24GB" || rec.DefaultQuant != "UD-Q6_K" {
			t.Fatalf("%s 基础配置异常: gpu=%q quant=%q", id, rec.DefaultGPU, rec.DefaultQuant)
		}
		if rec.DefaultVRAMGB <= 19.0 || rec.DefaultVRAMGB > 20.69 {
			t.Fatalf("%s 默认显存 %.2f GiB 必须贴合 20.4 GiB 且严守 L4 92%% 红线 20.69 GiB", id, rec.DefaultVRAMGB)
		}
		if rec.EstimatedRAMGB != 34.0 || rec.MinRAMGB != 24.0 || !rec.SupportsLowRAM || !rec.ExclusiveGPU {
			t.Fatalf("%s 派生内存/独占字段异常: est=%.1f min=%.1f low=%v excl=%v",
				id, rec.EstimatedRAMGB, rec.MinRAMGB, rec.SupportsLowRAM, rec.ExclusiveGPU)
		}

		variantCases := []struct {
			variant    string
			wantDiskGB float64
			wantRAMGB  float64
		}{
			{"UD-Q3_K_XL", 32.0, 20.0},
			{"UD-Q4_K_XL", 38.0, 24.0},
			{"UD-Q6_K", 54.0, 34.0},
			{"UD-Q8_K_XL", 64.0, 44.0},
		}
		for _, vc := range variantCases {
			mat, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
				RecipeID:     id,
				Quantization: vc.variant,
			})
			if err != nil {
				t.Fatalf("%s 核算 %s 矩阵失败: %v", id, vc.variant, err)
			}
			if mat.EstimatedDiskGB != vc.wantDiskGB {
				t.Errorf("%s 档位 %s 预计磁盘=%.1f GB，预期 %.1f GB", id, vc.variant, mat.EstimatedDiskGB, vc.wantDiskGB)
			}
			if mat.RequiredRAMGB != vc.wantRAMGB {
				t.Errorf("%s 档位 %s 预计常规内存=%.1f GiB，预期 %.1f GiB", id, vc.variant, mat.RequiredRAMGB, vc.wantRAMGB)
			}
			if mat.RecommendedGPU == nil || *mat.RecommendedGPU != "L4-24GB" {
				t.Errorf("%s 档位 %s 应推荐 L4-24GB（L4 50G×90%%=45G >= 44G），实际=%v", id, vc.variant, mat.RecommendedGPU)
			}

			script, err := RenderDeployScript(rec, map[string]any{"strata_variant": vc.variant}, "")
			if err != nil {
				t.Fatalf("%s 渲染 %s Strata 启动脚本失败: %v", id, vc.variant, err)
			}
			for _, sub := range []string{
				`NEXUS_STRATA_FAMILY="q4_lite"`,
				`NEXUS_STRATA_VARIANT="` + vc.variant + `"`,
				`STRATA_BIND="127.0.0.1"`,
			} {
				if !strings.Contains(script, sub) {
					t.Errorf("%s(%s) 脚本缺少 %s", id, vc.variant, sub)
				}
			}
			assertBashSyntaxOK(t, bashBin, id+"-"+vc.variant, script)
		}
	}
}

func TestS92BasaltProfilesAdapterAndTopLevelDTO(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	bashBin := findLocalBashForTest(t)

	// 插入合规 G4-Blackwell-96GB 节点用于验证顶层 DTO 透传与原地重配
	g4ID := "node-g4-basalt-dto"
	now := core.UTCNowISO()
	if _, err := store.SQL.ExecContext(ctx, `
		INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
		VALUES (?, 'G4 Basalt 验证卡', 'colab', 'G4-Blackwell-96GB', 95.59, 0, 180.0, 170.0, 1, 195, 15, 'running', 'simulation', ?, ?, ?)`,
		g4ID, now, now, now); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"model-qwen4-35b-a3b-basalt", "model-qwen4-35b-a3b-uncensored-basalt"} {
		rec, err := svc.GetRecipe(ctx, id)
		if err != nil {
			t.Fatalf("读取 Basalt 配方 %s 失败: %v", id, err)
		}
		if ResolveAdapter(rec).EngineKind() != string(catalog.EngineBasalt) {
			t.Fatalf("%s 适配器类型应为 basalt，实际=%q", id, ResolveAdapter(rec).EngineKind())
		}

		// 1. 显存、磁盘与 RAM 核算单调性核验（对齐 HTTP 默认 extra_overhead_gb=2.0 口径）
		if rec.DefaultVRAMGB < 35.5 || rec.DefaultVRAMGB > 36.5 {
			t.Errorf("%s DefaultVRAMGB 应贴近 36.0 GiB，实际=%.2f GiB", id, rec.DefaultVRAMGB)
		}
		matNVFP4, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			RecipeID:        id,
			ExtraOverheadGB: defaultExtraVRAMGB,
		})
		if err != nil {
			t.Fatalf("%s 默认 NVFP4 矩阵失败: %v", id, err)
		}
		if matNVFP4.RequiredVRAMGB < 35.5 || matNVFP4.RequiredVRAMGB > 36.5 {
			t.Errorf("%s 默认 NVFP4 显存应贴近 36.0 GiB，实际=%.2f GiB", id, matNVFP4.RequiredVRAMGB)
		}
		if matNVFP4.EstimatedDiskGB != 36.0 || matNVFP4.RequiredRAMGB != 16.0 || matNVFP4.RAMModeUsed != "ram" {
			t.Errorf("%s 默认 NVFP4 磁盘/内存异常: disk=%.1f ram=%.1f mode=%q", id, matNVFP4.EstimatedDiskGB, matNVFP4.RequiredRAMGB, matNVFP4.RAMModeUsed)
		}

		matMXFP8, err := svc.EvaluateVRAMMatrixWithRecipe(ctx, VRAMMatrixRequest{
			RecipeID:        id,
			BasaltVariant:   "MXFP8",
			BasaltPLEIO:     "direct",
			ExtraOverheadGB: defaultExtraVRAMGB,
		})
		if err != nil {
			t.Fatalf("%s MXFP8 矩阵失败: %v", id, err)
		}
		if matMXFP8.RequiredVRAMGB <= matNVFP4.RequiredVRAMGB+20.0 || matMXFP8.EstimatedDiskGB != 61.0 {
			t.Errorf("%s MXFP8 显存与磁盘应明显高于 NVFP4: vram=%.2f disk=%.1f", id, matMXFP8.RequiredVRAMGB, matMXFP8.EstimatedDiskGB)
		}
		if matMXFP8.RequiredRAMGB != 6.0 || matMXFP8.RAMModeUsed != "direct" {
			t.Errorf("%s ple_io=direct 主机内存应降至 6.0 GiB，实际 ram=%.1f mode=%q", id, matMXFP8.RequiredRAMGB, matMXFP8.RAMModeUsed)
		}

		vKVFP16 := EstimateDynamicVRAMGB(rec, map[string]any{"kv_cache_type": "fp16"})
		vKVInt8 := EstimateDynamicVRAMGB(rec, map[string]any{"kv_cache_type": "int8"})
		vKVNVFP4 := EstimateDynamicVRAMGB(rec, map[string]any{"kv_cache_type": "nvfp4"})
		if !(vKVFP16 > vKVInt8 && vKVInt8 > vKVNVFP4) {
			t.Errorf("%s KV 精度显存应满足 fp16(%.2f) > int8(%.2f) > nvfp4(%.2f)", id, vKVFP16, vKVInt8, vKVNVFP4)
		}
		vDraftOff := EstimateDynamicVRAMGB(rec, map[string]any{"basalt_drafter": "off"})
		vVisDyn := EstimateDynamicVRAMGB(rec, map[string]any{"vision_mode": "on"})
		if !(vDraftOff < vKVInt8 && vVisDyn > vKVInt8) {
			t.Errorf("%s 投机关闭/开启视觉显存增量异常: off=%.2f def=%.2f vis=%.2f", id, vDraftOff, vKVInt8, vVisDyn)
		}

		// 2. BasaltAdapter 渲染：验证 NVFP4/MXFP8、dflash2/dmtp/mtp/off、ram/direct 及 vision_mode=on 归一化为 dynamic
		for _, tc := range []struct {
			name    string
			params  map[string]any
			wants   []string
		}{
			{
				name:   "默认NVFP4_dflash2_ram_vision_on归一化dynamic",
				params: map[string]any{"basalt_variant": "NVFP4", "basalt_drafter": "dflash2", "basalt_ple_io": "ram", "kv_cache_type": "int8", "vision_mode": "on"},
				wants: []string{
					`export NEXUS_BASALT_VARIANT="NVFP4"`,
					`export NEXUS_BASALT_DRAFTER="dflash2"`,
					`export NEXUS_BASALT_PLE_IO="ram"`,
					`export NEXUS_BASALT_KV="int8"`,
					`export NEXUS_BASALT_VISION="dynamic"`,
					`export NEXUS_BASALT_MAX_RUNNING="4"`,
				},
			},
			{
				name:   "MXFP8_off_direct_nvfp4kv",
				params: map[string]any{"basalt_variant": "MXFP8", "basalt_drafter": "off", "basalt_ple_io": "direct", "kv_cache_type": "nvfp4", "vision_mode": "off", "parallel_slots": "2"},
				wants: []string{
					`export NEXUS_BASALT_VARIANT="MXFP8"`,
					`export NEXUS_BASALT_DRAFTER="off"`,
					`export NEXUS_BASALT_PLE_IO="direct"`,
					`export NEXUS_BASALT_KV="nvfp4"`,
					`export NEXUS_BASALT_VISION="off"`,
					`export NEXUS_BASALT_MAX_RUNNING="2"`,
					`model_entry["spec"] = 0`,
				},
			},
			{
				name:   "dmtp与mtp投机枚举",
				params: map[string]any{"basalt_drafter": "dmtp", "kv_cache_type": "fp16"},
				wants:  []string{`export NEXUS_BASALT_DRAFTER="dmtp"`, `export NEXUS_BASALT_KV="fp16"`},
			},
		} {
			script, err := RenderDeployScript(rec, tc.params, "")
			if err != nil {
				t.Fatalf("%s [%s] 渲染失败: %v", id, tc.name, err)
			}
			for _, w := range tc.wants {
				if !strings.Contains(script, w) {
					t.Errorf("%s [%s] 渲染脚本缺少 %s", id, tc.name, w)
				}
			}
			assertBashSyntaxOK(t, bashBin, id+"-"+tc.name, script)
		}
	}

	// 3. 验证部署与重配 DTO 同时兼容顶层 basalt_variant/basalt_drafter/basalt_ple_io 及 vision_mode=on 自动归一化落库
	dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID:      "model-qwen4-35b-a3b-basalt",
		NodeID:        &g4ID,
		BasaltVariant: "MXFP8",
		BasaltDrafter: "mtp",
		BasaltPLEIO:   "direct",
		Params:        map[string]any{"vision_mode": "on", "port": 8000},
	}, "", "test")
	if err != nil {
		t.Fatalf("顶层 Basalt DTO 部署失败: %v", err)
	}
	if toString(dep.Params["basalt_variant"]) != "MXFP8" ||
		toString(dep.Params["basalt_drafter"]) != "mtp" ||
		toString(dep.Params["basalt_ple_io"]) != "direct" ||
		toString(dep.Params["vision_mode"]) != "dynamic" {
		t.Fatalf("Basalt 部署参数归一化或顶层 DTO 透传异常: %+v", dep.Params)
	}

	reconf, err := svc.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{
		BasaltVariant: "NVFP4",
		BasaltDrafter: "off",
		BasaltPLEIO:   "ram",
	}, "", "test")
	if err != nil {
		t.Fatalf("顶层 Basalt DTO 原地重配失败: %v", err)
	}
	if !reconf.Restarted ||
		toString(reconf.Deployment.Params["basalt_variant"]) != "NVFP4" ||
		toString(reconf.Deployment.Params["basalt_drafter"]) != "off" ||
		toString(reconf.Deployment.Params["basalt_ple_io"]) != "ram" {
		t.Fatalf("Basalt 原地重配顶层 DTO 未生效: restarted=%v params=%+v", reconf.Restarted, reconf.Deployment.Params)
	}
}

func TestS92BasaltBlackwellArchitectureHardBlockNoForceOverride(t *testing.T) {
	ctx := context.Background()
	svc, store, _, token, _, router := setupTestEnv(t, core.ModeSimulation)
	now := core.UTCNowISO()

	rec, err := svc.GetRecipe(ctx, "model-qwen4-35b-a3b-basalt")
	if err != nil {
		t.Fatal(err)
	}

	// 1. 直接核验 checkGPUArchitectureBlock：全非 Blackwell 卡均硬拒绝，仅放行 G4-Blackwell-96GB
	nonBlackwellGPUs := []string{"T4-16GB", "L4-24GB", "A100-40GB", "A100-80GB", "H100-80GB"}
	for _, gpu := range nonBlackwellGPUs {
		reason := checkGPUArchitectureBlock(gpu, &rec, nil, rec.ModelRepo, false, "NVFP4")
		if reason == "" || !strings.Contains(reason, "Blackwell") || !strings.Contains(reason, "不可强制覆盖") {
			t.Errorf("checkGPUArchitectureBlock(%s) 必须返回 Basalt Blackwell 不可强制覆盖拦截原因，实际=%q", gpu, reason)
		}
	}
	if reason := checkGPUArchitectureBlock("G4-Blackwell-96GB", &rec, nil, rec.ModelRepo, false, "NVFP4"); reason != "" {
		t.Errorf("G4-Blackwell-96GB 不应被 Basalt 架构门禁拦截，实际=%q", reason)
	}

	// 2. 在线节点池：插入 5 张非 Blackwell 卡 + 1 张 G4-Blackwell-96GB
	nodeSpecs := []struct {
		id, name, gpu string
		vram          float64
	}{
		{"node-t4-b", "T4 卡", "T4-16GB", 15.0},
		{"node-l4-b", "L4 卡", "L4-24GB", 22.49},
		{"node-a100-40-b", "A100-40G 卡", "A100-40GB", 39.59},
		{"node-a100-80-b", "A100-80G 卡", "A100-80GB", 79.15},
		{"node-h100-80-b", "H100-80G 卡", "H100-80GB", 79.15},
		{"node-g4-b", "G4 Blackwell 卡", "G4-Blackwell-96GB", 95.59},
	}
	for _, ns := range nodeSpecs {
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'colab', ?, ?, 0, 180, 170, 1, 195, 10, 'running', 'simulation', ?, ?, ?)`,
			ns.id, ns.name, ns.gpu, ns.vram, now, now, now); err != nil {
			t.Fatal(err)
		}
	}

	// 3. 显存矩阵与单节点容量核验：所有非 Blackwell 节点必须 HardwareBlockReason != "" 且 AllowForceOverride == false
	httpReq := httptest.NewRequest(http.MethodPost, "/api/recipes/vram-matrix",
		strings.NewReader(`{"recipe_id":"model-qwen4-35b-a3b-basalt","include_node_capacity":true}`))
	httpReq.Header.Set("Authorization", "Bearer "+token)
	httpReq.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httpReq)
	if w.Code != http.StatusOK {
		t.Fatalf("矩阵接口返回 %d: %s", w.Code, w.Body.String())
	}
	var matResp VRAMMatrixResponse
	if err := json.Unmarshal(w.Body.Bytes(), &matResp); err != nil {
		t.Fatal(err)
	}
	if matResp.RecommendedGPU == nil || *matResp.RecommendedGPU != "G4-Blackwell-96GB" {
		t.Fatalf("Basalt 矩阵推荐卡必须唯一为 G4-Blackwell-96GB，实际=%v", matResp.RecommendedGPU)
	}
	for _, tier := range matResp.Tiers {
		if tier.GPUType == "G4-Blackwell-96GB" {
			if tier.Status == "blocked" {
				t.Errorf("G4-Blackwell-96GB 在矩阵中必须放行: %+v", tier)
			}
		} else if tier.Status != "blocked" || !strings.Contains(tier.Reason, "Blackwell") {
			t.Errorf("非 Blackwell 档位 %s 必须被硬拦截: %+v", tier.GPUType, tier)
		}
	}
	for _, nc := range matResp.NodeCapacities {
		if nc.NodeID == "node-g4-b" {
			if nc.HardwareBlockReason != "" || !nc.AllowForceOverride {
				t.Errorf("G4 节点容量不应被架构拦截: %+v", nc)
			}
		} else if nc.HardwareBlockReason == "" || nc.AllowForceOverride {
			t.Errorf("非 Blackwell 节点 %s 必须标记架构拦截且 AllowForceOverride=false: %+v", nc.NodeID, nc)
		}
	}

	// 4. 指定任意非 Blackwell 节点部署：即使携带 ForceOverride=true 也必须硬拒绝（ErrBadRequest）！
	for _, badID := range []string{"node-t4-b", "node-l4-b", "node-a100-40-b", "node-a100-80-b", "node-h100-80-b"} {
		nid := badID
		_, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
			RecipeID:      "model-qwen4-35b-a3b-basalt",
			NodeID:        &nid,
			ForceOverride: true,
		}, "", "test")
		if !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "Blackwell") {
			t.Fatalf("节点 %s 在 ForceOverride=true 下仍必须硬拒绝 Basalt 部署，实际 err=%v", badID, err)
		}
	}

	// 5. 自动选卡：在含 5 张非 Blackwell 卡的混合池中精确仅选中 G4-Blackwell-96GB
	autoDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-basalt",
	}, "", "test")
	if err != nil {
		t.Fatalf("自动选卡部署 Basalt 至混合池中的 G4 失败: %v", err)
	}
	if autoDep.NodeID != "node-g4-b" {
		t.Fatalf("自动选卡必须唯一命中 G4 Blackwell 节点 node-g4-b，实际命中 %s", autoDep.NodeID)
	}
}

func TestS92BasaltAndQ4LiteTelemetryProgressFailureDiagAndSpeed(t *testing.T) {
	ctx := context.Background()
	svc, store, _, _, executor, _ := setupTestEnv(t, core.ModeLive)
	now := core.UTCNowISO()

	// 插入 G4 与 L4 节点（Live 模式）
	g4 := "node-g4-s92-live"
	l4 := "node-l4-s92-live"
	for _, q := range []struct {
		id, name, gpu string
		vram, ram     float64
	}{
		{g4, "G4 Live", "G4-Blackwell-96GB", 95.59, 170.0},
		{l4, "L4 Live", "L4-24GB", 22.49, 50.0},
	} {
		if _, err := store.SQL.ExecContext(ctx, `
			INSERT INTO pool_nodes (id, name, source_type, gpu_type, vram_total_gb, vram_used_gb, ram_total_gb, ram_avail_gb, ram_observed, disk_total_gb, disk_used_gb, status, mode, last_heartbeat_at, created_at, updated_at)
			VALUES (?, ?, 'colab', ?, ?, 0, ?, ?, 1, 195, 10, 'running', 'live', ?, ?, ?)`,
			q.id, q.name, q.gpu, q.vram, q.ram+8, q.ram, now, now, now); err != nil {
			t.Fatal(err)
		}
	}

	// 1. 部署 Basalt 与 Strata q4_lite，核验日志名、视图元数据、探针路径与速度引擎映射
	basaltDep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-basalt",
		NodeID:   &g4,
	}, "", "test")
	if err != nil {
		t.Fatalf("Live 部署 Basalt 失败: %v", err)
	}
	if basaltDep.EngineType != string(catalog.EngineBasalt) {
		t.Fatalf("Basalt EngineType 应为 basalt，实际=%q", basaltDep.EngineType)
	}
	if basaltDep.ContextParamKey == nil || *basaltDep.ContextParamKey != "ctx_size" ||
		basaltDep.QuantParamKey == nil || *basaltDep.QuantParamKey != "basalt_variant" ||
		!slices.Equal(basaltDep.AvailableQuantOptions, []string{"NVFP4", "MXFP8"}) {
		t.Fatalf("Basalt 部署视图元数据异常: ctx=%v quant=%v opts=%v",
			basaltDep.ContextParamKey, basaltDep.QuantParamKey, basaltDep.AvailableQuantOptions)
	}
	if gotLog := expectedLogFileForDeployment(basaltDep, 8000); gotLog != "nexus_basalt_8000.log" {
		t.Fatalf("Basalt 日志文件名应为 nexus_basalt_8000.log，实际=%q", gotLog)
	}

	// 2. 启动进度与 HTTP 503 加载中不误判失败
	executor.probeStdout = "__NEXUS_HTTP__:503\n__NEXUS_ALIVE__:1\n__NEXUS_LOG_START__\n[阶段 4/4] 正在载入 .basalt 模型包并启动 Basalt 本地回环服务（127.0.0.1:8000）...\n__NEXUS_LOG_END__\n"
	st503, err := svc.GetDeploymentLiveStatus(ctx, basaltDep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if st503.Stage != "loading" || st503.Ready || st503.StartupProgress == nil || st503.StartupProgress.Phase != "loading" || st503.StartupProgress.Percent != nil {
		t.Fatalf("Basalt HTTP 503 + 阶段 4/4 应判为 loading 且无假百分比，实际 stage=%q ready=%v prog=%+v", st503.Stage, st503.Ready, st503.StartupProgress)
	}
	lastProbe := executor.calls[len(executor.calls)-1]
	if !strings.Contains(lastProbe, "HPATH='/health'") ||
		!strings.Contains(lastProbe, "EXPECTED_LOG='nexus_basalt_8000.log'") ||
		!strings.Contains(lastProbe, "NEXUS_SPEED_ENGINE='basalt'") {
		t.Errorf("Basalt 探针未正确注入 /health、nexus_basalt_8000.log 与 speedEngine=basalt")
	}

	// 阶段 2/4 下载中不得将 "2/4" 误算为 50%
	prog2 := latestStartupProgress([]string{"[阶段 2/4] 正在准备下载加速组件并拉取 .basalt 模型包（精度=NVFP4）..."})
	if prog2 == nil || prog2.Phase != "downloading" || prog2.Percent != nil {
		t.Fatalf("[阶段 2/4] 应判为 downloading 且 Percent 必须为 nil，实际=%+v", prog2)
	}
	// 无具体进度日志但收到 HTTP 503 且进程存活时也不误判 failed
	stage503Raw, _, ready503Raw, _ := classifyLiveStage(LiveProbeParsed{HTTPCode: 503, hasHTTPStatus: true, ProcessAlive: true, hasProcessState: true}, basaltDep.ModelName, false)
	if stage503Raw != "loading" || ready503Raw {
		t.Fatalf("裸 HTTP 503 + ProcessAlive 应归类为 loading 且 ready=false，实际 stage=%q ready=%v", stage503Raw, ready503Raw)
	}

	// 3. Basalt 测速解析（basalt_metrics 与回读 basalt_response）
	executor.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + basaltDep.ModelName + "\n__NEXUS_SPEED__:basalt_metrics,218.5,1920.0\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n"
	stReady, err := svc.GetDeploymentLiveStatus(ctx, basaltDep.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !stReady.Ready || stReady.InferenceSpeed == nil || stReady.InferenceSpeed.Source != "basalt_metrics" ||
		stReady.InferenceSpeed.GenerationTokensPerSecond == nil || *stReady.InferenceSpeed.GenerationTokensPerSecond != 218.5 {
		t.Fatalf("Basalt 就绪测速 basalt_metrics 解析异常: ready=%v speed=%+v", stReady.Ready, stReady.InferenceSpeed)
	}

	// 4. Strata q4_lite 测速引擎映射为 strata-q4-lite 并兼容 strata_timings
	q4Dep, err := svc.DeployRecipe(ctx, RecipeDeployRequest{
		RecipeID: "model-qwen4-35b-a3b-strata",
		NodeID:   &l4,
	}, "", "test")
	if err != nil {
		t.Fatalf("Live 部署 Strata q4_lite 失败: %v", err)
	}
	executor.probeStdout = "__NEXUS_HTTP__:200\n__NEXUS_ALIVE__:1\n__NEXUS_SERVED_MODELS__:" + q4Dep.ModelName + "\n__NEXUS_SPEED__:strata_timings,52.4,410.0\n__NEXUS_LOG_START__\n__NEXUS_LOG_END__\n"
	q4Live, err := svc.GetDeploymentLiveStatus(ctx, q4Dep.ID)
	if err != nil {
		t.Fatal(err)
	}
	q4Probe := executor.calls[len(executor.calls)-1]
	if !strings.Contains(q4Probe, "NEXUS_SPEED_ENGINE='strata-q4-lite'") {
		t.Errorf("Strata q4_lite 探针必须映射 speedEngine=strata-q4-lite")
	}
	if !q4Live.Ready || q4Live.InferenceSpeed == nil || q4Live.InferenceSpeed.Source != "strata_timings" ||
		q4Live.InferenceSpeed.GenerationTokensPerSecond == nil || *q4Live.InferenceSpeed.GenerationTokensPerSecond != 52.4 {
		t.Fatalf("Strata q4_lite strata_timings 测速未命中: ready=%v speed=%+v", q4Live.Ready, q4Live.InferenceSpeed)
	}

	// 5. Basalt 专属失败诊断规则（退出码 78 / 非 SM120 / 驱动 < 580.95.05 / 缺 libcublas.so.13）及良性日志防误报
	diagCases := []struct {
		name    string
		logLine string
		wantSub string
	}{
		{"退出码78架构不兼容", "[架构不兼容] 检测到主卡 NVIDIA L4 计算能力为 8.9（低于 Blackwell 门槛 12.0 / sm_120），exit code 78", "退出码 78"},
		{"裸退出码78", "basalt installer exited with exit status 78", "Blackwell"},
		{"驱动低于580.95.05", "[硬件不兼容] 驱动版本过旧：当前宿主机 NVIDIA 驱动 570.12.00 低于 Basalt v0.12.0 最低要求 580.95.05（too old for Basalt）", "580.95.05"},
		{"缺少libcublas.so.13", "error while loading shared libraries: libcublas.so.13: cannot open shared object file", "libcublas.so.13"},
		{"自动安装cuBLAS13失败", "已尝试安装 nvidia-cublas-cu13 但仍未定位到 libcublas.so.13", "CUDA 13"},
	}
	for _, tc := range diagCases {
		reason, matched := classifyDeploymentFailure(LiveProbeParsed{rawLogs: []string{tc.logLine}})
		if !matched || !strings.Contains(reason, tc.wantSub) {
			t.Errorf("[%s] 未命中预期 Basalt 失败诊断: matched=%v reason=%q wantSub=%q", tc.name, matched, reason, tc.wantSub)
		}
	}
	benignLines := []string{
		"[Basalt 安装] 硬件门禁通过：主卡 NVIDIA RTX PRO 6000 Blackwell（compute_cap=12.0，驱动=580.95.05），锁定版本 v0.12.0",
		"[星穹Basalt] 已生成配置 /tmp/cfg.json（模型=jesdga/Qwen4-35B-A3B-Basalt，上下文=131072，投机=dflash2）",
		"exec /opt/nexus-basalt/bin/basalt serve --config /tmp/cfg.json",
	}
	if reason, matched := classifyDeploymentFailure(LiveProbeParsed{rawLogs: benignLines}); matched {
		t.Errorf("Basalt 良性启动日志不应被误判为故障: matched=%v reason=%q", matched, reason)
	}
}
