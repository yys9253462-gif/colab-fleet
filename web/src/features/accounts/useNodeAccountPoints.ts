import { computed, onBeforeUnmount, onMounted, ref } from "vue";
import type { components } from "@/shared/api/schema.generated";
import { poolAccountPoints } from "./poolAccountPoints";

type Account = components["schemas"]["AccountOut"];
type Node = components["schemas"]["PoolNodeOut"];

// 每页共用一个时钟，余额估算基于完整显卡池，不受模型数量、分页或筛选影响。
export function useNodeAccountPoints(accounts: () => Account[], nodes: () => Node[], mode: () => string | undefined) {
  const nowMs = ref(Date.now());
  let timer: number;
  onMounted(() => {
    timer = window.setInterval(() => { nowMs.value = Date.now(); }, 30_000);
  });
  onBeforeUnmount(() => window.clearInterval(timer));

  const points = computed(() => poolAccountPoints(accounts(), nodes(), mode() ?? "", nowMs.value));
  function nodePoints(node?: Node) {
    return node?.account_id && node.mode === mode() ? points.value.get(node.account_id) : undefined;
  }
  return { nowMs, nodePoints };
}
