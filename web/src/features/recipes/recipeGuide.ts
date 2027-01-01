// 模型配方选型导购契约、徽标解析纯函数与五大模态 × 四档显卡精选推荐引擎
import type { components } from "@/shared/api/schema.generated";
import {
  computeRecipeRecommendRank,
  extractL4RecipeMeta,
  isBasaltRecipe,
  matchesRecipeGpuTier,
  nvfp4Unavailable,
  type RecipeGpuTierFilter
} from "./vramEstimate";

export type RecipeOut = components["schemas"]["RecipeOut"];

/** 后端 SelectionGuide 推荐分级枚举（与 internal/catalog/types.go 对齐） */
export type SelectionGuideTier = "flagship" | "recommended" | "specialized" | "legacy";

/** 后端 SelectionGuide 商用许可分级枚举 */
export type CommercialUsePolicy = "friendly" | "conditional" | "non_commercial";

/** 模型选型导购结构（合流后与 schema.generated.ts 自动生成的 SelectionGuide 零侵入兼容） */
export interface SelectionGuide {
  tier: SelectionGuideTier;
  badge: string;
  best_for: string[];
  why_choose: string;
  avoid_when: string;
  commercial_use: CommercialUsePolicy;
  speed_verified: boolean;
  measured_summary?: string;
  recommended_gpus: string[];
}

/** 零侵入扩展配方类型，兼容后端尚未返回 guide 字段的历史响应或自定义配方 */
export type RecipeWithGuide = RecipeOut & {
  guide?: SelectionGuide | null;
};

export interface GuideTierMeta {
  tier: SelectionGuideTier;
  label: string;
  shortLabel: string;
  rank: number;
  className: string;
}

export interface GuideCommercialMeta {
  policy: CommercialUsePolicy;
  label: string;
  title: string;
  className: string;
}

export interface GuideSpeedMeta {
  verified: boolean;
  pillLabel: string;
  summaryText: string;
  vramLedger: string;
}

export interface CuratedDeckSlot {
  recipeId: string;
  sceneTitle: string;
}

export interface DeckRecommendationItem {
  recipe: RecipeWithGuide;
  category: string;
  categoryLabel: string;
  sceneTitle: string;
  tierMeta: GuideTierMeta | null;
  commercialMeta: GuideCommercialMeta | null;
  speedMeta: GuideSpeedMeta | null;
  whyChoose: string;
  recommendedGpuText: string;
  fromCuratedSlot: boolean;
}

export interface DeckGpuPerspectiveOption {
  key: RecipeGpuTierFilter;
  label: string;
  shortLabel: string;
  hint: string;
}

export const DECK_GPU_PERSPECTIVE_OPTIONS: readonly DeckGpuPerspectiveOption[] = [
  { key: "all", label: "全部", shortLabel: "全部档位", hint: "按全站各显卡阶梯综合呈现王牌首推" },
  { key: "t4", label: "T4 16GB", shortLabel: "T4 16GB", hint: "入门低成本卡（空卡安全线 ≤ 13.80 GiB，主机内存约 12 GiB）" },
  { key: "l4", label: "L4 24GB", shortLabel: "L4 24GB", hint: "性价比主力卡（空卡安全线 ≤ 20.69 GiB，支持高速流式与多数多模态）" },
  { key: "a100", label: "A100 40/80GB", shortLabel: "A100 40/80GB", hint: "专业大显存卡（40G/80G 并发主力与无损大参数）" },
  { key: "g4", label: "G4 96GB / H100", shortLabel: "G4 96GB / H100", hint: "满血旗舰档（G4 原生 NVFP4 / Basalt Blackwell 极速与 96G/80G 超大显存）" }
] as const;

const DECK_CATEGORY_ORDER = ["llm", "uncensored", "image", "video", "audio"] as const;

const DECK_CATEGORY_LABELS: Record<string, string> = {
  llm: "大语言",
  uncensored: "无审查",
  image: "图像",
  video: "视频",
  audio: "语音与音乐",
  custom: "自定义"
};

/**
 * 五大模态 × 四档显卡「一键抄作业」真实调研场景首推槽位表
 * 所有模型 ID 与场景卖点均严格对齐全量 144 款清单实证核查结果。
 */
export const CURATED_DECK_SLOTS: Readonly<
  Record<string, Readonly<Partial<Record<RecipeGpuTierFilter, readonly CuratedDeckSlot[]>>>>
> = {
  llm: {
    all: [
      { recipeId: "model-gemma4-26b-a4b-gguf", sceneTitle: "L4 综合首选" },
      { recipeId: "model-qwen4-35b-a3b-nvfp4", sceneTitle: "G4 全能闪电王" },
      { recipeId: "model-minicpm5-15b-a25b-gguf", sceneTitle: "免费 T4 流畅主力" },
      { recipeId: "model-qwen4-35b-a3b-fp8", sceneTitle: "A100 40G 并发首选" },
      { recipeId: "model-deepseek-v41-flash-763b-strata", sceneTitle: "单卡 763B 终极智商" }
    ],
    t4: [
      { recipeId: "model-minicpm5-15b-a25b-gguf", sceneTitle: "免费 T4 全能首选" },
      { recipeId: "model-gpt-oss-20b-gguf", sceneTitle: "T4 强逻辑工具调用" },
      { recipeId: "model-ministral3-14b-reasoning-gguf", sceneTitle: "T4 轻量思维链解题" }
    ],
    l4: [
      { recipeId: "model-gemma4-26b-a4b-gguf", sceneTitle: "L4 综合首选" },
      { recipeId: "model-nemochonk-nano-95b-strata", sceneTitle: "L4 实测 95B 破壁王" },
      { recipeId: "model-muse-glimmer-15-30b-official-gguf", sceneTitle: "L4 看图+128K 三件套" },
      { recipeId: "model-qwen4-35b-a3b-l4-gguf", sceneTitle: "L4 千问四代中文主力" },
      { recipeId: "model-minicpm-v47-35b-a3b-gguf", sceneTitle: "L4 中文高速视觉识图" }
    ],
    a100: [
      { recipeId: "model-qwen4-35b-a3b-fp8", sceneTitle: "40G 并发多模态首选" },
      { recipeId: "model-ling-32-air-104b-strata", sceneTitle: "MIT 千亿极速王牌" },
      { recipeId: "model-muse-glimmer-15-30b", sceneTitle: "80G 原版无损旗舰" },
      { recipeId: "model-qwen3-coder-next-gguf", sceneTitle: "80G 专精 80B 写码" },
      { recipeId: "model-gpt-oss-120b-gguf", sceneTitle: "80G 120B 复杂推理" }
    ],
    g4: [
      { recipeId: "model-qwen4-35b-a3b-nvfp4", sceneTitle: "G4 全能闪电第一王" },
      { recipeId: "model-deepseek-v41-flash-763b-strata", sceneTitle: "单卡 763B 终极智商" },
      { recipeId: "model-qwen3-coder-next-nvfp4", sceneTitle: "G4 80B 专业编码王" },
      { recipeId: "model-qwen36-35b-a3b-nvfp4", sceneTitle: "G4 全站最快 364 词元" },
      { recipeId: "model-nemotron35-lightning-30b-nvfp4", sceneTitle: "百万文 97 倍并发王" }
    ]
  },
  uncensored: {
    all: [
      { recipeId: "model-muse-glimmer-15-30b-uncensored-gguf", sceneTitle: "L4 实测综合闭眼选" },
      { recipeId: "model-qwen4-35b-a3b-abliterated-nvfp4", sceneTitle: "G4 极速多模态王牌" },
      { recipeId: "model-deepseek-v4-pro-qwen35-9b-uncensored-gguf", sceneTitle: "免费 T4 深度思考" },
      { recipeId: "model-qwen4-35b-a3b-uncensored-gguf", sceneTitle: "A100 40G 全网人气王" },
      { recipeId: "model-qwen3-coder-next-uncensored-gguf", sceneTitle: "80B 代码安全审计王" }
    ],
    t4: [
      { recipeId: "model-deepseek-v4-pro-qwen35-9b-uncensored-gguf", sceneTitle: "T4 深度思考首选" },
      { recipeId: "model-gemma4-12b-heretic-gguf", sceneTitle: "T4 高保真多模态看图" },
      { recipeId: "model-ornith-15-9b-uncensored-gguf", sceneTitle: "T4 近无损 Q8 轻视觉" },
      { recipeId: "model-gpt-oss-20b-abliterated-gguf", sceneTitle: "T4 英文强推理备选" }
    ],
    l4: [
      { recipeId: "model-muse-glimmer-15-30b-uncensored-gguf", sceneTitle: "L4 实测综合闭眼选" },
      { recipeId: "model-glm47-flash-abliterated-gguf", sceneTitle: "L4 中文流畅高速专家" },
      { recipeId: "model-artemis-31b-v12-gguf", sceneTitle: "顶级角色扮演与文学" },
      { recipeId: "model-qwen3-coder-30b-a3b-abliterated-gguf", sceneTitle: "L4 专职代码安全审计" },
      { recipeId: "model-nemotron-cascade3-30b-a3b-heretic-gguf", sceneTitle: "L4 128K 超长文逻辑" }
    ],
    a100: [
      { recipeId: "model-qwen4-35b-a3b-uncensored-gguf", sceneTitle: "A100 40G 综合主力" },
      { recipeId: "model-qwen3-coder-next-uncensored-gguf", sceneTitle: "80G 代码安全旗舰" },
      { recipeId: "model-gemma4-31b-heretic-nvfp4", sceneTitle: "80G 视觉多模态主力" },
      { recipeId: "model-qwen38-flash-next-125b-uncensored-strata", sceneTitle: "A100 125B 稀疏专家" }
    ],
    g4: [
      { recipeId: "model-qwen4-35b-a3b-abliterated-nvfp4", sceneTitle: "G4 极速多模态首选" },
      { recipeId: "model-qwen4-35b-a3b-uncensored", sceneTitle: "G4 原版无损满血旗舰" },
      { recipeId: "model-deepseek-v41-flash-763b-uncensored-strata", sceneTitle: "单卡 763B 智商天花板" },
      { recipeId: "model-qwen38-27b-abliterated-nvfp4", sceneTitle: "G4 27B 稠密中文文笔" },
      { recipeId: "model-qwen3-coder-next-uncensored-gguf", sceneTitle: "G4 80B 代码安全审计" }
    ]
  },
  image: {
    all: [
      { recipeId: "model-z-image-turbo", sceneTitle: "L4 商用综合首选" },
      { recipeId: "model-ming-image-02-design", sceneTitle: "商用中文海报" },
      { recipeId: "model-p-image-oss", sceneTitle: "L4 7秒最快 H3 基因" },
      { recipeId: "model-flux2-klein-4b", sceneTitle: "T4 商用高清首选" },
      { recipeId: "model-minimax-h3-image", sceneTitle: "G4 顶配 6步生图王" }
    ],
    t4: [
      { recipeId: "model-flux2-klein-4b", sceneTitle: "T4 商用高清唯一首选" },
      { recipeId: "model-sdxl-turbo", sceneTitle: "2秒极速草图连通测" }
    ],
    l4: [
      { recipeId: "model-z-image-turbo", sceneTitle: "L4 商用综合闭眼选" },
      { recipeId: "model-ming-image-02-design", sceneTitle: "商用中文海报" },
      { recipeId: "model-p-image-oss", sceneTitle: "L4 7秒最快顶级画质" },
      { recipeId: "model-moss-image-kromoss", sceneTitle: "超轻商用精准控图" },
      { recipeId: "model-krea2-turbo", sceneTitle: "个人胶片写实原片" }
    ],
    a100: [
      { recipeId: "model-qwen-image-2512", sceneTitle: "80G 商用 20B 中文旗舰" },
      { recipeId: "model-glm-image", sceneTitle: "40G 商用长指令海报" },
      { recipeId: "model-flux2-dev-4bit", sceneTitle: "40G 免令牌 32B 写实" },
      { recipeId: "model-ming-image-02-design", sceneTitle: "极速商用中文海报" }
    ],
    g4: [
      { recipeId: "model-minimax-h3-image", sceneTitle: "G4 顶配 6步生图王" },
      { recipeId: "model-qwen-image-2512", sceneTitle: "商用中文天花板" },
      { recipeId: "model-flux2-dev", sceneTitle: "32B 无损写实光影" },
      { recipeId: "model-ming-image-02-design", sceneTitle: "极速 2K 商用海报" }
    ]
  },
  video: {
    all: [
      { recipeId: "model-wan22-ti2v-5b", sceneTitle: "L4 商用视频首选" },
      { recipeId: "model-ltx-video-13b-distilled", sceneTitle: "11秒 13B 黑马" },
      { recipeId: "model-minimax-h3", sceneTitle: "G4 音画同步顶配王" },
      { recipeId: "model-ltx25-diffusers", sceneTitle: "A100 8步音画一体" },
      { recipeId: "model-ltx-video-2b", sceneTitle: "L4 5秒分镜草片极速" }
    ],
    t4: [],
    l4: [
      { recipeId: "model-wan22-ti2v-5b", sceneTitle: "L4 商用视频首选" },
      { recipeId: "model-ltx-video-13b-distilled", sceneTitle: "11秒 13B 黑马" },
      { recipeId: "model-wan22-t2v-a14b-l4-4step", sceneTitle: "L4 电影双专家 4步" },
      { recipeId: "model-hunyuan-video-15-l4", sceneTitle: "L4 写实物理流体" },
      { recipeId: "model-ltx-video-2b", sceneTitle: "L4 5秒极速分镜草片" }
    ],
    a100: [
      { recipeId: "model-ltx25-diffusers", sceneTitle: "80G 免门禁 8步音画" },
      { recipeId: "model-wan22-t2v-a14b", sceneTitle: "80G 商用无损电影王" },
      { recipeId: "model-helios-distilled", sceneTitle: "80G 防伪影长镜头" },
      { recipeId: "model-wan22-ti2v-5b", sceneTitle: "40G 商用极速短片" }
    ],
    g4: [
      { recipeId: "model-minimax-h3", sceneTitle: "G4 音画同步顶配王" },
      { recipeId: "model-ltx25-diffusers", sceneTitle: "G4 轻量 8步音画大片" },
      { recipeId: "model-wan22-t2v-a14b", sceneTitle: "G4 无门槛商用电影" },
      { recipeId: "model-wan22-ti2v-5b", sceneTitle: "G4 4秒批产短视频" }
    ]
  },
  audio: {
    all: [
      { recipeId: "model-voxcpm2-l4", sceneTitle: "L4 流式克隆全能王" },
      { recipeId: "model-qwen3-tts-06b-l4", sceneTitle: "12路百毫秒克隆王" },
      { recipeId: "model-faster-whisper-large-v3-turbo", sceneTitle: "ASR+TTS 共卡黄金搭档" },
      { recipeId: "model-fun-asr-nano-2512", sceneTitle: "中文热词共卡新王" },
      { recipeId: "model-acestep-1.5-xl-turbo", sceneTitle: "4秒商用 AI 作曲王" }
    ],
    t4: [
      { recipeId: "model-kokoro-82m", sceneTitle: "T4 超轻共卡配音神器" },
      { recipeId: "model-voxcpm2", sceneTitle: "T4 中文方言与训练音色" },
      { recipeId: "model-funasr-sensevoice-small", sceneTitle: "T4 1.2G 极轻情感转写" },
      { recipeId: "model-qwen3-asr-1.7b", sceneTitle: "T4 22方言免署名转写" },
      { recipeId: "model-qwen3-tts-voicedesign", sceneTitle: "T4 一句话文字捏音色" }
    ],
    l4: [
      { recipeId: "model-voxcpm2-l4", sceneTitle: "L4 流式克隆全能王" },
      { recipeId: "model-qwen3-tts-06b-l4", sceneTitle: "12路百毫秒实时克隆" },
      { recipeId: "model-faster-whisper-large-v3-turbo", sceneTitle: "ASR+TTS 共卡黄金搭档" },
      { recipeId: "model-fun-asr-nano-2512", sceneTitle: "中文热词免署名转写" },
      { recipeId: "model-acestep-1.5-xl-turbo", sceneTitle: "4秒商用 AI 作曲王" }
    ],
    a100: [
      { recipeId: "model-moss-tts-v1.5", sceneTitle: "40G 商用长篇有声书" },
      { recipeId: "model-minimax-music3", sceneTitle: "40G 全精度带唱腔全曲" },
      { recipeId: "model-drama-3-int4", sceneTitle: "80G 多角色广播剧演播" },
      { recipeId: "model-voxcpm2-l4", sceneTitle: "ASR+TTS 共卡黄金搭档" }
    ],
    g4: [
      { recipeId: "model-ming-30-tts", sceneTitle: "G4 亚秒级指令配音" },
      { recipeId: "model-drama-3-int4", sceneTitle: "G4 35B 多角色广播剧" },
      { recipeId: "model-moss-tts-v1.5", sceneTitle: "G4 商用长篇有声书" },
      { recipeId: "model-minimax-music3", sceneTitle: "G4 全精度带唱腔全曲" }
    ]
  }
};

/** 将节点显卡型号或档位字符串归一化为决策台 5 档键 */
export function normalizeDeckGpuTier(raw?: string | null): RecipeGpuTierFilter {
  const norm = (raw || "").trim().toLowerCase();
  if (!norm || norm === "all") return "all";
  if (norm === "t4" || /\bt4\b|^t4[-_/]/.test(norm)) return "t4";
  if (norm === "l4" || /\bl4\b|^l4[-_/]/.test(norm)) return "l4";
  if (norm === "g4" || norm.includes("blackwell") || /\bg4\b|^g4[-_/]/.test(norm) || norm.includes("h100")) {
    return "g4";
  }
  if (norm === "a100" || norm.includes("a100")) return "a100";
  return "all";
}

/** 契约锁定纯函数 1：解析模型推荐分级徽标元数据（无 guide 时返回 null 以便优雅降级） */
export function resolveGuideTierMeta(recipe?: RecipeWithGuide | null): GuideTierMeta | null {
  const raw = recipe?.guide?.tier;
  if (raw === "flagship") {
    return {
      tier: "flagship",
      label: "首推王者",
      shortLabel: "首推",
      rank: 0,
      className: "flagship is-tier-flagship"
    };
  }
  if (raw === "recommended") {
    return {
      tier: "recommended",
      label: "强力推荐",
      shortLabel: "强推",
      rank: 1,
      className: "is-tier-recommended"
    };
  }
  if (raw === "specialized") {
    return {
      tier: "specialized",
      label: "场景专精",
      shortLabel: "专精",
      rank: 2,
      className: "is-tier-specialized"
    };
  }
  if (raw === "legacy") {
    return {
      tier: "legacy",
      label: "兼容兜底",
      shortLabel: "兜底",
      rank: 3,
      className: "is-tier-legacy"
    };
  }
  return null;
}

/** 契约锁定纯函数 2：解析商用合规徽标元数据（详细许可与警示收纳至悬停 title 防重复堆叠） */
export function resolveCommercialMeta(recipe?: RecipeWithGuide | null): GuideCommercialMeta | null {
  const policy = recipe?.guide?.commercial_use;
  if (policy !== "friendly" && policy !== "conditional" && policy !== "non_commercial") {
    return null;
  }
  const license = (recipe?.license_name || "").trim();
  const l4Warning = extractL4RecipeMeta(recipe)?.licenseWarning || "";
  const extraParts = [license ? `协议：${license}` : "", l4Warning].filter(Boolean);
  const suffix = extraParts.length > 0 ? `（${extraParts.join(" · ")}）` : "";

  if (policy === "friendly") {
    return {
      policy: "friendly",
      label: "可商用",
      title: `无门槛商用许可${suffix}`,
      className: "is-commercial-friendly"
    };
  }
  if (policy === "conditional") {
    return {
      policy: "conditional",
      label: "有条件商用",
      title: `有条件商用：上线商业服务前请核对许可条款${suffix}`,
      className: "is-commercial-conditional"
    };
  }
  return {
    policy: "non_commercial",
    label: "仅非商用",
    title: `仅限个人学习与科研评测，严禁用于商业用途${suffix}`,
    className: "is-commercial-non-commercial"
  };
}

/** 契约锁定纯函数 3：整合 guide 实测证据与既有 L4 估算/显存分项账 */
export function resolveGuideSpeedMeta(recipe?: RecipeWithGuide | null): GuideSpeedMeta | null {
  if (!recipe) return null;
  const guide = recipe.guide;
  const l4Meta = extractL4RecipeMeta(recipe);
  const vramLedger = l4Meta?.vramLedger || "";
  const fallbackSpeedText = [l4Meta?.speedLabel, l4Meta?.ttftLabel].filter(Boolean).join(" · ");

  if (guide?.speed_verified === true) {
    const summaryText = (guide.measured_summary || "").trim() || fallbackSpeedText;
    if (!summaryText && !vramLedger) return null;
    return {
      verified: true,
      pillLabel: "真机实测",
      summaryText,
      vramLedger
    };
  }

  if (l4Meta && (l4Meta.speedLabel || l4Meta.speedSourceTag || vramLedger)) {
    // 若 guide 明确标注 speed_verified=false，尊重 guide 真机实测门禁不虚标实测
    const verified = guide ? false : l4Meta.speedSource === "measured";
    const pillLabel = verified
      ? l4Meta.speedSourceTag || "真机实测"
      : l4Meta.speedSource === "estimated"
      ? l4Meta.speedSourceTag || "参考估算"
      : fallbackSpeedText
      ? l4Meta.speedSourceTag || "参考估算"
      : "";
    return {
      verified,
      pillLabel,
      summaryText: fallbackSpeedText,
      vramLedger
    };
  }

  return null;
}

function guideRankForSort(recipe: RecipeWithGuide): number {
  const tierMeta = resolveGuideTierMeta(recipe);
  if (tierMeta) return tierMeta.rank;
  return recipe.builtin ? 2 : 1.5;
}

function isSpeedVerified(recipe: RecipeWithGuide): boolean {
  if (recipe.guide) return recipe.guide.speed_verified === true;
  return extractL4RecipeMeta(recipe)?.speedSource === "measured";
}

function compareDeckFallback(a: RecipeWithGuide, b: RecipeWithGuide): number {
  const rankDiff = guideRankForSort(a) - guideRankForSort(b);
  if (rankDiff !== 0) return rankDiff;
  const verifiedDiff = (isSpeedVerified(b) ? 1 : 0) - (isSpeedVerified(a) ? 1 : 0);
  if (verifiedDiff !== 0) return verifiedDiff;
  const commercialScore = (r: RecipeWithGuide) =>
    r.guide?.commercial_use === "friendly" ? 0 : r.guide?.commercial_use === "conditional" ? 1 : 2;
  const comDiff = commercialScore(a) - commercialScore(b);
  if (comDiff !== 0) return comDiff;
  return computeRecipeRecommendRank(a) - computeRecipeRecommendRank(b);
}

const DECK_TIER_PROBE_GPU: Readonly<Record<Exclude<RecipeGpuTierFilter, "all">, string>> = {
  t4: "T4-16GB",
  l4: "L4-24GB",
  a100: "A100-80GB",
  g4: "G4-Blackwell-96GB"
};

function resolveNvfp4ModelRef(recipe: RecipeWithGuide): string {
  const wfModelId =
    typeof recipe.workflow_json?.model_id === "string" ? recipe.workflow_json.model_id.trim() : "";
  if (wfModelId) return wfModelId;
  return (recipe.model_repo || "").trim();
}

function matchesDeckGpuPerspective(recipe: RecipeWithGuide, tier: RecipeGpuTierFilter): boolean {
  if (tier === "all") return true;
  // Basalt 引擎严格限定 G4 Blackwell 架构，非 G4 视角一律不透出
  if (tier !== "g4" && isBasaltRecipe(recipe)) {
    return false;
  }
  // 非 Blackwell 视角一律先过 NVFP4 硬件门禁（传入 workflow_json.model_id 防误伤原生 FP8 的历史编号模型）
  if (tier !== "g4" && nvfp4Unavailable(recipe.default_quant, DECK_TIER_PROBE_GPU[tier], resolveNvfp4ModelRef(recipe))) {
    return false;
  }
  const recGpus = recipe.guide?.recommended_gpus;
  if (Array.isArray(recGpus) && recGpus.length > 0) {
    if (tier === "t4") {
      return recGpus.some((g) => /T4/i.test(g)) && matchesRecipeGpuTier(recipe, "t4");
    }
    if (tier === "l4") {
      return recGpus.some((g) => /L4/i.test(g)) && matchesRecipeGpuTier(recipe, "l4");
    }
    if (tier === "a100") {
      return recGpus.some((g) => /A100/i.test(g));
    }
    if (tier === "g4") {
      return recGpus.some((g) => /G4|BLACKWELL|H100/i.test(g));
    }
  }
  return matchesRecipeGpuTier(recipe, tier);
}

function buildDeckItem(recipe: RecipeWithGuide, sceneTitle: string, fromCuratedSlot: boolean): DeckRecommendationItem {
  const tierMeta = resolveGuideTierMeta(recipe);
  const commercialMeta = resolveCommercialMeta(recipe);
  const speedMeta = resolveGuideSpeedMeta(recipe);
  const recGpus = recipe.guide?.recommended_gpus;
  const recommendedGpuText =
    Array.isArray(recGpus) && recGpus.length > 0 ? recGpus[0] : recipe.default_gpu || "按需选卡";
  const resolvedScene =
    sceneTitle ||
    (recipe.guide?.badge || "").trim() ||
    (recipe.guide?.best_for?.[0] || "").trim() ||
    "综合精选";
  const whyChoose = (recipe.guide?.why_choose || "").trim() || (recipe.description || "").trim();

  return {
    recipe,
    category: recipe.category,
    categoryLabel: DECK_CATEGORY_LABELS[recipe.category] || recipe.category,
    sceneTitle: resolvedScene,
    tierMeta,
    commercialMeta,
    speedMeta,
    whyChoose,
    recommendedGpuText,
    fromCuratedSlot
  };
}

/**
 * 契约锁定纯函数 4：按当前分类与显卡视角生成 3~5 张「一键抄作业」场景首推卡
 * - activeCategory === "all"：跨 5 大赛道各推 1 张代表王牌（自动跳过该显卡完全不兼容的赛道，如 T4 + 视频）；
 * - 单一赛道：优先按真实调研槽位表取卡，不足时按分级权重 + 真机实测 + 场景去重自动兜底补齐。
 */
export function pickRecommendedDeck(
  recipes: readonly RecipeWithGuide[],
  activeCategory: string,
  gpuTier: RecipeGpuTierFilter | string = "all"
): DeckRecommendationItem[] {
  if (!Array.isArray(recipes) || recipes.length === 0) return [];
  const normCategory = (activeCategory || "all").trim().toLowerCase();
  const normTier = normalizeDeckGpuTier(gpuTier);
  const byId = new Map<string, RecipeWithGuide>();
  for (const r of recipes) {
    if (r?.id) byId.set(r.id, r);
  }

  // 全部分类模式：跨 5 大模态各推 1 张代表王牌
  if (normCategory === "all") {
    const items: DeckRecommendationItem[] = [];
    for (const cat of DECK_CATEGORY_ORDER) {
      const catPool = recipes.filter(
        (r) => r.category === cat && r.builtin && matchesDeckGpuPerspective(r, normTier)
      );
      if (catPool.length === 0) continue;

      const slots = CURATED_DECK_SLOTS[cat]?.[normTier] || [];
      let picked: DeckRecommendationItem | null = null;
      for (const slot of slots) {
        const hit = byId.get(slot.recipeId);
        if (hit && hit.category === cat && matchesDeckGpuPerspective(hit, normTier)) {
          picked = buildDeckItem(hit, slot.sceneTitle, true);
          break;
        }
      }
      if (!picked) {
        const fallback = catPool.slice().sort(compareDeckFallback)[0];
        if (fallback) {
          picked = buildDeckItem(fallback, "", false);
        }
      }
      if (picked) items.push(picked);
    }
    return items;
  }

  // 单一分类模式：消费精选槽位表并按分级/实测/场景去重补齐 3~5 张
  const candidates = recipes.filter(
    (r) => r.category === normCategory && matchesDeckGpuPerspective(r, normTier)
  );
  if (candidates.length === 0) return [];

  const slots = CURATED_DECK_SLOTS[normCategory]?.[normTier] || [];
  const picked: DeckRecommendationItem[] = [];
  const pickedIds = new Set<string>();
  const usedScenes = new Set<string>();

  for (const slot of slots) {
    if (picked.length >= 5) break;
    const hit = byId.get(slot.recipeId);
    if (!hit || hit.category !== normCategory || pickedIds.has(hit.id)) continue;
    // 对精选槽位统一走权威硬件与显卡视角校验（严禁向不兼容档位透出模型）
    if (!matchesDeckGpuPerspective(hit, normTier)) continue;
    picked.push(buildDeckItem(hit, slot.sceneTitle, true));
    pickedIds.add(hit.id);
    if (hit.guide?.best_for?.[0]) usedScenes.add(hit.guide.best_for[0]);
  }

  // 若精选槽位未达 5 张且池中还有剩余兼容候选（对视频+T4 已提前返回空；对 T4 生图仅 2 款时上限自然为 2）
  const targetMax = normTier === "t4" && normCategory === "image" ? Math.min(2, candidates.length) : Math.min(5, candidates.length);
  if (picked.length < targetMax) {
    const rest = candidates.filter((r) => !pickedIds.has(r.id)).sort(compareDeckFallback);
    // 第一轮优先挑适用场景不重复的候选
    for (const r of rest) {
      if (picked.length >= targetMax) break;
      const primaryScene = r.guide?.best_for?.[0] || "";
      if (primaryScene && usedScenes.has(primaryScene)) continue;
      picked.push(buildDeckItem(r, "", false));
      pickedIds.add(r.id);
      if (primaryScene) usedScenes.add(primaryScene);
    }
    // 第二轮仍未达 3 张下限时放宽场景去重直接补齐
    const minDesired = Math.min(3, targetMax);
    if (picked.length < minDesired) {
      for (const r of rest) {
        if (picked.length >= minDesired) break;
        if (pickedIds.has(r.id)) continue;
        picked.push(buildDeckItem(r, "", false));
        pickedIds.add(r.id);
      }
    }
  }

  return picked;
}
