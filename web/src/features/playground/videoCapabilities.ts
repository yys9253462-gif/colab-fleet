// 视频生成模型能力矩阵与提示词语言判定（镜像后端 internal/catalog/video_controls.go，保证前后端同源口径）

export type VideoPromptRewriteMode = "" | "builtin_h3_qwen3vl" | "builtin_ltx25_gemma4";

export interface VideoCapabilities {
  /** 是否命中内置视频能力矩阵 */
  known: boolean;
  /** 是否支持首帧参考图输入（图生视频） */
  supportsFirstFrame: boolean;
  /** 是否支持尾帧参考图输入（尾帧对齐 / 首尾帧过渡） */
  supportsLastFrame: boolean;
  /** 文本编码器是否原生支持中文提示词 */
  nativeChinese: boolean;
  /** 是否内置原地中文提示词改写器（零额外显存） */
  builtinPromptRewrite: boolean;
  /** 内置改写模式标识（未开启时为空字符串） */
  rewriteMode: VideoPromptRewriteMode;
  /** 面向用户的中文能力与语言建议说明 */
  rewriteHint: string;
  /** 最低合法生成帧数 */
  minFrames: number;
  /** 默认帧数候选项列表 */
  frameOptions: readonly number[];
  /** 帧数网格中文说明 */
  frameGridHint: string;
}

interface BuiltinVideoEntry {
  supportsFirstFrame: boolean;
  supportsLastFrame: boolean;
  nativeChinese: boolean;
  builtinPromptRewrite: boolean;
  rewriteMode: VideoPromptRewriteMode;
  rewriteHint: string;
  frameGrid: "minimax_h3" | "ltx" | "wan4k";
}

export const MINIMAX_H3_MIN_FRAMES = 124;
export const MINIMAX_H3_FRAME_OPTIONS: readonly number[] = [124, 192];
export const STANDARD_VIDEO_FRAME_OPTIONS: readonly number[] = [49, 81, 97, 121];

export const FRAME_GRID_HINTS = {
  minimax_h3: "MiniMax-H3 最低 124 帧（17k+5 时空网格）",
  ltx: "LTX 系列遵循 8k+1 网格（推荐 49 / 97 / 121 帧）",
  wan4k: "Wan / 混元 / Kandinsky 遵循 4k+1 网格（推荐 49 / 81 / 121 帧）"
} as const;

const CHINESE_CHAR_RE = /[\u4e00-\u9fff]/;

const ENTRY_MINIMAX_H3: BuiltinVideoEntry = {
  supportsFirstFrame: true,
  supportsLastFrame: true,
  nativeChinese: true,
  builtinPromptRewrite: true,
  rewriteMode: "builtin_h3_qwen3vl",
  rewriteHint: "内置 Qwen3-VL 原地改写中文为三段式英文结构化提示词（零额外显存），支持首/尾帧参考图",
  frameGrid: "minimax_h3"
};

const ENTRY_LTX25: BuiltinVideoEntry = {
  supportsFirstFrame: true,
  supportsLastFrame: false,
  nativeChinese: false,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "支持首帧参考图输入；推荐英文提示词以获得更稳定的镜头与声画质量",
  frameGrid: "ltx"
};

const ENTRY_WAN22_A14B_FULL: BuiltinVideoEntry = {
  supportsFirstFrame: false,
  supportsLastFrame: false,
  nativeChinese: true,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "纯文生视频模型；UMT5 文本编码器原生支持中英文提示词",
  frameGrid: "wan4k"
};

const ENTRY_HELIOS: BuiltinVideoEntry = {
  supportsFirstFrame: false,
  supportsLastFrame: false,
  nativeChinese: true,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "纯文生视频模型；原生支持中英文，复杂运镜可使用简洁短句",
  frameGrid: "wan4k"
};

const ENTRY_WAN22_TI2V_5B: BuiltinVideoEntry = {
  supportsFirstFrame: true,
  supportsLastFrame: false,
  nativeChinese: true,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "支持首帧参考图输入；UMT5 文本编码器原生支持中英文提示词",
  frameGrid: "wan4k"
};

const ENTRY_KANDINSKY5_LITE: BuiltinVideoEntry = {
  supportsFirstFrame: false,
  supportsLastFrame: false,
  nativeChinese: true,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "纯文生视频模型；Qwen2.5-VL 编码器原生支持中英文提示词",
  frameGrid: "wan4k"
};

const ENTRY_LTX_VIDEO: BuiltinVideoEntry = {
  supportsFirstFrame: true,
  supportsLastFrame: false,
  nativeChinese: false,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "支持首帧参考图输入；T5-XXL 编码器偏向英文，推荐使用英文提示词",
  frameGrid: "ltx"
};

const ENTRY_WAN21_13B: BuiltinVideoEntry = {
  supportsFirstFrame: false,
  supportsLastFrame: false,
  nativeChinese: true,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "纯文生视频模型；UMT5 文本编码器原生支持中英文提示词",
  frameGrid: "wan4k"
};

const ENTRY_WAN22_A14B_L4: BuiltinVideoEntry = {
  supportsFirstFrame: false,
  supportsLastFrame: false,
  nativeChinese: true,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "纯文生视频双专家模型；UMT5 文本编码器原生支持中英文提示词",
  frameGrid: "wan4k"
};

const ENTRY_HUNYUAN_15: BuiltinVideoEntry = {
  supportsFirstFrame: false,
  supportsLastFrame: false,
  nativeChinese: true,
  builtinPromptRewrite: false,
  rewriteMode: "",
  rewriteHint: "纯文生视频模型；Qwen2.5-VL 与 byT5 原生支持中文提示词与画面文字",
  frameGrid: "wan4k"
};

/** 全部 11 款内置视频配方精确映射表（按 recipeId 消歧，消除同仓多配方歧义） */
const BUILTIN_BY_RECIPE: Record<string, BuiltinVideoEntry> = {
  "model-minimax-h3": ENTRY_MINIMAX_H3,
  "model-ltx25-diffusers": ENTRY_LTX25,
  "model-wan22-t2v-a14b": ENTRY_WAN22_A14B_FULL,
  "model-helios-distilled": ENTRY_HELIOS,
  "model-wan22-ti2v-5b": ENTRY_WAN22_TI2V_5B,
  "model-kandinsky5-t2v-lite": ENTRY_KANDINSKY5_LITE,
  "model-ltx-video-2b": ENTRY_LTX_VIDEO,
  "model-wan21-t2v-13b": ENTRY_WAN21_13B,
  "model-wan22-t2v-a14b-l4-4step": ENTRY_WAN22_A14B_L4,
  "model-hunyuan-video-15-l4": ENTRY_HUNYUAN_15,
  "model-ltx-video-13b-distilled": ENTRY_LTX_VIDEO
};

/** 按运行时管线标识（pipelineKind）精确消歧映射表 */
const BUILTIN_BY_PIPELINE: Record<string, BuiltinVideoEntry> = {
  modular_minimax_h3: ENTRY_MINIMAX_H3,
  comfy_wan22_5b: ENTRY_WAN22_TI2V_5B,
  comfy_kandinsky5_lite: ENTRY_KANDINSKY5_LITE,
  comfy_ltx_video_2b: ENTRY_LTX_VIDEO,
  comfy_wan21_13b: ENTRY_WAN21_13B,
  comfy_wan22_a14b_4step: ENTRY_WAN22_A14B_L4,
  comfy_hunyuan15_4step: ENTRY_HUNYUAN_15,
  comfy_ltx_video_13b: ENTRY_LTX_VIDEO
};

/** 按模型仓库名回退查询表；同仓多配方 Comfy-Org/Wan-2.2 无消歧时保守落入纯文生防 A14B 误放行 */
const BUILTIN_BY_MODEL: Record<string, BuiltinVideoEntry> = {
  "minimaxai/minimax-h3": ENTRY_MINIMAX_H3,
  "unsloth/ltx-2.5-fp8": ENTRY_LTX25,
  "wan-ai/wan2.2-t2v-a14b-diffusers": ENTRY_WAN22_A14B_FULL,
  "bestwishysh/helios-distilled": ENTRY_HELIOS,
  "wan-ai/wan2.2-ti2v-5b-diffusers": ENTRY_WAN22_TI2V_5B,
  "kandinskylab/kandinsky-5.0-t2v-lite-distilled16steps-5s": ENTRY_KANDINSKY5_LITE,
  "kandinskylab/kandinsky-5.0-t2v-lite-sft-5s-diffusers": ENTRY_KANDINSKY5_LITE,
  "lightricks/ltx-video": ENTRY_LTX_VIDEO,
  "comfy-org/wan-2.1": ENTRY_WAN21_13B,
  "wan-ai/wan2.1-t2v-1.3b-diffusers": ENTRY_WAN21_13B,
  "comfy-org/wan-2.2": ENTRY_WAN22_A14B_L4,
  "comfy-org/hunyuan-video-1.5": ENTRY_HUNYUAN_15
};

function inferFrameGrid(model: string, recipeId?: string | null, pipelineKind?: string | null): "minimax_h3" | "ltx" | "wan4k" {
  const joined = `${model || ""} ${recipeId || ""} ${pipelineKind || ""}`;
  if (/minimax[-_]?h3/i.test(joined)) return "minimax_h3";
  if (/\bltx/i.test(joined)) return "ltx";
  return "wan4k";
}

function buildFrameMeta(grid: "minimax_h3" | "ltx" | "wan4k") {
  if (grid === "minimax_h3") {
    return {
      minFrames: MINIMAX_H3_MIN_FRAMES,
      frameOptions: MINIMAX_H3_FRAME_OPTIONS,
      frameGridHint: FRAME_GRID_HINTS.minimax_h3
    };
  }
  return {
    minFrames: 1,
    frameOptions: STANDARD_VIDEO_FRAME_OPTIONS,
    frameGridHint: grid === "ltx" ? FRAME_GRID_HINTS.ltx : FRAME_GRID_HINTS.wan4k
  };
}

function lookupModelEntry(normModel: string): BuiltinVideoEntry | undefined {
  if (!normModel) return undefined;
  if (Object.hasOwn(BUILTIN_BY_MODEL, normModel)) {
    return BUILTIN_BY_MODEL[normModel];
  }
  if (!normModel.includes("/")) {
    const matched = Object.entries(BUILTIN_BY_MODEL).find(([id]) => id.split("/")[1] === normModel);
    if (matched) return matched[1];
  }
  return undefined;
}

/** 查询视频模型完整能力矩阵，优先按 recipeId 与 pipelineKind 消歧，再回退模型仓库名 */
export function videoCapabilities(
  model: string,
  recipeId?: string | null,
  pipelineKind?: string | null
): VideoCapabilities {
  const normModel = (model || "").trim().toLowerCase();
  const normRecipe = typeof recipeId === "string" ? recipeId.trim().toLowerCase() : "";
  const normPipeline = typeof pipelineKind === "string" ? pipelineKind.trim().toLowerCase() : "";

  // 用户自定义配方（recipe-*）不套用内置能力表，按保守未知模型处理
  if (normRecipe.startsWith("recipe-")) {
    return {
      known: false,
      supportsFirstFrame: false,
      supportsLastFrame: false,
      nativeChinese: true,
      builtinPromptRewrite: false,
      rewriteMode: "",
      rewriteHint: "自定义视频模型，默认按纯文生路径发送提示词",
      ...buildFrameMeta(inferFrameGrid(normModel, normRecipe, normPipeline))
    };
  }

  let entry: BuiltinVideoEntry | undefined;
  if (normRecipe && Object.hasOwn(BUILTIN_BY_RECIPE, normRecipe)) {
    entry = BUILTIN_BY_RECIPE[normRecipe];
  } else if (normPipeline && Object.hasOwn(BUILTIN_BY_PIPELINE, normPipeline)) {
    entry = BUILTIN_BY_PIPELINE[normPipeline];
  } else {
    entry = lookupModelEntry(normModel);
  }

  if (entry) {
    return {
      known: true,
      supportsFirstFrame: entry.supportsFirstFrame,
      supportsLastFrame: entry.supportsLastFrame,
      nativeChinese: entry.nativeChinese,
      builtinPromptRewrite: entry.builtinPromptRewrite,
      rewriteMode: entry.rewriteMode,
      rewriteHint: entry.rewriteHint,
      ...buildFrameMeta(entry.frameGrid)
    };
  }

  return {
    known: false,
    supportsFirstFrame: false,
    supportsLastFrame: false,
    nativeChinese: true,
    builtinPromptRewrite: false,
    rewriteMode: "",
    rewriteHint: "当前模型按纯文生路径发送提示词",
    ...buildFrameMeta(inferFrameGrid(normModel, normRecipe, normPipeline))
  };
}

/** 判断提示词是否包含中文汉字（与后端 [\u4e00-\u9fff] 口径一致） */
export function hasChinesePrompt(text: string): boolean {
  return CHINESE_CHAR_RE.test(text || "");
}

/** 生成包含复用帧数的有序帧数候选数组 */
export function buildVideoFrameOptions(caps: VideoCapabilities, currentFrames: number | null): number[] {
  const base = [...caps.frameOptions];
  if (currentFrames !== null && !base.includes(currentFrames)) {
    return [...base, currentFrames].sort((a, b) => a - b);
  }
  return base;
}

/** 将后端返回的 prompt_rewrite_mode 枚举值格式化为简体中文标签（绝不裸露英文枚举键） */
export function formatVideoRewriteModeLabel(mode?: string | null): string {
  const norm = (mode || "").trim().toLowerCase();
  if (norm === "builtin_h3_qwen3vl") return "同卡 Qwen3-VL 已自动改写";
  if (norm === "builtin_ltx25_gemma4") return "同卡 Gemma4 已自动改写";
  if (norm === "fallback") return "改写回退原提示词";
  if (norm === "off") return "已关闭自动改写";
  if (norm === "skipped_english") return "英文直出未改写";
  if (norm === "skipped") return "未触发改写";
  return "提示词改写";
}

/** 根据后端返回的改写模式返回徽标语义色系（仅真实改写成功走绿色，其余均走琥珀或中性灰） */
export function videoRewriteModeTone(mode?: string | null): "success" | "warning" | "neutral" {
  const norm = (mode || "").trim().toLowerCase();
  if (norm === "builtin_h3_qwen3vl" || norm === "builtin_ltx25_gemma4") return "success";
  if (norm === "fallback") return "warning";
  return "neutral";
}

/** 判断视频卡片是否应展示「提示词改写对比」折叠区（普通模型仅返 skipped 且无改写结果时不渲染空壳） */
export function shouldShowVideoRewriteDetails(item: {
  enhancedPrompt?: string | null;
  promptRewriteMode?: string | null;
}): boolean {
  if ((item.enhancedPrompt || "").trim()) return true;
  const norm = (item.promptRewriteMode || "").trim().toLowerCase();
  if (!norm || norm === "skipped") return false;
  return (
    norm === "fallback" ||
    norm === "off" ||
    norm === "skipped_english" ||
    norm === "builtin_h3_qwen3vl" ||
    norm === "builtin_ltx25_gemma4"
  );
}
