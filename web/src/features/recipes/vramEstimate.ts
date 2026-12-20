// 部署向导动态显存估算、五模态视觉与文案映射、标题智能拆分、显卡档位快筛、能力微标签与下载进度解析工具
import type { components } from "@/shared/api/schema.generated";

type RecipeOut = components["schemas"]["RecipeOut"];

type RecipeMemory = Pick<RecipeOut, "estimated_vram_gb" | "default_vram_gb">;
export const VRAM_SAFE_FRACTION = 0.92;

type Budget = { required_vram_gb: number; input?: { quantization?: string } | null; tiers?: components["schemas"]["GPUTierEvaluation"][] | null };

// T4 的动态降级试算只反映在显卡档位中。架构不兼容不能用容量强制覆盖。
export function nodeBudget(estimate?: Budget | null, gpu?: string, quant?: string) {
  const t4 = gpu?.toUpperCase().includes("T4");
  const tier = estimate?.tiers?.find(t => t4 ? t.gpu_type === "T4" :
    !nvfp4Unavailable("bf16_nvfp4_kv", gpu) && t.gpu_type.startsWith("G4"));
  const blocked =
    tier?.status === "blocked" &&
    /原生 FP8|NVFP4|显卡架构不兼容拦截|GPTQ-Marlin|Compute Capability/i.test(tier.reason);
  const block = blocked ? tier.reason : nvfp4Unavailable(quant?.trim() || estimate?.input?.quantization, gpu)
    ? "NVFP4 缓存仅适用于指定的 Qwen4 配方和 G4 Blackwell 显卡" : "";
  const required = t4 && tier && Number.isFinite(tier.headroom_gb) && tier.vram_gb > 0
    ? Math.max(0, Math.round((tier.vram_gb - tier.headroom_gb) * 100) / 100)
    : estimate?.required_vram_gb ?? 0;
  return { required, block };
}

/** 与后端显卡架构判定一致，显存覆盖不能替代硬件支持。 */
export function nvfp4Unavailable(quant?: string, gpu?: string) {
  if (quant?.trim().toLowerCase() !== "bf16_nvfp4_kv") return false;
  const name = gpu?.trim().toUpperCase().replace(/^NVIDIA /, "") || "";
  return !["G4", "G4-BLACKWELL-96GB", "RTX PRO 6000 BLACKWELL SERVER EDITION"].includes(name);
}

export function defaultVramGb(recipe: RecipeMemory): number {
  return recipe.default_vram_gb ?? recipe.estimated_vram_gb;
}

export function emptyCardFit(required: number, total: number) {
  if (total <= 0) return { fits: false, level: "none", tone: "neutral", label: "暂无参考卡" } as const;
  const limit = total * VRAM_SAFE_FRACTION;
  if (required > limit) return {
    fits: false, level: "blocked", tone: "danger", label: `超空卡安全线 ${(required - limit).toFixed(1)} GB`
  } as const;
  return required <= total * 0.78
    ? { fits: true, level: "safe", tone: "success", label: "空卡余量充足" } as const
    : { fits: true, level: "tight", tone: "warning", label: "空卡余量紧凑" } as const;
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
  "UD-Q4_K_XL": "UD-Q4_K_XL 动态高精度四比特档",
  Q5_K: "Q5_K 高质量五比特均衡档",
  Q5_K_M: "Q5_K_M 高质量五比特档",
  Q5_K_S: "Q5_K_S 轻省五比特档",
  Q6_K: "Q6_K 近无损六比特高保真档",
  Q8_0: "Q8_0 八比特近无损档",
  IQ4_XS: "IQ4_XS 极限省显存档",
  Q3_K_XL: "Q3_K_XL 动态三比特高省显存档",
  Q3_K_M: "Q3_K_M 三比特极致压缩档",
  Q3_K_S: "Q3_K_S 三比特超低显存档",
  IQ3_S: "IQ3_S 极限三比特压缩档",
  IQ3_XXS: "IQ3_XXS 超极限三比特压缩档",
  Q2_K_XL: "Q2_K_XL 动态二比特极限压缩档",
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

export function formatQuantLabel(opt: string): string {
  return QUANT_LABELS[opt] || `${opt}（自定义精度档位）`;
}

/** 提炼卡片硬件条专用的紧凑量化短标识（如 FP8 / BF16 / Q4_K_M / GGUF） */
export function formatCompactQuantTag(raw?: string | null): string {
  const clean = (raw || "").trim();
  if (!clean) return "";
  const lower = clean.toLowerCase();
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
  if (gwProto.includes("transcription") || pipeKind.includes("asr") || pipeKind.includes("whisper") || pipeKind.includes("sensevoice") || pipeKind.includes("qwen3_asr")) {
    return true;
  }
  if (engine === "transformers-audio" && (recipe.category || "").toLowerCase() === "audio") {
    return true;
  }
  const sig = `${recipe.id || ""} ${recipe.name || ""} ${recipe.model_repo || ""}`;
  return /(whisper|qwen3[-_]?asr|sensevoice|paraformer|\basr\b|语音转写|自动语音识别)/i.test(sig);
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
    /(whisper|qwen3[-_]?asr|sensevoice|paraformer|\basr\b|语音转写|自动语音识别)/i.test(name)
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
    const isMusic = /music|ace[-_]?step|yue2|歌曲|作曲|音乐/.test(name);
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
    waitingHint: "正在检查引擎和模型文件。首次启动耗时取决于下载、加载和编译进度。",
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
  rawHint: string | undefined,
  progress?: StartupDisplay | null
): { stageLabel: string; hint: string } {
  if (progress && (stage !== progress.phase || !rawHint || !rawStageLabel)) {
    return {
      stageLabel: "正在" + progress.title,
      hint: "进度按当前阶段单独计算，完成后还需确认服务就绪。"
    };
  }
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
  { key: "t4", label: "T4 16 GB", hint: "默认参数预估不超过 16 GB" },
  { key: "l4", label: "L4 24 GB", hint: "默认参数预估不超过 24 GB" },
  { key: "a100", label: "A100 40 GB+", hint: "默认参数预估在 24 至 80 GB，或推荐使用 A100 / H100 且预估不超过 80 GB" },
  { key: "g4", label: "G4 96 GB", hint: "默认参数预估超过 48 GB，或推荐使用 G4" }
] as const;

export function matchesRecipeGpuTier(
  recipe: RecipeMemory & { default_gpu?: string },
  tier: RecipeGpuTierFilter
): boolean {
  if (tier === "all") return true;
  const vram = defaultVramGb(recipe);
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
      if (/(qwen3[-_]?asr|52 语|22 中文方言)/.test(haystack)) {
        pushBadge("多语种方言", "sky");
      } else if (/(99|srt|vtt|字幕|whisper)/.test(haystack)) {
        pushBadge("多语种字幕", "sky");
      } else if (/(sensevoice|方言|粤|15 倍|中文转写)/.test(haystack)) {
        pushBadge("中文方言极速", "sky");
      } else if (/(极速|超轻量|轻量|turbo|small)/.test(haystack)) {
        pushBadge("极速轻量", "sky");
      }
      return badges;
    }
    if (/(minimax[-_]?music|ace[-_]?step|yue2|歌曲|作曲|唱腔|音乐)/.test(haystack)) {
      pushBadge("音乐生成", "indigo");
      pushBadge(/(ace[-_]?step|yue2)/.test(haystack) ? "全曲立体声" : "带唱腔歌曲", "amber");
    }
    if (/(voicedesign|voice-design|声音设计|音色设计)/.test(haystack)) {
      pushBadge("声音设计", "indigo");
    }
    if (/(drama[-_]?3|多角色|广播剧)/.test(haystack)) {
      pushBadge("多角色剧场", "indigo");
    }
    if (/(零样本|语音克隆|声纹克隆|clone|zero-shot|voxcpm|qwen3-tts-12hz-1\.7b-base|omnivoice|cosyvoice|indextts|moss-tts|f5-tts|chatterbox)/.test(haystack)) {
      pushBadge("零样本克隆", "emerald");
    }
    if (/(kokoro|82m|0\.6b|极速|超轻量|轻量)/.test(haystack)) {
      pushBadge("极速轻量", "sky");
    }
    if (/(customvoice|情感|多角色|多语种|情绪|自然配音|播报|长篇)/.test(haystack)) {
      pushBadge("情感配音", "amber");
    }
    return badges;
  }

  if (cat === "image") {
    const cleaned = haystack.replace(/非蒸馏/g, "");
    if (/(edit|修图|编辑|改图|kontext|inpaint)/.test(cleaned)) {
      pushBadge("图像编辑", "indigo");
    }
    if (/(中文|汉字|海报|排版|qwen-image|glm-image|ernie-image|ideogram)/.test(cleaned)) {
      pushBadge("中文海报", "amber");
    }
    if (/(turbo|klein|schnell|极速|4步|8步|蒸馏)/.test(cleaned)) {
      pushBadge("极速出图", "emerald");
    } else if (/(非蒸馏|精细采样|2048|33\.1b|32b|旗舰)/.test(haystack)) {
      pushBadge("旗舰画质", "indigo");
    }
    if (/(flux|chroma|写实|摄影|人像|电影质感|hidream|krea|minimax-h3)/.test(cleaned)) {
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
  /flux[-_.]?3/i,
  /flux\.?2[-_]?dev/i,
  /krea[-_]?2/i,
  /ideogram[-_]?4\.?6/i,
  /ernie[-_]?image/i,
  /qwen[-_]?image[-_]?2512/i,
  /flux\.?2/i,
  /qwen[-_]?image/i,
  /wan2\.?2/i,
  /ltx[-_]?2/i,
  /qwen3[-_]?asr[-_]?1\.7b/i,
  /whisper[-_]?large[-_]?v3[-_]?turbo/i,
  /sensevoice[-_]?small/i,
  /qwen3[-_]?tts[-_]?12hz[-_]?1\.7b[-_]?base/i,
  /voxcpm2/i,
  /cosyvoice3/i,
  /indextts[-_]?2\.5/i,
  /moss[-_]?tts[-_]?v1\.5/i,
  /drama[-_]?3/i,
  /ace[-_]?step/i,
  /yue2/i,
  /minimax[-_]?music/i
];

/** 核心旗舰标杆模型判定（每模态克制挑选代表旗舰，授予精致推荐微标） */
const FLAGSHIP_BADGE_PATTERNS: readonly RegExp[] = [
  /qwen4[-_]?35b.*fp8/i,
  /qwen4[-_]?35b.*gguf/i,
  /gemma[-_]?4[-_]?31b/i,
  /qwen3[-_]?coder[-_]?next/i,
  /deepseek[-_]?v4/i,
  /flux[-_.]?3[-_]?image/i,
  /flux\.?2[-_]?dev/i,
  /ernie[-_]?image/i,
  /qwen[-_]?image/i,
  /wan2\.?2.*a14b/i,
  /minimax[-_]?h3/i,
  /ltx[-_]?2/i,
  /qwen3[-_]?asr[-_]?1\.7b/i,
  /whisper[-_]?large[-_]?v3[-_]?turbo/i,
  /qwen3[-_]?tts[-_]?12hz[-_]?1\.7b[-_]?base/i,
  /ace[-_]?step/i,
  /yue2/i,
  /drama[-_]?3/i,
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

type LiveStatus = components["schemas"]["DeploymentLiveStatusResponse"];
type ProgressReport = NonNullable<LiveStatus["startup_progress"]>;
const phaseTitles = { downloading: "下载权重", loading: "加载分片", compiling: "编译引擎" } as const;
type Phase = keyof typeof phaseTitles;
export interface StartupDisplay extends DownloadProgressInfo {
  phase: Phase;
  title: string;
}

function isMeasuredStage(stage: string): stage is Phase {
  return stage === "downloading" || stage === "loading" || stage === "compiling";
}

function formatCounts(done: number, total: number, unit?: string): string {
  if (unit === "bytes") {
    const units = ["B", "KiB", "MiB", "GiB", "TiB", "PiB"];
    const i = Math.min(units.length - 1, Math.floor(Math.log2(total) / 10));
    const format = (n: number) => Number((n / 1024 ** i).toFixed(2));
    return `${format(done)}/${format(total)} ${units[i]}`;
  }
  const suffix = unit === "shards" ? " 分片" : unit === "files" ? " 文件" :
    unit === "steps" ? " 步" : unit === "graphs" ? " 张计算图" : "";
  return `${done}/${total}${suffix}`;
}

function displayProgress(phase: Phase, report: ProgressReport): StartupDisplay {
  const { completed, total, percent } = report;
  let ratio = typeof percent === "number" && percent >= 0 && percent <= 100 ? percent : null;
  let summary = report.summary_text || null;
  if (typeof completed === "number" && Number.isSafeInteger(completed) &&
      typeof total === "number" && Number.isSafeInteger(total) && total > 0 && completed >= 0 && completed <= total) {
    // 四舍五入不能让未完成的阶段提前显示 100%。
    ratio = completed === total ? 100 : Math.min(99.9, Math.round(completed * 1000 / total) / 10);
    summary = formatCounts(completed, total, report.unit);
  }
  return {
    title: phaseTitles[phase], phase, percent: ratio, summaryText: summary,
    speedText: phase === "downloading" ? report.speed_text || null : null
  };
}

// 旧接口没有 startup_progress。只从同一行取值，按时间倒序识别阶段，不能拼接其他阶段的数字。
function legacyProgress(logs: readonly string[] | null | undefined): ProgressReport | null {
  const lines = (logs ?? []).slice(-30).join("\n").split(/[\r\n]+/);
  for (const line of lines.reverse()) {
    if (/application startup complete|uvicorn running on|server is listening on|started server process|engine startup complete|服务端口已就绪/i.test(line)) return null;
    if (/KV cache usage|installing|安装依赖|\.whl\b|\.tar\.gz\b|tokenizer\.json|compilation_config[=:]|download_dir[=:]/i.test(line)) continue;
    if (/-\d+-of-\d+\.(?:safetensors|bin|gguf)\b|\bcompiling\b.*\btook\s+\d/i.test(line)) continue;
    const marker = line.match(/\[权重下载进度\]\s+(bytes|files)\s+(\d+)\/(\d+)/);
    if (marker) return { phase: "downloading", unit: marker[1], completed: Number(marker[2]), total: Number(marker[3]) };
    const pct = line.match(/\b(\d{1,3}(?:\.\d+)?)\s*%/);
    const percent = pct && !/memory|utilization/i.test(line) ? Number(pct[1]) : undefined;
    const graph = /capturing (?:cuda\s*)?graphs?/i.test(line);
    const compiling = graph || /\bcompiling\b|(?:torch\.compile|compilation)\s*(?:progress|:)|编译引擎/i.test(line);
    if (compiling || /loading (?:safetensors )?(?:checkpoint )?shards?|loading safetensors|加载分片/i.test(line)) {
      const count = line.slice(Math.max(0, line.search(/compiling|capturing|loading|编译引擎|加载分片/i))).match(/\b(\d+)\s*\/\s*(\d+)\b/);
      return {
        phase: compiling ? "compiling" : "loading", percent, unit: graph ? "graphs" : compiling ? "steps" : "shards",
        ...(count ? { completed: Number(count[1]), total: Number(count[2]) } : {})
      };
    }
    if (!pct || !/weights?\b|下载进度|正在拉取|Fetching\s+\d+\s+files|\.safetensors\b|\.gguf\b/i.test(line)) continue;
    const speed = line.match(/\d+(?:\.\d+)?\s*(?:[GMK]i?)?B\/s/i);
    const size = line.match(/\d+(?:\.\d+)?\s*[GMK](?:i?B)?\s*\/\s*\d+(?:\.\d+)?\s*[GMK](?:i?B)?/i);
    const files = line.match(/Fetching\s+\d+\s+files.*?(\d+\s*\/\s*\d+)/i);
    return {
      phase: "downloading", percent, speed_text: speed?.[0].replace(/\s+/g, " "),
      summary_text: size?.[0].replace(/\s+/g, "") ?? (files ? "分片 " + files[1].replace(/\s+/g, "") : undefined)
    };
  }
  return null;
}

export function extractDownloadProgress(logs?: string[] | null): DownloadProgressInfo {
  const report = legacyProgress(logs);
  if (report?.phase !== "downloading") return { percent: null, speedText: null, summaryText: null };
  const { percent, speedText, summaryText } = displayProgress("downloading", report);
  return { percent, speedText, summaryText };
}

type StartupDeployment = Pick<components["schemas"]["RecipeDeploymentOut"], "status" | "ready_at">;

// 在线进程短暂未响应时，探针仍可能返回 starting 和启动期的旧日志。
// 重启、重配可能沿用旧 ready_at，列表明确处于启动中时仍允许旧接口提供进度。
export function awaitingOnlineProbe(live?: LiveStatus | null, deployment?: StartupDeployment): boolean {
  if (!live || live.ready || live.startup_progress || ["failed", "stopped", "ready"].includes(live.stage)) return false;
  if (live.stage === "starting" && live.stage_label === "等待模型确认") return false;
  if (live.stage === "starting" && live.ready_at && !deployment?.ready_at) return true;
  return deployment?.status
    ? ["running", "deployed"].includes(deployment.status)
    : Boolean(live.ready_at || deployment?.ready_at);
}

export function resolveStartupProgress(live?: LiveStatus | null, deployment?: StartupDeployment): StartupDisplay | null {
  if (!live || live.ready || !["starting", "deploying", "downloading", "loading", "compiling"].includes(live.stage)) return null;
  const { stage, startup_progress: report } = live;
  if (report && isMeasuredStage(report.phase)) return displayProgress(report.phase, report);
  if (report !== undefined || awaitingOnlineProbe(live, deployment)) return null;
  // 兼容旧接口省略进度字段的情况。模型名待确认与降级后的空进度都不能重播旧日志。
  if (stage === "starting" && (live.stage_label === "等待模型确认" || live.ready_at)) return null;
  const old = legacyProgress(live.recent_logs);
  if (old && isMeasuredStage(old.phase) && !(stage === "compiling" && old.phase !== "compiling") &&
      !(stage === "loading" && old.phase === "downloading")) return displayProgress(old.phase, old);
  return isMeasuredStage(stage) ? displayProgress(stage, { phase: stage }) : null;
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
