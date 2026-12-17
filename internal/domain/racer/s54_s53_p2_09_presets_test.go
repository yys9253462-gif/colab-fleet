package racer

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// TestS54S53P209CreatePresetRejectsImpossibleTiersAndNegativeVRAM 验证 S53-P2-09：
// 保存抢卡策略预设必须同步接入 R01 档位与显存下限兼容性校验，拦截负显存下限、负轮数与必败档位组合。
func TestS54S53P209CreatePresetRejectsImpossibleTiersAndNegativeVRAM(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()

	invalidCases := []struct {
		name string
		req  CreatePresetRequest
	}{
		{"负显存下限", CreatePresetRequest{Name: "负显存", GPUTiers: []string{"T4-16GB"}, MinVRAMGB: -4}},
		{"负最大轮数", CreatePresetRequest{Name: "负轮数", GPUTiers: []string{"T4-16GB"}, MaxRounds: -1}},
		{"T4 配 40GB 下限必败", CreatePresetRequest{Name: "T4配40G", GPUTiers: []string{"T4-16GB"}, MinVRAMGB: 40}},
		{"L4与A100-40 配 48GB 下限必败", CreatePresetRequest{Name: "小卡配48G", GPUTiers: []string{"L4-24GB", "A100-40GB"}, MinVRAMGB: 48}},
		{"TPU 配 16GB 下限必败", CreatePresetRequest{Name: "TPU配16G", GPUTiers: []string{"V5E1"}, MinVRAMGB: 16}},
		{"仅 NONE 不可申请", CreatePresetRequest{Name: "空档位", GPUTiers: []string{"NONE"}, MinVRAMGB: 0}},
	}
	for _, tc := range invalidCases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := env.svc.CreatePreset(ctx, tc.req, "test"); !errors.Is(err, ErrInvalidRacerInput) {
				t.Fatalf("无效预设 %q 应返回 ErrInvalidRacerInput，实际 err=%v", tc.name, err)
			}
		})
	}

	all, err := env.svc.ListPresets(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 0 {
		t.Fatalf("无效预设不应落库，实际落库 %d 条：%+v", len(all), all)
	}

	// 验证 HTTP 接口 POST /api/racer/presets 返回 400。
	body, _ := json.Marshal(CreatePresetRequest{Name: "接口无效预设", GPUTiers: []string{"T4-16GB"}, MinVRAMGB: 40})
	req := httptest.NewRequest(http.MethodPost, "/api/racer/presets", bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+env.token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	env.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("无效预设经 HTTP 接口应返回 400，实际 %d body=%s", rec.Code, rec.Body.String())
	}
}

// TestS54S53P209CreatePresetAcceptsAndNormalizesValidTiers 验证合法预设正常保存并剔除无法通过验收的冗余低显存档位。
func TestS54S53P209CreatePresetAcceptsAndNormalizesValidTiers(t *testing.T) {
	env := newRacerTestEnv(t, nil, nil)
	ctx := t.Context()

	got, err := env.svc.CreatePreset(ctx, CreatePresetRequest{
		Name:      "大显存混合",
		GPUTiers:  []string{"A100-80GB", "T4-16GB"},
		MinVRAMGB: 48,
	}, "test")
	if err != nil {
		t.Fatalf("合法预设保存失败：%v", err)
	}
	if !slices.Equal(got.GPUTiers, []string{"A100-80GB"}) {
		t.Fatalf("预设应按 R01 过滤不达标低显存档位，实际 %v", got.GPUTiers)
	}

	got2, err := env.svc.CreatePreset(ctx, CreatePresetRequest{
		Name:      "常规多档",
		GPUTiers:  []string{"A100-40GB", "L4-24GB"},
		MinVRAMGB: 24,
	}, "test")
	if err != nil {
		t.Fatalf("常规预设保存失败：%v", err)
	}
	if !slices.Equal(got2.GPUTiers, []string{"A100-40GB", "L4-24GB"}) {
		t.Fatalf("达标档位顺序与内容被意外修改：%v", got2.GPUTiers)
	}
}
