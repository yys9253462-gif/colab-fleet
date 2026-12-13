<script setup lang="ts">
import { ref } from "vue";
import { Check, Pencil } from "lucide-vue-next";
import type { components } from "@/shared/api/schema.generated";
import ModalDialog from "@/shared/components/ModalDialog.vue";

const props = defineProps<{ node: components["schemas"]["PoolNodeOut"]; saving?: boolean }>();
const emit = defineEmits<{
  close: [];
  save: [payload: { nodeId: string; name: string; note: string }];
}>();
const name = ref(props.node.name);
const note = ref(props.node.note || "");
const invalid = ref(false);
function submit() {
  invalid.value = !name.value.trim();
  if (invalid.value || props.saving) return;
  emit("save", { nodeId: props.node.id, name: name.value.trim(), note: note.value.trim() });
}
</script>

<template>
  <ModalDialog :open="true" title="编辑节点名称与备注" subtitle="修改显示名称，不影响正在运行的模型。"
    :busy="saving" size="sm" @update:open="(v) => { if (!v) emit('close'); }">
    <template #icon><Pencil class="h-4 w-4" /></template>
    <form novalidate class="space-y-4 text-sm" @submit.prevent="submit">
      <div>
        <label for="gpu-label" class="font-semibold text-nexus-text">节点展示名称</label>
        <input id="gpu-label" v-model="name" type="text" required maxlength="64" class="nexus-input mt-2"
          :aria-invalid="invalid" placeholder="例如：美西主力 A100 节点" @input="invalid = false" />
        <p v-if="invalid" role="alert" class="mt-1 text-xs text-rose-700 dark:text-rose-300">节点名称不能为空</p>
      </div>
      <div>
        <div class="flex flex-wrap items-center justify-between">
          <label for="gpu-note" class="font-semibold text-nexus-text">节点备注（可选）</label>
          <span class="num-tabular text-xs text-nexus-muted">{{ note.length }} / 240</span>
        </div>
        <textarea id="gpu-note" v-model="note" rows="3" maxlength="240" class="nexus-input mt-2 resize-y"
          placeholder="记录承载的模型、到期提醒或网络线路说明" />
      </div>
      <div class="flex flex-wrap justify-end gap-2 border-t border-nexus-border pt-4">
        <button type="button" :disabled="saving" class="nexus-btn-secondary max-sm:min-h-11 max-sm:flex-1" @click="emit('close')">取消</button>
        <button type="submit" :disabled="saving" class="nexus-btn-primary max-sm:min-h-11 max-sm:flex-1">
          <Check class="h-4 w-4" />{{ saving ? "保存中..." : "保存更改" }}
        </button>
      </div>
    </form>
  </ModalDialog>
</template>
