<script setup lang="ts">
// 全站键盘快捷键速查弹窗（支持按 ? 呼出与 Alt+数字 毫秒切页，点击任意条目可直接触发跳转）
import { useRouter } from "vue-router";
import { navItems } from "@/app/layout/navigation";
import { ArrowRight, Keyboard } from "lucide-vue-next";
import ModalDialog from "@/shared/components/ModalDialog.vue";
import { useUiStore } from "@/shared/stores/uiStore";

defineProps<{
  open: boolean;
}>();

const emit = defineEmits<{
  (e: "update:open", val: boolean): void;
}>();

const router = useRouter();
const ui = useUiStore();

interface ShortcutRow {
  keys: string[];
  label: string;
  desc: string;
  run: () => void;
}

const navShortcuts: ShortcutRow[] = navItems.flatMap((item) =>
  item.shortcutDigit
    ? [{ keys: ["Alt", item.shortcutDigit], label: item.label, desc: item.description, run: () => go(item.to) }]
    : []
);

const isMac =
  typeof navigator !== "undefined" && /Mac|iPhone|iPad|iPod/i.test(navigator.platform || navigator.userAgent);

const actionShortcuts: ShortcutRow[] = [
  {
    keys: [isMac ? "⌘" : "Ctrl", "K"],
    label: "全局超级指令面板",
    desc: "秒搜 116 款模型、在线节点、账号与全部工具",
    run: () => {
      emit("update:open", false);
      ui.openCommandPalette();
    }
  },
  {
    keys: ["/"],
    label: "页内搜索框快速聚焦",
    desc: "在模型配方广场与我的在线模型中直接定位搜索框，按 Esc 快清",
    run: () => go("/recipes")
  },
  {
    keys: ["?"],
    label: "快捷键速查表",
    desc: "非输入焦点状态下随时查看并点击触发全部全站热键",
    run: () => emit("update:open", false)
  },
  {
    keys: ["Esc"],
    label: "逐层关闭栈顶弹窗 / 中止生成",
    desc: "按栈顶逐层关闭命令面板、模态弹窗与侧滑抽屉，试验场流式生成中可一键中止",
    run: () => emit("update:open", false)
  }
];

function go(path: string): void {
  emit("update:open", false);
  void router.push(path);
}
</script>

<template>
  <ModalDialog
    :open="open"
    title="全站键盘快捷键速查"
    subtitle="在非输入焦点状态下直接按键触发，点击任意行亦可立刻直达"
    size="lg"
    @update:open="emit('update:open', $event)"
  >
    <template #icon>
      <div class="flex h-7 w-7 items-center justify-center rounded-lg bg-sky-500/12 text-sky-600 dark:text-sky-400">
        <Keyboard class="h-4 w-4" />
      </div>
    </template>

    <div class="space-y-5 text-xs">
      <section class="space-y-2">
        <h4 class="font-semibold text-nexus-text">全局效率指令</h4>
        <div class="grid gap-2 sm:grid-cols-2">
          <button
            v-for="item in actionShortcuts"
            :key="item.label"
            type="button"
            class="flex flex-col justify-between gap-2 rounded-xl border border-nexus-border bg-nexus-elevated/60 p-3 text-left transition hover:border-sky-500/40 hover:bg-nexus-elevated"
            @click="item.run()"
          >
            <div class="flex items-center justify-between gap-2">
              <span class="font-semibold text-nexus-text">{{ item.label }}</span>
              <span class="inline-flex items-center gap-0.5">
                <kbd
                  v-for="k in item.keys"
                  :key="k"
                  class="rounded border border-nexus-border bg-nexus-surface px-1.5 py-0.5 font-mono text-[10px] text-nexus-secondary"
                >
                  {{ k }}
                </kbd>
              </span>
            </div>
            <p class="text-[11px] leading-relaxed text-nexus-muted">{{ item.desc }}</p>
          </button>
        </div>
      </section>

      <section class="space-y-2">
        <h4 class="font-semibold text-nexus-text">12 个页面快捷切换（Alt + 数字、减号或等号）</h4>
        <div class="grid gap-2 sm:grid-cols-2">
          <button
            v-for="item in navShortcuts"
            :key="item.label"
            type="button"
            class="group flex items-center justify-between gap-3 rounded-xl border border-nexus-border bg-nexus-surface px-3 py-2.5 text-left transition hover:border-sky-500/40 hover:bg-nexus-elevated/60"
            @click="item.run()"
          >
            <div class="min-w-0">
              <div class="flex items-center gap-2">
                <span class="font-semibold text-nexus-text">{{ item.label }}</span>
                <span class="truncate text-[11px] text-nexus-muted">{{ item.desc }}</span>
              </div>
            </div>
            <div class="flex shrink-0 items-center gap-1.5">
              <kbd
                v-for="k in item.keys"
                :key="k"
                class="rounded border border-nexus-border bg-nexus-elevated px-1.5 py-0.5 font-mono text-[10px] text-nexus-secondary"
              >
                {{ k }}
              </kbd>
              <ArrowRight class="h-3.5 w-3.5 text-nexus-muted transition group-hover:translate-x-0.5 group-hover:text-sky-500" />
            </div>
          </button>
        </div>
      </section>
    </div>
  </ModalDialog>
</template>
