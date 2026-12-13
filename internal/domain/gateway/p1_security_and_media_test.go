// 本文件验证统一网关关键安全修复与多模态行为回归：
// 1. P1-19：局部更新密钥传入空权限数组拒绝静默提权，严格返回 400 中文错误；
// 2. P2：图像与视频响应严格校验安全媒体类型白名单并移除矢量图放行，彻底封堵多态视频穿透；
// 3. P2：语音合成多节点故障切换按实际命中部署解析默认克隆/训练音色，不写死首节点配置。
package gateway_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/gateway"
)

// TestP119PatchKeyEmptyScopesMustRejectNoEscalation 验证局部更新密钥传入空权限数组必须返回 400，绝不静默提权为含智能体协议权限的超级密钥。
func TestP119PatchKeyEmptyScopesMustRejectNoEscalation(t *testing.T) {
	h := newGatewayHarness(t, core.ModeSimulation)
	ctx := context.Background()

	// 创建仅具备 images 单一权限的受限密钥。
	created, err := h.gwSvc.CreateKey(ctx, gateway.GatewayKeyCreateInput{
		Name:   "仅图像受限密钥",
		Scopes: []string{"images"},
	})
	if err != nil {
		t.Fatalf("创建受限密钥失败: %v", err)
	}

	patchHTTP := func(rawBody string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch, "/api/gateway/keys/"+created.Key.ID, strings.NewReader(rawBody))
		req.Header.Set("Authorization", "Bearer "+h.adminToken)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		return rec
	}

	// 1. 通过 HTTP PATCH 显式传入 {"scopes":[]} 必须直接返回 400 且包含明确中文报错。
	recEmpty := patchHTTP(`{"scopes":[]}`)
	if recEmpty.Code != http.StatusBadRequest {
		t.Fatalf("局部更新传入空权限数组应返回 400，实际 %d body=%s", recEmpty.Code, recEmpty.Body.String())
	}
	if !strings.Contains(recEmpty.Body.String(), "请至少保留一项访问权限范围") {
		t.Fatalf("空权限数组 400 响应缺少预期中文提示，实际 body=%s", recEmpty.Body.String())
	}

	// 2. 传入仅包含空白字符串的权限数组同样必须返回 400。
	recBlank := patchHTTP(`{"scopes":["", "   "]}`)
	if recBlank.Code != http.StatusBadRequest || !strings.Contains(recBlank.Body.String(), "请至少保留一项访问权限范围") {
		t.Fatalf("全空白权限数组应返回 400 中文提示，实际 %d body=%s", recBlank.Code, recBlank.Body.String())
	}

	// 3. 核验密钥权限未被静默提权，仍仅限 images 且严禁访问 mcp 与 chat。
	stored, err := h.gwSvc.GetKey(ctx, created.Key.ID)
	if err != nil {
		t.Fatalf("回读受限密钥失败: %v", err)
	}
	if !slices.Equal(stored.Scopes, []string{"images"}) {
		t.Fatalf("空数组失败后原密钥权限范围被意外篡改: %+v", stored.Scopes)
	}
	if _, err := h.gwSvc.VerifyGatewayKey(ctx, created.RawKey, "mcp"); !errors.Is(err, gateway.ErrKeyScopeDenied) {
		t.Fatalf("原仅图像密钥绝不能获得 mcp 权限，实际 err=%v", err)
	}
	if _, err := h.gwSvc.VerifyGatewayKey(ctx, created.RawKey, "chat"); !errors.Is(err, gateway.ErrKeyScopeDenied) {
		t.Fatalf("原仅图像密钥绝不能获得 chat 权限，实际 err=%v", err)
	}

	// 4. 直接服务层调用传入非空零长切片同样拒绝。
	if _, err := h.gwSvc.UpdateKey(ctx, created.Key.ID, gateway.GatewayKeyPatchInput{Scopes: []string{}}); !errors.Is(err, gateway.ErrInvalidRequest) || !strings.Contains(err.Error(), "请至少保留一项访问权限范围") {
		t.Fatalf("服务层 UpdateKey 传空切片应报 ErrInvalidRequest，实际 %v", err)
	}

	// 5. 省略 scopes 字段仅改名时保持原权限不变；合法缩小/变更权限正常生效。
	recRename := patchHTTP(`{"name":"仅图像受限密钥-改名"}`)
	if recRename.Code != http.StatusOK {
		t.Fatalf("省略 scopes 仅改名应成功返回 200，实际 %d body=%s", recRename.Code, recRename.Body.String())
	}
	storedAfterRename, _ := h.gwSvc.GetKey(ctx, created.Key.ID)
	if !slices.Equal(storedAfterRename.Scopes, []string{"images"}) {
		t.Fatalf("仅改名不应改动原有 scopes: %+v", storedAfterRename.Scopes)
	}

	recValidUpdate := patchHTTP(`{"scopes":["images","audio"]}`)
	if recValidUpdate.Code != http.StatusOK {
		t.Fatalf("更新合法 scopes 应返回 200，实际 %d body=%s", recValidUpdate.Code, recValidUpdate.Body.String())
	}
	storedAfterValid, _ := h.gwSvc.GetKey(ctx, created.Key.ID)
	if !slices.Equal(storedAfterValid.Scopes, []string{"images", "audio"}) {
		t.Fatalf("合法更新后 scopes 未生效: %+v", storedAfterValid.Scopes)
	}

	// 6. 创建密钥接口显式传入空权限数组同样拒绝静默提权。
	reqCreateEmpty := httptest.NewRequest(http.MethodPost, "/api/gateway/keys", strings.NewReader(`{"name":"空权限创建测试","scopes":[]}`))
	reqCreateEmpty.Header.Set("Authorization", "Bearer "+h.adminToken)
	reqCreateEmpty.Header.Set("Content-Type", "application/json")
	recCreateEmpty := httptest.NewRecorder()
	h.router.ServeHTTP(recCreateEmpty, reqCreateEmpty)
	if recCreateEmpty.Code != http.StatusBadRequest || !strings.Contains(recCreateEmpty.Body.String(), "请至少保留一项访问权限范围") {
		t.Fatalf("创建密钥显式传空 scopes 应返 400，实际 %d body=%s", recCreateEmpty.Code, recCreateEmpty.Body.String())
	}
}

// buildMinimalValidOggPage 构造符合 RFC 3533 规范的最小 Ogg 起始页字节流，用于验证合法 video/ogg 放行。
func buildMinimalValidOggPage() []byte {
	page := make([]byte, 32)
	copy(page[0:4], "OggS")
	page[4] = 0x00 // 规范版本号 0
	page[5] = 0x02 // 起始页标志 BOS
	page[26] = 1   // 分段计数 = 1
	page[27] = 4   // 首段长度 = 4
	copy(page[28:32], []byte{0x80, 't', 'h', 'e'})
	return page
}

// TestP2MediaResponseBlocksSVGAndPolyglotMimeType 验证移除 SVG 放行并严格执行图像/视频安全媒体类型白名单，彻底拦截多态视频。
func TestP2MediaResponseBlocksSVGAndPolyglotMimeType(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	apiKey := createTestAPIKey(t, h)

	type mockReply struct {
		contentType string
		body        []byte
	}
	replies := make(chan mockReply, 1)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		rep := <-replies
		w.Header().Set("Content-Type", rep.contentType)
		_, _ = w.Write(rep.body)
	}))
	defer upstream.Close()

	h.seedDeployment(t, "node-img-sec", "GPU", upstream.URL, "test/image-sec", "openai-image", "live", "{}", 1, 100)
	h.seedDeployment(t, "node-vid-sec", "GPU", upstream.URL, "test/video-sec", "openai-video", "live", "{}", 1, 100)

	pngBytes := readSimulationSample(t, "simulation.png")
	mp4Bytes := readSimulationSample(t, "simulation.mp4")
	jpegBytes := []byte{0xff, 0xd8, 0xff, 0xe0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00, 0xff, 0xd9}
	gifBytes := []byte("GIF89a\x01\x00\x01\x00\x80\x00\x00\x00\x00\x00\xff\xff\xff!\xf9\x04\x01\x00\x00\x00\x00,\x00\x00\x00\x00\x01\x00\x01\x00\x00\x02\x02D\x01\x00;")
	webpBytes := []byte{'R', 'I', 'F', 'F', 0x1a, 0x00, 0x00, 0x00, 'W', 'E', 'B', 'P', 'V', 'P', '8', ' ', 0x0e, 0x00, 0x00, 0x00}
	webmBytes := []byte{0x1a, 0x45, 0xdf, 0xa3, 0x9f, 0x42, 0x86, 0x81, 0x01, 0x42, 0xf7, 0x81, 0x01, 0x42, 0xf2, 0x81, 0x04}
	oggBytes := buildMinimalValidOggPage()
	svgBytes := []byte(`<svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	xmlSVGBytes := []byte(`<?xml version="1.0"?><svg xmlns="http://www.w3.org/2000/svg"><script>alert(1)</script></svg>`)
	polyglotOggHTML := []byte(`OggS<html><body><script>alert('xss')</script></body></html>`)

	b64 := base64.StdEncoding.EncodeToString

	cases := []struct {
		name        string
		path        string
		model       string
		contentType string
		body        []byte
		wantStatus  int
	}{
		// 图像拦截用例：严禁 SVG、非白名单 mime_type 与跨模态类型。
		{"拒绝裸SVG响应", "/v1/images/generations", "test/image-sec", "image/svg+xml", svgBytes, http.StatusBadGateway},
		{"拒绝无类型头SVG响应", "/v1/images/generations", "test/image-sec", "application/octet-stream", svgBytes, http.StatusBadGateway},
		{"拒绝XML包装SVG响应", "/v1/images/generations", "test/image-sec", "application/octet-stream", xmlSVGBytes, http.StatusBadGateway},
		{"拒绝Base64内嵌SVG", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(svgBytes) + `","mime_type":"image/svg+xml"}]}`), http.StatusBadGateway},
		{"拒绝dataURI内嵌SVG", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"url":"data:image/svg+xml;base64,` + b64(svgBytes) + `"}]}`), http.StatusBadGateway},
		{"拒绝PNG配恶意text/html类型", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(pngBytes) + `","mime_type":"text/html"}]}`), http.StatusBadGateway},
		{"拒绝PNG配跨模态video/mp4类型", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(pngBytes) + `","mime_type":"video/mp4"}]}`), http.StatusBadGateway},
		{"拒绝同条目夹带恶意dataURL", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(pngBytes) + `","url":"data:text/html;base64,` + b64([]byte(`<h1>evil</h1>`)) + `"}]}`), http.StatusBadGateway},

		// 图像合法白名单放行用例：PNG / JPEG / WebP / GIF。
		{"放行安全PNG", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(pngBytes) + `","mime_type":"image/png"}]}`), http.StatusOK},
		{"放行安全JPEG", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(jpegBytes) + `","mime_type":"image/jpeg"}]}`), http.StatusOK},
		{"放行安全WebP", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(webpBytes) + `","mime_type":"image/webp"}]}`), http.StatusOK},
		{"放行安全GIF", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(gifBytes) + `","mime_type":"image/gif"}]}`), http.StatusOK},
		{"放行安全PNG的dataURI", "/v1/images/generations", "test/image-sec", "application/json", []byte(`{"data":[{"url":"data:image/png;base64,` + b64(pngBytes) + `"}]}`), http.StatusOK},

		// 视频拦截用例：彻底封堵 OggS+HTML 多态视频与非法 mime_type。
		{"拒绝多态OggS配text/html", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(polyglotOggHTML) + `","mime_type":"text/html"}]}`), http.StatusBadGateway},
		{"拒绝无mime_type的多态OggS文本", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(polyglotOggHTML) + `"}]}`), http.StatusBadGateway},
		{"拒绝合法MP4配text/html", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(mp4Bytes) + `","mime_type":"text/html"}]}`), http.StatusBadGateway},
		{"拒绝合法MP4配image/svg+xml", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(mp4Bytes) + `","mime_type":"image/svg+xml"}]}`), http.StatusBadGateway},
		{"拒绝非白名单video/quicktime", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(mp4Bytes) + `","mime_type":"video/quicktime"}]}`), http.StatusBadGateway},
		{"拒绝顶层mime_type为text/html", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"mime_type":"text/html","data":[{"b64_json":"` + b64(mp4Bytes) + `"}]}`), http.StatusBadGateway},

		// 视频合法白名单放行用例：MP4 / WebM / Ogg。
		{"放行安全MP4", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(mp4Bytes) + `","mime_type":"video/mp4"}]}`), http.StatusOK},
		{"放行安全WebM", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(webmBytes) + `","mime_type":"video/webm"}]}`), http.StatusOK},
		{"放行规范Ogg视频", "/v1/videos/generations", "test/video-sec", "application/json", []byte(`{"data":[{"b64_json":"` + b64(oggBytes) + `","mime_type":"video/ogg"}]}`), http.StatusOK},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			// 重置熔断，防止前一个 502 用例使同测试节点进入熔断冷却。
			h.gwSvc.ResetCircuitBreakers("")
			replies <- mockReply{contentType: tc.contentType, body: tc.body}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(`{"model":"`+tc.model+`","prompt":"安全验收"}`))
			req.Header.Set("Authorization", "Bearer "+apiKey)
			req.Header.Set("Content-Type", "application/json")
			rec := httptest.NewRecorder()
			h.router.ServeHTTP(rec, req)
			if rec.Code != tc.wantStatus {
				t.Fatalf("用例「%s」状态码不符：got=%d want=%d body=%s", tc.name, rec.Code, tc.wantStatus, rec.Body.String())
			}
		})
	}
}

// TestP2SpeechFailoverUsesHitTargetDefaultVoice 验证语音合成多节点故障切换时，按实际命中的目标部署独立读取默认克隆音色。
func TestP2SpeechFailoverUsesHitTargetDefaultVoice(t *testing.T) {
	h := newGatewayHarness(t, core.ModeLive)
	ctx := context.Background()
	apiKey := createTestAPIKey(t, h)

	// 配置为 failover 策略并允许重试，确保按创建时间倒序先尝试主节点再切换备用节点。
	strat := "failover"
	retries := 2
	if _, err := h.gwSvc.UpdateConfig(ctx, gateway.GatewayConfigPatchInput{
		RoutingStrategy: &strat,
		MaxRetries:      &retries,
	}); err != nil {
		t.Fatalf("更新网关策略失败: %v", err)
	}

	var primaryGot, backupGot map[string]any
	primarySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&primaryGot)
		w.WriteHeader(http.StatusBadGateway)
		_, _ = w.Write([]byte(`{"error":"primary down"}`))
	}))
	defer primarySrv.Close()

	backupSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&backupGot)
		w.Header().Set("Content-Type", "audio/wav")
		_, _ = w.Write(testWAV(1, 16000))
	}))
	defer backupSrv.Close()

	// 先插入备用节点（较早 created_at），再插入主节点（较晚 created_at），保证 failover 顺序为 [primary, backup]。
	h.seedDeployment(t, "node-backup", "G4-Blackwell-96GB", backupSrv.URL, "openbmb/VoxCPM2", "openai-audio", "live", `{"voice":"备节点音色"}`, 12.35, 800)
	h.seedDeployment(t, "node-primary", "G4-Blackwell-96GB", primarySrv.URL, "openbmb/VoxCPM2", "openai-audio", "live", `{"voice":"主节点音色"}`, 12.35, 800)

	now := core.UTCNowISO()
	if _, err := h.store.SQL.Exec(`INSERT INTO recipes (id,name,category,description,builtin,workflow_json,extracted_params_json,created_at,updated_at) VALUES ('rcp-vox','VoxCPM2','audio','',1,'{}','[]',?,?)`, now, now); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.SQL.Exec(`UPDATE recipe_deployments SET recipe_id='rcp-vox'`); err != nil {
		t.Fatal(err)
	}
	// 明确拉开两个部署的创建时间顺序：主节点最新排第一，备用节点次之排第二。
	_, _ = h.store.SQL.Exec(`UPDATE recipe_deployments SET created_at='2026-12-13T10:00:00Z' WHERE node_id='node-backup'`)
	_, _ = h.store.SQL.Exec(`UPDATE recipe_deployments SET created_at='2026-12-13T11:00:00Z' WHERE node_id='node-primary'`)

	wavPrimary := testWAV(5, 24000)
	wavBackup := testWAV(6, 16000)
	if _, err := h.gwSvc.CreateVoice(ctx, gateway.VoiceCreateInput{
		Name:     "主节点音色",
		RefText:  "主节点参考台词",
		AudioB64: base64.StdEncoding.EncodeToString(wavPrimary),
	}); err != nil {
		t.Fatalf("创建主节点音色失败: %v", err)
	}
	if _, err := h.gwSvc.CreateVoice(ctx, gateway.VoiceCreateInput{
		Name:     "备节点音色",
		RefText:  "备节点参考台词",
		AudioB64: base64.StdEncoding.EncodeToString(wavBackup),
	}); err != nil {
		t.Fatalf("创建备节点音色失败: %v", err)
	}

	callSpeech := func() *httptest.ResponseRecorder {
		primaryGot, backupGot = nil, nil
		h.gwSvc.ResetCircuitBreakers("")
		req := httptest.NewRequest(http.MethodPost, "/v1/audio/speech", bytes.NewBufferString(`{"model":"openbmb/VoxCPM2","input":"多节点切换语音测试"}`))
		req.Header.Set("Authorization", "Bearer "+apiKey)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.router.ServeHTTP(rec, req)
		return rec
	}

	// 场景 1：主备配置不同默认克隆音色 -> 主节点失败切换至备用节点后，备用节点必须拿到自己的「备节点音色」。
	rec1 := callSpeech()
	if rec1.Code != http.StatusOK || rec1.Header().Get("X-Nexus-Node-Id") != "node-backup" {
		t.Fatalf("场景 1 故障切换应成功命中 node-backup，实际 status=%d node=%q body=%s", rec1.Code, rec1.Header().Get("X-Nexus-Node-Id"), rec1.Body.String())
	}
	if primaryGot["reference_text"] != "主节点参考台词" {
		t.Fatalf("主节点应收到主节点音色参考台词，实际 %+v", primaryGot)
	}
	if backupGot["reference_text"] != "备节点参考台词" || backupGot["reference_audio_b64"] != base64.StdEncoding.EncodeToString(wavBackup) {
		t.Fatalf("故障切换后备用节点错用了非本节点默认音色: got=%+v", backupGot)
	}

	// 场景 2：主节点有默认克隆音色、备用节点未配置默认音色 -> 切到备用节点时绝不能把主节点克隆音频误注入备用节点。
	_, _ = h.store.SQL.Exec(`UPDATE recipe_deployments SET runtime_tuning_json='{}' WHERE node_id='node-backup'`)
	rec2 := callSpeech()
	if rec2.Code != http.StatusOK || rec2.Header().Get("X-Nexus-Node-Id") != "node-backup" {
		t.Fatalf("场景 2 故障切换失败: status=%d body=%s", rec2.Code, rec2.Body.String())
	}
	if backupGot["reference_audio_b64"] != nil || backupGot["reference_text"] != nil {
		t.Fatalf("备用节点未配默认克隆音色却被污染注入主节点音色: got=%+v", backupGot)
	}

	// 场景 3：主节点无默认音色、备用节点有默认克隆音色 -> 切到备用节点后必须正确查库并注入备用节点的默认克隆音色。
	_, _ = h.store.SQL.Exec(`UPDATE recipe_deployments SET runtime_tuning_json='{}' WHERE node_id='node-primary'`)
	_, _ = h.store.SQL.Exec(`UPDATE recipe_deployments SET runtime_tuning_json='{"voice":"备节点音色"}' WHERE node_id='node-backup'`)
	rec3 := callSpeech()
	if rec3.Code != http.StatusOK || rec3.Header().Get("X-Nexus-Node-Id") != "node-backup" {
		t.Fatalf("场景 3 故障切换失败: status=%d body=%s", rec3.Code, rec3.Body.String())
	}
	if primaryGot["reference_audio_b64"] != nil {
		t.Fatalf("无默认音色的主节点不应收到克隆参考音频: got=%+v", primaryGot)
	}
	if backupGot["reference_text"] != "备节点参考台词" || backupGot["reference_audio_b64"] != base64.StdEncoding.EncodeToString(wavBackup) {
		t.Fatalf("切至备用节点后漏查备用节点默认克隆音色: got=%+v", backupGot)
	}
}
