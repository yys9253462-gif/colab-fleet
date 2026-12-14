package recipes

import (
	"errors"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"strings"
	"testing"
)

func TestR35TuningBoundsAndAudit(t *testing.T) {
	s, store, _, _, _, dep := tuningFixture(t)
	ctx := t.Context()
	badPreset := "not-a-preset"
	badResolution := "8192x1024"
	for _, cfg := range []RuntimeTuningConfig{{Preset: &badPreset}, {Resolution: &badResolution}} {
		if _, err := s.ReconfigureDeployment(ctx, dep.ID, DeploymentReconfigureRequest{RuntimeTuning: &cfg}, "", "test"); !errors.Is(err, ErrBadRequest) {
			t.Errorf("越界热调被接受 %v", err)
		}
	}
	v := " WAV "
	cfg := RuntimeTuningConfig{ResponseFormat: &v}
	if err := validateRuntimeTuning(&cfg, "audio-speech"); err != nil || *cfg.ResponseFormat != "wav" {
		t.Errorf("大写音频格式未归一 %v", err)
	}
	steps := 31
	req := DeploymentReconfigureRequest{RuntimeTuning: &RuntimeTuningConfig{Steps: &steps}}
	before := readTuningState(t, store, dep.ID)
	res, err := s.ReconfigureDeployment(ctx, dep.ID, req, "", "test")
	after := readTuningState(t, store, dep.ID)
	if err != nil || res.Restarted || after.successes != before.successes+1 {
		t.Error("免重启热调未独立审计", err)
	}
	if _, err := store.SQL.Exec("UPDATE recipe_deployments SET gateway_protocol='unsupported' WHERE id=?", dep.ID); err != nil {
		t.Fatal(err)
	}
	if _, err = s.ReconfigureDeployment(ctx, dep.ID, req, "", "test"); !errors.Is(err, ErrBadRequest) {
		t.Error("不支持协议允许热调", err)
	}
	if got := readTuningState(t, store, dep.ID); got != after {
		t.Fatal("被拒请求更改了部署")
	}
}
func TestR35RecipeSizing(t *testing.T) {
	s, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	bad := -1.0
	req := RecipeImportRequest{Name: "测试", WorkflowJSON: map[string]any{"model_id": "org/demo"}, ParamsB: bad}
	if _, err := s.ImportCustomRecipe(ctx, req, "test"); !errors.Is(err, ErrBadRequest) {
		t.Error("导入允许负数参数量", err)
	}
	req.Name = "测试2"
	req.ParamsB = 0
	rec, err := s.ImportCustomRecipe(ctx, req, "test")
	if err != nil {
		t.Fatal(err)
	}
	large := strings.Repeat("a", 256*1024)
	for _, patch := range []RecipePatchRequest{{ParamsB: &bad}, {StartCommand: &large}} {
		if _, err := s.UpdateCustomRecipe(ctx, rec.ID, patch, "test"); !errors.Is(err, ErrBadRequest) {
			t.Error("越界更新未拦截", err)
		}
	}
}
