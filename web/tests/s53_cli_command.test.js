import test from "node:test";
import assert from "node:assert/strict";
import { section } from "./r33-setup.js";

// P1-24：账号页接受后端按真实服务用户与路径生成的终端备用登录命令，拒绝不安全或旧的错误命令。
test("S53 P1-24 终端备用登录命令校验", () => {
  const { commandStyleOf } = section("CLIAccountModal.vue", "function loginCommand(", "function setMessage(", {}, "commandStyleOf");
  const id = "cli-0123456789abcdef0123456789abcdef";
  const service = `cd /opt/colab-nexus-v2 && sudo -u colab-nexus-svc env COLAB_NEXUS_DATA_DIR=/var/lib/colab-nexus-v2 COLAB_NEXUS_CLI_BIN=/opt/colab-nexus-v2/cli/bin/colab HOME=/var/lib/colab-nexus-v2 ./colab-nexus cli-login --environment ${id}`;
  assert.equal(commandStyleOf(id, service), "service");
  assert.equal(commandStyleOf(id, `colab-nexus cli-login --environment ${id}`), "path");
  for (const bad of [
    `cd /opt/colab-nexus-v2 && sudo -u colab-nexus ./colab-nexus cli-login --environment ${id}`,
    service.replace("/var/lib/colab-nexus-v2 ", "/var/lib/x;rm -rf / "),
    service.replace("/var/lib/colab-nexus-v2 ", "/var/lib/../etc "),
    service.replace(id, "cli-ffffffffffffffffffffffffffffffff"),
    service + " && id",
    undefined
  ]) {
    assert.equal(commandStyleOf(id, bad), undefined, String(bad));
  }
});
