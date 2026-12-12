package gateway_test

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// 控制面与网关读写同一数据库，但各自持有内存缓存。检查模型真正收到的内容。
func TestVoiceChangesReachAnotherGateway(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	control := gateway.NewService(h.store)
	key := createTestAPIKey(t, h)
	forwarded := make(chan map[string]any, 4)
	model := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var payload map[string]any
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error("上游收到无效的请求体")
		}
		forwarded <- payload
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testWAV(1, 16000))
	}))
	defer model.Close()
	h.seedDeployment(t, "node-cache", "G4-Blackwell-96GB", model.URL, "openbmb/VoxCPM2", "openai-audio", "live", "", 12.35, 800)
	now := core.UTCNowISO()
	if _, err := h.store.SQL.Exec(`INSERT INTO recipes (id,name,category,description,builtin,workflow_json,extracted_params_json,created_at,updated_at)
		VALUES ('voice-cache','演练语音','audio','',1,'{}','[]',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SQL.Exec("UPDATE recipe_deployments SET recipe_id='voice-cache'"); err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	create := func(name, text string, seconds float64) (string, string) {
		t.Helper()
		audio := base64.StdEncoding.EncodeToString(testWAV(seconds, 16000))
		v, err := control.CreateVoice(ctx, gateway.VoiceCreateInput{Name: name, RefText: text, AudioB64: audio})
		if err != nil {
			t.Fatal(err)
		}
		return v.ID, audio
	}
	check := func(name, audio, text, lora string) {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"演练","voice":"`+name+`","response_format":"wav"}`))
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		var got map[string]any
		select {
		case got = <-forwarded:
		default:
		}
		if audio == "" && lora == "" && rec.Code == http.StatusUnprocessableEntity && got == nil {
			return // 模型不接受未注册的自定义音色名。
		}
		gotAudio, _ := got["reference_audio_b64"].(string)
		gotText, _ := got["reference_text"].(string)
		gotLora, _ := got["lora_id"].(string)
		if rec.Code != http.StatusOK || got == nil || gotAudio != audio || gotText != text || gotLora != lora {
			t.Errorf("%s：HTTP %d，实际/期望参考录音长度 %d/%d，文字匹配 %t，训练音色匹配 %t", name, rec.Code, len(gotAudio), len(audio), gotText == text, gotLora == lora)
		}
	}
	remove := func(id string) {
		t.Helper()
		if err := control.DeleteVoice(ctx, id); err != nil {
			t.Fatal(err)
		}
	}
	check("新建后可见", "", "", "")
	_, created := create("新建后可见", "第一次", 4)
	check("新建后可见", created, "第一次", "")

	id, original := create("删除后不可用", "删除前", 4)
	check("删除后不可用", original, "删除前", "")
	remove(id)
	check("删除后不可用", "", "", "")

	id, original = create("同名重建A", "甲", 5)
	check("同名重建a", original, "甲", "")
	remove(id)
	_, replacement := create("同名重建a", "乙", 6)
	check("同名重建A", replacement, "乙", "")
	check("同名重建A", replacement, "乙", "")

	id, original = create("同名换类型", "使用录音", 7)
	check("同名换类型", original, "使用录音", "")
	remove(id)
	trained, err := control.RegisterTrainedVoice(ctx, gateway.NewVoiceID(), "同名换类型", "合成测试", "voxcpm2", nil)
	if err != nil {
		t.Fatal(err)
	}
	check("同名换类型", "", "", trained.ID)
	remove(trained.ID)
	check("同名换类型", "", "", "")
}
