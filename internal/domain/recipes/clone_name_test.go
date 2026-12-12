package recipes

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
)

func TestRecipeNamesCountCharacters(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	name := strings.Repeat("模型", 50)
	in := RecipeImportRequest{Name: name, WorkflowJSON: map[string]any{"model_id": "demo/model"}}
	if got, err := svc.ImportCustomRecipe(ctx, in, "test"); err != nil || got.Name != name {
		t.Errorf("100 个汉字的配方名称导入失败：%v", err)
	}
	in.Name += "多"
	if _, err := svc.ImportCustomRecipe(ctx, in, "test"); !errors.Is(err, ErrBadRequest) {
		t.Error("101 字的配方名称未拒绝")
	}
	in.Name = "短名"
	created, err := svc.ImportCustomRecipe(ctx, in, "test")
	if err != nil {
		t.Fatal(err)
	}
	name = strings.Repeat("语音", 49) + "2号"
	if got, err := svc.UpdateCustomRecipe(ctx, created.ID, RecipePatchRequest{Name: &name}, "test"); err != nil || got.Name != name {
		t.Errorf("100 字的配方名称更新失败：%v", err)
	}
	name += "多"
	if _, err := svc.UpdateCustomRecipe(ctx, created.ID, RecipePatchRequest{Name: &name}, "test"); !errors.Is(err, ErrBadRequest) {
		t.Error("更新时接受了 101 字的配方名")
	}
}

func TestRepeatedClonesRespectNameLimit(t *testing.T) {
	svc, _, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	want := strings.Repeat("星", 100)
	seen := map[string]bool{}
	for i := 1; i <= 52; i++ {
		clone, err := svc.CloneRecipeWithName(ctx, "model-qwen4-35b-a3b-fp8", want, "test")
		if err != nil {
			t.Fatal(err)
		}
		actual := clone.Recipe.Name
		if seen[actual] || utf8.RuneCountInString(actual) > 100 || !utf8.ValidString(actual) {
			t.Errorf("第 %d 个同名副本，名称长度 %d 字，重复 %t", i, utf8.RuneCountInString(actual), seen[actual])
		}
		if i == 1 && actual != want {
			t.Error("首个副本名称被截短")
		}
		if i == 2 && !strings.HasSuffix(actual, " #2") {
			t.Error("重名序号未保留")
		}
		seen[actual] = true
	}
}

func TestConcurrentClonesReserveDistinctNames(t *testing.T) {
	svc, store, _, _, _, _ := setupTestEnv(t, core.ModeSimulation)
	ctx := t.Context()
	const copies = 12
	// 占住唯一写连接，等所有请求读完源配方再放行。
	held, err := store.SQL.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer held.Close()
	base := store.SQL.Stats().WaitCount
	type result struct {
		name string
		err  error
	}
	done := make(chan result, copies)
	for i := 0; i < copies; i++ {
		go func() {
			got, e := svc.CloneRecipeWithName(ctx, "model-qwen4-35b-a3b-fp8", "并发副本", "test")
			done <- result{got.Recipe.Name, e}
		}()
	}
	until := time.Now().Add(5 * time.Second)
	for store.SQL.Stats().WaitCount-base < copies && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	waiting := store.SQL.Stats().WaitCount - base
	held.Close()
	seen := map[string]bool{}
	for i := 0; i < copies; i++ {
		r := <-done
		if r.err != nil {
			t.Errorf("保存失败：%v", r.err)
		}
		seen[r.name] = true
	}
	if waiting < copies {
		t.Fatal("没有同时等到所有克隆请求")
	}
	if len(seen) != copies {
		t.Fatalf("并发保存 %d 份却只有 %d 个不同名称", copies, len(seen))
	}
	for i := 1; i <= copies; i++ {
		name := "并发副本"
		if i > 1 {
			name += fmt.Sprintf(" #%d", i)
		}
		if !seen[name] {
			t.Fatalf("缺少 %s", name)
		}
	}
}
