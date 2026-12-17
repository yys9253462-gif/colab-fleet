// 第 54 轮 P2-19 回归测试：hasPendingCLI 同步校验 service 模式草稿的 terminal_command
import test from "node:test";
import assert from "node:assert/strict";
import { loadTs } from "./s54-setup.js";

function makeMemoryStorage() {
  const map = new Map();
  return {
    getItem: (k) => (map.has(k) ? map.get(k) : null),
    setItem: (k, v) => map.set(k, String(v)),
    removeItem: (k) => map.delete(k)
  };
}

test("S54 P2-19：hasPendingCLI 拒绝缺少或非法 terminal_command 的 service 模式旧草稿，接受合法托管命令与 path 模式", () => {
  const safeLocal = makeMemoryStorage();
  const safeSession = makeMemoryStorage();
  const pending = loadTs("shared/utils/pendingOAuth.ts", {
    "./safeStorage": { safeLocal, safeSession }
  });

  const marker = pending.currentLoginMarker();
  const envId = "cli-0123456789abcdef0123456789abcdef";
  const expiresAt = new Date(Date.now() + 10 * 60_000).toISOString();
  const draftKey = "nexus_v2_pending_cli_environment";
  const validServiceCmd = `cd /opt/colab-nexus-v2 && sudo -u colab-nexus-svc env COLAB_NEXUS_DATA_DIR=/var/lib/colab-nexus-v2 COLAB_NEXUS_CLI_BIN=/opt/colab-nexus-v2/cli/bin/colab HOME=/var/lib/colab-nexus-v2 ./colab-nexus cli-login --environment ${envId}`;

  // 1. 升级前遗留的无 terminal_command 的 service 草稿 -> 必须返回 false（避免账号页误弹空框）
  safeLocal.setItem(draftKey, JSON.stringify({
    login: marker,
    environment_id: envId,
    alias: "旧版草稿",
    commandStyle: "service",
    expires_at: expiresAt
  }));
  assert.equal(pending.hasPendingCLI(), false, "缺少 terminal_command 的 service 模式草稿不应触发自动弹出");

  // 2. 带非法/注入 terminal_command 的 service 草稿 -> 必须返回 false
  safeLocal.setItem(draftKey, JSON.stringify({
    login: marker,
    environment_id: envId,
    alias: "非法命令",
    commandStyle: "service",
    terminal_command: validServiceCmd + " && id",
    expires_at: expiresAt
  }));
  assert.equal(pending.hasPendingCLI(), false, "不安全 terminal_command 的 service 草稿必须被拒绝");

  // 3. 带合法 service terminal_command 的草稿 -> 返回 true
  safeLocal.setItem(draftKey, JSON.stringify({
    login: marker,
    environment_id: envId,
    alias: "合法托管草稿",
    commandStyle: "service",
    terminal_command: validServiceCmd,
    expires_at: expiresAt
  }));
  assert.equal(pending.hasPendingCLI(), true, "携带合法托管 terminal_command 的 service 草稿应正常恢复");

  // 4. path 模式草稿（无需 terminal_command）-> 返回 true
  safeLocal.setItem(draftKey, JSON.stringify({
    login: marker,
    environment_id: envId,
    alias: "通用命令草稿",
    commandStyle: "path",
    expires_at: expiresAt
  }));
  assert.equal(pending.hasPendingCLI(), true, "path 模式草稿应正常恢复");
});
