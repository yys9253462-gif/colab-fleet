import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import * as controls from "../src/features/deployments/tuningVoice.ts";
import * as formatUtil from "../src/shared/utils/format.ts";

const source = name => readFileSync(new URL("../src/features/deployments/" + name, import.meta.url), "utf8");

test("调优保存不丢失音色库内的默认音色，允许主动还原", () => {
  const form = source("TuningReconfigureModal.vue");
  assert.ok(!form.includes('tuning.voice = caps.voice !== "none"'), "初始化时不能清空自定义音色");
  const { persistedVoice, supportsLibraryVoice } = controls;
  const vox = { voice: "none", clone: true, trainFamily: "voxcpm2" };
  const qwen = { voice: "qwen", clone: false, trainFamily: "qwen3tts" };
  const chatterbox = { voice: "none", clone: true, trainFamily: "" };
  for (const caps of [vox, qwen, chatterbox]) {
    assert.equal(persistedVoice(caps, "已存音色"), "已存音色");
    assert.equal(persistedVoice(caps, ""), undefined);
  }
  assert.equal(persistedVoice({ voice: "none", clone: false, trainFamily: "" }, "未知"), undefined);
  assert.equal(persistedVoice({ ...vox, speech: false }, "不适用"), undefined);
  assert.equal(supportsLibraryVoice(qwen, { kind: "lora", train_model: "qwen3tts" }), true);
  assert.equal(supportsLibraryVoice(vox, { kind: "lora", train_model: "qwen3tts" }), false);
  assert.equal(supportsLibraryVoice(chatterbox, { kind: "lora", train_model: "" }), false);
  assert.equal(supportsLibraryVoice(qwen, { kind: "clone" }), false);
  assert.equal(supportsLibraryVoice(vox, { kind: "clone" }), true);
  assert.match(form, /payload\.voice = persistedVoice/);
  assert.ok(source("MediaTuningFields.vue").includes("我的音色"));
});

// 运行弹窗的真实初始化、编辑和提交逻辑，不访问网络，也不预加载音色列表。
function isolated(text, imports, globals = {}) {
  const exports = {};
  const { outputText } = ts.transpileModule(text, {
    compilerOptions: { module: ts.ModuleKind.CommonJS, target: ts.ScriptTarget.ES2022 }
  });
  runInNewContext(outputText, { ...globals, exports, require(name) {
    if (!Object.hasOwn(imports, name)) throw new Error("测试未提供依赖 " + name);
    return imports[name];
  } });
  return exports;
}

test("热调弹窗在音色库不可用时保留默认音色，可更换和清除", async () => {
  const audio = isolated(source("../playground/audioCapabilities.ts"), {
    "./kokoroSpeakers": isolated(source("../playground/kokoroSpeakers.ts"), {})
  });
  const setup = source("TuningReconfigureModal.vue").split('<script setup lang="ts">')[1].split("</script>")[0];
  const props = vue.reactive({ open: true, deployment: null });
  const requests = [];
  const scope = vue.effectScope();
  try {
    const form = scope.run(() => isolated(setup + "\nexport { tuning, resetNeutral, handleSave };", {
      vue,
      "./tuningVoice": controls,
      "@/shared/utils/format": formatUtil,
      "../playground/audioCapabilities": audio,
      "../recipes/nodeSource": { isSshNode: () => false },
      "../recipes/useVramMatrix": { useVramMatrix: () => ({}) },
      "../recipes/vramEstimate": {},
      "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) },
      "@/shared/api/client": { apiFetch: async (url, options) => {
        requests.push({ url, body: JSON.parse(JSON.stringify(options.body)) });
      } }
    }, { defineProps: () => props, defineEmits: () => () => {} }));
    for (const model of ["openbmb/VoxCPM2", "ResembleAI/Chatterbox", "k2-fsa/OmniVoice",
      "Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice", "Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign"]) {
      props.deployment = { id: model, model_name: model, tuning_protocol: "audio-speech",
        runtime_tuning: { voice: "我的音色" } };
      await vue.nextTick();
      assert.equal(form.tuning.voice, "我的音色", model);
      for (const voice of ["我的音色", "另一个音色", undefined]) {
        if (!voice) form.resetNeutral();
        else if (voice !== "我的音色") form.tuning.voice = voice;
        await form.handleSave();
        assert.equal(requests.length, 1, model);
        const request = requests.pop();
        assert.equal(request.url, "/api/recipes/deployments/" + encodeURIComponent(model) + "/tuning");
        assert.equal(request.body.voice, voice, model);
      }
    }
  } finally {
    scope.stop();
  }
});
