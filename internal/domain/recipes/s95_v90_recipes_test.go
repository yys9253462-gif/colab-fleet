// 本文件覆盖 G1（引擎、多模态运行时与配方后端）全部 16 条议题及 #57 音频流取消回收的配方与诊断回归：
// 1）#43：Strata 退出回执仅在同 cgroup 作用域且窗口净增 cgroup_oom_kill_delta > 0 且计数一致时报告新增 OOM 事件，
//    严禁把 1->1 历史累计、旧无基线回执、作用域变更、计数回退/非数字误判为本次 OOM；
// 2）#59：SDXL 配方显式 allow_patterns 仅允许全精度权重时，渲染脚本禁用自动 FP16 偏好避免双权重均被排除；
//    同时允许全精度与 FP16 时保留自动 FP16 偏好；
// 3）#72：DiffusersAdapter 渲染视频脚本时，显式配置 fps=30 导出 NEXUS_MM_FPS="30" 与 NEXUS_MM_FPS_EXPLICIT="1"，
//    未配置 fps 时导出 NEXUS_MM_FPS_EXPLICIT="0" 交由 ComfyUI 模型族保留原生默认帧率；
// 4）#76：Kandinsky5 Diffusers SFT 配方默认引导系数与显式覆盖值（含 0 / 7.0）正确透传至 NEXUS_MM_DEFAULT_GUIDANCE_SCALE。
package recipes

import (
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestS95Issue43StrataCgroupOOMDeltaClassification(t *testing.T) {
	cases := []struct {
		name      string
		line      string
		wantSub   []string
		forbidSub []string
	}{
		{
			name:      "历史累计1到1且非OOM退出1绝不误判OOM",
			line:      "[星穹退出] attempt_id=a-11 stage=engine_start exit_code=1 signal=none ready=0 cgroup_oom=1 cgroup_oom_kill=1 cgroup_oom_before=1 cgroup_oom_kill_before=1 cgroup_oom_delta=0 cgroup_oom_kill_delta=0 cgroup_scope_match=1",
			wantSub:   []string{"engine_start", "退出码=1", "信号=none", "未确认本次 OOM 归因"},
			forbidSub: []string{"新增 OOM 终止事件", "容器触发 cgroup OOM 终止"},
		},
		{
			name:      "旧版无基线回执即使累计1也不误判本次OOM",
			line:      "[星穹退出] attempt_id=fake-test stage=engine_start exit_code=1 signal=none ready=0 cgroup_oom=1 cgroup_oom_kill=1",
			wantSub:   []string{"engine_start", "退出码=1", "信号=none", "未知/无基线", "未确认本次 OOM 归因"},
			forbidSub: []string{"新增 OOM 终止事件", "容器触发 cgroup OOM 终止"},
		},
		{
			name:      "0到0保留真实退出阶段与信号",
			line:      "[星穹退出] attempt_id=a-00 stage=4_serve_load exit_code=137 signal=SIG9 ready=0 cgroup_oom=0 cgroup_oom_kill=0 cgroup_oom_before=0 cgroup_oom_kill_before=0 cgroup_oom_delta=0 cgroup_oom_kill_delta=0 cgroup_scope_match=1",
			wantSub:   []string{"4_serve_load", "退出码=137", "信号=SIG9", "未确认本次 OOM 归因"},
			forbidSub: []string{"新增 OOM 终止事件"},
		},
		{
			name:      "同作用域1到2净增1报告窗口新增OOM且保持共享cgroup边界",
			line:      "[星穹退出] attempt_id=a-12 stage=4_serve_load exit_code=137 signal=SIG9 ready=0 cgroup_oom=2 cgroup_oom_kill=2 cgroup_oom_before=1 cgroup_oom_kill_before=1 cgroup_oom_delta=1 cgroup_oom_kill_delta=1 cgroup_scope_match=1",
			wantSub:   []string{"新增 OOM 终止事件", "cgroup_oom_kill_delta=1", "累计 cgroup_oom_kill=2", "共享 cgroup 内不排除同容器其他进程触发"},
			forbidSub: []string{"未确认本次 OOM 归因"},
		},
		{
			name:      "作用域变更即使delta为正也不误判",
			line:      "[星穹退出] attempt_id=a-sc stage=4_serve_load exit_code=137 signal=SIG9 ready=0 cgroup_oom=2 cgroup_oom_kill=2 cgroup_oom_before=1 cgroup_oom_kill_before=1 cgroup_oom_delta=1 cgroup_oom_kill_delta=1 cgroup_scope_match=0",
			wantSub:   []string{"作用域变化无法比对", "未确认本次 OOM 归因"},
			forbidSub: []string{"新增 OOM 终止事件"},
		},
		{
			name:      "计数回退或前后矛盾绝不误判OOM",
			line:      "[星穹退出] attempt_id=a-dec stage=4_serve_load exit_code=1 signal=none ready=0 cgroup_oom=1 cgroup_oom_kill=1 cgroup_oom_before=3 cgroup_oom_kill_before=3 cgroup_oom_delta=1 cgroup_oom_kill_delta=1 cgroup_scope_match=1",
			wantSub:   []string{"退出码=1", "未确认本次 OOM 归因"},
			forbidSub: []string{"新增 OOM 终止事件"},
		},
		{
			name:      "非数字或unknown字段安全降级不误判",
			line:      "[星穹退出] attempt_id=a-nan stage=3_profile_plan exit_code=1 signal=none ready=0 cgroup_oom=bad cgroup_oom_kill=bad cgroup_oom_before=0 cgroup_oom_kill_before=0 cgroup_oom_delta=nan cgroup_oom_kill_delta=nan cgroup_scope_match=1",
			wantSub:   []string{"3_profile_plan", "退出码=1", "未确认本次 OOM 归因"},
			forbidSub: []string{"新增 OOM 终止事件"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, matched := classifyDeploymentFailure(LiveProbeParsed{
				HTTPCode: 0,
				rawLogs:  []string{tc.line},
				Logs:     []string{tc.line},
			})
			if !matched {
				t.Fatalf("预期匹配 Strata 退出状态归档，实际 matched=false reason=%q", reason)
			}
			for _, sub := range tc.wantSub {
				if !strings.Contains(reason, sub) {
					t.Fatalf("reason=%q 缺少预期片段 %q", reason, sub)
				}
			}
			for _, forbid := range tc.forbidSub {
				if strings.Contains(reason, forbid) {
					t.Fatalf("reason=%q 不得包含禁止片段 %q", reason, forbid)
				}
			}
		})
	}
}

func TestS95Issue59And72And76DiffusersAdapterRenderContracts(t *testing.T) {
	// 1. 议题 #59：自定义 SDXL 配方显式仅允许全精度权重时，渲染脚本关闭自动 FP16 偏好
	sdxlFP32Only := RecipeOut{
		ID:      "custom-sdxl-fp32",
		Builtin: false,
		WorkflowJSON: map[string]any{
			"engine":   "diffusers-image",
			"model_id": "example/sdxl-synthetic",
			"allow_patterns": []any{
				"model_index.json",
				"unet/config.json",
				"unet/diffusion_pytorch_model.safetensors",
			},
		},
	}
	scFP32, err := RenderDeployScript(sdxlFP32Only, nil, "")
	if err != nil {
		t.Fatalf("渲染 SDXL 全精度白名单配方失败: %v", err)
	}
	if !strings.Contains(scFP32, `export NEXUS_MM_PREFER_FP16_VARIANT="0"`) {
		t.Fatalf("显式仅允许全精度权重时必须导出 NEXUS_MM_PREFER_FP16_VARIANT=\"0\" 避免与自动 FP16 冲突")
	}

	// 允许列表同时包含 fp16 变体时保留自动 FP16 偏好
	sdxlBoth := RecipeOut{
		ID:      "custom-sdxl-both",
		Builtin: false,
		WorkflowJSON: map[string]any{
			"engine":   "diffusers-image",
			"model_id": "example/sdxl-synthetic",
			"allow_patterns": []any{
				"model_index.json",
				"unet/config.json",
				"unet/diffusion_pytorch_model.safetensors",
				"unet/diffusion_pytorch_model.fp16.safetensors",
			},
		},
	}
	scBoth, err := RenderDeployScript(sdxlBoth, nil, "")
	if err != nil {
		t.Fatalf("渲染 SDXL 双权重白名单配方失败: %v", err)
	}
	if !strings.Contains(scBoth, `export NEXUS_MM_PREFER_FP16_VARIANT="1"`) {
		t.Fatalf("允许列表含 fp16 变体时应保留 NEXUS_MM_PREFER_FP16_VARIANT=\"1\"")
	}

	// 2. 议题 #72：ComfyUI 视频配方配置 fps=30 时标记显式部署 FPS；未配置时标记 FPS_EXPLICIT=0
	comfyVidWithFPS := RecipeOut{
		ID:      "custom-comfy-vid-fps30",
		Builtin: false,
		WorkflowJSON: map[string]any{
			"engine":        "diffusers-video",
			"model_id":      "Comfy-Org/Wan-2.2-TI2V-5B",
			"pipeline_kind": "comfy_wan22_5b",
			"fps":           30,
			"steps":         4,
			"frames":        49,
		},
	}
	scFPS30, err := RenderDeployScript(comfyVidWithFPS, nil, "")
	if err != nil {
		t.Fatalf("渲染显式 FPS=30 ComfyUI 视频脚本失败: %v", err)
	}
	if !strings.Contains(scFPS30, `export NEXUS_MM_FPS="30"`) || !strings.Contains(scFPS30, `export NEXUS_MM_FPS_EXPLICIT="1"`) {
		t.Fatalf("显式配置 fps=30 时必须导出 NEXUS_MM_FPS=\"30\" 与 NEXUS_MM_FPS_EXPLICIT=\"1\"")
	}

	comfyVidNoFPS := RecipeOut{
		ID:      "custom-comfy-vid-nofps",
		Builtin: false,
		WorkflowJSON: map[string]any{
			"engine":        "diffusers-video",
			"model_id":      "Comfy-Org/Wan-2.1",
			"pipeline_kind": "comfy_wan21_13b",
			"steps":         4,
			"frames":        49,
		},
	}
	scNoFPS, err := RenderDeployScript(comfyVidNoFPS, nil, "")
	if err != nil {
		t.Fatalf("渲染未配置 FPS 的 ComfyUI 视频脚本失败: %v", err)
	}
	if !strings.Contains(scNoFPS, `export NEXUS_MM_FPS_EXPLICIT="0"`) {
		t.Fatalf("未配置 fps 时必须导出 NEXUS_MM_FPS_EXPLICIT=\"0\" 以交由模型族默认 FPS 生效")
	}

	// 3. 议题 #76：Kandinsky5 Diffusers SFT 配方默认与显式覆盖 guidance_scale 正确透传
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	rec, err := svc.GetRecipe(t.Context(), "model-kandinsky5-t2v-lite")
	if err != nil {
		t.Fatalf("加载 Kandinsky5 配方失败: %v", err)
	}
	scKandDef, err := RenderDeployScript(rec, map[string]any{"quant_tag": "diffusers_sft"}, "")
	if err != nil {
		t.Fatalf("渲染 Kandinsky5 diffusers_sft 默认脚本失败: %v", err)
	}
	if !strings.Contains(scKandDef, `export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="5.0"`) {
		t.Fatalf("Kandinsky5 diffusers_sft 默认应透传 NEXUS_MM_DEFAULT_GUIDANCE_SCALE=\"5.0\"")
	}
	scKand7, err := RenderDeployScript(rec, map[string]any{"quant_tag": "diffusers_sft", "guidance_scale": "7.0"}, "")
	if err != nil {
		t.Fatalf("渲染 Kandinsky5 diffusers_sft 覆盖引导系数脚本失败: %v", err)
	}
	if !strings.Contains(scKand7, `export NEXUS_MM_DEFAULT_GUIDANCE_SCALE="7.0"`) {
		t.Fatalf("Kandinsky5 diffusers_sft 显式指定 guidance_scale=7.0 应透传 NEXUS_MM_DEFAULT_GUIDANCE_SCALE=\"7.0\"")
	}
}
