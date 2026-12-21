// S65 前端 56 项全量缺陷修复与 SE-OPS-08 部署失败远端错误尾行回归测试（真实逻辑执行 + 响应式状态验证）
import test from "node:test";
import assert from "node:assert/strict";
import { existsSync, readFileSync } from "node:fs";
import { dirname, posix } from "node:path";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import { parse as parseSfc } from "vue/compiler-sfc";

const SRC_ROOT = new URL("../src/", import.meta.url);
const readSrc = (rel) => readFileSync(new URL(rel, SRC_ROOT), "utf8");
const stubIcon = new Proxy({}, { get: () => ({}) });

function resolveSrcRel(fromRel, spec) {
  let base = "";
  if (spec.startsWith("@/")) {
    base = spec.slice(2);
  } else if (spec.startsWith("./") || spec.startsWith("../")) {
    base = posix.normalize(posix.join(dirname(fromRel), spec));
  } else {
    return null;
  }
  for (const cand of [base, `${base}.ts`, `${base}/index.ts`]) {
    if (existsSync(new URL(cand, SRC_ROOT))) return cand;
  }
  return null;
}

function execModule(code, imports = {}, globals = {}, currentRel = "index.ts", cache = new Map()) {
  const exportsObj = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console, Date, Math, Number, String, Array, Object, Set, Map, RegExp, Error, Promise,
    URL, URLSearchParams, DOMException, Event, EventTarget, AbortController, AbortSignal,
    Blob, Uint8Array, Float32Array, DataView, ArrayBuffer, Response, Headers, TextEncoder,
    setTimeout, clearTimeout, setInterval, clearInterval,
    ...globals,
    exports: exportsObj,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "vue") return vue;
      if (name === "lucide-vue-next") return stubIcon;
      if (name.endsWith(".css") || name.endsWith(".vue")) return {};
      const rel = resolveSrcRel(currentRel, name);
      if (rel) {
        if (cache.has(rel)) return cache.get(rel);
        const mod = execModule(readSrc(rel), imports, globals, rel, cache);
        cache.set(rel, mod);
        return mod;
      }
      throw new Error(`测试未提供依赖：${name}（来自 ${currentRel}）`);
    }
  });
  return exportsObj;
}

function loadTsModule(rel, imports = {}, globals = {}) {
  return execModule(readSrc(rel), imports, globals, rel, new Map());
}

function execSfcSetup(rel, exportNames, imports = {}, globals = {}) {
  const { descriptor } = parseSfc(readSrc(rel), { filename: rel });
  const body =
    (descriptor.scriptSetup?.content ?? "") +
    (exportNames.length ? `\nexport { ${exportNames.join(", ")} };\n` : "");
  return execModule(body, imports, globals, rel, new Map());
}

// =========================================================================
// 第一批（s64-a-41）：全局工具、顶栏外壳、登录倒计时与无障碍对比度
// =========================================================================

test("S65 P1-112：gpuTiers 费率与后端实扣严格对齐且账号卡片优先采用后端估算续航", () => {
  const { GPU_TIER_SPECS } = loadTsModule("shared/utils/gpuTiers.ts");
  const byTier = new Map(GPU_TIER_SPECS.map((s) => [s.tier, s.cuPerHour]));
  assert.equal(byTier.get("T4-16GB"), 1.32);
  assert.equal(byTier.get("L4-24GB"), 2.73);
  assert.equal(byTier.get("A100-40GB"), 11.77);
  assert.equal(byTier.get("A100-80GB"), 14.5);
  assert.equal(byTier.get("H100-80GB"), 19.6);
  assert.equal(byTier.get("G4-Blackwell-96GB"), 12.35);
  const cards = readSrc("features/accounts/AccountCardsSection.vue");
  assert.match(cards, /estimated_hours_by_gpu/);
});

test("S65 P1-113：friendlyErrors 精准区分端口占用、普通英文含 oom 子串与本地连接拒绝", () => {
  const { translateHttpError } = loadTsModule("shared/utils/friendlyErrors.ts");

  const portBusy = translateHttpError(500, { detail: "listen tcp :8000: bind: address already in use" });
  assert.match(portBusy, /端口/);
  assert.doesNotMatch(portBusy, /显卡.*占用|解锁/);

  const portBusy2 = translateHttpError(500, { detail: "port 8080 is in use by another process" });
  assert.match(portBusy2, /端口/);
  assert.doesNotMatch(portBusy2, /显卡.*占用|解锁/);

  const notOom = translateHttpError(500, { detail: "waiting room timeout while queueing" });
  assert.doesNotMatch(notOom, /显存不足|内存不足/);

  const realOom = translateHttpError(500, { detail: "RuntimeError: CUDA out of memory (OOM)" });
  assert.match(realOom, /显存|内存/);

  const refused = translateHttpError(502, { detail: "dial tcp 127.0.0.1:8000: connect: connection refused" });
  assert.match(refused, /尚未监听端口|连接被拒绝|服务尚未就绪/);
  assert.doesNotMatch(refused, /代理连通性/);
});

test("S65 P2-122~125：业务弹窗门控、顶栏活跃算力号判空、登录墙钟倒计时与深底字号控件对比度", () => {
  const uiStoreSrc = readSrc("shared/stores/uiStore.ts");
  assert.match(uiStoreSrc, /hasBlockingBusinessModal/);
  assert.match(uiStoreSrc, /utilityModalCount/);

  const shellSrc = readSrc("app/layout/AppShell.vue");
  assert.match(shellSrc, /isBusinessModalBlocking/);
  assert.match(shellSrc, /role\s*!==\s*"storage"/);

  const cmdSrc = readSrc("features/onboarding/CommandPaletteModal.vue");
  assert.match(cmdSrc, /hasBlockingBusinessModal/);

  const loginSrc = readSrc("features/auth/LoginPage.vue");
  assert.match(loginSrc, /lockoutDeadlineMs/);
  assert.match(loginSrc, /visibilitychange/);

  const fontSrc = readSrc("shared/components/FontScaleControl.vue");
  assert.match(fontSrc, /onDarkSurface/);
  const drawerSrc = readSrc("app/layout/MobileNavigationDrawer.vue");
  assert.match(drawerSrc, /on-dark-surface/);
});

// =========================================================================
// 第二批（s64-a-35）：多区域抢卡、状态归因、并发追踪与总览页
// =========================================================================

test("S65 P1-097：taskStatus 仅由全局轮次事件改写轮次，并按 last_timestamp 防止乱序回退", () => {
  const { recordRacerProgress } = loadTsModule("features/racer/taskStatus.ts");
  const states = new Map();
  recordRacerProgress(states, {
    type: "round_waiting",
    message: "整任务等待第 2 轮",
    timestamp: "2026-12-20T00:01:00Z",
    event_source: "boot-1",
    seq: 10
  });
  recordRacerProgress(states, {
    type: "round_waiting",
    account_id: "acc-1",
    message: "单账号复核中",
    timestamp: "2026-12-20T00:01:05Z",
    event_source: "boot-1",
    seq: 11
  });
  assert.equal(states.get("round")?.message, "整任务等待第 2 轮", "带 account_id 的单账号等待日志不得覆盖整任务 round 状态槽");

  // 跨来源乱序日志：以 last_timestamp || timestamp 为准，较旧时间戳不得覆盖更新的已聚合成员
  recordRacerProgress(states, {
    type: "probe",
    message: "跨重启更新的探测",
    timestamp: "2026-12-20T00:00:10Z",
    last_timestamp: "2026-12-20T00:05:00Z",
    event_source: "boot-2",
    seq: 1
  });
  recordRacerProgress(states, {
    type: "probe",
    message: "较早时间乱序到达的旧探测",
    timestamp: "2026-12-20T00:02:00Z",
    event_source: "boot-3",
    seq: 99
  });
  assert.equal(states.get("round")?.message, "跨重启更新的探测");
});

test("S65 P2-088：并发追踪器在服务重启快照序号回绕时清除重启前旧批次残影", () => {
  const { useRacerConcurrency } = loadTsModule("features/racer/useRacerConcurrency.ts");
  const scope = vue.effectScope();
  try {
    const tasksRef = vue.ref([
      {
        id: "t1",
        status: "running",
        in_flight: 0,
        peak_concurrency: 2,
        concurrency_seq: 2,
        concurrency_timestamp: "2026-12-20T00:05:00Z",
        logs: [
          {
            task_id: "t1",
            type: "probe",
            event_source: "old-boot",
            seq: 50,
            in_flight: 2,
            peak_concurrency: 2,
            timestamp: "2026-12-20T00:00:50Z"
          }
        ]
      }
    ]);
    const tasksComputed = vue.computed(() => tasksRef.value);
    const tracker = scope.run(() => useRacerConcurrency(tasksComputed));
    assert.equal(tracker.counts(tasksRef.value[0]).current, 0, "重启后新快照序号回绕时必须取代旧日志在途并发残影");
    assert.equal(tracker.counts(tasksRef.value[0]).peak, 2, "全周期最高并发仍应保留历史峰值");
  } finally {
    scope.stop();
  }
});

test("S65 P1-096/P1-098/P2-089/P2-090/P2-091/P2-092：抢卡列表上限、复核清除、清屏水位、短卡型解析与总览模态判断", () => {
  const { resolveGpuTierId } = loadTsModule("features/racer/useRacerDraft.ts", {
    pinia: { defineStore: () => () => ({}) },
    "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ replace() {} }) },
    "@/shared/utils/safeStorage": {
      safeSession: { getItem: () => null, setItem() {}, removeItem() {} }
    }
  });
  assert.equal(resolveGpuTierId("T4"), "T4-16GB");
  assert.equal(resolveGpuTierId("L4"), "L4-24GB");
  assert.equal(resolveGpuTierId("A100-40GB"), "A100-40GB");

  const racerSrc = readSrc("features/racer/RacerPage.vue");
  assert.match(racerSrc, /limit=200/);
  assert.match(racerSrc, /hiddenRunningCount/);
  assert.match(racerSrc, /clearedMaxSeenTimeMs/);

  const taskListSrc = readSrc("features/racer/RacerTaskList.vue");
  assert.match(taskListSrc, /clearedAll/);

  const dashSrc = readSrc("features/dashboard/DashboardPage.vue");
  assert.match(dashSrc, /audio-transcriptions/);
  assert.match(dashSrc, /paraformer|qwen3/i);
  assert.match(dashSrc, /!accountsQuery\.isError\.value/);
});

// =========================================================================
// 第三批（s64-a-36）：账号总览、免费零单元 T4 计费隔离与显卡池
// =========================================================================

test("S65 P1-100：poolAccountPoints 不把零单元免费 T4 计入每小时消耗或预估扣费", () => {
  const { poolAccountPoints } = loadTsModule("features/accounts/poolAccountPoints.ts");
  const now = Date.now();
  const oneHourAgo = new Date(now - 3600_000).toISOString();
  const accounts = [
    {
      id: "a1", alias: "零单元测试号", cu_balance: 0, cu_balance_observed: 0,
      cu_balance_observed_at: oneHourAgo, cu_balance_reported: true, status: "active"
    },
    {
      id: "a2", alias: "正常计费号", cu_balance: 50, cu_balance_observed: 50,
      cu_balance_observed_at: oneHourAgo, cu_balance_reported: true, status: "active"
    }
  ];
  const nodes = [
    {
      id: "n-free",
      account_id: "a1",
      mode: "live",
      source_type: "colab",
      status: "running",
      gpu_type: "T4-16GB",
      zero_cu_t4: true,
      cu_per_hour: 0,
      created_at: oneHourAgo
    },
    {
      id: "n-paid",
      account_id: "a2",
      mode: "live",
      source_type: "colab",
      status: "running",
      gpu_type: "T4-16GB",
      zero_cu_t4: false,
      cu_per_hour: 1.96,
      created_at: oneHourAgo
    }
  ];
  const summaryMap = poolAccountPoints(accounts, nodes, "live", now);
  const freeSummary = summaryMap.get("a1");
  const paidSummary = summaryMap.get("a2");
  assert.ok(freeSummary && paidSummary);
  assert.equal(freeSummary.rate, 0, "免费零单元 T4 燃速必须为 0");
  assert.equal(freeSummary.estimated, 0, "免费零单元 T4 不应因按 1.96 扣费而出现误算");
  assert.ok((paidSummary.rate ?? 0) > 1.9, "正常付费 T4 仍按实际燃速计费");
  assert.ok((paidSummary.estimated ?? 50) < 49, "正常付费 T4 运行 1 小时后预估余额应下降");
});

test("S65 P1-099/P1-101/P2-093~096：账号续航口径、重授权锁别名、0-CU 跳转、过期状态与池总览停机区分", () => {
  assert.match(readSrc("features/accounts/AccountOverview.vue"), /active_billing_nodes_count/);
  assert.match(readSrc("features/accounts/CLIAccountModal.vue"), /:disabled="busy \|\| Boolean\(reauthorizeAccount\)"/);
  assert.match(readSrc("features/accounts/AccountFormModal.vue"), /value="expired"/);
  assert.match(readSrc("features/racer/ZeroCUT4Form.vue"), /initialAccountId/);
  assert.match(readSrc("features/accounts/PoolOverview.vue"), /typeof stats\?\.running_nodes === "number"/);
  assert.match(readSrc("features/accounts/NodeSnapshot.vue"), /refreshBeforeExport|capturedAt/);
});

// =========================================================================
// 第四批（s64-a-37）+ SE-OPS-08：显存/磁盘预检、分页补拉与部署失败远端尾行
// =========================================================================

test("S65 SE-OPS-08：extractFailureLogTail 与 diagnoseDeploymentLogs 准确解析后端脱敏尾行且不破坏分词器隐私护栏", () => {
  const { extractFailureLogTail, diagnoseDeploymentLogs } = loadTsModule("features/recipes/deployDiagnostics.ts");
  const logsWithTail = [
    "[部署任务] 已下发远端启动脚本，等待进程就绪...",
    "[部署诊断] 远端推理进程已退出，请结合以下真实日志排查。",
    "--- 远端启动日志末尾（已脱敏） ---",
    "Traceback (most recent call last):",
    "  File \"/opt/server.py\", line 42, in <module>",
    "ValueError: unsupported quantization config for current GPU"
  ];
  const tail = extractFailureLogTail(logsWithTail);
  assert.equal(tail.length, 3);
  assert.match(tail[2], /unsupported quantization config/);

  const diag = diagnoseDeploymentLogs(logsWithTail, "failed");
  assert.ok(diag);
  assert.deepEqual(diag.remoteTailLines, tail);

  // 非失败态绝不附加 remoteTailLines
  const runningDiag = diagnoseDeploymentLogs(logsWithTail, "running");
  assert.equal(runningDiag?.remoteTailLines, undefined);

  // 确认部署向导与模型卡片均提供专属尾行区块与复制入口
  assert.match(readSrc("features/recipes/DeployProgressPanel.vue"), /远端真实错误尾行/);
  assert.match(readSrc("features/deployments/DeploymentCard.vue"), /远端真实错误尾行/);
});

test("S65 P1-102~104 & P2-097~100：架构拦截识别、显存矩阵封顶、部署列表分状态补拉与配方导入校验", async () => {
  const seenPaths = [];
  const { deploymentListQuery } = loadTsModule("shared/api/deploymentList.ts", {
    "./client": {
      apiFetch: async (path) => {
        seenPaths.push(path);
        return { items: [], total: 0 };
      }
    }
  });
  assert.match(readSrc("features/recipes/vramEstimate.ts"), /GPTQ-Marlin|Compute Capability/);
  assert.match(readSrc("features/recipes/VramMatrixModal.vue"), /Math\.min\(128/);
  assert.match(readSrc("features/recipes/ImportRecipeModal.vue"), /\.slice\(0,\s*96\)/);
  assert.doesNotMatch(readSrc("features/recipes/ImportRecipeModal.vue"), /quantization:\s*"gguf_q4"/);

  const q = deploymentListQuery({ limit: 50, status: "failed", offset: 30 });
  await q.queryFn({ signal: new AbortController().signal });
  assert.match(seenPaths[0], /status=failed/);
  assert.match(seenPaths[0], /offset=30/);

  assert.match(readSrc("features/deployments/DeploymentsPage.vue"), /failedDepsQuery/);
  assert.match(readSrc("features/deployments/DeploymentsPage.vue"), /key_unavailable_reason/);
  assert.match(readSrc("features/deployments/TuningReconfigureModal.vue"), /forceOverrideReconfig/);
  assert.match(readSrc("features/recipes/DeploySuccessView.vue"), /watch\(\s*\(\)\s*=>\s*props\.deployment\.status/);
});

// =========================================================================
// 第五批（s64-a-38）：统一网关请求查询、音频面板保活、密钥治理与测试器
// =========================================================================

test("S65 P1-105~106 & P2-101~105：Claude 日志查询值、转写面板免销毁、密钥限速十万与停用密钥拦截", () => {
  const reqTab = readSrc("features/playground/GatewayRequestsTab.vue");
  assert.match(reqTab, /value="anthropic"/);
  assert.match(reqTab, /value="openai-audio-transcriptions"/);

  const pgSrc = readSrc("features/playground/PlaygroundPage.vue");
  assert.doesNotMatch(pgSrc, /<TranscriptionPanel[^>]*:key="selectedModel"/);
  assert.match(pgSrc, /embedding|rerank/);

  const audioSrc = readSrc("features/playground/AudioPanel.vue");
  assert.doesNotMatch(audioSrc, /<TranscriptionPanel[^>]*:key="model"/);

  const policySrc = readSrc("features/playground/GatewayKeyPolicyForm.vue");
  assert.match(policySrc, /max="100000"/);
  assert.match(policySrc, /latestIssuedKeyUsable/);

  const editorSrc = readSrc("features/playground/useGatewayKeyEditor.ts");
  assert.match(editorSrc, /100000/);
  assert.match(editorSrc, /setQueryData/);

  assert.match(readSrc("features/playground/VoiceLibraryModal.vue"), /loadVoices\(true\)/);
  assert.match(readSrc("features/playground/GatewayCurlTesterModal.vue"), /pingResult\.value = null/);
});

// =========================================================================
// 第六批（s64-a-39）：训练中心、WAV 0 字节块解析、终端自愈与远端文件管理器
// =========================================================================

test("S65 P2-107：audioPrep.pcmChunks 正常越过 0 字节 RIFF 扩展块而不提前截断有效 PCM 音频", async () => {
  const { pcmChunks } = loadTsModule("features/training/audioPrep.ts");
  // 构造最小合法 WAV：RIFF 头(12) + fmt 块(24) + 0 字节 JUNK 块(8) + data 块(8 + 16000 字节 PCM)
  const pcmBytes = 16000; // 16kHz 16-bit 单声道 = 0.5 秒
  const totalSize = 12 + 24 + 8 + 8 + pcmBytes;
  const buf = new ArrayBuffer(totalSize);
  const view = new DataView(buf);
  const writeAscii = (off, str) => {
    for (let i = 0; i < str.length; i++) view.setUint8(off + i, str.charCodeAt(i));
  };
  writeAscii(0, "RIFF");
  view.setUint32(4, totalSize - 8, true);
  writeAscii(8, "WAVE");
  // fmt 块
  writeAscii(12, "fmt ");
  view.setUint32(16, 16, true);
  view.setUint16(20, 1, true); // PCM
  view.setUint16(22, 1, true); // 单声道
  view.setUint32(24, 16000, true); // 16kHz
  view.setUint32(28, 32000, true); // 字节率
  view.setUint16(32, 2, true); // 块对齐
  view.setUint16(34, 16, true); // 位深
  // 0 字节 JUNK 块（chunkSize = 0 -> step = 8）
  writeAscii(36, "JUNK");
  view.setUint32(40, 0, true);
  // data 块
  writeAscii(44, "data");
  view.setUint32(48, pcmBytes, true);

  const blob = new Blob([buf], { type: "audio/wav" });
  const chunks = await pcmChunks(blob, 60);
  assert.ok(chunks, "遇到 0 字节 JUNK 块后仍须解析出后续 data 块");
  assert.equal(chunks.files.length, 1);
  assert.equal(chunks.seconds, 0.5);
  assert.equal(chunks.files[0].size, 44 + pcmBytes);
});

test("S65 P1-107~109 & P2-106/108/109/110/111：训练模型正则、云盘降级出口、300字保护、终端重连与文件软链截断", () => {
  const trainSrc = readSrc("features/training/TrainingPage.vue");
  const match = trainSrc.match(/deployPattern:\s*(\/qwen3-tts[^,\n]+)/);
  assert.ok(match, "必须存在 qwen3tts deployPattern");
  const re = eval(match[1]);
  assert.equal(re.test("Qwen/Qwen3-TTS-12Hz-1.7B-CustomVoice"), true);
  assert.equal(re.test("Qwen/Qwen3-TTS-12Hz-1.7B-VoiceDesign"), true);
  assert.equal(re.test("Qwen/Qwen3-TTS-12Hz-1.7B-Base"), false, "不得将 1.7B-Base 识别为可推理/试听目标");
  assert.match(trainSrc, /重新挂载谷歌云盘/);
  assert.match(trainSrc, /超过 300 字/);
  assert.match(trainSrc, /部署状态待核对/);

  const termSrc = readSrc("features/workbench/InteractiveTerminalPanel.vue");
  assert.match(termSrc, /reconnectBanner\.value = null/);
  assert.match(termSrc, /aria-label="重连终端"[\s\S]{0,120}connState === 'connecting'/);

  const filesSrc = readSrc("features/workbench/RemoteFilesPanel.vue");
  assert.match(filesSrc, /is_symlink\?: boolean/);
  assert.match(filesSrc, /dirTruncated/);
  assert.match(filesSrc, /dirSkippedInvalid/);
  assert.match(filesSrc, /readError\.message/);
});

// =========================================================================
// 第七批（s64-a-40）：系统设置、备份导入、代理分批、反代安全与体检
// =========================================================================

test("S65 P2-115：VpsReverseProxyBuilder 拦截连续斜杠与越界端口，并为 Nginx 子路径补齐 308 跳转", () => {
  const scope = vue.effectScope();
  try {
    const builder = scope.run(() =>
      execSfcSetup(
        "features/onboarding/VpsReverseProxyBuilder.vue",
        ["domain", "localPort", "subPath", "validationError", "caddyConfig", "nginxConfig"],
        {
          vue,
          "@/shared/stores/uiStore": { useUiStore: () => ({ notify() {} }) }
        },
        { withDefaults: (_p, d) => d, defineProps: () => ({}) }
      )
    );
    builder.domain.value = "nexus.example.com";
    builder.localPort.value = 8765;

    // 1. 连续斜杠必须报错拒绝，不得输出协议相对重定向
    builder.subPath.value = "//evil";
    assert.match(builder.validationError.value, /连续斜杠/);
    assert.doesNotMatch(builder.caddyConfig.value, /redir \/\/evil/);

    builder.subPath.value = "/a//b";
    assert.match(builder.validationError.value, /连续斜杠/);

    // 2. 越界端口必须报错，不得静默钳位为 1024/65535
    builder.subPath.value = "/nexus";
    builder.localPort.value = 80;
    assert.match(builder.validationError.value, /1024.*65535/);
    assert.doesNotMatch(builder.nginxConfig.value, /127\.0\.0\.1:1024/);

    // 3. 合法子路径下 Nginx 必须包含无尾斜杠 308 精准跳转块
    builder.localPort.value = 8765;
    assert.equal(builder.validationError.value, "");
    assert.match(builder.nginxConfig.value, /location = \/nexus \{\s*return 308 \/nexus\/;/);
  } finally {
    scope.stop();
  }
});

test("S65 P2-113：ProxiesPage 批量异常节点处置超过 2000 条自动分批提交并汇总计数", async () => {
  const batches = [];
  const notices = [];
  const scope = vue.effectScope();
  try {
    const page = scope.run(() =>
      execSfcSetup(
        "features/proxies/ProxiesPage.vue",
        ["batchDisableFailedMutation"],
        {
          vue: { ...vue, onBeforeUnmount() {} },
          "vue-router": { useRoute: () => ({ query: {} }), useRouter: () => ({ push() {}, replace() {} }) },
          "@tanstack/vue-query": {
            useQuery: () => ({
              data: vue.ref(null),
              isLoading: vue.ref(false),
              isFetching: vue.ref(false),
              isError: vue.ref(false),
              error: vue.ref(null),
              refetch: async () => ({})
            }),
            useMutation: (opts) => ({
              isPending: vue.ref(false),
              async mutate(vars) {
                const res = await opts.mutationFn(vars);
                opts.onSuccess?.(res, vars);
                return res;
              }
            }),
            useQueryClient: () => ({ invalidateQueries: () => {} })
          },
          "@/shared/api/client": {
            apiFetch: async (_path, opts) => {
              batches.push(opts.body.node_ids.length);
              return { ok: true, action: opts.body.action, updated_count: opts.body.node_ids.length - 1, skipped_count: 1 };
            }
          },
          "@/shared/stores/uiStore": {
            useUiStore: () => ({
              privacyMask: false,
              notify: (...args) => notices.push(args)
            })
          },
          "@/shared/utils/privacy": {
            maskProxyText: (t) => t
          }
        }
      )
    );

    const nodes = Array.from({ length: 4500 }, (_, i) => ({ id: `node-${i}` }));
    await page.batchDisableFailedMutation.mutate(nodes);
    assert.deepEqual(batches, [2000, 2000, 500], "4500 条异常节点须按 2000/2000/500 自动分批提交");
    assert.ok(notices.some((n) => String(n[1]).includes("4497")), "汇总提示应累计全部批次成功数量");
  } finally {
    scope.stop();
  }
});

test("S65 P1-110~111 & P2-112/114/116/117/118/119/120/121：告警锁定、16MB 备份、CSV 校验、审计枚举、组合键与体检直达", () => {
  const alertsSrc = readSrc("features/settings/AlertsSettingsPanel.vue");
  const disabledMatches = alertsSrc.match(/:disabled="updateWebhooksMutation\.isPending\.value"/g) || [];
  assert.ok(disabledMatches.length >= 8, "告警列表操作与弹窗 4 个表单控件均须在保存途中禁用");
  assert.doesNotMatch(alertsSrc, /editor\.revision !== formRevision\)\) return/);

  const backupSrc = readSrc("features/settings/BackupMigrationPanel.vue");
  assert.match(backupSrc, /const MAX_IMPORT_BYTES = 16 \* 1024 \* 1024/);
  assert.doesNotMatch(backupSrc, /≤2MB/);

  const ledgerSrc = readSrc("features/ledger/LedgerPage.vue");
  assert.match(ledgerSrc, /contentType\.includes\("text\/html"\)/);
  assert.match(ledgerSrc, /getStoredToken\(\) !== token/);
  assert.doesNotMatch(ledgerSrc, /watch\(byGpuList/);
  assert.match(readSrc("features/ledger/LedgerRecordsTable.vue"), /hasUnlistedSelectedGpu/);

  const auditSrc = readSrc("features/ledger/AuditLogsTable.vue");
  assert.match(auditSrc, /value="warning"/);
  assert.match(auditSrc, /value="skipped"/);
  assert.match(auditSrc, /"settings\.updated"/);
  assert.match(auditSrc, /"system\.backup_exported"/);
  assert.doesNotMatch(auditSrc, /<option value="success">/);

  const secSrc = readSrc("features/settings/SecuritySessionsPanel.vue");
  assert.doesNotMatch(secSrc, /:key="row\.masked_source"/);

  const cmdSrc = readSrc("features/onboarding/CommandPaletteModal.vue");
  assert.doesNotMatch(cmdSrc, /keywords:\s*`\$\{acc\.alias\}/);

  const proxySettingsSrc = readSrc("features/settings/ProxySettingsPanel.vue");
  assert.match(proxySettingsSrc, /default_proxy_decrypt_failed/);
  assert.match(proxySettingsSrc, /hf_token_decrypt_failed/);

  const mcpSrc = readSrc("features/settings/GatewayMcpPanel.vue");
  assert.match(mcpSrc, /unlock_node:\s*"/);

  const healthSrc = readSrc("features/onboarding/HealthCheckModal.vue");
  assert.match(healthSrc, /\/api\/system\/preflight\?fresh=true/);
  assert.match(healthSrc, /@click="void runCheck\(true\)"/);
  assert.match(healthSrc, /\/settings\?tab=security/);
});
