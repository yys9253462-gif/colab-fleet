// 本文件验证「我的音色」：WAV 校验、增删查、按音色名合成时只路由到支持克隆的内置模型并把参考录音下发。
package gateway_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

func testWAV(seconds float64, rate int) []byte {
	n := int(seconds * float64(rate))
	data := make([]byte, n*2)
	var b bytes.Buffer
	b.WriteString("RIFF")
	_ = binary.Write(&b, binary.LittleEndian, uint32(36+len(data)))
	b.WriteString("WAVEfmt ")
	_ = binary.Write(&b, binary.LittleEndian, uint32(16))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint16(1))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate))
	_ = binary.Write(&b, binary.LittleEndian, uint32(rate*2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(2))
	_ = binary.Write(&b, binary.LittleEndian, uint16(16))
	b.WriteString("data")
	_ = binary.Write(&b, binary.LittleEndian, uint32(len(data)))
	b.Write(data)
	return b.Bytes()
}

func TestR18VoiceProfileValidationAndCRUD(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	ctx := context.Background()
	good := base64.StdEncoding.EncodeToString(testWAV(8, 24000))
	for _, bad := range []gateway.VoiceCreateInput{
		{Name: "alloy", AudioB64: good},
		{Name: "zf_xiaobei", AudioB64: good},
		{Name: "带空格 的名字", AudioB64: good},
		{Name: "短录音", AudioB64: base64.StdEncoding.EncodeToString(testWAV(1, 24000))},
		{Name: "长录音", AudioB64: base64.StdEncoding.EncodeToString(testWAV(40, 16000))},
		{Name: "不是wav", AudioB64: base64.StdEncoding.EncodeToString([]byte("ID3 not a wav file at all......................"))},
	} {
		if _, err := h.gwSvc.CreateVoice(ctx, bad); !errors.Is(err, gateway.ErrInvalidRequest) {
			t.Fatalf("应拒绝 %q: %v", bad.Name, err)
		}
	}
	v, err := h.gwSvc.CreateVoice(ctx, gateway.VoiceCreateInput{Name: "我的声音", RefText: "这是参考文字", AudioB64: good})
	if err != nil || v.DurationSec != 8 || v.SampleRate != 24000 {
		t.Fatalf("创建音色失败: %+v err=%v", v, err)
	}
	if _, err := h.gwSvc.CreateVoice(ctx, gateway.VoiceCreateInput{Name: "我的声音", AudioB64: good}); !errors.Is(err, gateway.ErrInvalidRequest) {
		t.Fatalf("同名音色应被拒绝: %v", err)
	}
	list, _ := h.gwSvc.ListVoices(ctx)
	if len(list) != 1 || list[0].Name != "我的声音" {
		t.Fatalf("列表异常: %+v", list)
	}
	if err := h.gwSvc.DeleteVoice(ctx, v.ID); err != nil {
		t.Fatal(err)
	}
	if list, _ := h.gwSvc.ListVoices(ctx); len(list) != 0 {
		t.Fatal("删除后不应再能查到音色")
	}
}

func TestR18SpeechWithClonedVoiceForwardsReference(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)
	var got map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&got)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testWAV(1, 16000))
	}))
	defer srv.Close()
	h.seedDeployment(t, "node-vox", "G4-Blackwell-96GB", srv.URL, "openbmb/VoxCPM2", "openai-audio", "live", "", 12.35, 800)
	h.seedDeployment(t, "node-kok", "G4-Blackwell-96GB", srv.URL, "hexgrad/Kokoro-82M", "openai-audio", "live", "", 12.35, 800)
	now := core.UTCNowISO()
	if _, err := h.store.SQL.Exec(`INSERT INTO recipes (id,name,category,description,builtin,workflow_json,extracted_params_json,created_at,updated_at) VALUES ('rcp-builtin-audio','内置语音','audio','',1,'{}','[]',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET recipe_id='rcp-builtin-audio'`); err != nil {
		t.Fatal(err)
	}
	wav := testWAV(6, 24000)
	if _, err := h.gwSvc.CreateVoice(context.Background(), gateway.VoiceCreateInput{Name: "老板的声音", RefText: "大家好", AudioB64: base64.StdEncoding.EncodeToString(wav)}); err != nil {
		t.Fatal(err)
	}
	call := func(model string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"`+model+`","input":"欢迎光临","voice":"老板的声音","response_format":"wav"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		return rec
	}
	if rec := call("openbmb/VoxCPM2"); rec.Code != http.StatusOK {
		t.Fatalf("克隆合成失败: %d %s", rec.Code, rec.Body.String())
	}
	if got["voice"] != "default" || got["reference_text"] != "大家好" || got["reference_audio_b64"] != base64.StdEncoding.EncodeToString(wav) {
		t.Fatalf("未下发参考录音: voice=%v text=%v hasAudio=%v", got["voice"], got["reference_text"], got["reference_audio_b64"] != nil)
	}
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET runtime_tuning_json = '{"voice":"老板的声音"}'`); err != nil {
		t.Fatal(err)
	}
	got = nil
	req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", strings.NewReader(`{"model":"openbmb/VoxCPM2","input":"示例"}`))
	req.Header.Set("Authorization", "Bearer "+apiKey)
	rec := httptest.NewRecorder()
	h.router.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || got["reference_text"] != "大家好" {
		t.Errorf("热调默认音色未查库，状态 %d", rec.Code)
	}

	if rec := call("hexgrad/Kokoro-82M"); rec.Code != http.StatusUnprocessableEntity || !strings.Contains(rec.Body.String(), "voice_clone_unsupported") {
		t.Fatalf("不支持克隆的模型应返回 422: %d %s", rec.Code, rec.Body.String())
	}
}
