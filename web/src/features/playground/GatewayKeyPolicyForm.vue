<script setup lang="ts">
import { computed } from "vue";
import { useUiStore } from "@/shared/stores/uiStore";
import { CalendarClock, ChevronDown, ChevronUp, Edit3, Layers, Plus, ShieldAlert, ShieldCheck, X } from "lucide-vue-next";
import CopyButton from "@/shared/components/CopyButton.vue";
import { EXPIRY_PRESETS, SCOPE_SCENARIO_PRESETS, STANDARD_SCOPES } from "./gatewayKeyPolicy";
import type { useGatewayKeyEditor } from "./useGatewayKeyEditor";

const ui = useUiStore();
const props = defineProps<{
  editor: ReturnType<typeof useGatewayKeyEditor>;
  onlineModelChoices: string[];
}>();
const emit = defineEmits<{ applyIssued: [] }>();
const {
  form, formError, editingKey, latestIssuedKey, policyFormExpanded, customModelInput,
  isEditMode, hasScopeSelected, hasMcpRead, hasMcpFull, expiryPreviewText, creating, saving,
  cancelEdit, handlePolicySubmit, toggleScope, applyScopePreset, toggleAllowedModel, addCustomAllowedModel
} = props.editor;

// 仅允许启用且未过期的新签密钥直接填入试验场使用
const latestIssuedKeyUsable = computed(() => {
  const issued = latestIssuedKey.value?.key;
  if (!issued) return false;
  if (issued.enabled === false) return false;
  if ((issued as { is_expired?: boolean }).is_expired) return false;
  if (issued.expires_at) {
    const expMs = Date.parse(issued.expires_at);
    if (Number.isFinite(expMs) && expMs <= Date.now()) return false;
  }
  return true;
});
</script>

<template>
  <div
    class="gateway-policy rounded-xl border transition"
    :class="
      isEditMode
        ? 'border-sky-500/50 bg-sky-500/5'
        : 'border-nexus-border bg-nexus-elevated'
    "
  >
    <div class="flex flex-wrap items-center justify-between gap-2 px-4 py-3">
      <div class="policy-heading">
        <Edit3 v-if="isEditMode" class="h-3.5 w-3.5 text-sky-500" />
        <Plus v-else class="h-3.5 w-3.5 text-sky-500" />
        <span>{{ isEditMode ? `正在编辑密钥策略 · ${editingKey?.name}` : "签发新统一网关接口密钥" }}</span>
        <span
          v-if="isEditMode && editingKey"
          class="max-w-[260px] truncate rounded bg-nexus-surface px-1.5 py-0.5 font-mono text-[10px] font-normal text-nexus-muted tabular-nums"
          :title="ui.privacyMask ? undefined : editingKey.raw_key || editingKey.key_prefix"
        >
          {{ ui.privacyMask ? '••••••••' : editingKey.raw_key || editingKey.key_prefix }}
        </span>
      </div>
      <div class="flex items-center gap-1.5">
        <button
          v-if="isEditMode"
          type="button"
          class="nexus-btn-secondary min-h-[34px] px-2.5 py-1 text-[11px] sm:min-h-0"
          @click="cancelEdit"
        >
          取消编辑
        </button>
        <button
          v-else
          type="button"
          class="inline-flex min-h-[34px] items-center gap-1 rounded-lg border border-nexus-border bg-nexus-surface px-2.5 py-1 text-[11px] font-medium text-nexus-text hover:border-sky-500/40 sm:min-h-0"
          @click="policyFormExpanded = !policyFormExpanded"
        >
          <ChevronUp v-if="policyFormExpanded" class="h-3.5 w-3.5" />
          <ChevronDown v-else class="h-3.5 w-3.5" />
          {{ policyFormExpanded ? "收起签发面板" : "展开签发新密钥" }}
        </button>
      </div>
    </div>

    <form
      v-if="policyFormExpanded"
      class="space-y-3.5 border-t border-nexus-border/70 px-3.5 py-3.5 sm:px-4"
      @submit.prevent="handlePolicySubmit"
    >
      <!-- 第一步：基本名称与每分钟限速（主提交按钮自然置于策略区正下方，告别手机端填完折返上滑） -->
      <div class="grid grid-cols-1 gap-3 sm:grid-cols-12">
        <label class="space-y-1 sm:col-span-7">
          <span class="text-[11px] text-nexus-muted">密钥备注名称</span>
          <input
            v-model="form.name"
            type="text"
            maxlength="80"
            placeholder="如 Cherry Studio 主力密钥"
            class="nexus-input bg-nexus-surface"
          />
        </label>
        <label class="space-y-1 sm:col-span-5">
          <span class="text-[11px] text-nexus-muted">每分钟限速上限</span>
          <div class="relative flex items-center">
            <input
              v-model.number="form.rate_limit_rpm"
              type="number"
              min="1"
              max="100000"
              aria-label="每分钟限速上限（次/分）"
              class="nexus-input bg-nexus-surface pr-14 font-mono tabular-nums"
            />
            <span class="pointer-events-none absolute right-3 text-[11px] font-medium text-nexus-muted">次/分</span>
          </div>
        </label>
      </div>

      <!-- 第二步：授权作用域与智能体读写分权 -->
      <div class="space-y-2 rounded-xl border border-nexus-border/80 bg-nexus-surface/65 p-3">
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="font-medium text-nexus-text">授权作用域（至少选 1 项）</span>
          <div v-if="!editingKey?.fixed_model" class="flex flex-wrap items-center gap-1.5">
            <span class="text-[10px] text-nexus-muted">场景快选：</span>
            <button
              v-for="preset in SCOPE_SCENARIO_PRESETS"
              :key="preset.key"
              type="button"
              :title="preset.hint"
              class="inline-flex min-h-[32px] items-center rounded-md border border-nexus-border bg-nexus-elevated px-2.5 py-1 text-[11px] text-nexus-muted transition hover:border-sky-500/45 hover:text-sky-600 dark:hover:text-sky-300 sm:min-h-[28px] sm:px-2 sm:py-0.5 sm:text-[10px]"
              @click="applyScopePreset(preset.scopes)"
            >
              {{ preset.label }}
            </button>
          </div>
        </div>

        <div class="flex flex-wrap items-center gap-1.5">
          <button
            v-for="sc in STANDARD_SCOPES"
            :key="sc.value"
            type="button"
            class="min-h-[36px] rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-[30px]"
            :class="
              form.scopes.includes(sc.value)
                ? 'border-sky-500 bg-sky-500/15 text-sky-700 dark:text-sky-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
            "
            @click="toggleScope(sc.value)"
          >
            {{ sc.label }}
          </button>

          <span v-if="!editingKey?.fixed_model" class="mx-0.5 hidden h-4 w-px bg-nexus-border sm:inline-block" aria-hidden="true" />

          <!-- MCP 智能体读写分权互斥双胶囊 -->
          <button
            v-if="!editingKey?.fixed_model"
            type="button"
            title="允许调用 6 项只读查询工具（概览/账号/节点/模型/配方/账单），禁止远端执行与释放显卡"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-[30px]"
            :class="
              hasMcpRead
                ? 'border-emerald-500/60 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
            "
            @click="toggleScope('mcp_read')"
          >
            <ShieldCheck class="h-3 w-3" />
            智能体只读（推荐）
          </button>
          <button
            v-if="!editingKey?.fixed_model"
            type="button"
            title="开放全部 12 项智能体工具，包含远端代码执行、抢卡、部署、解锁与释放节点，请谨慎授予"
            class="inline-flex min-h-[36px] items-center gap-1 rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-[30px]"
            :class="
              hasMcpFull
                ? 'border-amber-500/65 bg-amber-500/15 text-amber-800 dark:text-amber-300'
                : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
            "
            @click="toggleScope('mcp')"
          >
            <ShieldAlert class="h-3 w-3" />
            智能体全权（含执行/停卡）
          </button>
        </div>
        <p v-if="!hasScopeSelected" class="text-[11px] font-medium text-rose-600 dark:text-rose-400">
          请至少勾选 1 项授权作用域；系统已禁止空选默认全开以防误授权。
        </p>
      </div>

      <!-- 第三步：有效期与模型白名单双栏治理 -->
      <div class="grid grid-cols-1 gap-3 lg:grid-cols-2">
        <!-- 有效期设置 -->
        <div class="space-y-2 rounded-xl border border-nexus-border/80 bg-nexus-surface/65 p-3">
          <div class="flex items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1 font-medium text-nexus-text">
              <CalendarClock class="h-3.5 w-3.5 text-sky-500" />
              有效期策略
            </span>
            <span class="font-mono text-[10px] text-nexus-muted tabular-nums">{{ expiryPreviewText }}</span>
          </div>
          <div class="flex flex-wrap gap-1.5">
            <button
              v-for="ep in EXPIRY_PRESETS"
              :key="ep.key"
              type="button"
              :title="ep.hint"
              class="min-h-[36px] rounded-lg border px-2.5 py-1 text-[11px] font-medium transition sm:min-h-[30px] sm:px-2"
              :class="
                form.expiryPreset === ep.key
                  ? 'border-sky-500 bg-sky-500/15 text-sky-700 dark:text-sky-300'
                  : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
              "
              @click="form.expiryPreset = ep.key"
            >
              {{ ep.label }}
            </button>
          </div>
          <input
            v-if="form.expiryPreset === 'custom'"
            v-model="form.customExpiryLocal"
            type="datetime-local"
            aria-label="自定义密钥到期时间"
            class="nexus-input bg-nexus-surface py-1.5 font-mono text-[11px] tabular-nums"
          />
        </div>

        <!-- 模型白名单限制 -->
        <div class="space-y-2 rounded-xl border border-nexus-border/80 bg-nexus-surface/65 p-3">
          <p v-if="editingKey?.fixed_mode && !editingKey.fixed_model" class="text-[11px] text-nexus-muted">
            这把独立密钥仍保留原模型和运行模式限制。修改授权模型或授予智能体权限后，将恢复普通密钥的访问规则。
          </p>
          <div class="flex flex-wrap items-center justify-between gap-2">
            <span class="inline-flex items-center gap-1 font-medium text-nexus-text">
              <Layers class="h-3.5 w-3.5 text-indigo-500" />
              模型调用白名单
            </span>
            <div v-if="!editingKey?.fixed_model" class="inline-flex rounded-lg border border-nexus-border bg-nexus-elevated p-0.5 text-[11px] sm:text-[10px]">
              <button
                type="button"
                class="min-h-[32px] rounded-md px-2.5 py-1 font-medium transition sm:min-h-[26px] sm:px-2 sm:py-0.5"
                :class="!form.restrictModels ? 'bg-nexus-surface text-sky-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted'"
                @click="form.restrictModels = false"
              >
                不限模型
              </button>
              <button
                type="button"
                class="min-h-[32px] rounded-md px-2.5 py-1 font-medium transition sm:min-h-[26px] sm:px-2 sm:py-0.5"
                :class="form.restrictModels ? 'bg-nexus-surface text-indigo-600 shadow-sm dark:text-indigo-400' : 'text-nexus-muted'"
                @click="form.restrictModels = true"
              >
                仅限指定模型
              </button>
            </div>
          </div>

          <div v-if="editingKey?.fixed_model" class="break-all text-[11px] text-nexus-muted">
            <p class="mb-1 font-medium text-nexus-text">{{ editingKey.fixed_model }}</p>
            固定密钥只允许调用此模型，不能修改白名单或授权智能体。策略变更对所有关联显卡生效。
          </div>
          <div v-else-if="!form.restrictModels" class="text-[11px] text-nexus-muted">
            当前允许访问授权作用域内的全部在线模型；切至「仅限指定模型」可锁定单模型或指定模型组。
          </div>
          <div v-else class="space-y-2">
            <div v-if="onlineModelChoices.length > 0" class="flex flex-wrap gap-1.5">
              <button
                v-for="m in onlineModelChoices"
                :key="m"
                type="button"
                class="min-h-[32px] max-w-full truncate rounded-md border px-2.5 py-1 font-mono text-[11px] transition sm:min-h-[28px] sm:px-2 sm:py-0.5 sm:text-[10px]"
                :class="
                  form.allowedModels.some((x) => x.toLowerCase() === m.toLowerCase())
                    ? 'border-indigo-500/60 bg-indigo-500/15 text-indigo-700 dark:text-indigo-300'
                    : 'border-nexus-border bg-nexus-surface text-nexus-muted hover:text-nexus-text'
                "
                :title="m"
                @click="toggleAllowedModel(m)"
              >
                {{ m }}
              </button>
            </div>
            <div class="flex gap-1.5">
              <input
                v-model="customModelInput"
                type="text"
                placeholder="输入模型标识后回车添加（逗号分隔多项）..."
                class="nexus-input flex-1 bg-nexus-surface py-1.5 font-mono text-[11px]"
                @keydown.enter="(ev: KeyboardEvent) => { if (ev.isComposing || ev.keyCode === 229) return; ev.preventDefault(); addCustomAllowedModel(); }"
              />
              <button
                type="button"
                class="nexus-btn-secondary min-h-[36px] shrink-0 px-3 py-1 text-[11px] sm:min-h-0 sm:px-2.5"
                @click="addCustomAllowedModel"
              >
                添加
              </button>
            </div>
            <div v-if="form.allowedModels.length > 0" class="flex flex-wrap gap-1.5">
              <span
                v-for="m in form.allowedModels"
                :key="m"
                class="inline-flex max-w-full items-center gap-1 rounded-full border border-indigo-500/40 bg-indigo-500/12 px-2.5 py-1 font-mono text-[10px] text-indigo-700 dark:text-indigo-300 sm:px-2 sm:py-0.5"
              >
                <span class="truncate">{{ m }}</span>
                <button
                  type="button"
                  aria-label="移除白名单模型"
                  class="inline-flex h-5 w-5 items-center justify-center rounded-full hover:bg-rose-500/15 hover:text-rose-500"
                  @click="toggleAllowedModel(m)"
                >
                  <X class="h-3 w-3" />
                </button>
              </span>
            </div>
          </div>
        </div>
      </div>

      <div
        v-if="formError"
        class="rounded-xl border border-rose-500/35 bg-rose-500/10 px-3 py-2 text-rose-700 dark:text-rose-300"
      >
        {{ formError }}
      </div>

      <!-- 第四步：自然顺手的主提交操作栏（填完策略后直接位于底部点击，手机端彻底告别上滑折返） -->
      <div class="flex flex-col-reverse gap-2 border-t border-nexus-border/70 pt-3 sm:flex-row sm:items-center sm:justify-between">
        <span class="text-[11px] text-nexus-muted">
          {{
            isEditMode
              ? "保存后立即热生效，不影响已绑定的外部客户端密钥明文。"
              : "新密钥加密存档，签发后可在列表中查看和复制。"
          }}
        </span>
        <div class="flex items-center gap-2">
          <button
            v-if="isEditMode"
            type="button"
            class="nexus-btn-secondary min-h-[40px] flex-1 sm:min-h-[36px] sm:flex-none"
            @click="cancelEdit"
          >
            取消编辑
          </button>
          <button
            type="submit"
            :disabled="!hasScopeSelected || creating || saving"
            class="nexus-btn-primary min-h-[40px] w-full px-4 py-2 disabled:opacity-50 sm:min-h-[36px] sm:w-auto sm:min-w-[168px]"
          >
            <ShieldCheck v-if="isEditMode" class="h-3.5 w-3.5" />
            <Plus v-else class="h-3.5 w-3.5" />
            {{
              isEditMode
                ? saving
                  ? "保存中..."
                  : "保存策略热生效"
                : creating
                ? "签发中..."
                : "签发新密钥"
            }}
          </button>
        </div>
      </div>

      <!-- 新签密钥 -->
      <div
        v-if="latestIssuedKey"
        class="space-y-2 rounded-xl border border-amber-500/40 bg-amber-500/10 p-3 text-amber-800 dark:text-amber-200"
      >
        <div class="flex flex-wrap items-center justify-between gap-2">
          <span class="font-semibold">新密钥明文（已安全加密存档，可在下方列表随时查看复制）</span>
          <div class="flex items-center gap-1.5">
            <CopyButton :text="latestIssuedKey.raw_key" toast-target="新签网关密钥" size="xs" />
            <button
              v-if="latestIssuedKeyUsable"
              type="button"
              class="rounded-lg bg-emerald-600 px-2.5 py-1 text-[11px] font-semibold text-white hover:bg-emerald-500"
              @click="emit('applyIssued')"
            >
              直接填入试验场使用
            </button>
          </div>
        </div>
        <div class="break-all font-mono font-semibold text-nexus-text">
          {{ ui.privacyMask ? '••••••••' : latestIssuedKey.raw_key }}
        </div>
        <p
          v-if="!latestIssuedKeyUsable"
          class="text-[11px] text-amber-900 dark:text-amber-200"
        >
          该密钥当前处于停用或已过期状态，请先在下方列表启用或「续期 30 天」后再填入试验场调用。
        </p>
      </div>
    </form>
  </div>
</template>
