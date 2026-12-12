<script setup lang="ts">
import { computed, ref } from "vue";
import { Database, Terminal } from "lucide-vue-next";
import CopyButton from "@/shared/components/CopyButton.vue";
import StatusBadge from "@/shared/components/StatusBadge.vue";

const migrateOs = ref<"linux" | "windows">("linux");
const migrateDryRun = ref(true);

// 通用脱敏路径占位符（绝不包含任何本机私人目录）
const activeMigrateCommand = computed(() => {
  const flag = migrateDryRun.value ? " --dry-run" : "";
  if (migrateOs.value === "windows") {
    return `.\\colab-nexus.exe migrate-v1 --from "C:\\path\\to\\colab-nexus\\data"${flag}`;
  }
  return `./colab-nexus migrate-v1 --from "/opt/colab-nexus/data"${flag}`;
});
</script>

<template>
  <section class="nexus-card space-y-4 p-5">
    <div class="panel-heading flex flex-wrap items-center justify-between gap-2">
      <div class="flex flex-wrap items-center gap-2">
        <Database class="h-4 w-4 text-emerald-500" />
        <h3 class="text-sm font-semibold text-nexus-text">一代数据无损迁移指引</h3>
        <StatusBadge tone="success" label="只读原库 · 零覆盖一代" size="xs" />
      </div>

      <div class="flex flex-wrap items-center gap-2 text-xs">
        <div class="inline-flex rounded-xl border border-nexus-border bg-nexus-elevated p-0.5 text-[11px]">
          <button
            type="button"
            class="rounded-lg px-2.5 py-1 font-medium transition"
            :class="migrateOs === 'linux' ? 'bg-nexus-surface text-blue-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
            @click="migrateOs = 'linux'"
          >
            Linux 云主机
          </button>
          <button
            type="button"
            class="rounded-lg px-2.5 py-1 font-medium transition"
            :class="migrateOs === 'windows' ? 'bg-nexus-surface text-blue-600 shadow-sm dark:text-sky-400' : 'text-nexus-muted hover:text-nexus-text'"
            @click="migrateOs = 'windows'"
          >
            Windows 终端
          </button>
        </div>
        <label class="inline-flex cursor-pointer select-none items-center gap-1.5 rounded-xl border border-nexus-border bg-nexus-elevated px-2.5 py-1.5 text-[11px] font-medium text-nexus-text">
          <input v-model="migrateDryRun" type="checkbox" class="h-3.5 w-3.5 rounded accent-emerald-600" />
          <span>空跑预检（--dry-run 零写盘）</span>
        </label>
      </div>
    </div>

    <p class="text-xs leading-relaxed text-nexus-muted">
      二代单文件内核内置一键迁移命令 <code class="font-mono">migrate-v1</code>，以只读方式读取一代数据目录（将命令中的路径替换为实际的一代 <code class="font-mono">data</code> 目录，内含 <code class="font-mono">nexus.db</code> 与加密密钥目录），自动重加密迁移并保护二代 54 款内置模型。推荐先勾选空跑预检核对条数，确认无误后再取消勾选执行正式写入。
    </p>

    <div class="overflow-hidden rounded-xl border border-slate-300/90 bg-slate-900 shadow-card ring-1 ring-slate-900/5 dark:border-slate-800 dark:bg-slate-950 dark:ring-white/5">
      <div class="flex flex-wrap items-center justify-between gap-2 border-b border-slate-700/80 bg-slate-800/90 px-3.5 py-2 text-[11px] text-slate-200 dark:border-slate-800 dark:bg-slate-900/90">
        <span class="inline-flex items-center gap-1.5 font-mono">
          <Terminal class="h-3.5 w-3.5 text-emerald-400" />
          {{ migrateOs === "windows" ? "PowerShell / 命令行" : "Bash / Shell" }}
          · {{ migrateDryRun ? "安全空跑预检模式" : "正式写入模式" }}
        </span>
        <CopyButton
          :text="activeMigrateCommand"
          label="复制迁移命令"
          toast-target="一代数据迁移命令"
          variant="dark"
          size="xs"
        />
      </div>
      <pre class="overflow-x-auto p-3.5 font-mono text-[11px] leading-relaxed" :class="migrateDryRun ? 'text-emerald-200' : 'text-amber-200'">{{ activeMigrateCommand }}</pre>
    </div>
  </section>
</template>
