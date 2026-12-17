// 第 55 轮 M28-03 回归测试：抢卡前端显存上限估算与后端 tierCapacityGB 严格对齐（斜杠拆分、TPU/NONE 计 0 GB）、消除预设弹窗重复副本并修正单测查询键
import test from "node:test";
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import * as vue from "vue";
import { loadSfcSetup, loadTs, makeFakeMutation, readSrc } from "./s54-setup.js";

test("S55 M28-03：tierMaxVramGB 拆分斜杠混合档位并将 V5E1/V6E1/TPU/NONE 判为 0 GB", () => {
  const draftMod = loadTs("features/racer/useRacerDraft.ts", {
    vue,
    "vue-router": { useRouter: () => ({ replace() {} }), useRoute: () => ({ query: {} }) },
    "@/shared/stores/draftStore": { useDraftStore: () => vue.reactive({ racerDraft: null, consumeRacerDraft: () => null }) }
  });

  // TPU 与 NONE 无 GPU 显存，必须返回 0 GB
  for (const zeroTier of ["V5E1", "V6E1", "TPU-V5E1", "TPU-V6E1", "TPU", "NONE", "v5e1", "none", "V5E1/NONE", "TPU-V5E1/V6E1"]) {
    assert.equal(draftMod.tierMaxVramGB(zeroTier), 0, `档位 ${zeroTier} 应按 0 GB 处理`);
  }

  // 斜杠混合档位取各分段最大标称显存
  assert.equal(draftMod.tierMaxVramGB("T4-16GB/V5E1"), 16);
  assert.equal(draftMod.tierMaxVramGB("V5E1/L4-24GB"), 24);
  assert.equal(draftMod.tierMaxVramGB("A100-40GB/L4-24GB"), 40);
  assert.equal(draftMod.tierMaxVramGB("A100-40GB/A100-80GB"), 80);
  assert.equal(draftMod.tierMaxVramGB("A100/H100-80GB"), 80);
  assert.equal(draftMod.tierMaxVramGB("L4-24GB/G4-Blackwell-96GB"), 96);
  // 未知新型号仍保持 Infinity 不误剔除
  assert.equal(draftMod.tierMaxVramGB("B200-192GB"), Number.POSITIVE_INFINITY);

  // filterAcceptableGpuTiers 叠加 minVramGb > 0 时必须剔除 TPU/NONE 及混合零显存档位
  assert.deepEqual(draftMod.filterAcceptableGpuTiers(["V5E1", "V6E1", "TPU-V5E1", "NONE", "V5E1/NONE"], 16), []);
  assert.deepEqual(draftMod.filterAcceptableGpuTiers(["V5E1", "L4-24GB/T4-16GB", "NONE"], 24), ["L4-24GB/T4-16GB"]);
  assert.deepEqual(draftMod.filterAcceptableGpuTiers(["V5E1", "NONE"], 0), ["V5E1", "NONE"]);

  // useRacerDraft 表单校验必须拦截纯 TPU/NONE 叠加 minVramGB > 0
  const scope = vue.effectScope();
  try {
    const { form, numericInputError } = scope.run(() => draftMod.useRacerDraft(vue.ref(false)));
    form.gpuPriority = ["V5E1", "TPU-V6E1", "NONE"];
    form.minVramGB = 16;
    assert.match(numericInputError.value, /^最低显存/, "仅选 TPU/NONE 且 minVramGB > 0 时必须拦截");
  } finally {
    scope.stop();
  }
});

test("S55 M28-03：RacerPresetsModal 复用 filterAcceptableGpuTiers 拦截 TPU/NONE 预设且消除重复内联估算副本", async () => {
  const modalSrc = readSrc("features/racer/RacerPresetsModal.vue");
  assert.doesNotMatch(
    modalSrc,
    /upper\.includes\("BLACKWELL"\)/,
    "RacerPresetsModal 不得保留手写重复显存估算副本，必须统一复用 filterAcceptableGpuTiers"
  );

  const scope = vue.effectScope();
  try {
    let called = false;
    const props = vue.reactive({
      open: true,
      gpuTiers: ["V5E1", "TPU-V6E1", "NONE"],
      minVramGb: 16,
      pollIntervalSeconds: 5,
      maxRounds: 0,
      accountIds: null
    });
    const draftMod = loadTs("features/racer/useRacerDraft.ts", {
      vue,
      "vue-router": { useRouter: () => ({ replace() {} }), useRoute: () => ({ query: {} }) },
      "@/shared/stores/draftStore": { useDraftStore: () => vue.reactive({ racerDraft: null, consumeRacerDraft: () => null }) }
    });
    const modal = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerPresetsModal.vue",
        ["form", "saveMutation", "vramTierMismatch"],
        {
          vue,
          "@tanstack/vue-query": { useMutation: makeFakeMutation() },
          "@/shared/api/client": {
            apiFetch: async () => {
              called = true;
              return {};
            }
          },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ notify() {} }) },
          "./useRacerDraft": draftMod
        },
        {
          defineProps: () => props,
          defineEmits: () => () => {}
        }
      )
    );
    modal.form.name = "TPU加最低显存非法预设";
    assert.equal(modal.vramTierMismatch.value, true, "TPU/NONE 叠加 minVramGb=16 必须触发 vramTierMismatch");
    await assert.rejects(() => modal.saveMutation.mutationFn(), /最低显存/, "保存预设必须拒绝纯 TPU/NONE 叠加 minVramGb > 0");
    assert.equal(called, false, "非法预设不得发出后端请求");
  } finally {
    scope.stop();
  }
});

test("S55 M28-03：s54_p2_73_racer_vram_tiers.test.js 模拟查询键与 RacerPage 一致为 proxies-overview", () => {
  const testSrc = readFileSync(new URL("./s54_p2_73_racer_vram_tiers.test.js", import.meta.url), "utf8");
  assert.doesNotMatch(testSrc, /"proxies-list"/, "单测不得残留错误查询键 proxies-list");
  assert.match(testSrc, /"proxies-overview"/, "单测模拟查询键必须对齐 RacerPage 实际的 proxies-overview");
});
