// 部署向导动态显存估算、五模态视觉与文案映射、标题智能拆分、显卡档位快筛、能力微标签与下载进度解析工具
import type { components } from "@/shared/api/schema.generated";

type RecipeOut = components["schemas"]["RecipeOut"];

export const QWEN4_NATIVE_KV = "bf16_nvfp4_kv";

export function supportsQwen4NativeKvGpu(gpu: string | undefined): boolean {
  const label = (gpu || "").trim().toUpperCase().replace(/^NVIDIA /, "");
  return ["G4", "G4-BLACKWELL-96GB", "RTX PRO 6000 BLACKWELL SERVER EDITION"].includes(label);
}

export const QUANT_LABELS: Record<string, string> = {
  bf16: "原版无损 BF16（高精度推荐大卡）",
  bf16_nvfp4_kv: "BF16 权重 + NVFP4 缓存（G4 长上下文）",
  fp16: "半精度 FP16（通用加速）",
  fp8: "八比特 FP8（显存减半接近无损）",
  int8: "八比特 INT8（节省显存）",
  int4: "四比特 INT4（极省显存）",
  awq: "AWQ 四比特预量化",
  gptq: "GPTQ 四比特预量化",
  bitsandbytes: "动态四比特量化（bitsandbytes）",
  gguf_q4: "GGUF Q4 均衡量化",
  Q4_K_M: "Q4_K_M 均衡档（性价比最佳推荐）",
  Q4_K_S: "Q4_K_S 轻省四比特档（更省显存）",
  Q4_K_XL: "Q4_K_XL 动态高精度四比特档",
  Q5_K_M: "Q5_K_M 高质量五比特档",
  Q5_K_S: "Q5_K_S 轻省五比特档",
  Q6_K: "Q6_K 近无损六比特高保真档",
  Q8_0: "Q8_0 八比特近无损档",
  IQ4_XS: "IQ4_XS 极限省显存档",
  Q3_K_XL: "Q3_K_XL 动态三比特高省显存档",
  Q3_K_M: "Q3_K_M 三比特极致压缩档",
  Q3_K_S: "Q3_K_S 三比特超低显存档",
  IQ2_XXS: "IQ2_XXS 极限二比特实验档",
  Q2_K: "Q2_K 二比特实验压缩档"
};

export interface ContextPresetItem {
  value: number;
  label: string;
  desc: string;
  aliases?: number[];
}

// 完整覆盖 4K / 8K / 16K / 32K / 64K / 128K / 200K / 400K / 800K / 1M 十档窗口
export const CONTEXT_PRESETS: readonly ContextPresetItem[] = [
  { value: 4096, label: "4K", desc: "极省显存" },
  { value: 8192, label: "8K", desc: "轻量对话" },
  { value: 16384, label: "16K", desc: "常规均衡" },
  { value: 32768, label: "32K", desc: "日常代码" },
  { value: 65536, label: "64K", desc: "长文分析" },
  { value: 131072, label: "128K", desc: "标准旗舰" },
  { value: 204800, label: "200K", desc: "超长项目", aliases: [200000] },
  { value: 409600, label: "400K", desc: "超大窗口", aliases: [400000] },
  { value: 819200, label: "800K", desc: "极限长文", aliases: [800000] },
  { value: 1048576, label: "1M", desc: "百万满血", aliases: [1000000] }
] as const;

export function matchesContextPreset(current: number | null | undefined, preset: ContextPresetItem): boolean {
  if (!current || !Number.isFinite(current)) return false;
  if (current === preset.value) return true;
  return Boolean(preset.aliases?.includes(current));
}

function quantBytesPerParam(raw?: string): number {
  const q = (raw || "").trim().toLowerCase();
  if (!q || q.includes("bf16") || q.includes("fp16")) return 2.0;
  if (q.includes("fp8") || q.includes("int8") || q.includes("q8")) return 1.05;
  if (q.includes("q6")) return 0.8;
  if (q.includes("q5")) return 0.68;
  if (q.includes("q4_k_s") || q.includes("iq4")) return 0.52;
  if (
    q.includes("q4") ||
    q.includes("int4") ||
    q.includes("awq") ||
    q.includes("gptq") ||
    q.includes("bitsandbytes")
  ) {
    return 0.58;
  }
  if (q.includes("q3")) return 0.44;
  if (q.includes("q2") || q.includes("iq2")) return 0.34;
  return 1.0;
}

/**
 * 依据当前所选量化档位与上下文长度实时估算所需显存（GB）
 */
export function estimateDynamicVramGb(
  recipe: Pick<RecipeOut, "estimated_vram_gb" | "default_quant" | "params_b">,
  selectedQuant?: string,
  selectedContext?: number,
  defaultContext?: number
): number {
  if (selectedQuant === QWEN4_NATIVE_KV) {
    const tokens = selectedContext || defaultContext || 131072;
    // 以原配方 128K BF16 实测基线替换缓存，单序列固定状态和 BF16 权重保持不变。
    const bytesPerToken = 10 * 2 * 2 * (256 / 16 * 9) + 10 * 128 / 4;
    const cacheDelta = (tokens * bytesPerToken - 131072 * 21120) / 2 ** 30;
    return Number(((recipe.estimated_vram_gb || 72) + cacheDelta).toFixed(2));
  }
  const baseVram = Math.max(1, Number(recipe.estimated_vram_gb) || 1);
  const defFactor = quantBytesPerParam(recipe.default_quant);
  const curFactor = quantBytesPerParam(selectedQuant || recipe.default_quant);

  // 权重部分按量化位宽比例动态缩放（保留 15% 固定运行时开销）
  const ratio = defFactor > 0 ? curFactor / defFactor : 1;
  const overhead = Math.min(4, baseVram * 0.15);
  let estimated = (baseVram - overhead) * ratio + overhead;

  // 若调整了上下文长度窗口，按参数量动态叠加 KV 缓存显存增量
  const curCtx = Number(selectedContext) || 0;
  const baseCtx = Math.max(4096, Number(defaultContext) || 16384);
  if (curCtx > 0 && curCtx !== baseCtx) {
    const paramsB = recipe.params_b > 0 ? recipe.params_b : Math.max(4, baseVram / 1.5);
    const gbPer32k = Math.max(0.8, paramsB * 0.065);
    const deltaChunks = (curCtx - baseCtx) / 32768;
    estimated = Math.max(overhead + 1, estimated + deltaChunks * gbPer32k);
  }

  return Number(Math.max(1, estimated).toFixed(1));
}

export function formatQuantLabel(opt: string): string {
  return QUANT_LABELS[opt] || `${opt}（自定义精度档位）`;
}

/** 提炼卡片硬件条专用的紧凑量化短标识（如 FP8 / BF16 / Q4_K_M / GGUF） */
export function formatCompactQuantTag(raw?: string | null): string {
  const clean = (raw || "").trim();
  if (!clean) return "";
  const lower = clean.toLowerCase();
  if (lower === QWEN4_NATIVE_KV) return "BF16 / NVFP4 KV";
  if (lower === "bf16") return "BF16";
  if (lower === "fp16") return "FP16";
  if (lower === "fp8") return "FP8";
  if (lower === "int8") return "INT8";
  if (lower === "int4") return "INT4";
  if (lower === "awq") return "AWQ";
  if (lower === "gptq") return "GPTQ";
  if (lower === "bitsandbytes") return "BNB4";
  if (lower === "gguf_q4") return "GGUF Q4";
  return clean.toUpperCase().slice(0, 10);
}

/** 统一判定模型配方是否属于语音转写（ASR）服务 */
export function isTranscriptionRecipe(recipe: {
  id?: string;
  name?: string;
  category?: string;
  model_repo?: string;
  description?: string;
  workflow_json?: Record<string, unknown>;
}): boolean {
  const wf = recipe.workflow_json;
  const gwProto = typeof wf?.gateway_protocol === "string" ? wf.gateway_protocol.toLowerCase() : "";
  const pipeKind = typeof wf?.pipeline_kind === "string" ? wf.pipeline_kind.toLowerCase() : "";
  const engine = typeof wf?.engine === "string" ? wf.engine.toLowerCase() : "";
  if (gwProto.includes("transcription") || pipeKind.includes("asr") || pipeKind.includes("whisper") || pipeKind.includes("sensevoice")) {
    return true;
  }
  if (engine === "transformers-audio" && (recipe.category || "").toLowerCase() === "audio") {
    return true;
  }
  const sig = `${recipe.id || ""} ${recipe.name || ""} ${recipe.model_repo || ""}`;
  return /(whisper|sensevoice|paraformer|\basr\b|语音转写|自动语音识别)/i.test(sig);
}

/** 将「模型英文主名 (中文亮点卖点)」优雅拆分为主标题与副亮点行，避免 1440px 卡片截断中文卖点 */
export function splitRecipeTitle(rawName: string): { mainTitle: string; tagline: string } {
  const trimmed = (rawName || "").trim();
  const match = trimmed.match(/^(.+?)\s*[（(]([^()（）]+)[)）]\s*$/);
  if (match && match[1].trim().length >= 3 && match[2].trim().length >= 2) {
    return { mainTitle: match[1].trim(), tagline: match[2].trim() };
  }
  return { mainTitle: trimmed, tagline: "" };
}

export interface ModalityUiMeta {
  kind: "chat" | "image" | "video" | "audio" | "transcription";
  label: string;
  actionLabel: string;
  readyActionLabel: string;
  pendingActionLabel: string;
  readyStageLabel: string;
  readyHint: string;
  waitingHint: string;
  badgeClass: string;
  accentBorderClass: string;
}

/** 统一解析全站各模态的图标色调、就绪文案与按钮动作名称（杜绝音频/视频出现「试聊」违和文案） */
export function resolveModalityUiMeta(
  protocol?: string | null,
  modelName?: string | null,
  category?: string | null
): ModalityUiMeta {
  const proto = (protocol || "").trim().toLowerCase();
  const cat = (category || "").trim().toLowerCase();
  const name = (modelName || "").trim().toLowerCase();

  if (
    proto.includes("transcription") ||
    proto === "audio-transcriptions" ||
    /(whisper|sensevoice|paraformer|\basr\b|语音转写|自动语音识别)/i.test(name)
  ) {
    return {
      kind: "transcription",
      label: "语音转写",
      actionLabel: "去转写音频",
      readyActionLabel: "已就绪 · 立即转写音频",
      pendingActionLabel: "前往试验场（就绪后转写）",
      readyStageLabel: "语音转写服务已就绪，可上传录音转文字",
      readyHint: "远端语音识别引擎已绿灯就绪，现在即可前往试验场「转写」工坊上传录音一键转文字。",
      waitingHint: "首次拉起需加载声学识别权重（约 1~3 分钟）；绿灯后即可上传录音实时转写。",
      badgeClass: "border-teal-500/35 bg-teal-500/12 text-teal-700 dark:text-teal-300",
      accentBorderClass: "border-l-teal-500"
    };
  }

  if (proto.includes("audio") || cat === "audio") {
    const isMusic = /music|歌曲|音乐/.test(name);
    return {
      kind: "audio",
      label: isMusic ? "AI 音乐" : "语音合成",
      actionLabel: isMusic ? "立即创作音乐" : "立即试听配音",
      readyActionLabel: isMusic ? "已就绪 · 立即创作音乐" : "已就绪 · 立即试听配音",
      pendingActionLabel: isMusic ? "前往试验场（就绪后作曲）" : "前往试验场（就绪后配音）",
      readyStageLabel: isMusic ? "音乐生成模型已就绪，可立即创作歌曲" : "语音合成模型已就绪，可立即配音试听",
      readyHint: isMusic
        ? "远端音乐引擎已绿灯就绪，前往试验场输入歌词与曲风即可生成带唱腔音频。"
        : "远端语音合成服务已绿灯就绪，前往试验场输入文本即可合成并在线试听。",
      waitingHint: "首次拉起需准备音频环境并加载声学权重（约 1~3 分钟）；绿灯后即可在线试听并下载。",
      badgeClass: "border-emerald-500/35 bg-emerald-500/12 text-emerald-700 dark:text-emerald-300",
      accentBorderClass: "border-l-emerald-500"
    };
  }

  if (proto.includes("video") || cat === "video") {
    return {
      kind: "video",
      label: "视频生成",
      actionLabel: "立即生视频",
      readyActionLabel: "已就绪 · 立即生视频",
      pendingActionLabel: "前往试验场（就绪后生视频）",
      readyStageLabel: "视频生成引擎已就绪，可立即渲染短视频",
      readyHint: "远端视频引擎已绿灯就绪，前往试验场输入镜头描述即可渲染并在线播放 MP4。",
      waitingHint: "视频模型权重较大，首次加载约需 3~8 分钟；进度实时更新，绿灯后即可生成短视频。",
      badgeClass: "border-amber-500/35 bg-amber-500/12 text-amber-700 dark:text-amber-300",
      accentBorderClass: "border-l-amber-500"
    };
  }

  if (proto.includes("image") || cat === "image") {
    return {
      kind: "image",
      label: "图像生成",
      actionLabel: "立即画一张",
      readyActionLabel: "已就绪 · 立即画一张",
      pendingActionLabel: "前往试验场（就绪后绘新图）",
      readyStageLabel: "绘图模型已就绪，可立即出图预览",
      readyHint: "远端绘图引擎已绿灯就绪，前往试验场输入中文画面描述即可高清出图并下载。",
      waitingHint: "首次拉起需准备绘图环境与权重加载（约 2~5 分钟）；绿灯后即可在试验场画图预览。",
      badgeClass: "border-violet-500/35 bg-violet-500/12 text-violet-700 dark:text-violet-300",
      accentBorderClass: "border-l-violet-500"
    };
  }

  return {
    kind: "chat",
    label: cat === "uncensored" ? "无审查对话" : "文本对话",
    actionLabel: "立即试聊",
    readyActionLabel: "已就绪 · 立即前往试聊",
    pendingActionLabel: "前往试验场（就绪后试聊）",
    readyStageLabel: "大语言模型已就绪，可立即流式对话",
    readyHint: "远端推理服务已绿灯就绪，现在即可前往试验场流式试聊，或把三件套粘贴到外部软件。",
    waitingHint: "首次拉起需下载权重并装入显存（通常 1~5 分钟）；请先趁加载间隙复制保存专属密钥。",
    badgeClass:
      cat === "uncensored"
        ? "border-rose-500/35 bg-rose-500/12 text-rose-700 dark:text-rose-300"
        : "border-sky-500/35 bg-sky-500/12 text-sky-700 dark:text-sky-300",
    accentBorderClass: "border-l-sky-500"
  };
}

/** 修正后端实时状态通用文案，防止非对话模态出现「可立即对话 / 试聊」等跨模态违和字样 */
export function adaptLiveStatusTextForModality(
  protocol: string | null | undefined,
  modelName: string | null | undefined,
  stage: string | undefined,
  rawStageLabel: string | undefined,
  rawHint: string | undefined
): { stageLabel: string; hint: string } {
  const meta = resolveModalityUiMeta(protocol, modelName);
  if (meta.kind === "chat") {
    return {
      stageLabel: rawStageLabel || "正在探查远端运行状态与权重加载进度...",
      hint: rawHint || meta.waitingHint
    };
  }
  if (stage === "ready") {
    const labelBad = !rawStageLabel || /对话|试聊/.test(rawStageLabel);
    const hintBad = !rawHint || /对话|试聊/.test(rawHint);
    return {
      stageLabel: labelBad ? meta.readyStageLabel : rawStageLabel,
      hint: hintBad ? meta.readyHint : rawHint
    };
  }
  const fixedHint = rawHint
    ? rawHint.replace(/立刻试聊|立即试聊|直接开聊/g, meta.actionLabel)
    : meta.waitingHint;
  return {
    stageLabel: rawStageLabel ? rawStageLabel.replace(/对话/g, meta.label) : "正在探查远端运行状态与权重加载进度...",
    hint: fixedHint
  };
}

export type RecipeGpuTierFilter = "all" | "t4" | "l4" | "a100" | "g4";

export interface RecipeGpuTierOption {
  key: RecipeGpuTierFilter;
  label: string;
  hint: string;
}

export const RECIPE_GPU_TIER_OPTIONS: readonly RecipeGpuTierOption[] = [
  { key: "all", label: "全部档位", hint: "展示当前分类下全部显存阶梯模型" },
  { key: "t4", label: "T4 16G", hint: "预计显存 ≤ 16 GB，入门免费显卡可跑" },
  { key: "l4", label: "L4 24G", hint: "预计显存 ≤ 24 GB，高性价比主力显卡可跑" },
  { key: "a100", label: "A100 40G+", hint: "25~80 GB 专业大显存或推荐 A100/H100 档位" },
  { key: "g4", label: "G4 96G 旗舰", hint: "超 48 GB 显存或推荐 G4 96G 旗舰满血运行" }
] as const;

export function matchesRecipeGpuTier(
  recipe: { estimated_vram_gb: number; default_gpu?: string },
  tier: RecipeGpuTierFilter
): boolean {
  if (tier === "all") return true;
  const vram = Number(recipe.estimated_vram_gb) || 0;
  const gpu = (recipe.default_gpu || "").toUpperCase();
  if (tier === "t4") return vram <= 16;
  if (tier === "l4") return vram <= 24;
  if (tier === "a100") return (vram > 24 && vram <= 80) || (/(A100|H100)/.test(gpu) && vram <= 80);
  if (tier === "g4") return vram > 48 || /(G4|BLACKWELL|96G)/.test(gpu);
  return true;
}

export interface RecipeCapabilityBadge {
  label: string;
  tone: "sky" | "indigo" | "emerald" | "amber" | "rose";
}

/** 从配方名称、简介、仓库与分类提炼最多 2 枚精炼纯简体中文能力微标签 */
export function extractRecipeCapabilityBadges(recipe: {
  name?: string;
  description?: string;
  category?: string;
  model_repo?: string;
  release_label?: string;
  default_quant?: string;
  workflow_json?: Record<string, unknown>;
}): RecipeCapabilityBadge[] {
  const wfTags = Array.isArray(recipe.workflow_json?.tags)
    ? (recipe.workflow_json?.tags as unknown[]).map(String).join(" ")
    : "";
  const haystack = [
    recipe.name || "",
    recipe.description || "",
    recipe.model_repo || "",
    recipe.release_label || "",
    recipe.default_quant || "",
    wfTags
  ]
    .join(" ")
    .toLowerCase();
  const cat = (recipe.category || "").trim().toLowerCase();
  const badges: RecipeCapabilityBadge[] = [];
  const pushBadge = (label: string, tone: RecipeCapabilityBadge["tone"]) => {
    if (badges.length >= 2) return;
    if (badges.some((b) => b.label === label)) return;
    badges.push({ label, tone });
  };

  if (cat === "audio") {
    if (isTranscriptionRecipe(recipe)) {
      pushBadge("语音转写", "emerald");
      if (/(99|srt|vtt|字幕|whisper)/.test(haystack)) {
        pushBadge("多语种字幕", "sky");
      } else if (/(sensevoice|方言|粤|15 倍|中文转写)/.test(haystack)) {
        pushBadge("中文方言极速", "sky");
      } else if (/(极速|超轻量|轻量|turbo|small)/.test(haystack)) {
        pushBadge("极速轻量", "sky");
      }
      return badges;
    }
    if (/(minimax[-_]?music|歌曲|唱腔|音乐)/.test(haystack)) {
      pushBadge("音乐生成", "indigo");
      pushBadge("带唱腔歌曲", "amber");
    }
    if (/(voicedesign|voice-design|声音设计|音色设计)/.test(haystack)) {
      pushBadge("声音设计", "indigo");
    }
    if (/(零样本|语音克隆|声纹克隆|clone|zero-shot|voxcpm|omnivoice|cosyvoice|indextts|f5-tts|chatterbox)/.test(haystack)) {
      pushBadge("零样本克隆", "emerald");
    }
    if (/(kokoro|82m|0\.6b|极速|超轻量|轻量)/.test(haystack)) {
      pushBadge("极速轻量", "sky");
    }
    if (/(customvoice|情感|多角色|多语种|情绪|自然配音|播报)/.test(haystack)) {
      pushBadge("情感配音", "amber");
    }
    return badges;
  }

  if (cat === "image") {
    const cleaned = haystack.replace(/非蒸馏/g, "");
    if (/(edit|修图|编辑|改图|kontext|inpaint)/.test(cleaned)) {
      pushBadge("图像编辑", "indigo");
    }
    if (/(中文|汉字|海报|排版|qwen-image|glm-image)/.test(cleaned)) {
      pushBadge("中文海报", "amber");
    }
    if (/(turbo|klein|schnell|极速|4步|8步|蒸馏)/.test(cleaned)) {
      pushBadge("极速出图", "emerald");
    } else if (/(非蒸馏|精细采样|2048)/.test(haystack)) {
      pushBadge("旗舰画质", "indigo");
    }
    if (/(flux|chroma|写实|摄影|人像|电影质感|hidream)/.test(cleaned)) {
      pushBadge("写实画质", "sky");
    }
    return badges;
  }

  if (cat === "video") {
    if (/(音画同生|音视频同生|音频同步|配音同步|ltx-2|minimax[-_]h3)/.test(haystack)) {
      pushBadge("音画同生", "indigo");
    }
    if (/(i2v|ti2v|图生视频|首尾帧|framepack)/.test(haystack)) {
      pushBadge("图生视频", "emerald");
    }
    if (/(实时|极速|lite|distilled)/.test(haystack)) {
      pushBadge("实时极速", "amber");
    }
    if (/(a14b|hunyuanvideo|wan2|电影|1080p|高帧)/.test(haystack)) {
      pushBadge("电影级画质", "sky");
    }
    if (badges.length === 0 && /(t2v|文生视频)/.test(haystack)) {
      pushBadge("文生视频", "sky");
    }
    return badges;
  }

  if (/(coder|代码|编程|开发|sql)/.test(haystack)) pushBadge("代码推理", "indigo");
  if (/(thinking|qwq|deepseek-r1|r1-|深度思考|慢思考|逻辑推理|数学推理|reasoning)/.test(haystack)) {
    pushBadge("深度思考", "sky");
  }
  if (/(qwen.*-vl|vl-|全模态|多模态|视觉理解|看图|图文|gemma-4)/.test(haystack)) {
    pushBadge("多模态视觉", "emerald");
  }
  if (/(长上下文|128k|256k|409600|百万字|长文档|长文本)/.test(haystack)) {
    pushBadge("长上下文", "amber");
  }
  if (badges.length < 2 && /(gguf|q4_k_m|int4|低显存)/.test(haystack)) {
    pushBadge("低显存量化", "emerald");
  }
  if (badges.length === 0 && cat === "uncensored") {
    pushBadge("零拒答微调", "rose");
  }
  return badges;
}

const CATEGORY_ORDER: Record<string, number> = {
  llm: 0,
  uncensored: 1,
  image: 2,
  video: 3,
  audio: 4,
  custom: 5
};

const FLAGSHIP_PRIORITY_PATTERNS: readonly RegExp[] = [
  /qwen4[-_]?35b.*fp8/i,
  /qwen4[-_]?35b.*gguf/i,
  /qwen3\.?8[-_]?27b/i,
  /qwen3\.?6[-_]?27b/i,
  /gemma[-_]?4[-_]?31b/i,
  /gemma[-_]?4[-_]?26b/i,
  /qwen3[-_]?coder[-_]?next/i,
  /deepseek[-_]?v4/i,
  /deepseek[-_]?r1/i,
  /glm[-_]?4\.?7/i,
  /gpt[-_]?oss[-_]?120b/i,
  /gpt[-_]?oss[-_]?20b/i,
  /minimax[-_]?h3/i,
  /flux\.?2/i,
  /qwen[-_]?image/i,
  /wan2\.?2/i,
  /ltx[-_]?2/i,
  /whisper[-_]?large[-_]?v3[-_]?turbo/i,
  /sensevoice[-_]?small/i,
  /voxcpm2/i,
  /minimax[-_]?music/i
];

/** 核心旗舰标杆模型判定（每模态克制挑选代表旗舰，授予精致推荐微标） */
const FLAGSHIP_BADGE_PATTERNS: readonly RegExp[] = [
  /qwen4[-_]?35b.*fp8/i,
  /qwen4[-_]?35b.*gguf/i,
  /gemma[-_]?4[-_]?31b/i,
  /qwen3[-_]?coder[-_]?next/i,
  /deepseek[-_]?v4/i,
  /flux\.?2[-_]?dev/i,
  /qwen[-_]?image/i,
  /wan2\.?2.*a14b/i,
  /minimax[-_]?h3/i,
  /ltx[-_]?2/i,
  /whisper[-_]?large[-_]?v3[-_]?turbo/i,
  /minimax[-_]?music/i,
  /voxcpm2/i
];

export function isFlagshipRecipe(recipe: Pick<RecipeOut, "id" | "name" | "model_repo" | "builtin">): boolean {
  if (!recipe.builtin) return false;
  const sig = `${recipe.id} ${recipe.name} ${recipe.model_repo || ""}`;
  return FLAGSHIP_BADGE_PATTERNS.some((pattern) => pattern.test(sig));
}

/**
 * 旗舰大模型置顶推荐排序权重（绝不让语音/小模型按字母排在首位）
 */
export function computeRecipeRecommendRank(recipe: RecipeOut): number {
  const catBase = (CATEGORY_ORDER[recipe.category] ?? 6) * 1000;
  const sig = `${recipe.id} ${recipe.name} ${recipe.model_repo || ""}`;
  let flagshipIdx = 500;
  for (let i = 0; i < FLAGSHIP_PRIORITY_PATTERNS.length; i += 1) {
    if (FLAGSHIP_PRIORITY_PATTERNS[i].test(sig)) {
      flagshipIdx = i * 10;
      break;
    }
  }
  // 自定义/克隆副本仅保留极轻排序微调（+15），不再施加 +120 惩罚沉底
  const builtinBonus = recipe.builtin ? 0 : 15;
  const paramBonus = Math.max(0, 99 - Math.min(99, Math.round(Number(recipe.params_b) || 0)));
  return catBase + flagshipIdx + builtinBonus + paramBonus * 0.1;
}

export interface DownloadProgressInfo {
  percent: number | null;
  speedText: string | null;
  summaryText: string | null;
}

/** 从云端启动日志末尾提取权重下载百分比、速度与分片进度 */
export function extractDownloadProgress(logs?: string[] | null): DownloadProgressInfo {
  if (!Array.isArray(logs) || logs.length === 0) {
    return { percent: null, speedText: null, summaryText: null };
  }
  let percent: number | null = null;
  let speedText: string | null = null;
  let summaryText: string | null = null;

  for (let i = logs.length - 1; i >= 0; i -= 1) {
    const line = String(logs[i] || "").trim();
    if (!line) continue;

    if (percent === null) {
      const pctMatch = line.match(/(\d{1,3}(?:\.\d+)?)\s*%/);
      if (pctMatch) {
        const val = Number(pctMatch[1]);
        if (Number.isFinite(val) && val >= 0 && val <= 100) {
          percent = Math.round(val);
        }
      }
    }
    if (speedText === null) {
      const spdMatch = line.match(/(\d+(?:\.\d+)?\s*(?:GB|MB|KB|GiB|MiB|KiB|B)\/s)/i);
      if (spdMatch) speedText = spdMatch[1].replace(/\s+/g, " ");
    }
    if (summaryText === null) {
      const fracMatch = line.match(
        /(\d+(?:\.\d+)?\s*(?:GiB|MiB|KiB|GB|MB|KB|G|M|K)\s*\/\s*\d+(?:\.\d+)?\s*(?:GiB|MiB|KiB|GB|MB|KB|G|M|K))/i
      );
      if (fracMatch) {
        summaryText = fracMatch[1].replace(/\s+/g, "");
      } else {
        const filesMatch = line.match(/Fetching\s+(\d+)\s+files.*?(\d+\s*\/\s*\d+)/i);
        if (filesMatch) summaryText = `分片 ${filesMatch[2].replace(/\s+/g, "")}`;
      }
    }
    if (percent !== null && speedText !== null && summaryText !== null) break;
  }
  return { percent, speedText, summaryText };
}

export function triggerJsonDownload(filename: string, data: unknown): void {
  const blob = new Blob([JSON.stringify(data, null, 2)], { type: "application/json;charset=utf-8" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = filename;
  document.body.appendChild(a);
  a.click();
  document.body.removeChild(a);
  window.setTimeout(() => URL.revokeObjectURL(url), 1000);
}
