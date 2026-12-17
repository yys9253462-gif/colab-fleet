// 第 54 轮 P2-67 回归测试：训练归档态可见前提说明、状态切换清空确认窗、cancelJob 遇 409 自动刷新缓存
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import { section } from "./r33-setup.js";
import { FakeApiError, readSrc } from "./s54-setup.js";

test("S54 P2-67：TrainingPage 状态轮询切换清空二次确认，cancelJob 遇到 409 同步刷新任务缓存", async () => {
  const scope = vue.effectScope();
  try {
    const selectedId = vue.ref("job-1");
    const job = vue.ref({ id: "job-1", status: "preparing" });
    let refreshCount = 0;
    const notices = [];

    const ctx = scope.run(() =>
      section(
        "TrainingPage.vue",
        "type JobAction =",
        "async function deleteJob",
        {
          ref: vue.ref,
          watch: vue.watch,
          onBeforeUnmount: () => {},
          selectedId,
          job,
          ApiError: FakeApiError,
          apiFetch: async () => {
            throw new FakeApiError(409, "当前节点仍在归档中，暂不允许停止");
          },
          refreshAll: async () => {
            refreshCount++;
          },
          ui: {
            notify(t, m, d) {
              notices.push({ t, m, d });
            }
          },
          window: {
            setTimeout: () => 1,
            clearTimeout: () => {}
          }
        },
        "pendingAction,confirmAction,cancelJob"
      )
    );

    // 1. 先进入一次确认窗（例如 preparing 态准备取消）
    assert.equal(ctx.confirmAction("cancel"), false);
    assert.equal(ctx.pendingAction.value, "cancel");

    // 2. 轮询刷新时任务状态切换为 saving -> 必须立即清空 4 秒确认窗，防止残留旧动作误触发
    job.value = { id: "job-1", status: "saving" };
    assert.equal(ctx.pendingAction.value, undefined, "任务状态自动切换时必须同步清空待确认动作");

    // 3. 在 saving 态确认两次点击调用 cancelJob，收到 409 冲突 -> 必须调用 refreshAll() 刷新最新状态
    await ctx.cancelJob(); // 第一次点击：进入确认
    assert.equal(ctx.pendingAction.value, "cancel");
    await ctx.cancelJob(); // 第二次点击：发起请求并收到 409
    assert.equal(notices.length, 1);
    assert.equal(refreshCount, 1, "cancelJob 捕获 409 状态冲突时必须调用 refreshAll() 立即刷新缓存");
  } finally {
    scope.stop();
  }
});

test("S54 P2-67：saving 态正文直接展示可见前提说明小字，不再仅藏于原生 title 悬停属性", () => {
  const page = readSrc("features/training/TrainingPage.vue");
  const start = page.indexOf('v-if="job.status === \'preparing\' || job.status === \'saving\'"');
  const end = page.indexOf('v-if="job.status === \'review\'', start);
  assert.ok(start > 0 && end > start, "未找到 preparing/saving 区块");
  const block = page.slice(start, end);
  // 去掉 HTML 注释与属性中的 title="..."，确认用户可见正文里仍有明确前提说明
  const visibleWithoutTitleAttr = block
    .replace(/<!--[\s\S]*?-->/g, "")
    .replace(/\btitle="[^"]*"/g, "");
  assert.match(
    visibleWithoutTitleAttr,
    /停机.*删除|显卡池.*停机/,
    "saving 态必须在可见正文（非仅 title 悬停属性）中直接展示停止归档的前提说明"
  );
});
