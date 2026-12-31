package catalog

import (
	"bytes"
	"slices"
	"strings"
	"testing"
	"testing/fstest"
)

// cloneEmbeddedFullFS 构造包含全部 13 份模型清单与 5 份导购清单的可修改内存文件系统，供门禁反向拦截单测使用。
func cloneEmbeddedFullFS(t *testing.T) fstest.MapFS {
	t.Helper()
	mem := make(fstest.MapFS, len(manifestOrder)+len(guidanceManifestOrder))
	modelFiles, err := EmbeddedFiles()
	if err != nil {
		t.Fatalf("读取内嵌模型清单失败: %v", err)
	}
	for k, v := range modelFiles {
		cp := make([]byte, len(v))
		copy(cp, v)
		mem[k] = &fstest.MapFile{Data: cp}
	}
	guideFiles, err := EmbeddedGuidanceFiles()
	if err != nil {
		t.Fatalf("读取内嵌导购清单失败: %v", err)
	}
	for k, v := range guideFiles {
		cp := make([]byte, len(v))
		copy(cp, v)
		mem[k] = &fstest.MapFile{Data: cp}
	}
	return mem
}

// replaceGuideBlockField 精确替换指定导购文件中某模型条目内的单行字段值。
func replaceGuideBlockField(t *testing.T, content, modelID, fieldPrefix, newLine string) string {
	t.Helper()
	lines := strings.Split(content, "\n")
	targetHeader := `  - id: "` + modelID + `"`
	inBlock := false
	replaced := false
	for i, ln := range lines {
		if strings.HasPrefix(ln, "  - id: ") {
			inBlock = (strings.TrimSpace(ln) == strings.TrimSpace(targetHeader))
			continue
		}
		if inBlock && strings.HasPrefix(ln, fieldPrefix) {
			lines[i] = newLine
			replaced = true
			break
		}
	}
	if !replaced {
		t.Fatalf("未在导购文本中定位到模型 %s 的字段 %q", modelID, fieldPrefix)
	}
	return strings.Join(lines, "\n")
}

// removeGuideBlockLine 删除指定模型导购条目中的某一行字段。
func removeGuideBlockLine(t *testing.T, content, modelID, fieldPrefix string) string {
	t.Helper()
	lines := strings.Split(content, "\n")
	targetHeader := `  - id: "` + modelID + `"`
	inBlock := false
	out := make([]string, 0, len(lines))
	removed := false
	for _, ln := range lines {
		if strings.HasPrefix(ln, "  - id: ") {
			inBlock = (strings.TrimSpace(ln) == strings.TrimSpace(targetHeader))
			out = append(out, ln)
			continue
		}
		if inBlock && !removed && strings.HasPrefix(ln, fieldPrefix) {
			removed = true
			continue
		}
		out = append(out, ln)
	}
	if !removed {
		t.Fatalf("未在导购文本中删除模型 %s 的字段 %q", modelID, fieldPrefix)
	}
	return strings.Join(out, "\n")
}

// insertGuideBlockLineAfter 在指定模型导购条目的锚点字段后追加一行。
func insertGuideBlockLineAfter(t *testing.T, content, modelID, afterPrefix, insertLine string) string {
	t.Helper()
	lines := strings.Split(content, "\n")
	targetHeader := `  - id: "` + modelID + `"`
	inBlock := false
	out := make([]string, 0, len(lines)+1)
	inserted := false
	for _, ln := range lines {
		out = append(out, ln)
		if strings.HasPrefix(ln, "  - id: ") {
			inBlock = (strings.TrimSpace(ln) == strings.TrimSpace(targetHeader))
			continue
		}
		if inBlock && !inserted && strings.HasPrefix(ln, afterPrefix) {
			out = append(out, insertLine)
			inserted = true
		}
	}
	if !inserted {
		t.Fatalf("未在模型 %s 的锚点 %q 后插入新行", modelID, afterPrefix)
	}
	return strings.Join(out, "\n")
}

// TestS91EmbeddedGuidanceFilesAndFull136Coverage 验证 13 份模型文件零破坏、5 份导购文件合规与 136/136 双向覆盖及深拷贝隔离。
func TestS91EmbeddedGuidanceFilesAndFull136Coverage(t *testing.T) {
	modelFiles, err := EmbeddedFiles()
	if err != nil {
		t.Fatalf("读取内嵌模型清单失败: %v", err)
	}
	if len(modelFiles) != 14 {
		t.Fatalf("EmbeddedFiles 必须严格维持 14 份模型清单，实际 %d 份", len(modelFiles))
	}

	guideFiles, err := EmbeddedGuidanceFiles()
	if err != nil {
		t.Fatalf("读取内嵌导购清单失败: %v", err)
	}
	if len(guideFiles) != 5 {
		t.Fatalf("EmbeddedGuidanceFiles 必须返回 5 份导购清单，实际 %d 份", len(guideFiles))
	}
	for name, raw := range guideFiles {
		if bytes.HasPrefix(raw, []byte{0xEF, 0xBB, 0xBF}) {
			t.Errorf("导购清单 %s 含非法 UTF-8 BOM", name)
		}
		if bytes.Contains(raw, []byte("\r")) {
			t.Errorf("导购清单 %s 含非法 CR 回车符", name)
		}
		if lines := countGuidanceLines(raw); lines > maxGuidanceFileLines {
			t.Errorf("导购清单 %s 行数 %d 超出 %d 行红线", name, lines, maxGuidanceFileLines)
		}
	}

	cat := MustLoad()
	if cat.Len() != ExpectedBuiltinCount {
		t.Fatalf("内置模型总数应为 %d，实际 %d", ExpectedBuiltinCount, cat.Len())
	}

	flagshipTotal := 0
	flagshipByCat := map[Category]int{}
	verifiedCount := 0
	l4MeasuredCount := 0
	trueNVFP4Count := 0
	strataCount := 0

	for _, m := range cat.All() {
		if m.Guide == nil {
			t.Fatalf("内置模型 %s 缺失选型导购对象", m.ID)
		}
		if m.Guide.Tier == GuideTierFlagship {
			flagshipTotal++
			flagshipByCat[m.Category]++
		}
		if m.Guide.SpeedVerified {
			verifiedCount++
		}
		if strings.EqualFold(m.Workflow.L4SpeedSource, "measured") {
			l4MeasuredCount++
			if !m.Guide.SpeedVerified {
				t.Errorf("模型 %s 标注 l4_speed_source=measured，但 speed_verified 为 false", m.ID)
			}
		}
		if isTrueNVFP4Model(m) {
			trueNVFP4Count++
			if !slices.Equal(m.Guide.RecommendedGPUs, []string{"G4-Blackwell-96GB"}) {
				t.Errorf("原生 NVFP4 模型 %s 仅允许 G4-Blackwell-96GB，实际 %v", m.ID, m.Guide.RecommendedGPUs)
			}
		}
		if m.Workflow.Engine == string(EngineStrata) {
			strataCount++
			if slices.Contains(m.Guide.RecommendedGPUs, "T4-16GB") {
				t.Errorf("Strata 模型 %s 禁止推荐 T4-16GB，实际 %v", m.ID, m.Guide.RecommendedGPUs)
			}
		}
	}

	if flagshipTotal > ExpectedBuiltinCount/4 {
		t.Errorf("全站 flagship 数量 %d 超出 25%% 上限 %d", flagshipTotal, ExpectedBuiltinCount/4)
	}
	if trueNVFP4Count != 11 || strataCount != 11 {
		t.Errorf("预期命中 11 款真 NVFP4 与 11 款 Strata 模型，实际 nvfp4=%d strata=%d", trueNVFP4Count, strataCount)
	}
	if l4MeasuredCount != 59 || verifiedCount < l4MeasuredCount {
		t.Errorf("预期 59 款 L4 实测且全部 speed_verified=true，实际 l4=%d verified=%d", l4MeasuredCount, verifiedCount)
	}

	// 验证历史编号实为 FP8 的 model-gemma4-31b-heretic-nvfp4 未被误判为纯 G4 NVFP4
	gemmaFP8, ok := cat.Get("model-gemma4-31b-heretic-nvfp4")
	if !ok || gemmaFP8.Guide == nil {
		t.Fatal("未加载 model-gemma4-31b-heretic-nvfp4 导购信息")
	}
	if isTrueNVFP4Model(gemmaFP8) {
		t.Fatal("model-gemma4-31b-heretic-nvfp4 实际权重为 FP8，严禁误判为原生 NVFP4")
	}
	if !slices.Contains(gemmaFP8.Guide.RecommendedGPUs, "A100-80GB") {
		t.Errorf("model-gemma4-31b-heretic-nvfp4 应兼容 A100-80GB，实际 %v", gemmaFP8.Guide.RecommendedGPUs)
	}

	// 验证 SelectionGuide.Clone 与 Catalog.Get 深拷贝隔离，严防调用方篡改内存只读目录
	if (*SelectionGuide)(nil).Clone() != nil {
		t.Fatal("nil SelectionGuide.Clone() 必须返回 nil")
	}
	sample, ok := cat.Get("model-qwen4-35b-a3b-fp8")
	if !ok || sample.Guide == nil {
		t.Fatal("未找到 model-qwen4-35b-a3b-fp8")
	}
	origBadge := sample.Guide.Badge
	origBestFor0 := sample.Guide.BestFor[0]
	origGPU0 := sample.Guide.RecommendedGPUs[0]
	sample.Guide.Badge = "已被外部篡改"
	sample.Guide.BestFor[0] = "已被外部篡改"
	sample.Guide.RecommendedGPUs[0] = "T4-16GB"

	reRead, _ := cat.Get("model-qwen4-35b-a3b-fp8")
	if reRead.Guide.Badge != origBadge || reRead.Guide.BestFor[0] != origBestFor0 || reRead.Guide.RecommendedGPUs[0] != origGPU0 {
		t.Fatalf("Catalog.Get 返回的 SelectionGuide 未深拷贝隔离，原始值被篡改")
	}
}

// TestS91GuidanceAll8GatesNegativeRejections 逐条验证全部 8 条强门禁对造错样本的精准拦截能力。
func TestS91GuidanceAll8GatesNegativeRejections(t *testing.T) {
	t.Run("门禁1_BOM_CRLF_制表符_未知键_重复键_重复ID_超500行", func(t *testing.T) {
		// 1.1 UTF-8 BOM
		fsBOM := cloneEmbeddedFullFS(t)
		fsBOM["guidance/video.yaml"].Data = append([]byte{0xEF, 0xBB, 0xBF}, fsBOM["guidance/video.yaml"].Data...)
		if _, err := LoadFromFS(fsBOM, true); err == nil || !strings.Contains(err.Error(), "BOM") {
			t.Errorf("预期拦截 UTF-8 BOM，实际 err=%v", err)
		}

		// 1.2 CRLF
		fsCR := cloneEmbeddedFullFS(t)
		fsCR["guidance/video.yaml"].Data = bytes.ReplaceAll(fsCR["guidance/video.yaml"].Data, []byte("\n"), []byte("\r\n"))
		if _, err := LoadFromFS(fsCR, true); err == nil || !strings.Contains(err.Error(), "CR") {
			t.Errorf("预期拦截 CRLF，实际 err=%v", err)
		}

		// 1.3 制表符缩进
		fsTab := cloneEmbeddedFullFS(t)
		fsTab["guidance/video.yaml"].Data = bytes.Replace(fsTab["guidance/video.yaml"].Data, []byte("    tier:"), []byte("\ttier:"), 1)
		if _, err := LoadFromFS(fsTab, true); err == nil || !strings.Contains(err.Error(), "制表符") {
			t.Errorf("预期拦截制表符缩进，实际 err=%v", err)
		}

		// 1.4 未知键
		fsUnknown := cloneEmbeddedFullFS(t)
		fsUnknown["guidance/video.yaml"].Data = []byte(insertGuideBlockLineAfter(
			t, string(fsUnknown["guidance/video.yaml"].Data), "model-minimax-h3", "    tier:", `    unknown_extra: "bad"`,
		))
		if _, err := LoadFromFS(fsUnknown, true); err == nil || !strings.Contains(err.Error(), "未知导购字段") {
			t.Errorf("预期拦截未知导购字段，实际 err=%v", err)
		}

		// 1.5 单条目重复键
		fsDupKey := cloneEmbeddedFullFS(t)
		fsDupKey["guidance/video.yaml"].Data = []byte(insertGuideBlockLineAfter(
			t, string(fsDupKey["guidance/video.yaml"].Data), "model-minimax-h3", "    tier:", `    tier: "recommended"`,
		))
		if _, err := LoadFromFS(fsDupKey, true); err == nil || !strings.Contains(err.Error(), "重复声明导购字段") {
			t.Errorf("预期拦截单条目重复字段，实际 err=%v", err)
		}

		// 1.6 重复模型 ID
		fsDupID := cloneEmbeddedFullFS(t)
		extraEntry := `  - id: "model-minimax-h3"
    tier: "recommended"
    badge: "重复测试"
    commercial_use: "conditional"
    speed_verified: false
    recommended_gpus: ["G4-Blackwell-96GB"]
    best_for: ["测试"]
    why_choose: "重复编号测试"
    avoid_when: "重复编号测试"
`
		fsDupID["guidance/video.yaml"].Data = append(fsDupID["guidance/video.yaml"].Data, []byte(extraEntry)...)
		if _, err := LoadFromFS(fsDupID, true); err == nil || !strings.Contains(err.Error(), "重复模型编号") {
			t.Errorf("预期拦截重复模型编号，实际 err=%v", err)
		}

		// 1.7 单文件超过 500 行
		fsLong := cloneEmbeddedFullFS(t)
		fsLong["guidance/video.yaml"].Data = append(fsLong["guidance/video.yaml"].Data, bytes.Repeat([]byte("# 填充注释行\n"), 420)...)
		if _, err := LoadFromFS(fsLong, true); err == nil || !strings.Contains(err.Error(), "超出上限 500 行") {
			t.Errorf("预期拦截超出 500 行红线，实际 err=%v", err)
		}
	})

	t.Run("门禁2_缺失覆盖_孤儿ID_赛道错配", func(t *testing.T) {
		// 2.1 缺少 1 款模型导购（135/136）
		fsMiss := cloneEmbeddedFullFS(t)
		rawVid := string(fsMiss["guidance/video.yaml"].Data)
		cut := strings.Index(rawVid, `  - id: "model-ltx-video-13b-distilled"`)
		if cut < 0 {
			t.Fatal("未找到 video 末尾测试条目")
		}
		fsMiss["guidance/video.yaml"].Data = []byte(rawVid[:cut])
		if _, err := LoadFromFS(fsMiss, true); err == nil || !strings.Contains(err.Error(), "覆盖不完整") {
			t.Errorf("预期拦截缺少导购覆盖，实际 err=%v", err)
		}

		// 2.2 孤儿 ID
		fsOrphan := cloneEmbeddedFullFS(t)
		orphan := `  - id: "model-orphan-ghost-999"
    tier: "specialized"
    badge: "孤儿测试"
    commercial_use: "friendly"
    speed_verified: false
    recommended_gpus: ["L4-24GB"]
    best_for: ["测试"]
    why_choose: "孤儿模型测试"
    avoid_when: "孤儿模型测试"
`
		fsOrphan["guidance/video.yaml"].Data = append(fsOrphan["guidance/video.yaml"].Data, []byte(orphan)...)
		if _, err := LoadFromFS(fsOrphan, true); err == nil || !strings.Contains(err.Error(), "孤儿导购编号") {
			t.Errorf("预期拦截孤儿导购编号，实际 err=%v", err)
		}

		// 2.3 跨赛道错放（将 llm 模型塞入 video 导购文件）
		fsWrongCat := cloneEmbeddedFullFS(t)
		rawLLM := string(fsWrongCat["guidance/llm.yaml"].Data)
		startIdx := strings.Index(rawLLM, `  - id: "model-qwen4-35b-a3b-fp8"`)
		nextIdx := strings.Index(rawLLM[startIdx+10:], "\n  - id: ")
		block := rawLLM[startIdx : startIdx+10+nextIdx+1]
		fsWrongCat["guidance/llm.yaml"].Data = []byte(rawLLM[:startIdx] + rawLLM[startIdx+10+nextIdx+1:])
		fsWrongCat["guidance/video.yaml"].Data = append(fsWrongCat["guidance/video.yaml"].Data, []byte(block)...)
		if _, err := LoadFromFS(fsWrongCat, true); err == nil || !strings.Contains(err.Error(), "归属赛道不一致") {
			t.Errorf("预期拦截跨赛道错放，实际 err=%v", err)
		}
	})

	t.Run("门禁3_枚举_字数_去重_非空", func(t *testing.T) {
		cases := []struct {
			name      string
			file      string
			id        string
			prefix    string
			newLine   string
			wantInErr string
		}{
			{"非法tier枚举", "guidance/video.yaml", "model-wan22-ti2v-5b", "    tier:", `    tier: "super_king"`, "tier 枚举非法"},
			{"非法commercial_use枚举", "guidance/video.yaml", "model-wan22-ti2v-5b", "    commercial_use:", `    commercial_use: "free_all"`, "commercial_use 枚举非法"},
			{"badge超12字", "guidance/video.yaml", "model-wan22-ti2v-5b", "    badge:", `    badge: "超过十二个汉字长度限制的定位短标"`, "badge 长度"},
			{"best_for超3项", "guidance/video.yaml", "model-wan22-ti2v-5b", "    best_for:", `    best_for: ["一", "二", "三", "四"]`, "best_for 必须包含 1~3 项"},
			{"best_for含重复项", "guidance/video.yaml", "model-wan22-ti2v-5b", "    best_for:", `    best_for: ["商业短片", "商业短片"]`, "best_for 存在重复项"},
			{"best_for单项超12字", "guidance/video.yaml", "model-wan22-ti2v-5b", "    best_for:", `    best_for: ["这个适用场景标签明显超过十二个字"]`, "best_for 单项长度"},
			{"why_choose超80字", "guidance/video.yaml", "model-wan22-ti2v-5b", "    why_choose:", `    why_choose: "` + strings.Repeat("好", 81) + `"`, "why_choose 长度"},
			{"avoid_when为空", "guidance/video.yaml", "model-wan22-ti2v-5b", "    avoid_when:", `    avoid_when: ""`, "avoid_when 不能为空"},
		}
		for _, tc := range cases {
			mem := cloneEmbeddedFullFS(t)
			mem[tc.file].Data = []byte(replaceGuideBlockField(t, string(mem[tc.file].Data), tc.id, tc.prefix, tc.newLine))
			if _, err := LoadFromFS(mem, true); err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("子用例[%s] 预期包含 %q，实际 err=%v", tc.name, tc.wantInErr, err)
			}
		}
	})

	t.Run("门禁4_recommended_gpus规范与硬防线", func(t *testing.T) {
		cases := []struct {
			name      string
			file      string
			id        string
			newLine   string
			wantInErr string
		}{
			{"简写显卡L4拦截", "guidance/video.yaml", "model-wan22-ti2v-5b", `    recommended_gpus: ["L4", "A100-40GB"]`, "未使用规范档位名"},
			{"非GPU加速器拦截", "guidance/video.yaml", "model-wan22-ti2v-5b", `    recommended_gpus: ["L4-24GB", "V5E1"]`, "非法云端显卡档位"},
			{"漏掉默认显卡拦截", "guidance/video.yaml", "model-wan22-ti2v-5b", `    recommended_gpus: ["A100-40GB", "G4-Blackwell-96GB"]`, "必须包含默认显卡"},
			{"Strata混入T4拦截", "guidance/llm.yaml", "model-nemochonk-nano-95b-strata", `    recommended_gpus: ["T4-16GB", "L4-24GB"]`, "禁止包含 T4-16GB"},
			{"真NVFP4混入A100拦截", "guidance/llm.yaml", "model-qwen4-35b-a3b-nvfp4", `    recommended_gpus: ["G4-Blackwell-96GB", "A100-80GB"]`, "仅允许 G4-Blackwell-96GB"},
		}
		for _, tc := range cases {
			mem := cloneEmbeddedFullFS(t)
			mem[tc.file].Data = []byte(replaceGuideBlockField(t, string(mem[tc.file].Data), tc.id, "    recommended_gpus:", tc.newLine))
			if _, err := LoadFromFS(mem, true); err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("子用例[%s] 预期包含 %q，实际 err=%v", tc.name, tc.wantInErr, err)
			}
		}
	})

	t.Run("门禁5_commercial_use与许可证强一致", func(t *testing.T) {
		cases := []struct {
			name      string
			file      string
			id        string
			newLine   string
			wantInErr string
		}{
			{"非商用FLUX误标conditional", "guidance/image.yaml", "model-flux2-dev", `    commercial_use: "conditional"`, "属于非商用许可"},
			{"非商用krea-2误标friendly", "guidance/image.yaml", "model-krea2-raw", `    commercial_use: "friendly"`, "属于非商用许可"},
			{"条件商用LTX误标friendly", "guidance/video.yaml", "model-ltx25-diffusers", `    commercial_use: "friendly"`, "附带商用限制条款"},
			{"条件商用FunASR误标friendly", "guidance/audio.yaml", "model-funasr-sensevoice-small", `    commercial_use: "friendly"`, "附带商用限制条款"},
			{"条件商用NemotronOpen误标friendly", "guidance/llm.yaml", "model-nemotron3-super-120b-nvfp4", `    commercial_use: "friendly"`, "附带商用限制条款"},
			{"宽松Apache误标non_commercial", "guidance/video.yaml", "model-wan22-ti2v-5b", `    commercial_use: "non_commercial"`, "禁止误标为"},
			{"宽松OpenMDW误标non_commercial", "guidance/llm.yaml", "model-nemotron35-lightning-30b-nvfp4", `    commercial_use: "non_commercial"`, "禁止误标为"},
		}
		for _, tc := range cases {
			mem := cloneEmbeddedFullFS(t)
			mem[tc.file].Data = []byte(replaceGuideBlockField(t, string(mem[tc.file].Data), tc.id, "    commercial_use:", tc.newLine))
			if _, err := LoadFromFS(mem, true); err == nil || !strings.Contains(err.Error(), tc.wantInErr) {
				t.Errorf("子用例[%s] 预期包含 %q，实际 err=%v", tc.name, tc.wantInErr, err)
			}
		}
	})

	t.Run("门禁6_flagship比例上限", func(t *testing.T) {
		// video 共 11 款，上限 max(3, floor(11*0.25))=3；原已有 2 款，再升级 2 款至 4 款触发单赛道上限拦截
		mem := cloneEmbeddedFullFS(t)
		vid := string(mem["guidance/video.yaml"].Data)
		vid = replaceGuideBlockField(t, vid, "model-ltx25-diffusers", "    tier:", `    tier: "flagship"`)
		vid = replaceGuideBlockField(t, vid, "model-wan22-t2v-a14b", "    tier:", `    tier: "flagship"`)
		mem["guidance/video.yaml"].Data = []byte(vid)
		if _, err := LoadFromFS(mem, true); err == nil || !strings.Contains(err.Error(), "超出上限 3") {
			t.Errorf("预期拦截 video 赛道 flagship 超出 3 款上限，实际 err=%v", err)
		}

		// 直接验证全站 25% 门禁（例如总计 100 款、flagship 26 款）
		if err := validateFlagshipQuotas(100, 26, map[Category]int{CategoryLLM: 100}, map[Category]int{CategoryLLM: 25}, true); err == nil || !strings.Contains(err.Error(), "25%") {
			t.Errorf("预期拦截全站 flagship 超出 25%% 上限，实际 err=%v", err)
		}
	})

	t.Run("门禁7_speed_verified实测一致性", func(t *testing.T) {
		// 7.1 l4_speed_source=measured 却标 speed_verified=false
		mem1 := cloneEmbeddedFullFS(t)
		vid1 := replaceGuideBlockField(t, string(mem1["guidance/video.yaml"].Data), "model-wan22-ti2v-5b", "    speed_verified:", `    speed_verified: false`)
		vid1 = removeGuideBlockLine(t, vid1, "model-wan22-ti2v-5b", "    measured_summary:")
		mem1["guidance/video.yaml"].Data = []byte(vid1)
		if _, err := LoadFromFS(mem1, true); err == nil || !strings.Contains(err.Error(), "l4_speed_source=measured") {
			t.Errorf("预期拦截 measured 模型标 speed_verified=false，实际 err=%v", err)
		}

		// 7.2 speed_verified=true 却省略 measured_summary
		mem2 := cloneEmbeddedFullFS(t)
		mem2["guidance/video.yaml"].Data = []byte(removeGuideBlockLine(t, string(mem2["guidance/video.yaml"].Data), "model-wan22-ti2v-5b", "    measured_summary:"))
		if _, err := LoadFromFS(mem2, true); err == nil || !strings.Contains(err.Error(), "必须填写非空") {
			t.Errorf("预期拦截 speed_verified=true 缺失 measured_summary，实际 err=%v", err)
		}

		// 7.3 speed_verified=true 但摘要含「估算」
		mem3 := cloneEmbeddedFullFS(t)
		mem3["guidance/video.yaml"].Data = []byte(replaceGuideBlockField(
			t, string(mem3["guidance/video.yaml"].Data), "model-wan22-ti2v-5b", "    measured_summary:", `    measured_summary: "L4估算约18秒出片"`,
		))
		if _, err := LoadFromFS(mem3, true); err == nil || !strings.Contains(err.Error(), "估算") {
			t.Errorf("预期拦截 measured_summary 含估算字样，实际 err=%v", err)
		}

		// 7.4 speed_verified=false 却填写 measured_summary
		mem4 := cloneEmbeddedFullFS(t)
		mem4["guidance/video.yaml"].Data = []byte(insertGuideBlockLineAfter(
			t, string(mem4["guidance/video.yaml"].Data), "model-ltx25-diffusers", "    speed_verified:", `    measured_summary: "未经实测的说明"`,
		))
		if _, err := LoadFromFS(mem4, true); err == nil || !strings.Contains(err.Error(), "禁止填写 measured_summary") {
			t.Errorf("预期拦截 speed_verified=false 填写 measured_summary，实际 err=%v", err)
		}

		// 7.5 跨卡实测（非 l4 measured）却未写明卡型
		mem5 := cloneEmbeddedFullFS(t)
		mem5["guidance/video.yaml"].Data = []byte(replaceGuideBlockField(
			t, string(mem5["guidance/video.yaml"].Data), "model-minimax-h3", "    measured_summary:", `    measured_summary: "真机实测42.86秒出片"`,
		))
		if _, err := LoadFromFS(mem5, true); err == nil || !strings.Contains(err.Error(), "显式标明实际卡型") {
			t.Errorf("预期拦截跨卡实测未写明卡型，实际 err=%v", err)
		}

		// 7.6 跨卡实测（非 l4 measured）却宣称 L4 实测
		mem6 := cloneEmbeddedFullFS(t)
		mem6["guidance/video.yaml"].Data = []byte(replaceGuideBlockField(
			t, string(mem6["guidance/video.yaml"].Data), "model-minimax-h3", "    measured_summary:", `    measured_summary: "G4与L4 实测42.86秒"`,
		))
		if _, err := LoadFromFS(mem6, true); err == nil || !strings.Contains(err.Error(), "禁止在 measured_summary 中宣称") {
			t.Errorf("预期拦截跨卡模型谎称 L4 实测，实际 err=%v", err)
		}
	})

	t.Run("门禁8_端到端搜索词防污染", func(t *testing.T) {
		for _, tok := range []string{"gpt-oss-120b", "Kokoro-82M", "OrbitFixture"} {
			mem := cloneEmbeddedFullFS(t)
			mem["guidance/video.yaml"].Data = []byte(replaceGuideBlockField(
				t, string(mem["guidance/video.yaml"].Data), "model-wan22-ti2v-5b", "    avoid_when:", `    avoid_when: "请对比 `+tok+` 后再决定"`,
			))
			if _, err := LoadFromFS(mem, true); err == nil || !strings.Contains(err.Error(), tok) {
				t.Errorf("预期拦截非本款文案污染搜索词 %q，实际 err=%v", tok, err)
			}
		}
	})
}

// TestS91LoadFromFSNonBuiltinSkipsMissingGuidanceAndValidatesPresentGuidance 验证非内置模式对缺省导购跳过且对存在坏导购仍强拦截。
func TestS91LoadFromFSNonBuiltinSkipsMissingGuidanceAndValidatesPresentGuidance(t *testing.T) {
	baseFS := func() fstest.MapFS {
		return fstest.MapFS{
			"models/llm.yaml": {Data: []byte(`models:
  - id: "demo-llm-1"
    name: "演示模型"
    category: "llm"
    description: "测试"
    default_gpu: "L4-24GB"
    estimated_vram_gb: 12
    estimated_disk_gb: 20
    model_repo: "org/demo"
    license_name: "Apache-2.0"
    supports_tuning: true
    workflow:
      engine: "vllm"
      model_id: "org/demo"
      port: 8000
      health_path: "/v1/models"
`)},
			"models/llm_l4.yaml":        {Data: []byte("models:\n")},
			"models/g4_blackwell.yaml":  {Data: []byte("models:\n")},
			"models/strata.yaml":        {Data: []byte("models:\n")},
			"models/basalt.yaml":        {Data: []byte("models:\n")},
			"models/uncensored.yaml":    {Data: []byte("models:\n")},
			"models/uncensored_l4.yaml": {Data: []byte("models:\n")},
			"models/image.yaml":         {Data: []byte("models:\n")},
			"models/image_l4.yaml":      {Data: []byte("models:\n")},
			"models/image_l4_plus.yaml": {Data: []byte("models:\n")},
			"models/video.yaml":         {Data: []byte("models:\n")},
			"models/audio.yaml":         {Data: []byte("models:\n")},
			"models/audio_l4.yaml":      {Data: []byte("models:\n")},
			"models/audio_l4_plus.yaml": {Data: []byte("models:\n")},
		}
	}

	// 无导购文件时直接跳过
	cat, err := LoadFromFS(baseFS(), false)
	if err != nil || cat.Len() != 1 {
		t.Fatalf("非内置模式缺失导购目录应兼容跳过，实际 err=%v", err)
	}

	// 存在含坏数据的导购文件时必须拦截
	badFS := baseFS()
	badFS["guidance/llm.yaml"] = &fstest.MapFile{Data: []byte(`guides:
  - id: "demo-llm-1"
    tier: "invalid_tier"
    badge: "测试"
    commercial_use: "friendly"
    speed_verified: false
    recommended_gpus: ["L4-24GB"]
    best_for: ["测试"]
    why_choose: "测试"
    avoid_when: "测试"
`)}
	if _, err := LoadFromFS(badFS, false); err == nil || !strings.Contains(err.Error(), "tier 枚举非法") {
		t.Fatalf("非内置模式存在坏导购文件时必须拦截，实际 err=%v", err)
	}
}
