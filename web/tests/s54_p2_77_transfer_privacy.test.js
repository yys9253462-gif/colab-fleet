// 第 54 轮 S53-P2-77 回归测试：账号迁移面板隐私脱敏改用非贪婪共享管道，且录屏隐私模式隐藏本地文件名
import test from "node:test";
import assert from "node:assert/strict";
import * as vue from "vue";
import * as formatUtil from "../src/shared/utils/format.ts";
import { loadSfcSetup, renderSfcWithSetup } from "./s54-setup.js";

test("S54 S53-P2-77：AccountTransferPanel 脱敏不吞双书名号中间文本、遮蔽报错内地址邮箱，并在隐私模式隐藏本地文件名", async () => {
  const scope = vue.effectScope();
  try {
    const ui = vue.reactive({ privacyMask: true, notify() {} });
    const panel = scope.run(() =>
      loadSfcSetup(
        "features/settings/AccountTransferPanel.vue",
        [
          "ui",
          "exporting",
          "lastExport",
          "importText",
          "importName",
          "importPass",
          "importEncrypted",
          "importing",
          "importResult",
          "displayDetail",
          "doExport",
          "onFile",
          "doImport",
          "resultLabel",
          "oauthLabel"
        ],
        {
          vue: { ...vue, onScopeDispose: () => {} },
          "@tanstack/vue-query": { useQueryClient: () => ({ invalidateQueries: async () => {} }) },
          "@/shared/utils/download": { triggerBlobDownload() {} },
          "@/shared/api/client": { apiFetch: async () => ({}) },
          "@/shared/stores/uiStore": { useUiStore: () => ui },
          "@/shared/utils/format": formatUtil,
          "@/shared/utils/pendingOAuth": { currentLoginMarker: () => "login-1", loginChangedEvent: "login-changed" }
        },
        {
          window: { addEventListener() {}, removeEventListener() {} }
        }
      )
    );

    // 1. 双书名号中间的业务文案绝不能被贪婪正则吞噬，且邮箱与代理 URL/IP 必须被统一管道脱敏
    const rawDetail =
      "账号「瑞典主力甲」在导入阶段发现独立代理「东京高速线」连接失败（socks5://admin:pass123@198.51.100.88:1080，联系 ops@example.com）";
    const masked = panel.displayDetail(rawDetail);
    assert.match(masked, /在导入阶段发现独立代理/, "非贪婪脱敏必须完整保留双书名号之间的业务说明");
    assert.doesNotMatch(masked, /瑞典主力甲/, "账号别名必须脱敏");
    assert.doesNotMatch(masked, /pass123/, "代理口令必须脱敏");
    assert.doesNotMatch(masked, /198\.51\.100\.88/, "公网 IP 地址必须脱敏");
    assert.doesNotMatch(masked, /ops@example\.com/, "邮箱地址必须脱敏");

    // 2. 录屏隐私模式下本地迁移文件名不得裸露
    panel.importName.value = "sweden-prod-admin-2026-accounts.json";
    panel.importResult.value = {
      created: 0,
      skipped: 0,
      failed: 1,
      oauth_client: "none",
      items: [
        {
          alias: "瑞典主力甲",
          email: "ops@example.com",
          result: "failed",
          message: rawDetail
        }
      ],
      warnings: [
        "账号「瑞典主力乙」跳过：远端地址 http://203.0.113.9:8080 不可达，请核对「代理池」"
      ]
    };

    const htmlPrivate = await renderSfcWithSetup(
      "features/settings/AccountTransferPanel.vue",
      { ...panel, ...formatUtil },
      {}
    );
    assert.doesNotMatch(
      htmlPrivate,
      /sweden-prod-admin-2026-accounts\.json/,
      "录屏隐私模式下不得原样展示本地迁移文件名"
    );
    assert.doesNotMatch(htmlPrivate, /203\.0\.113\.9/, "录屏隐私模式下 warnings 里的公网地址必须脱敏");
    assert.match(htmlPrivate, /已选择迁移文件|已隐藏/, "隐私模式下应展示安全脱敏后的文件提示");

    // 关闭隐私模式时恢复正常显示原文件名
    ui.privacyMask = false;
    const htmlNormal = await renderSfcWithSetup(
      "features/settings/AccountTransferPanel.vue",
      { ...panel, ...formatUtil },
      {}
    );
    assert.match(htmlNormal, /sweden-prod-admin-2026-accounts\.json/, "关闭隐私模式后应正常展示所选文件名");
  } finally {
    scope.stop();
  }
});
