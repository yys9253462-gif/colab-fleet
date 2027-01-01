// S62 前端全量核验与修复回归测试（先红后绿覆盖 P1 吐司避让、双主题对比度、v2.2.61 新模型对齐、OOM、竞态与安全加固）
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync, readdirSync, statSync } from "node:fs";
import { join } from "node:path";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc } from "vue/compiler-sfc";
import * as formatUtil from "../src/shared/utils/format.ts";
import { translateHttpError, translateNetworkError } from "../src/shared/utils/friendlyErrors.ts";
import { isSafeHttpUrl, safeHref } from "../src/shared/utils/safeUrl.ts";

const SRC_ROOT = new URL("../src/", import.meta.url);
const readSrc = (rel) => readFileSync(new URL(rel, SRC_ROOT), "utf8");
const stubIcon = new Proxy({}, { get: () => ({}) });

function execModule(code, imports = {}, globals = {}) {
  const exportsObj = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console, Date, Math, Number, String, Array, Object, Set, Map, RegExp, Error, Promise,
    URL, URLSearchParams, DOMException, Event, EventTarget, AbortController, AbortSignal,
    Blob, Uint8Array, Float32Array, DataView, ArrayBuffer, Response, Headers,
    setTimeout, clearTimeout, setInterval, clearInterval,
    ...globals,
    exports: exportsObj,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "@/shared/utils/format") return formatUtil;
      if (name === "lucide-vue-next") return stubIcon;
      if (name.endsWith(".css") || name.endsWith(".vue")) return {};
      throw new Error("测试未提供依赖：" + name);
    }
  });
  return exportsObj;
}

function execSfcSetup(rel, exportNames, imports = {}, globals = {}) {
  const { descriptor } = parseSfc(readSrc(rel), { filename: rel });
  const body = (descriptor.scriptSetup?.content ?? "") +
    (exportNames.length ? `\nexport { ${exportNames.join(", ")} };\n` : "");
  return execModule(body, imports, globals);
}

function makeFakeStorage() {
  const store = new Map();
  return {
    getItem: (k) => (store.has(k) ? store.get(k) : null),
    setItem: (k, v) => store.set(k, String(v)),
    removeItem: (k) => store.delete(k),
    invalidateMemoryKey: () => {},
    clearMemory: () => store.clear()
  };
}

function makeFakeMutation() {
  return (opts) => {
    const isPending = vue.ref(false);
    return {
      isPending,
      async mutate(vars) {
        isPending.value = true;
        try {
          const res = await opts.mutationFn(vars);
          opts.onSuccess?.(res, vars);
          opts.onSettled?.(res, null, vars);
          return res;
        } catch (err) {
          opts.onError?.(err, vars);
          opts.onSettled?.(undefined, err, vars);
          return undefined;
        } finally {
          isPending.value = false;
        }
      }
    };
  };
}

function walkVueFiles(dir, out = []) {
  for (const name of readdirSync(dir)) {
    const full = join(dir, name);
    const st = statSync(full);
    if (st.isDirectory()) walkVueFiles(full, out);
    else if (name.endsWith(".vue")) out.push(full);
  }
  return out;
}

// ============================================================================
// 1. 试验场右下角双吐司遮挡根因（P1）
// ============================================================================
test("S62-01 桌面端试验场吐司避让右缘复用按钮且卡片本体不截获点击", () => {
  const appSrc = readSrc("app/App.vue");
  const { descriptor } = parseSfc(appSrc, { filename: "App.vue" });
  const tpl = descriptor.template?.content ?? "";
  // 单条吐司卡片本体禁止设置 pointer-events-auto 拦击下方按钮，只给交互按钮自身开指针响应
  const cardMatch = tpl.match(/<div\s+v-for="item in visibleToasts"[\s\S]*?>/);
  assert.ok(cardMatch, "未找到吐司卡片根节点");
  assert.doesNotMatch(cardMatch[0], /\bpointer-events-auto\b/, "吐司卡片本体不应整卡拦截指针点击");
  assert.match(cardMatch[0], /\bpointer-events-none\b/, "吐司卡片本体应显式透传指针事件");
  assert.match(tpl, /@click="handleToastAction\(item\)"[\s\S]{0,160}|pointer-events-auto[\s\S]{0,160}@click="handleToastAction\(item\)"/);
  assert.match(tpl, /aria-label="关闭通知"[\s\S]{0,220}pointer-events-auto|pointer-events-auto[\s\S]{0,220}aria-label="关闭通知"/);

  // 真实执行 App.vue 的 toastContainerClass 计算逻辑，验证试验场桌面端不再贴右缘遮挡复用按钮
  const route = vue.reactive({ name: "playground", fullPath: "/playground", meta: {}, query: {} });
  const ui = vue.reactive({
    hasTopModalOpen: false,
    toasts: [{ id: 1, type: "success", title: "音频合成完成", fromDialog: false }],
    siteTitle: "星穹算力台",
    mobileNavOpen: false,
    closeAllUtilityModals() {},
    dismissToast() {}
  });
  const scope = vue.effectScope();
  try {
    const app = scope.run(() => execSfcSetup(
      "app/App.vue",
      ["toastContainerClass"],
      {
        vue: { ...vue, onErrorCaptured: () => {}, onScopeDispose: () => {} },
        "@/shared/lazyModule": { isLoadFailure: () => false, moduleProblem: vue.ref(null), reloadModulePage() {}, reportModuleProblem() {} },
        "@tanstack/vue-query": { useQueryClient: () => ({ clear() {} }) },
        "@/shared/api/client": { onStoredSessionChange: () => () => {} },
        "vue-router": { useRoute: () => route, useRouter: () => ({ replace: async () => {}, push: async () => {} }) },
        "@/app/router": { sanitizeRedirectPath: () => null },
        "@/shared/stores/authStore": { useAuthStore: () => vue.reactive({ loading: false, authenticated: true, statusError: "", markSignedOut() {}, refreshStatus: async () => true }) },
        "@/shared/utils/sessionDrafts": { clearSessionDrafts() {} },
        "@/shared/stores/uiStore": { useUiStore: () => ui }
      }
    ));
    const cls = app.toastContainerClass.value;
    assert.match(cls, /\blg:right-auto\b/, "桌面端试验场吐司必须解除右侧固定定位以避开右缘复用按钮");
    assert.match(cls, /\blg:left-\[/, "桌面端试验场吐司应移至主画布左缘区域");
  } finally {
    scope.stop();
  }

  // PlaygroundPage.vue 底部留白与滚动避让必须同时覆盖桌面端（不再局限于 max-width: 1023px）
  const playSrc = readSrc("features/playground/PlaygroundPage.vue");
  const styleBlock = parseSfc(playSrc, { filename: "PlaygroundPage.vue" }).descriptor.styles[0]?.content ?? "";
  // 去掉 @media (max-width: 1023px) 块之后，桌面端仍须包含 .playground-page.has-notices:has(.history-actions) 留白规则
  const outsideMobileMedia = styleBlock.replace(/@media\s*\(max-width:\s*1023px\)\s*\{[\s\S]*?\n\}/g, "");
  assert.match(outsideMobileMedia, /\.playground-page\.has-notices:has\(\.history-actions\)/, "桌面端须保留试验场通知底部留白");
  assert.match(outsideMobileMedia, /\.playground-page\.has-notices\s*:deep\(\.history-actions\s+button\)/, "桌面端须保留历史操作按钮滚动避让边距");
});

// ============================================================================
// 2. 浅色/暗黑对比度与 <Teleport to="body">（P1）
// ============================================================================
test("S62-02 浅色加深补丁覆盖 Teleport 弹窗且全站无暗黑裸低对比色", () => {
  const css = readSrc("index.css");
  // index.css 浅色加深规则不能再被 :where(#main-content) 锁死（会漏掉 Teleport 弹窗、吐司与登录页）
  assert.doesNotMatch(css, /html:where\(:not\(\.dark\)\)\s*:where\(#main-content\)\s*\.text-(sky|emerald|amber|rose)-600/, "浅色加深规则不应限定于 #main-content");
  for (const color of ["sky", "emerald", "amber", "rose"]) {
    assert.match(css, new RegExp(`html:where\\(:not\\(\\.dark\\)\\)\\s*\\.text-${color}-600\\s*\\{`), `浅色全局应加深 .text-${color}-600`);
  }
  // 暗黑模式需对任意漏写 dark:text-* 的裸 text-rose-600 等提供 :where() 零权重兜底，不覆盖显式 dark: 类
  assert.match(css, /html\.dark\s*:where\(\.text-rose-600\)/, "暗黑模式应对裸 text-rose-600 提供低权重兜底提亮");

  // LoginPage.vue 不得使用浅色对比度不达标的 text-emerald-500 / text-rose-500 展示状态文字
  const loginSrc = readSrc("features/auth/LoginPage.vue");
  assert.doesNotMatch(loginSrc, /textColor:\s*"text-rose-500\b/, "登录页强度提示不应使用低对比度 text-rose-500");
  assert.doesNotMatch(loginSrc, /confirmMatched[\s\S]{0,120}\btext-emerald-500\b/, "登录页确认口令一致提示不应使用 2.54:1 的 text-emerald-500");
  assert.doesNotMatch(loginSrc, /confirmMismatch[\s\S]{0,120}\btext-rose-500\b/, "登录页不一致提示不应使用 3.67:1 的 text-rose-500");

  // 全站扫描：不允许裸 text-(rose|emerald|amber|sky)-600 缺少 dark:text- 搭配
  const srcPath = new URL(".", SRC_ROOT).pathname.replace(/^\/([A-Za-z]:)/, "$1");
  const badHits = [];
  for (const file of walkVueFiles(srcPath)) {
    const lines = readFileSync(file, "utf8").split(/\r?\n/);
    lines.forEach((line, idx) => {
      if (/(?<!hover:)(?<!dark:)\btext-(rose|emerald|amber|sky)-600\b/.test(line) && !line.includes("dark:text-")) {
        badHits.push(`${file}:${idx + 1}: ${line.trim()}`);
      }
    });
  }
  assert.deepEqual(badHits, [], "以下 Vue 模板行存在暗黑模式下缺失 dark:text-* 的裸 600 色阶：\n" + badHits.join("\n"));

  // 深色代码与日志底板提亮检查（避免 2.66:1 的 text-slate-600 与 4.24:1 的 text-slate-500）
  const codeBlock = readSrc("features/playground/HighlightedCodeBlock.vue");
  assert.doesNotMatch(codeBlock, /\btext-slate-600\b/, "深色代码块行号对比度不能停留在 text-slate-600");
  for (const rel of ["features/deployments/DeploymentCard.vue", "features/recipes/DeployProgressPanel.vue", "features/playground/ChatMarkdownView.vue"]) {
    assert.doesNotMatch(readSrc(rel), /class="[^"]*\btext-slate-500\b/, `${rel} 深色终端/代码头部不应使用低于 4.5:1 的 text-slate-500`);
  }
});

// ============================================================================
// 3. v2.2.61 新模型语义对齐：FLUX.3 / MOSS-TTS v1.5 / CosyVoice3 / MediaTuningFields（P1）
// ============================================================================
test("S62-03A FLUX.3 在 L4-24GB 低显存节点开启扩写时自动回退站内对话模型，消除双向静默跳过", async () => {
  const sentBodies = [];
  const props = vue.reactive({
    model: "black-forest-labs/FLUX-3-image-klein",
    apiKey: "sk-nexus-test-0000",
    onlineChatModels: ["Qwen/Qwen3-8B", "Qwen/Qwen3-32B"],
    nodeVramGb: 24,
    nodeGpuType: "L4-24GB",
    prefillPrompt: null
  });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() => execSfcSetup(
      "features/playground/ImagePanel.vue",
      ["promptText", "enhancePrompt", "enhancerModel", "advancedOpen", "seed", "flux3BuiltinEnhancerDisabled", "generateImage"],
      {
        vue: { ...vue, onBeforeUnmount: () => {} },
        "./modelFetch": {
          modelFetch: async (_url, init) => {
            sentBodies.push(JSON.parse(String(init.body)));
            return new Response(JSON.stringify({ data: [{ b64_json: "QQ==" }] }), {
              status: 200,
              headers: { "Content-Type": "application/json" }
            });
          },
          isRasterData: () => false
        },
        "@/shared/utils/safeUrl": { isSafeHttpUrl, safeHref },
        "@/shared/api/client": { resolveApiUrl: (p) => p },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
        "@/shared/utils/friendlyErrors": { translateHttpError: () => "err", translateNetworkError: (e) => String(e) },
        "./archiveResult": { archiveNodeId: () => undefined },
        "./downloadName": { buildReadableDownloadName: () => "img.png" },
        "./errorGuidance": { classifyPlaygroundError: () => null, decodeBase64ToBlobUrl: () => "blob:ok" }
      },
      {
        URL: { revokeObjectURL() {} },
        window: { setInterval: () => 1, clearInterval() {} },
        performance: { now: () => 1000 },
        defineProps: () => props,
        defineEmits: () => () => {}
      }
    ));
    assert.equal(panel.flux3BuiltinEnhancerDisabled.value, true, "L4-24GB(<34GB) 必须识别出 FLUX.3 原厂扩写器已停用");
    panel.promptText.value = "雨夜赛博古镇";
    panel.enhancePrompt.value = true;
    panel.enhancerModel.value = "";
    await panel.generateImage();
    assert.equal(sentBodies.length, 1);
    assert.equal(sentBodies[0].enhance_prompt, true);
    assert.equal(
      sentBodies[0].prompt_enhancer_model,
      undefined,
      "L4-24GB 自动模式下应留空 prompt_enhancer_model，交由后端避开熔断节点并按最低延迟优选站内对话模型（CL64 B12-01）"
    );

    // 用户显式下拉指定对话模型时，才透传 prompt_enhancer_model
    panel.enhancerModel.value = "Qwen/Qwen3-32B";
    await panel.generateImage();
    assert.equal(sentBodies[1].prompt_enhancer_model, "Qwen/Qwen3-32B", "用户显式指定扩写对话模型时必须透传");

    // 换到 >=34 GB 的 A100-80GB 节点并重置为自动模式时，保持自动不强制指定外部对话模型
    panel.enhancerModel.value = "";
    props.nodeVramGb = 80;
    props.nodeGpuType = "A100-80GB";
    await vue.nextTick();
    assert.equal(panel.flux3BuiltinEnhancerDisabled.value, false);
    await panel.generateImage();
    assert.equal(sentBodies[2].prompt_enhancer_model, undefined, "高显存节点自动模式下不应强制指定外部对话模型");

    // 复用历史应回填 prompt_enhancer_model、自动展开 advancedOpen 并限制 seed <= 2147483647
    props.prefillPrompt = {
      id: 9,
      text: "历史图",
      params: { enhance_prompt: true, prompt_enhancer_model: "Qwen/Qwen3-32B", negative_prompt: "模糊", seed: 9999999999 }
    };
    await vue.nextTick();
    assert.equal(panel.enhancerModel.value, "Qwen/Qwen3-32B");
    assert.equal(panel.advancedOpen.value, true);
    assert.equal(panel.seed.value, "", "超过 32 位有符号整型上限的 seed 不应回填");
  } finally {
    scope.stop();
  }
});

test("S62-03B MOSS-TTS v1.5 长音色描述走 instructions 字段，CosyVoice3 支持克隆与方言 instructions 并存", async () => {
  const audioCapsMod = execModule(readSrc("features/playground/audioCapabilities.ts"), {
    "./kokoroSpeakers": execModule(readSrc("features/playground/kokoroSpeakers.ts"))
  });
  const useSpeechVoiceMod = execModule(readSrc("features/playground/useSpeechVoice.ts"), {
    vue,
    "@/shared/api/client": { apiFetch: async () => ({ items: [{ id: "v1", name: "我的参考音", kind: "clone", train_model: "" }] }) },
    "./audioCapabilities": audioCapsMod,
    "./kokoroSpeakers": execModule(readSrc("features/playground/kokoroSpeakers.ts"))
  });

  // 1) MOSS-TTS v1.5：超过 32 字符的中文音色描述必须改发 instructions，不得发到 voice 被按 language 静默丢弃
  const mossCaps = audioCapsMod.audioCapabilities("openmoss-team/MOSS-TTS-v1.5", "audio-speech", "model-moss-tts-v15");
  assert.equal(mossCaps.instructions, "voice", "MOSS-TTS v1.5 能力表应标记音色描述走 instructions");
  const scope1 = vue.effectScope();
  try {
    const sv = scope1.run(() => useSpeechVoiceMod.useSpeechVoice(vue.computed(() => mossCaps)));
    const longDesc = "沉稳温和的青年男声新闻播报风格，语速适中略带磁性，句尾自然收束并保持清晰的普通话咬字";
    assert.ok(longDesc.length > 32);
    sv.select("custom");
    sv.editorText.value = longDesc;
    const resolved = sv.resolve("今天天气晴朗。");
    assert.equal(resolved.voice, "", "MOSS-TTS v1.5 自定义音色描述不应再放入 voice 字段");
    assert.equal(resolved.instructions, longDesc, "MOSS-TTS v1.5 自定义音色描述必须放入 instructions 字段");
    assert.equal(resolved.params.instructions, longDesc, "归档参数应保存 instructions 供历史复用");
    sv.select("");
    sv.restore(resolved.params);
    assert.equal(sv.editorText.value, longDesc, "历史复用应精确还原 MOSS-TTS v1.5 的音色描述");
  } finally {
    scope1.stop();
  }

  // 2) CosyVoice3：支持参考录音克隆（voice）+ 方言/风格指令（instructions）同时发送与回填
  const cosyCaps = audioCapsMod.audioCapabilities("FunAudioLLM/Fun-CosyVoice3-0.5B-2512", "audio-speech", "model-cosyvoice3");
  assert.equal(cosyCaps.instructions, "dialect", "CosyVoice3 能力表应标记支持方言/风格 instructions");
  assert.equal(cosyCaps.clone, true);
  assert.equal(cosyCaps.voice, "none", "CosyVoice3 不再把指令混入 voice 描述，彻底避免与参考录音冲突");

  const sentAudioBodies = [];
  const archivedItems = [];
  const audioProps = vue.reactive({
    model: "FunAudioLLM/Fun-CosyVoice3-0.5B-2512",
    apiKey: "sk-nexus-test-0000",
    protocol: "audio-speech",
    recipeId: "model-cosyvoice3",
    prefillPrompt: null
  });
  const scope2 = vue.effectScope();
  try {
    const panel = scope2.run(() => execSfcSetup(
      "features/playground/AudioPanel.vue",
      ["inputText", "instructionsInput", "selection", "generateAudio", "updateVoices", "select"],
      {
        vue: { ...vue, onBeforeUnmount: () => {}, onDeactivated: () => {} },
        "./modelFetch": {
          modelFetch: async (_url, init) => {
            sentAudioBodies.push(JSON.parse(String(init.body)));
            return {
              ok: true,
              status: 200,
              headers: new Headers({ "content-type": "audio/wav" }),
              blob: async () => new Blob([new Uint8Array([82, 73, 70, 70, 1, 2, 3, 4])], { type: "audio/wav" })
            };
          }
        },
        "@/shared/api/client": { resolveApiUrl: (p) => p, apiFetch: async () => ({ items: [] }) },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
        "@/shared/utils/format": formatUtil,
        "@/shared/utils/friendlyErrors": { translateHttpError: () => "err", translateNetworkError: (e) => String(e) },
        "./audioCapabilities": audioCapsMod,
        "./useSpeechVoice": useSpeechVoiceMod,
        "./archiveResult": { archiveNodeId: () => undefined },
        "./downloadName": { buildReadableDownloadName: () => "a.wav" },
        "./errorGuidance": { classifyPlaygroundError: () => null, sanitizeMediaMime: () => "audio/wav" }
      },
      {
        URL: { createObjectURL: () => "blob:wav", revokeObjectURL() {} },
        OfflineAudioContext: class { async decodeAudioData() { return { length: 2400, numberOfChannels: 1 }; } },
        window: { setInterval: () => 1, clearInterval() {} },
        performance: { now: () => 100 },
        defineProps: () => audioProps,
        defineEmits: () => (ev, payload) => { if (ev === "archive") archivedItems.push(payload); }
      }
    ));
    panel.updateVoices([{ id: "v1", name: "我的参考音", kind: "clone", train_model: "" }]);
    panel.select("saved:v1");
    panel.inputText.value = "巴适得板，今天吃火锅！";
    panel.instructionsInput.value = "请用四川话欢快地朗读";
    await panel.generateAudio();
    assert.equal(sentAudioBodies.length, 1);
    assert.equal(sentAudioBodies[0].voice, "我的参考音", "CosyVoice3 克隆参考音色必须通过 voice 发送");
    assert.equal(sentAudioBodies[0].instructions, "请用四川话欢快地朗读", "CosyVoice3 方言风格指令必须通过 instructions 发送");
    assert.equal(archivedItems[0]?.params?.instructions, "请用四川话欢快地朗读", "归档应保存 instructions");

    // 复用历史应还原 instructionsInput
    panel.instructionsInput.value = "";
    audioProps.prefillPrompt = { id: 2, text: "再来一句", params: { voice_selection: "saved:v1", instructions: "请用粤语温柔地说" } };
    await vue.nextTick();
    assert.equal(panel.instructionsInput.value, "请用粤语温柔地说");
  } finally {
    scope2.stop();
  }
});

test("S62-03C MediaTuningFields 清理双控件共用 v-model 冲突", () => {
  const tpl = parseSfc(readSrc("features/deployments/MediaTuningFields.vue"), { filename: "MediaTuningFields.vue" }).descriptor.template?.content ?? "";
  // 下拉框与多行文本框不得再直接同时绑定同一个 v-model="voiceField" 渲染造成互相拉扯
  const hasSelectVoiceField = /<select[^>]*v-model="voiceField"/.test(tpl);
  const hasTextareaVoiceField = /<textarea[^>]*v-model="voiceField"/.test(tpl);
  assert.ok(!(hasSelectVoiceField && hasTextareaVoiceField), "MediaTuningFields 不应让 <select> 与 <textarea> 共用同一个 v-model=\"voiceField\"");
});

// ============================================================================
// 4. 音色训练页 300MB 压缩音频与扩展头 WAV 防 OOM（P1）+ VoiceLibraryModal 微调
// ============================================================================
test("S62-04 音色训练扩展头 WAV 流式切片与超限压缩音频防 OOM", async () => {
  const audioPrep = execModule(readSrc("features/training/audioPrep.ts"));

  // 4A. 构造带 JUNK + LIST/INFO 扩展头的合法 16-bit PCM WAV（非固定 44 字节偏移）
  const sampleRate = 8000;
  const seconds = 65;
  const pcmBytes = sampleRate * 2 * seconds;
  const junkChunkSize = 12; // "JUNK" + size(4) + 12 bytes = 20 bytes
  const fmtChunkSize = 16;  // "fmt " + size(4) + 16 bytes = 24 bytes
  const listBodySize = 16;  // "LIST" + size(4) + 16 bytes = 24 bytes
  const headerTotal = 12 + (8 + junkChunkSize) + (8 + fmtChunkSize) + (8 + listBodySize) + 8;
  const buf = new ArrayBuffer(headerTotal + pcmBytes);
  const dv = new DataView(buf);
  const writeTag = (off, s) => [...s].forEach((c, i) => dv.setUint8(off + i, c.charCodeAt(0)));
  writeTag(0, "RIFF");
  dv.setUint32(4, headerTotal + pcmBytes - 8, true);
  writeTag(8, "WAVE");
  let off = 12;
  writeTag(off, "JUNK"); dv.setUint32(off + 4, junkChunkSize, true); off += 8 + junkChunkSize;
  writeTag(off, "fmt "); dv.setUint32(off + 4, fmtChunkSize, true);
  dv.setUint16(off + 8, 1, true); // PCM
  dv.setUint16(off + 10, 1, true); // 单声道
  dv.setUint32(off + 12, sampleRate, true);
  dv.setUint32(off + 16, sampleRate * 2, true);
  dv.setUint16(off + 20, 2, true);
  dv.setUint16(off + 22, 16, true);
  off += 8 + fmtChunkSize;
  writeTag(off, "LIST"); dv.setUint32(off + 4, listBodySize, true); off += 8 + listBodySize;
  writeTag(off, "data"); dv.setUint32(off + 4, pcmBytes, true);

  const extWavBlob = new Blob([buf], { type: "audio/wav" });
  const chunks = await audioPrep.pcmChunks(extWavBlob, 60);
  assert.ok(chunks !== null, "带 JUNK/LIST 扩展头的 PCM WAV 必须被流式切片器识别而非返回 null");
  assert.equal(chunks.trimmed, true);
  assert.equal(chunks.seconds, 60);
  assert.equal(chunks.files.length, 2);

  // 4B. 超 32MB 压缩音频（如 MP3）必须拦截，绝不调用 decodeAudioData 全量解码致浏览器 OOM
  let decodeCalls = 0;
  const audioPrepGuarded = execModule(readSrc("features/training/audioPrep.ts"), {}, {
    AudioContext: class {
      async decodeAudioData() { decodeCalls++; return { duration: 10, numberOfChannels: 1 }; }
      async close() {}
    }
  });
  const fakeLargeMp3 = {
    size: 40 * 1024 * 1024,
    type: "audio/mpeg",
    slice(start, end) {
      return new Blob([new Uint8Array([0x49, 0x44, 0x33, 0x04, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00]).subarray(start, end)]);
    },
    async arrayBuffer() { throw new Error("绝不应读取大压缩音频全量 ArrayBuffer"); }
  };
  await assert.rejects(
    () => audioPrepGuarded.blobToMonoWav(fakeLargeMp3, 24000, 900),
    /压缩音频|32\s*MB|WAV/,
    "超 32 MB 非 PCM 压缩音频必须显式报错拦截，禁止进入全量 decodeAudioData"
  );
  assert.equal(decodeCalls, 0, "被拦截的压缩大音频绝不能触发 decodeAudioData");

  // 4C. VoiceLibraryModal 按需微调：stopAll 复位 pendingDeleteId、MediaRecorder 挂 onerror、删除防并发
  const vlmSrc = readSrc("features/playground/VoiceLibraryModal.vue");
  assert.match(vlmSrc, /function stopAll\(\)[\s\S]{0,220}pendingDeleteId\.value\s*=\s*""/, "stopAll 应复位 pendingDeleteId");
  assert.match(vlmSrc, /current\.onerror\s*=/, "MediaRecorder 应挂载 onerror 防止录音卡死");
  assert.match(vlmSrc, /deletingIds|deletingId/, "删除操作应具备防重入锁");
});

// ============================================================================
// 5. 批次弹窗切账号清缓存与防串号（P1）
// ============================================================================
test("S62-05 AccountBatchesModal 切账号立即复位确认态与草稿，且飞行中请求不串号刷错缓存", async () => {
  const invalidated = [];
  let resolveAdd;
  const apiCalls = [];
  const props = vue.reactive({
    open: true,
    account: { id: "acc-A", alias: "账号A", active_gpu_count: 0, status: "active", role: "compute", cu_balance: 100 }
  });
  const scope = vue.effectScope();
  try {
    const modal = scope.run(() => execSfcSetup(
      "features/accounts/AccountBatchesModal.vue",
      ["confirmDeleteBatchId", "cleanExpiredConfirmOpen", "formError", "form", "addBatchMutation", "cleanExpiredMutation"],
      {
        vue: { ...vue, onBeforeUnmount: () => {} },
        "vue-router": { useRouter: () => ({ push() {} }) },
        "@tanstack/vue-query": {
          useQuery: () => ({
            data: vue.ref({ items: [], active_balance: 100, expiring_soon_cu: 0 }),
            isLoading: vue.ref(false),
            isError: vue.ref(false),
            isFetching: vue.ref(false),
            dataUpdatedAt: vue.ref(Date.now()),
            refetch: async () => {}
          }),
          useMutation: makeFakeMutation(),
          useQueryClient: () => ({ invalidateQueries: (q) => invalidated.push(q.queryKey) })
        },
        "@/shared/api/client": {
          apiFetch: (url, opts) => {
            apiCalls.push({ url, body: opts?.body });
            return new Promise((resolve) => { resolveAdd = resolve; });
          }
        },
        "@/shared/stores/draftStore": { useDraftStore: () => ({ setRacerDraft() {} }) },
        "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
        "@/shared/utils/format": formatUtil,
        "../racer/racerAccounts": { isAccountCooling: () => false },
        "./gpuEligibility": { gpuEligibility: () => "allowed", preferredRaceTier: () => "L4-24GB" }
      },
      { window: { setTimeout, clearTimeout }, defineProps: () => props, defineEmits: () => () => {} }
    ));

    // 场景 1：保持弹窗开启切换账号 A -> B，立即清空二次删除确认态、清理确认框、报错与备注草稿
    modal.confirmDeleteBatchId.value = "batch-1";
    modal.cleanExpiredConfirmOpen.value = true;
    modal.formError.value = "旧账号报错";
    modal.form.note = "A 的备注";
    props.account = { id: "acc-B", alias: "账号B", active_gpu_count: 0, status: "active", role: "compute", cu_balance: 50 };
    await vue.nextTick();
    assert.equal(modal.confirmDeleteBatchId.value, null, "切换账号必须清空二次删除确认态");
    assert.equal(modal.cleanExpiredConfirmOpen.value, false, "切换账号必须关闭清理过期确认弹窗");
    assert.equal(modal.formError.value, "", "切换账号必须清空表单错误");
    assert.equal(modal.form.note, "", "切换账号必须清空表单备注");

    // 场景 2：账号 B 发起补录，请求飞行期间切到账号 C 并填写新备注；切到 C 会主动重拉 C 缓存，而 B 成功后必须只刷新 B 的缓存且不得清空 C 的草稿
    modal.form.granted_cu = 50;
    modal.form.valid_days = 90;
    modal.form.note = "B 补录";
    const pending = modal.addBatchMutation.mutate({ account: "acc-B" });
    invalidated.length = 0;
    props.account = { id: "acc-C", alias: "账号C", active_gpu_count: 0, status: "active", role: "compute", cu_balance: 20 };
    await vue.nextTick();
    assert.ok(invalidated.some((k) => k[0] === "account-batches" && k[1] === "acc-C"), "切到新账号 C 时应立即失效/重拉新账号缓存");
    invalidated.length = 0;
    modal.form.note = "C 正在输入的草稿";
    resolveAdd({ id: "b-new" });
    await pending;
    assert.ok(invalidated.some((k) => k[0] === "account-batches" && k[1] === "acc-B"), "必须刷新原提交账号 acc-B 的批次缓存");
    assert.ok(!invalidated.some((k) => k[0] === "account-batches" && k[1] === "acc-C"), "原账号回调不得误刷当前账号 acc-C 的批次缓存");
    assert.equal(modal.form.note, "C 正在输入的草稿", "原账号补录成功不得静默清空新账号正在编辑的表单");
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 6. GatewayRoutingPanel 最大重试上限与后端 10 对齐
// ============================================================================
test("S62-06 GatewayRoutingPanel 最大重试次数校验与提交上限对齐后端 10", async () => {
  const gwSrc = readSrc("features/settings/GatewayRoutingPanel.vue");
  assert.match(gwSrc, /max="10"/, "重试次数输入框 max 必须为 10");
  const patched = [];
  const gwData = vue.ref({ routing_strategy: "cache_aware", circuit_breaker_threshold: 3, circuit_breaker_cooldown_seconds: 60, max_retries: 8, timeout_seconds: 300 });
  const scope = vue.effectScope();
  try {
    const panel = scope.run(() => execSfcSetup(
      "features/settings/GatewayRoutingPanel.vue",
      ["maxRetries", "validation", "saveGatewayMutation"],
      {
        vue,
        "@tanstack/vue-query": {
          useQuery: () => ({ data: gwData, isError: vue.ref(false), isLoading: vue.ref(false), isFetching: vue.ref(false), refetch() {} }),
          useMutation: makeFakeMutation(),
          useQueryClient: () => ({ setQueryData() {}, invalidateQueries() {} })
        },
        "@/shared/api/client": { apiFetch: async (_u, opts) => { patched.push(opts.body); return opts.body; } },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
        "@/shared/utils/format": formatUtil
      }
    ));
    assert.equal(panel.maxRetries.value, 8);
    assert.equal(panel.validation.value, "", "后端已存的 8 次重试不得触发前端校验报错");
    panel.maxRetries.value = 10;
    await vue.nextTick();
    assert.equal(panel.validation.value, "", "上限 10 应通过校验");
    await panel.saveGatewayMutation.mutate();
    assert.equal(patched[0]?.max_retries, 10, "提交上限不得被钳制为 5");
    panel.maxRetries.value = 11;
    await vue.nextTick();
    assert.match(panel.validation.value, /0 至 10/, "超 10 应提示 0 至 10 之间的整数");
  } finally {
    scope.stop();
  }
});

// ============================================================================
// 7. 改密 128 位上限与新建余额 1,000,000 上限对齐
// ============================================================================
test("S62-07 PasswordSettingsPanel 与 AccountFormModal 校验上限与后端对齐", async () => {
  // 7A. 改密面板：trim 后 >= 8、<= 128、禁控制字符、成功后复位明文开关
  const pwdSrc = readSrc("features/settings/PasswordSettingsPanel.vue");
  assert.match(pwdSrc, /maxlength="128"/, "新口令输入框应加 maxlength=\"128\"");
  let submitted = 0;
  const scope1 = vue.effectScope();
  try {
    const p = scope1.run(() => execSfcSetup(
      "features/settings/PasswordSettingsPanel.vue",
      ["currentPassword", "newPassword", "confirmPassword", "showCurrentPwd", "showNewPwd", "showConfirmPwd", "formError", "handleChangePassword"],
      {
        vue,
        "@tanstack/vue-query": { useMutation: makeFakeMutation(), useQueryClient: () => ({ invalidateQueries() {} }) },
        "@/shared/api/client": { apiFetch: async () => { submitted++; return { ok: true, message: "ok" }; } },
        "@/shared/stores/authStore": { useAuthStore: () => ({ refreshStatus: async () => true }) },
        "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) }
      }
    ));
    p.currentPassword.value = "OldPass123!";
    // 8 个空格必须被拦
    p.newPassword.value = "        ";
    p.confirmPassword.value = "        ";
    p.handleChangePassword();
    assert.ok(p.formError.value.length > 0, "8 个空白字符不得通过前端新口令校验");
    assert.equal(submitted, 0);

    // 129 字符必须被拦
    p.newPassword.value = "A".repeat(129);
    p.confirmPassword.value = "A".repeat(129);
    p.handleChangePassword();
    assert.match(p.formError.value, /128/, "超 128 字符必须明确拦截");
    assert.equal(submitted, 0);

    // 控制字符必须被拦
    p.newPassword.value = "Abcd1234\x07!";
    p.confirmPassword.value = "Abcd1234\x07!";
    p.handleChangePassword();
    assert.match(p.formError.value, /控制字符/, "含控制字符的新口令必须被拦截");
    assert.equal(submitted, 0);

    // 合法提交成功后必须重置全部明文显隐开关
    p.showCurrentPwd.value = true;
    p.showNewPwd.value = true;
    p.showConfirmPwd.value = true;
    p.newPassword.value = "ValidPass123!";
    p.confirmPassword.value = "ValidPass123!";
    p.handleChangePassword();
    await new Promise((r) => setTimeout(r, 10));
    assert.equal(submitted, 1);
    assert.equal(p.showCurrentPwd.value, false);
    assert.equal(p.showNewPwd.value, false);
    assert.equal(p.showConfirmPwd.value, false);
  } finally {
    scope1.stop();
  }

  // 7B. AccountFormModal 新建初始余额上限 1,000,000 对齐后端
  const accSrc = readSrc("features/accounts/AccountFormModal.vue");
  assert.match(accSrc, /max="1000000"/, "初始余额输入框应带 max=\"1000000\"");
  assert.match(accSrc, /socks5h:\/\//, "代理校验文案应包含 socks5h://");
  const accProps = vue.reactive({ open: true, editing: null, storageInUse: false });
  const scope2 = vue.effectScope();
  try {
    const m = scope2.run(() => execSfcSetup(
      "features/accounts/AccountFormModal.vue",
      ["form", "fieldErrors", "validateForm"],
      {
        vue,
        "@tanstack/vue-query": { useMutation: makeFakeMutation() },
        "@/shared/api/client": { apiFetch: async () => ({}) },
        "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
        "@/shared/utils/format": formatUtil,
        "../racer/racerAccounts": { isAccountCooling: () => false },
        "./accountPlans": { accountPlan: () => ({}), googlePlans: [], manualPlan: () => "auto", monthlyLabel: () => "" }
      },
      { defineProps: () => accProps, defineEmits: () => () => {} }
    ));
    m.form.alias = "测试号";
    m.form.email = "test@example.com";
    m.form.cu_balance = 1_000_001;
    assert.equal(m.validateForm(), false, "新建初始余额超过 1,000,000 必须拦截");
    assert.match(m.fieldErrors.cu_balance, /1,000,000|1000000/);
    m.form.cu_balance = 1_000_000;
    assert.equal(m.validateForm(), true, "等于 1,000,000 应合法放行");
  } finally {
    scope2.stop();
  }
});

// ============================================================================
// 8. DeployWizardModal safeHref + rel="noopener noreferrer" + 抢卡档位与 HF 令牌防竞态
// ============================================================================
test("S62-08 DeployWizardModal 外链经 safeHref 净化并带 noopener noreferrer", () => {
  const src = readSrc("features/recipes/DeployWizardModal.vue");
  assert.doesNotMatch(src, /:href="recipe\.source_url"/, "不得裸绑 :href=\"recipe.source_url\"");
  assert.match(src, /:href="safeHref\(recipe\?\.source_url\)"/, "recipe.source_url 必须经过 safeHref() 净化");
  assert.doesNotMatch(src, /rel="noreferrer"(?!\s)/, "外链 rel 应统一为 noopener noreferrer");
  assert.match(src, /rel="noopener noreferrer"/);
  assert.match(src, /recommendedRacerTiersForVram/, "DeployWizardModal 去抢大卡档位须统一复用 recommendedRacerTiersForVram 与 RecipesPage 保持一致");
  assert.match(src, /calcMinVramGbForRacer/, "DeployWizardModal 去抢大卡最低显存须统一按 92% 安全系数折算");
});

// ============================================================================
// 9. 空令牌并发 401 去重 + sanitizeRedirectPath 加固 + 读队列唤醒二次检查 + QueryClient 跳 4xx
// ============================================================================
test("S62-09 空令牌并发 401 仅触发一次钩子，共享读队列超时不泄多余 fetch，redirect 净化防绕过", async () => {
  // 9A. 空令牌并发 6 个 401 只触发 1 次 unauthorizedHook，且不反复 changeLoginMarker
  const listeners = new Map();
  let loginChangedCount = 0;
  let changeMarkerCalls = 0;
  const fakeWindow = {
    addEventListener(type, fn) { if (!listeners.has(type)) listeners.set(type, []); listeners.get(type).push(fn); },
    removeEventListener() {},
    dispatchEvent(ev) {
      if (ev?.type === "nexus-login-changed") loginChangedCount++;
      for (const fn of listeners.get(ev?.type) || []) fn(ev);
    },
    location: { href: "http://127.0.0.1:8765/#/dashboard" }
  };
  const fakeLocal = makeFakeStorage();
  const clientMod = execModule(readSrc("shared/api/client.ts"), {
    "@/shared/utils/friendlyErrors": { extractValidationErrors: () => [], translateHttpError, translateNetworkError },
    "@/shared/utils/pendingOAuth": {
      loginChangedEvent: "nexus-login-changed",
      clearPendingOAuth() {},
      changeLoginMarker() { changeMarkerCalls++; fakeWindow.dispatchEvent({ type: "nexus-login-changed" }); }
    },
    "@/shared/utils/safeStorage": { safeLocal: fakeLocal, safeSession: makeFakeStorage() }
  }, {
    window: fakeWindow,
    fetch: async () => ({ ok: false, status: 401, headers: { get: () => null }, text: async () => "{}" })
  });
  let hookCalls = 0;
  clientMod.onUnauthorized(() => { hookCalls++; clientMod.setStoredToken(""); });
  await Promise.allSettled(Array.from({ length: 6 }, (_, i) => clientMod.apiFetch(`/api/test/${i}`)));
  assert.equal(hookCalls, 1, "空令牌并发 6 个 401 必须去重为 1 次 unauthorizedHook");
  assert.equal(changeMarkerCalls, 0, "原本已为空令牌时 setStoredToken(\"\") 不应重复派发 changeLoginMarker");
  assert.equal(loginChangedCount, 0);

  // 9B. 共享读队列并发超时：6 个排队请求超时时，已中止的 5/6 号不得再发出 fetch
  let fetchCalled = 0;
  const clientQ = execModule(readSrc("shared/api/client.ts"), {
    "@/shared/utils/friendlyErrors": { extractValidationErrors: () => [], translateHttpError, translateNetworkError },
    "@/shared/utils/pendingOAuth": { loginChangedEvent: "x", clearPendingOAuth() {}, changeLoginMarker() {} },
    "@/shared/utils/safeStorage": { safeLocal: makeFakeStorage(), safeSession: makeFakeStorage() }
  }, {
    window: fakeWindow,
    fetch: (_url, opts) => new Promise((_res, reject) => {
      fetchCalled++;
      opts.signal?.addEventListener("abort", () => reject(opts.signal.reason), { once: true });
    })
  });
  await Promise.allSettled(Array.from({ length: 6 }, () => clientQ.apiFetch("/api/settings", { timeoutMs: 60 })));
  assert.ok(fetchCalled <= 4, `共享读队列并发超时唤醒后已中止请求不应继续 fetch，实际 fetchCalled=${fetchCalled}`);

  // 9C. sanitizeRedirectPath 拦截变体与控制字符
  const routerSrc = readSrc("app/router.ts");
  const fnMatch = routerSrc.match(/export function sanitizeRedirectPath[\s\S]*?\n\}/);
  assert.ok(fnMatch, "未找到 sanitizeRedirectPath");
  const { sanitizeRedirectPath } = execModule(fnMatch[0]);
  for (const bad of ["/login", "/login?a=1", "/login/", "/login#foo", "/LOGIN", "/\t/evil.com", "/\n/evil.com", "/a\rb", "//evil.com", "/\\evil.com"]) {
    assert.equal(sanitizeRedirectPath(bad), null, `应拦截危险/登录回跳路径：${JSON.stringify(bad)}`);
  }
  for (const good of ["/dashboard", "/playground?tab=audio", "/recipes#list", "/login-help"]) {
    assert.equal(sanitizeRedirectPath(good), good, `合法站内路径应放行：${good}`);
  }

  // 9D. main.ts QueryClient 跳过 4xx 重试
  const mainSrc = readSrc("main.ts");
  assert.match(mainSrc, /ApiError[\s\S]{0,120}400[\s\S]{0,60}500/, "QueryClient 默认 retry 应跳过 4xx 客户端错误");
});

// ============================================================================
// 10. 3 处用户可见界面旧文案更新为当前内置配方总数（144 款）
// ============================================================================
test("S62-10 三处用户可见界面旧文案全部同步更新为 144 款", () => {
  for (const rel of [
    "features/auth/LoginPage.vue",
    "features/onboarding/KeyboardShortcutsModal.vue",
    "features/settings/MigrationCommandPanel.vue"
  ]) {
    const text = readSrc(rel);
    assert.doesNotMatch(text, /54\s*款/, `${rel} 不得再残留旧文案 54 款`);
    assert.doesNotMatch(text, /130\s*款/, `${rel} 不得再残留旧文案 130 款`);
    assert.doesNotMatch(text, /136\s*款/, `${rel} 不得再残留旧文案 136 款`);
    assert.match(text, /144\s*款/, `${rel} 应更新为 144 款`);
  }
});

// ============================================================================
// 11. 抢卡页 Pro 档（无 H100 权限）单选抢 G4 风险提示条（不阻断启动）
// ============================================================================
test("S62-11 Pro 档或 H100 受限账号抢 G4 展示中文风险提示且不阻断启动", () => {
  const elig = execModule(readSrc("features/accounts/gpuEligibility.ts"));
  const proB3 = {
    id: "b3",
    alias: "B3",
    tier: "pro",
    entitlements: {
      subscription_tier: "pro",
      subscription_status: "ok",
      hardware_fresh: true,
      hardware_status: "ok",
      eligible_gpus: ["T4", "L4", "A100"],
      ineligible_gpus: ["H100"]
    }
  };
  const proPlusA5 = {
    id: "a5",
    alias: "A5",
    tier: "pro_plus",
    entitlements: {
      subscription_tier: "pro_plus",
      subscription_status: "ok",
      hardware_fresh: true,
      hardware_status: "ok",
      eligible_gpus: ["T4", "L4", "A100", "G4", "H100"],
      ineligible_gpus: []
    }
  };
  assert.equal(typeof elig.isProG4RiskAccount, "function", "gpuEligibility.ts 应导出 isProG4RiskAccount 纯函数");
  assert.equal(typeof elig.findProG4RiskAccounts, "function", "gpuEligibility.ts 应导出 findProG4RiskAccounts 纯函数");
  assert.equal(elig.isProG4RiskAccount(proB3), true, "Pro 档且无 H100 权限账号应命中风险判定");
  assert.equal(elig.isProG4RiskAccount(proPlusA5), false, "Pro+ 全权限账号不应误报风险");
  // 单选 G4 命中风险，同时不拦截 G4 自身资格
  assert.notEqual(elig.gpuEligibility(proB3, "G4-Blackwell-96GB"), "denied", "不能阻断 Pro 档尝试 G4");
  assert.equal(elig.findProG4RiskAccounts([proB3], ["G4-Blackwell-96GB"]).length, 1);
  // 仅选 L4 不应触发 G4 风险
  assert.equal(elig.findProG4RiskAccounts([proB3], ["L4-24GB"]).length, 0);
  // 已有 A100/L4 兜底时（非单选 G4），不按「单选 G4」误报（或仅在单选 G4 时提醒）
  assert.equal(elig.findProG4RiskAccounts([proB3], ["G4-Blackwell-96GB", "L4-24GB"]).length, 0, "已勾选 A100/L4 兜底时无需报单选 G4 风险");

  const racerSrc = readSrc("features/racer/RacerPage.vue");
  assert.match(racerSrc, /data-testid="pro-g4-risk-banner"/, "RacerPage 应渲染醒目的 Pro 档抢 G4 中文风险提示条");
  assert.match(racerSrc, /findProG4RiskAccounts|isProG4RiskAccount/);
});

// ============================================================================
// 12. useEventStream 切网恢复兼容非 401 error 终态，base_ui_guards 不再固化旧缺陷
// ============================================================================
test("S62-12 useEventStream 网络恢复兼容重试耗尽后的 error 终态，但 401 鉴权失效不盲连", async () => {
  const listeners = new Map();
  const fakeWindow = {
    addEventListener(type, fn) { if (!listeners.has(type)) listeners.set(type, []); listeners.get(type).push(fn); },
    removeEventListener() {},
    setTimeout,
    clearTimeout,
    location: { href: "http://127.0.0.1:8765/#/racer" }
  };
  let ticketCalls = 0;
  let ticketShouldFail401 = false;
  let ticketShouldFailNet = true;

  class FakeApiError extends Error {
    constructor(status, msg) { super(msg); this.status = status; }
  }
  const mod = execModule(readSrc("shared/api/useEventStream.ts"), {
    vue: { ...vue, onBeforeUnmount: () => {} },
    "./client": {
      ApiError: FakeApiError,
      resolveApiUrl: (p) => "./" + p.replace(/^\//, ""),
      apiFetch: async () => {
        ticketCalls++;
        if (ticketShouldFail401) throw new FakeApiError(401, "未登录");
        if (ticketShouldFailNet) throw new Error("网络断开");
        return { ticket: "t-" + ticketCalls };
      }
    }
  }, {
    window: fakeWindow,
    navigator: { onLine: true },
    EventSource: class { close() {} addEventListener() {} }
  });

  // 1) 重试耗尽（maxRetries: 0）进入 error 终态后，浏览器触发 online 应自动复活重连
  const stream = mod.useEventStream({ url: "/api/racer/events", maxRetries: 0 });
  await stream.connect();
  assert.equal(stream.status.value, "error");
  assert.equal(ticketCalls, 1);

  ticketShouldFailNet = false;
  for (const fn of listeners.get("online") || []) fn();
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(ticketCalls, 2, "重试耗尽进入 error 态后，网络恢复 online 必须触发重新取票续连");

  // 2) 若因 401 鉴权失效进入 error 态，online 不得盲目重连
  ticketShouldFail401 = true;
  await stream.connect();
  assert.equal(stream.status.value, "error");
  const countAt401 = ticketCalls;
  for (const fn of listeners.get("online") || []) fn();
  await new Promise((r) => setTimeout(r, 20));
  assert.equal(ticketCalls, countAt401, "401 会话失效终态下 online 事件不得盲目重连");
});

// ============================================================================
// 13. 关键附带 P2 实证守卫（VideoPanel / RacerPage 清屏 / CurlTester / vramEstimate / safeLocal）
// ============================================================================
test("S62-13 关键附带 P2 修复验证（VideoPanel 假异步 / 清屏公式 / curl 文件名 / 量化标签 / 安全存储）", () => {
  // VideoPanel 不再仅凭通用 parsed.id 误判异步任务
  const videoSrc = readSrc("features/playground/VideoPanel.vue");
  assert.doesNotMatch(videoSrc, /\|\|\s*parsed\.task_id\s*\|\|\s*parsed\.id/, "VideoPanel 不应仅凭通用 parsed.id 误判为异步视频任务");

  // RacerPage 清屏时间截断用 Math.max
  const racerSrc = readSrc("features/racer/RacerPage.vue");
  assert.doesNotMatch(racerSrc, /Math\.min\(terminalClearedAt\.value \|\| Infinity, clearedMaxSeenTimeMs\.value \+ 1\)/);

  // GatewayCurlTesterModal safeFileName 剔除 @ < ,
  const curlSrc = readSrc("features/playground/GatewayCurlTesterModal.vue");
  assert.match(curlSrc, /safeFileName\s*=.*@.*,|safeFileName\s*=.*<.*,/);

  // vramEstimate 补全 5 项缺失量化标签
  const vramMod = execModule(readSrc("features/recipes/vramEstimate.ts"), {
    "@/shared/api/schema.generated": {}
  });
  for (const tag of ["IQ3_S", "IQ3_XXS", "Q2_K_XL", "Q5_K", "UD-Q4_K_XL"]) {
    assert.ok(Object.hasOwn(vramMod.QUANT_LABELS, tag), `QUANT_LABELS 应补齐 ${tag}`);
  }

  // GatewayMcpPanel 等 6 个模块统一使用 safeLocal / safeSession，不再直连原生 storage
  for (const rel of [
    "features/onboarding/BeginnerTipBanner.vue",
    "features/playground/PlaygroundHistory.vue",
    "features/racer/useRacerDraft.ts",
    "features/recipes/useRecipeFilters.ts",
    "features/settings/GatewayMcpPanel.vue",
    "features/workbench/InteractiveTerminalPanel.vue"
  ]) {
    assert.doesNotMatch(readSrc(rel), /\b(?:localStorage|sessionStorage)\.(?:getItem|setItem|removeItem)/, `${rel} 应统一改用 safeLocal/safeSession`);
  }
});
