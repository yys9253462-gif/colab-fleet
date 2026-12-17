// 第 54 轮 S53-P2-73 回归测试：抢卡表单权限预判与策略预设保存同步最低显存档位剔除规则
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as gpuEligibility from "../src/features/accounts/gpuEligibility.ts";
import * as racerAccounts from "../src/features/racer/racerAccounts.ts";
import * as taskStatus from "../src/features/racer/taskStatus.ts";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, loadTs, makeFakeMutation } from "./s54-setup.js";

test("S54 S53-P2-73：useRacerDraft 按最低显存剔除不达标档位并在全剔除时拦截", () => {
  const draftMod = loadTs("features/racer/useRacerDraft.ts", {
    vue,
    "vue-router": { useRouter: () => ({ replace() {} }), useRoute: () => ({ query: {} }) },
    "@/shared/stores/draftStore": { useDraftStore: () => vue.reactive({ racerDraft: null, consumeRacerDraft: () => null }) }
  });

  assert.equal(typeof draftMod.filterAcceptableGpuTiers, "function", "useRacerDraft 必须导出 filterAcceptableGpuTiers 统一剔除函数");
  assert.deepEqual(
    draftMod.filterAcceptableGpuTiers(["G4-Blackwell-96GB", "A100-40GB", "L4-24GB", "T4-16GB"], 48),
    ["G4-Blackwell-96GB"]
  );
  assert.deepEqual(draftMod.filterAcceptableGpuTiers(["A100-40GB", "L4-24GB"], 41), []);
  assert.deepEqual(draftMod.filterAcceptableGpuTiers(["A100", "L4-24GB"], 60), ["A100"]);
  assert.deepEqual(draftMod.filterAcceptableGpuTiers(["A100"], 81), []);
  assert.deepEqual(draftMod.filterAcceptableGpuTiers(["L4-24GB", "T4-16GB"], 0), ["L4-24GB", "T4-16GB"]);

  const scope = vue.effectScope();
  try {
    const { form, numericInputError } = scope.run(() => draftMod.useRacerDraft(vue.ref(false)));
    form.gpuPriority = ["L4-24GB", "T4-16GB"];
    form.minVramGB = 40;
    assert.match(numericInputError.value, /^最低显存/, "全部已选档位标称显存低于最低显存时必须返回最低显存拦截提示");
    form.minVramGB = 24;
    assert.equal(numericInputError.value, "", "存在满足最低显存的档位时不应误报错误");
  } finally {
    scope.stop();
  }
});

test("S54 S53-P2-73：RacerPage 权限预判按最低显存剔除后有效档位判定，不误判无高档权限账号可参与", () => {
  const scope = vue.effectScope();
  try {
    const draftMod = loadTs("features/racer/useRacerDraft.ts", {
      vue,
      "vue-router": { useRouter: () => ({ replace() {} }), useRoute: () => ({ query: {} }) },
      "@/shared/stores/draftStore": { useDraftStore: () => vue.reactive({ racerDraft: null, consumeRacerDraft: () => null }) }
    });
    const accountOnlyL4 = {
      id: "acc-l4-only",
      alias: "仅L4权限号",
      status: "active",
      role: "compute",
      auth_type: "cli",
      cli_managed: true,
      active_gpu_count: 0,
      cu_balance: 100,
      cu_balance_reported: true,
      entitlements: {
        hardware_fresh: true,
        hardware_status: "ok",
        eligible_gpus: ["L4", "T4"],
        ineligible_gpus: ["A100", "H100", "G4"]
      }
    };
    const racer = scope.run(() =>
      loadSfcSetup(
        "features/racer/RacerPage.vue",
        ["form", "permitted", "permissionNote", "canStartRace", "retryBlockReasons"],
        {
          vue,
          "vue-router": { useRouter: () => ({ push() {}, replace() {} }), useRoute: () => ({ query: {} }) },
          "@tanstack/vue-query": {
            useQuery: (opts) => {
              const key = vue.isRef(opts.queryKey) ? opts.queryKey.value : opts.queryKey;
              const k0 = Array.isArray(key) ? key[0] : key;
              if (k0 === "accounts-summary") {
                return {
                  data: vue.ref({ mode: "live", items: [accountOnlyL4] }),
                  isLoading: vue.ref(false),
                  isError: vue.ref(false),
                  isFetching: vue.ref(false),
                  error: vue.ref(null),
                  dataUpdatedAt: vue.ref(Date.now()),
                  refetch: async () => ({})
                };
              }
              if (k0 === "proxies-overview") {
                return {
                  data: vue.ref({ regions: [{ region_code: "US", enabled_nodes: 1, healthy_nodes: 1 }] }),
                  isLoading: vue.ref(false),
                  isError: vue.ref(false),
                  isFetching: vue.ref(false),
                  refetch: async () => ({})
                };
              }
              if (k0 === "racer-tasks") {
                return {
                  data: vue.ref({
                    mode: "live",
                    items: [
                      {
                        id: "t-old-high-vram",
                        name: "旧高显存任务",
                        mode: "live",
                        status: "failed",
                        max_attempts: 5,
                        zero_cu_t4: false,
                        min_vram_gb: 48,
                        gpu_priority: ["A100-80GB", "L4-24GB"],
                        account_ids: ["acc-l4-only"],
                        logs: []
                      }
                    ],
                    running_count: 0,
                    won_count: 0
                  }),
                  isLoading: vue.ref(false),
                  isError: vue.ref(false),
                  isFetching: vue.ref(false),
                  dataUpdatedAt: vue.ref(Date.now()),
                  refetch: async () => ({})
                };
              }
              return {
                data: vue.ref({ items: [] }),
                isLoading: vue.ref(false),
                isError: vue.ref(false),
                isFetching: vue.ref(false),
                dataUpdatedAt: vue.ref(Date.now()),
                refetch: async () => ({})
              };
            },
            useMutation: makeFakeMutation(),
            useQueryClient: () => ({ invalidateQueries() {}, fetchQuery: async () => ({ logs: [] }) })
          },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => vue.reactive({ privacyMask: false, notify() {} }) },
          "@/shared/stores/draftStore": { useDraftStore: () => vue.reactive({ racerDraft: null, consumeRacerDraft: () => null, setDeployNodeDraft() {} }) },
          "@/shared/utils/format": formatUtil,
          "../accounts/gpuEligibility": gpuEligibility,
          "../accounts/poolQueries": { useAccountSync: () => ({ sync: async () => {}, isPending: vue.ref(false) }) },
          "../accounts/accountPlans": { isAccountCooling: () => false },
          "./racerAccounts": racerAccounts,
          "./taskStatus": taskStatus,
          "./useRacerConcurrency": { useRacerConcurrency: () => ({ counts: () => ({ current: 0, peak: 0 }), recordLog() {}, recordTask() {} }) },
          "./useRacerDraft": draftMod
        }
      )
    );

    racer.form.gpuPriority = ["A100-80GB", "L4-24GB"];
    racer.form.minVramGB = 48;
    assert.equal(racer.permitted.value.length, 0, "L4-24GB 被 48 GB 最低显存剔除后，仅有 L4 权限的账号不得被误判为有资格参与");
    assert.equal(racer.canStartRace.value, false, "有效高显存档位无任何有权限账号时必须禁止启动");
    assert.ok(racer.retryBlockReasons.value["t-old-high-vram"], "历史任务重试也必须按 min_vram_gb 剔除不达标档位后拦截无权限账号");
  } finally {
    scope.stop();
  }
});

test("S54 S53-P2-73：RacerPresetsModal 拒绝保存全部档位均不满足最低显存的必败预设", async () => {
  const scope = vue.effectScope();
  try {
    let called = false;
    const props = vue.reactive({
      open: true,
      gpuTiers: ["L4-24GB", "T4-16GB"],
      minVramGb: 48,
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
    modal.form.name = "必败预设";
    await assert.rejects(
      () => modal.saveMutation.mutationFn(),
      /最低显存|满足/,
      "所有档位标称显存均低于最低显存时，保存策略预设必须在前端拦截报错"
    );
    assert.equal(called, false, "必败预设被拦截后绝不能调用后端 POST /api/racer/presets");
  } finally {
    scope.stop();
  }
});
