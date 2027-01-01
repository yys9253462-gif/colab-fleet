package recipes

import (
	"errors"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

// TestS93Issue2StrataNativeSpecGuardAndFailureClassification 覆盖 Issue #2 后端全部预检与诊断归因护栏：
// 1. 部署与重配预检对 q4_lite / qwen38 传 spec_mode=off 返回 ErrBadRequest（绝不静默覆盖），放行 auto/mtp 与非 native 家族；
// 2. 失败分类器精准识别 native IQ 参数契约报错、--expert-profile 缺失、[星穹退出] 阶段/退出码/信号（且 137+cgroup_oom_kill=0 绝不武断归因 OOM）。
func TestS93Issue2StrataNativeSpecGuardAndFailureClassification(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()

	for _, rid := range []string{
		"model-qwen4-35b-a3b-strata",
		"model-qwen4-35b-a3b-uncensored-strata",
		"model-qwen38-flash-next-125b-strata",
		"model-qwen38-flash-next-125b-uncensored-strata",
	} {
		rec, err := svc.GetRecipe(ctx, rid)
		if err != nil {
			t.Fatalf("加载内置配方 %s 失败: %v", rid, err)
		}
		// 显式关闭 spec_mode=off 必须在前置预检被硬拦截，不静默改写
		if err := validateStrataNativeSpecMode(rec, map[string]any{"spec_mode": "off"}); !errors.Is(err, ErrBadRequest) || !strings.Contains(err.Error(), "--spec >= 2") {
			t.Fatalf("配方 %s 传 spec_mode=off 必须返回 ErrBadRequest 并指明 --spec >= 2，实际 err=%v", rid, err)
		}
		// auto / mtp 正常放行
		for _, okMode := range []string{"auto", "mtp"} {
			if err := validateStrataNativeSpecMode(rec, map[string]any{"spec_mode": okMode}); err != nil {
				t.Fatalf("配方 %s 传 spec_mode=%s 应放行，实际 err=%v", rid, okMode, err)
			}
		}
	}

	// 非 native 家族（如 nemochonk/hy4）允许 spec_mode=off
	for _, rid := range []string{"model-nemochonk-nano-95b-strata", "model-hy41-flash-155b-strata"} {
		rec, err := svc.GetRecipe(ctx, rid)
		if err != nil {
			t.Fatalf("加载非 native 配方 %s 失败: %v", rid, err)
		}
		if err := validateStrataNativeSpecMode(rec, map[string]any{"spec_mode": "off"}); err != nil {
			t.Fatalf("非 native 配方 %s 允许 spec_mode=off，实际 err=%v", rid, err)
		}
	}

	// 失败分类器回归
	cases := []struct {
		name        string
		logs        []string
		wantSub     string
		forbidSub   string
		wantMatched bool
	}{
		{
			name: "独立engine日志出现native_IQ_pack契约报错",
			logs: []string{
				"[阶段 4/4] 正在载入模型并启动 Strata 本地回环服务...",
				"--- 引擎日志末尾 ---",
				"strata generate: [native IQ pack] is a native (IQ) pack: it needs --native SHARD1, --spec T (T >= 2) and --prefill CHUNK",
				"[星穹退出] attempt_id=a1 stage=4_serve_load exit_code=2 signal=none ready=0 cgroup_oom=0 cgroup_oom_kill=0",
			},
			wantSub:     "Strata native 索引包启动参数不满足引擎契约",
			wantMatched: true,
		},
		{
			name: "独立engine日志缺少expert_profile",
			logs: []string{
				"strata serve: verify: needs the profile-filled VRAM expert tier (--expert-profile and --expert-cache)",
			},
			wantSub:     "缺少热专家轮廓表",
			wantMatched: true,
		},
		{
			name: "退出码137但cgroup_oom_kill为0不得武断归因OOM",
			logs: []string{
				"[星穹退出] attempt_id=a2 stage=4_serve_load exit_code=137 signal=SIG9 ready=0 cgroup_oom=0 cgroup_oom_kill=0",
			},
			wantSub:     "退出码=137",
			forbidSub:   "系统内存不足",
			wantMatched: true,
		},
		{
			name: "窗口内cgroup_oom_kill净增大于0明确报告本窗口新增OOM事件",
			logs: []string{
				"[星穹退出] attempt_id=a3 stage=4_serve_load exit_code=137 signal=SIG9 ready=0 cgroup_oom=2 cgroup_oom_kill=2 cgroup_oom_before=1 cgroup_oom_kill_before=1 cgroup_oom_delta=1 cgroup_oom_kill_delta=1 cgroup_scope_match=1",
			},
			wantSub:     "新增 OOM 终止事件",
			wantMatched: true,
		},
		{
			name: "阶段3离线计划拒绝保留精确阶段与退出码",
			logs: []string{
				"[星穹退出] attempt_id=a4 stage=3_profile_plan exit_code=1 signal=none ready=0 cgroup_oom=unknown cgroup_oom_kill=unknown",
			},
			wantSub:     "3_profile_plan",
			forbidSub:   "系统内存不足",
			wantMatched: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reason, matched := classifyDeploymentFailure(LiveProbeParsed{HTTPCode: 0, rawLogs: tc.logs, Logs: tc.logs})
			if matched != tc.wantMatched {
				t.Fatalf("matched=%v want=%v reason=%q", matched, tc.wantMatched, reason)
			}
			if !strings.Contains(reason, tc.wantSub) {
				t.Fatalf("reason=%q 未包含预期 %q", reason, tc.wantSub)
			}
			if tc.forbidSub != "" && strings.Contains(reason, tc.forbidSub) {
				t.Fatalf("reason=%q 不应包含禁止文案 %q", reason, tc.forbidSub)
			}
		})
	}
}
