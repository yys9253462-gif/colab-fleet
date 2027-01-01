// S91 模型配方广场前端导购体验全栈重构专项回归测试
// 覆盖：recipeGuide 纯函数与 144 款实盘槽位对账、智能选型决策台与 E2E 防冲突红线、
// 筛选排序与中文同义词全文搜索、移动端无空行结构守卫、卡片 7 层层级与无 guide 优雅降级、对比抽屉 4 组对照行
import test from "node:test";
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import * as vue from "vue";
import { parse as parseSfc } from "vue/compiler-sfc";
import * as formatUtil from "../src/shared/utils/format.ts";
import * as gpuTiers from "../src/shared/utils/gpuTiers.ts";
import * as vramEstimate from "../src/features/recipes/vramEstimate.ts";
import {
  iconStub,
  loadSfcSetup,
  loadTs,
  passthroughComponent,
  readSrc,
  renderSfcWithSetup
} from "./s54-setup.js";

const REPO_ROOT = new URL("../../", import.meta.url);
const recipeGuide = loadTs("features/recipes/recipeGuide.ts", { "./vramEstimate": vramEstimate });

function parseBuiltinCatalogMeta() {
  const modelsDir = new URL("internal/catalog/models/", REPO_ROOT);
  const files = readdirSync(modelsDir).filter((f) => f.endsWith(".yaml"));
  const metaById = new Map();
  for (const file of files) {
    const raw = readFileSync(new URL(file, modelsDir), "utf8");
    const blocks = raw.split(/\n(?=\s*-\s+id:\s*)/);
    for (const block of blocks) {
      const idMatch = block.match(/^\s*-\s+id:\s*["']?([a-z0-9._-]+)["']?/m);
      const catMatch = block.match(/^\s*category:\s*["']?([a-z0-9_-]+)["']?/m);
      const paramsMatch = block.match(/^\s*params_b:\s*([0-9.]+)/m);
      if (idMatch && catMatch) {
        metaById.set(idMatch[1], {
          category: catMatch[1],
          params_b: paramsMatch ? Number(paramsMatch[1]) : 0
        });
      }
    }
  }
  return metaById;
}

function makeSampleRecipes() {
  return [
    {
      id: "model-gemma4-26b-a4b-gguf",
      name: "Gemma 4 26B-A4B GGUF（L4 真机实测高速主力）",
      category: "llm",
      builtin: true,
      description: "谷歌 26B 激活 4B 高速稀疏模型，默认 64K 上下文。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 17.1,
      default_vram_gb: 17.1,
      estimated_disk_gb: 18,
      model_repo: "unsloth/gemma-4-26B-A4B-it-GGUF",
      license_name: "Apache-2.0",
      params_b: 26,
      default_quant: "Q4_K_M",
      release_label: "2026-12",
      created_at: "2026-12-10T00:00:00Z",
      workflow_json: {
        engine: "llama-server",
        l4_speed_source: "measured",
        l4_speed_label: "56.1 词元/秒",
        vram_ledger: "权重 15.2G + KV 1.1G + 开销 0.8G"
      },
      guide: {
        tier: "flagship",
        badge: "L4实测高速全能王",
        best_for: ["L4日常盲选主力", "64K高速对话", "可开无审查插件"],
        why_choose: "L4真机实测飙到56.1词元/秒，仅占17.1G显存自带64K窗口且Apache-2.0自由商用。",
        avoid_when: "默认仅加载纯文本权重不支持看图；需要识图选Glimmer三件套。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "L4-24GB真机实测56.1词元/秒、首字1.13秒，显存约17.1G",
        recommended_gpus: ["L4-24GB", "A100-40GB"]
      }
    },
    {
      id: "model-minicpm5-15b-a25b-gguf",
      name: "MiniCPM5 15B-A2.5B GGUF（免费 T4 流畅主力）",
      category: "llm",
      builtin: true,
      description: "面壁 15B 激活 2.5B 轻量混合专家模型。",
      default_gpu: "T4-16GB",
      estimated_vram_gb: 10.5,
      default_vram_gb: 10.5,
      estimated_disk_gb: 10,
      model_repo: "openbmb/MiniCPM5-15B-A2.5B-GGUF",
      license_name: "Apache-2.0",
      params_b: 15,
      default_quant: "Q4_K_M",
      release_label: "2026-12",
      created_at: "2026-12-15T00:00:00Z",
      workflow_json: { engine: "llama-server" },
      guide: {
        tier: "flagship",
        badge: "免费T4全能首选",
        best_for: ["免费T4主力", "中文日常对话", "低显存长文"],
        why_choose: "总参15B仅激活2.5B，在免费T4上吐字最顺滑。",
        avoid_when: "复杂多步数学不如大卡模型。",
        commercial_use: "friendly",
        speed_verified: false,
        recommended_gpus: ["T4-16GB", "L4-24GB"]
      }
    },
    {
      id: "model-qwen4-35b-a3b-nvfp4",
      name: "Qwen4-35B-A3B NVFP4（G4 原生四比特闪电王）",
      category: "llm",
      builtin: true,
      description: "千问四代 G4 原生四比特模型。",
      default_gpu: "G4-Blackwell-96GB",
      estimated_vram_gb: 29.3,
      default_vram_gb: 29.3,
      estimated_disk_gb: 30,
      model_repo: "RadixArk/Qwen4-35B-A3B-NVFP4",
      license_name: "Apache-2.0",
      params_b: 35,
      default_quant: "nvfp4",
      release_label: "2026-12",
      created_at: "2026-12-20T00:00:00Z",
      workflow_json: {
        engine: "vllm",
        quantization: "nvfp4",
        l4_speed_source: "measured",
        l4_tier_status: "large_gpu_only",
        l4_speed_label: "G4 实测 252-263 tok/s",
        vram_ledger: "NVFP4 权重 23.1G + FP8 KV 2.8G"
      },
      guide: {
        tier: "flagship",
        badge: "G4全能闪电第一王",
        best_for: ["G4综合首选主力", "200K~1M长文", "可选原生看图"],
        why_choose: "千问四代强智商配260词元/秒闪电吐字与200K高并发。",
        avoid_when: "原生NVFP4仅支持G4 Blackwell显卡。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "G4-96GB实测252~263词元/秒、首字0.03秒",
        recommended_gpus: ["G4-Blackwell-96GB"]
      }
    },
    {
      id: "model-muse-glimmer-15-30b-uncensored-gguf",
      name: "Muse Glimmer 1.5 30B Uncensored GGUF（L4 实测无审查）",
      category: "uncensored",
      builtin: true,
      description: "零拒答整模型配无损投机加速。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 18.3,
      default_vram_gb: 18.3,
      estimated_disk_gb: 19,
      model_repo: "AtomicChat/Muse-Glimmer-1.5-30B-Uncensored-GGUF",
      license_name: "Apache-2.0",
      params_b: 30,
      default_quant: "Q4_K_M",
      release_label: "2026-11",
      created_at: "2026-11-20T00:00:00Z",
      workflow_json: {
        engine: "llama-server",
        l4_speed_source: "measured",
        l4_speed_label: "33.6-46.2 词元/秒",
        vram_ledger: "权重 15.8G + DFlash 1.5G + KV 1.0G"
      },
      guide: {
        tier: "flagship",
        badge: "中卡实测综合首选",
        best_for: ["L4综合对话", "四档思考可控", "日常无审查主力"],
        why_choose: "L4唯一真机实测破40词元/秒的30B稠密无审查款。",
        avoid_when: "不含视觉看图；偏爱极致角色扮演可选Artemis。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "L4实测33.6~46.2词元/秒，关思考首字1.24秒",
        recommended_gpus: ["L4-24GB", "A100-40GB"]
      }
    },
    {
      id: "model-deepseek-v4-pro-qwen35-9b-uncensored-gguf",
      name: "DeepSeek-V4-Pro Qwen3.5 9B Uncensored（T4 无审查）",
      category: "uncensored",
      builtin: true,
      description: "9.7B 轻量零拒答思考模型。",
      default_gpu: "T4-16GB",
      estimated_vram_gb: 7.5,
      default_vram_gb: 7.5,
      estimated_disk_gb: 7,
      model_repo: "example/DeepSeek-V4-Pro-9B-Uncensored-GGUF",
      license_name: "Apache-2.0",
      params_b: 9.7,
      default_quant: "Q4_K_M",
      release_label: "2026-10",
      created_at: "2026-10-10T00:00:00Z",
      workflow_json: { engine: "llama-server" },
      guide: {
        tier: "flagship",
        badge: "入门卡思考首选",
        best_for: ["免费T4深度思考", "中文逻辑问答"],
        why_choose: "仅7.5G显存即可在T4开启思考链。",
        avoid_when: "不支持视觉看图。",
        commercial_use: "friendly",
        speed_verified: false,
        recommended_gpus: ["T4-16GB", "L4-24GB"]
      }
    },
    {
      id: "model-ming-image-02-design",
      name: "Ming-Image-0.2-Design（MIT 商业平面海报王）",
      category: "image",
      builtin: true,
      description: "蚂蚁 MIT 无门槛商用平面海报模型。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 16.7,
      default_vram_gb: 16.7,
      estimated_disk_gb: 19,
      model_repo: "inclusionAI/Ming-Image-0.2-Design",
      license_name: "MIT",
      params_b: 12,
      default_quant: "int8",
      release_label: "2026-12",
      created_at: "2026-12-18T00:00:00Z",
      workflow_json: {
        engine: "diffusers-image",
        l4_speed_source: "measured",
        l4_speed_label: "1MP 12步热 12.2s",
        vram_ledger: "DiT INT8 5.75G + 编码器 10.7G + VAE 0.24G"
      },
      guide: {
        tier: "flagship",
        badge: "MIT平面设计王",
        best_for: ["中文海报", "商业平面设计", "2K高清排版"],
        why_choose: "MIT无门槛商用免门禁，1MP仅12.2秒，中文文字排版极准。",
        avoid_when: "2K峰值贴近L4上限不宜混部。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "L4实测：1MP 12步热12.2s（16.7G）；2K 50~55s",
        recommended_gpus: ["L4-24GB", "A100-40GB", "G4-Blackwell-96GB"]
      }
    },
    {
      id: "model-krea2-turbo",
      name: "Krea-2 Turbo（8步原片摄影）",
      category: "image",
      builtin: true,
      description: "非商用胶片人像原片写实摄影模型。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 16.9,
      default_vram_gb: 16.9,
      estimated_disk_gb: 18,
      model_repo: "krea/krea-2-turbo",
      license_name: "krea-2-community-license",
      params_b: 12,
      default_quant: "int8",
      release_label: "2026-11",
      created_at: "2026-11-11T00:00:00Z",
      workflow_json: {
        engine: "diffusers-image",
        l4_speed_source: "measured",
        l4_speed_label: "8步热 15.5s",
        license_warning: "仅限非商用（krea-2-community-license）",
        vram_ledger: "INT8 权重 16.9G"
      },
      guide: {
        tier: "recommended",
        badge: "L4原片摄影速出",
        best_for: ["个人写实人像", "去AI塑料感摄影"],
        why_choose: "免门禁8步直出真实胶片摄影光影。",
        avoid_when: "仅限非商用严禁商业用途！商用请改选Z-Image-Turbo。",
        commercial_use: "non_commercial",
        speed_verified: true,
        measured_summary: "L4实测：1024方图8步热15.5s，显存16.9 GiB",
        recommended_gpus: ["L4-24GB", "A100-40GB"]
      }
    },
    {
      id: "model-flux2-klein-4b",
      name: "FLUX.2 [klein] 4B（T4 商用极速生图）",
      category: "image",
      builtin: true,
      description: "T4 16GB 可用的 4 步高清商用绘图模型。",
      default_gpu: "T4-16GB",
      estimated_vram_gb: 11.0,
      default_vram_gb: 11.0,
      estimated_disk_gb: 11,
      model_repo: "black-forest-labs/FLUX.2-klein-4B",
      license_name: "Apache-2.0",
      params_b: 3.9,
      default_quant: "bf16",
      release_label: "2026-10",
      created_at: "2026-10-05T00:00:00Z",
      workflow_json: {
        engine: "diffusers-image",
        l4_speed_source: "measured",
        l4_speed_label: "4步热 9.0s"
      },
      guide: {
        tier: "flagship",
        badge: "T4商用极速王",
        best_for: ["T4真1024高清", "低成本商用配图"],
        why_choose: "Apache-2.0无门槛商用，T4唯一稳出1024高清现代DiT。",
        avoid_when: "仅3.9B体量，复杂汉字不及L4旗舰。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "L4实测：1024方图4步热9.0s，显存11.0 GiB",
        recommended_gpus: ["T4-16GB", "L4-24GB"]
      }
    },
    {
      id: "model-ltx-video-13b-distilled",
      name: "LTX-Video 13B Distilled（11秒高画质视频）",
      category: "video",
      builtin: true,
      description: "13B 八步蒸馏高画质短视频模型。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 18.29,
      default_vram_gb: 18.29,
      estimated_disk_gb: 22,
      model_repo: "Lightricks/LTX-Video-13B-Distilled",
      license_name: "LTX-Community",
      params_b: 13,
      default_quant: "fp8",
      release_label: "2026-11",
      created_at: "2026-11-28T00:00:00Z",
      workflow_json: {
        engine: "diffusers-video",
        l4_speed_source: "measured",
        l4_speed_label: "49帧8步热 11s",
        vram_ledger: "主干 FP8 15.6G + VAE 2.69G"
      },
      guide: {
        tier: "recommended",
        badge: "L4十一秒高画质",
        best_for: ["L4高画质速出", "13B清晰短片"],
        why_choose: "13B FP8 8步蒸馏在L4仅11秒出49帧，速度画质双强。",
        avoid_when: "无音轨；商用须核阅LTX年营收门槛。",
        commercial_use: "conditional",
        speed_verified: true,
        measured_summary: "L4实测：49帧8步热11s（冷30s），显存18.29 GiB",
        recommended_gpus: ["L4-24GB", "A100-40GB"]
      }
    },
    {
      id: "model-wan22-ti2v-5b",
      name: "Wan2.2 TI2V-5B（L4 商用视频首选）",
      category: "video",
      builtin: true,
      description: "通义万相 2.2 4 步高速视频生成。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 16.07,
      default_vram_gb: 16.07,
      estimated_disk_gb: 18,
      model_repo: "Wan-AI/Wan2.2-TI2V-5B",
      license_name: "Apache-2.0",
      params_b: 5,
      default_quant: "bf16",
      release_label: "2026-12",
      created_at: "2026-12-01T00:00:00Z",
      workflow_json: {
        engine: "diffusers-video",
        l4_speed_source: "measured",
        l4_speed_label: "49帧4步热 18s",
        vram_ledger: "主干 13.8G + 48通道VAE 2.27G"
      },
      guide: {
        tier: "flagship",
        badge: "L4商用视频首推",
        best_for: ["L4商用首选视频", "24fps丝滑短片"],
        why_choose: "Apache-2.0无门槛商用，18秒出24fps流畅短片。",
        avoid_when: "无原生音轨且T4不可用。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "L4实测：49帧4步热18s（16.07 GiB）",
        recommended_gpus: ["L4-24GB", "A100-40GB", "G4-Blackwell-96GB"]
      }
    },
    {
      id: "model-voxcpm2-l4",
      name: "VoxCPM2 L4 并发档（SGLang Omni 流式克隆）",
      category: "audio",
      builtin: true,
      description: "中文 9 方言真流式声音克隆。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 12.39,
      default_vram_gb: 12.39,
      estimated_disk_gb: 8,
      model_repo: "openbmb/VoxCPM2",
      license_name: "Apache-2.0",
      params_b: 2.3,
      default_quant: "bf16",
      release_label: "2026-12",
      created_at: "2026-12-12T00:00:00Z",
      workflow_json: {
        engine: "tts-server",
        l4_speed_source: "measured",
        l4_speed_label: "首包 415ms",
        vram_ledger: "TTS 主干 10.2G + 共驻余量 2.19G"
      },
      guide: {
        tier: "flagship",
        badge: "L4流式克隆全能王",
        best_for: ["L4商用流式克隆", "中文9方言配音", "ASR+TTS黄金共卡"],
        why_choose: "Apache-2.0商用，8路真流式首包415ms，已实测与ASR共卡。",
        avoid_when: "T4不可用；需训练LoRA音色请用原生单路档。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "L4实测：12.39G真流式首包415ms/克隆1.36s",
        recommended_gpus: ["L4-24GB", "A100-40GB"]
      }
    },
    {
      id: "model-faster-whisper-large-v3-turbo",
      name: "faster-whisper Large V3 Turbo（99语共卡转写）",
      category: "audio",
      builtin: true,
      description: "CTranslate2 99 语种极速语音转写。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 1.72,
      default_vram_gb: 1.72,
      estimated_disk_gb: 3,
      model_repo: "Systran/faster-whisper-large-v3-turbo",
      license_name: "MIT",
      params_b: 0.8,
      default_quant: "fp16",
      release_label: "2026-10",
      created_at: "2026-10-12T00:00:00Z",
      workflow_json: {
        engine: "transformers-audio",
        gateway_protocol: "audio-transcriptions",
        l4_speed_source: "measured",
        l4_speed_label: "2.23~3.40s",
        vram_ledger: "CTranslate2 权重 1.72G"
      },
      guide: {
        tier: "flagship",
        badge: "99语极速共卡ASR",
        best_for: ["99语高精度字幕", "L4共卡转写王"],
        why_choose: "MIT无门槛商用，仅占1.72GiB，已实测与TTS黄金共卡。",
        avoid_when: "纯中文专有名词热词可搭配Fun-ASR-Nano。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "L4实测：显存1.72 GiB，全4格式转写2.23~3.40s",
        recommended_gpus: ["L4-24GB", "A100-40GB"]
      }
    },
    {
      id: "model-kokoro-82m",
      name: "Kokoro-82M（超轻共卡配音）",
      category: "audio",
      builtin: true,
      description: "82M 超轻量 54 音色真流式语音合成。",
      default_gpu: "T4-16GB",
      estimated_vram_gb: 2.5,
      default_vram_gb: 2.5,
      estimated_disk_gb: 1,
      model_repo: "hexgrad/Kokoro-82M",
      license_name: "Apache-2.0",
      params_b: 0.08,
      default_quant: "fp16",
      release_label: "2026-06",
      created_at: "2026-06-01T00:00:00Z",
      workflow_json: {
        engine: "tts-server",
        l4_speed_source: "measured",
        l4_speed_label: "首包 1.99s"
      },
      guide: {
        tier: "flagship",
        badge: "超轻共卡配音神器",
        best_for: ["T4低成本配音", "ASR+TTS黄金共卡"],
        why_choose: "仅82M/2.5GiB显存内置54音色，T4共卡零压力。",
        avoid_when: "不支持参考录音克隆。",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "L4实测：权重347MiB，真流式首包1.99s",
        recommended_gpus: ["T4-16GB", "L4-24GB"]
      }
    },
    {
      id: "model-legacy-sample",
      name: "Legacy-7B-Old（兼容旧档）",
      category: "llm",
      builtin: true,
      description: "旧版本兼容模型。",
      default_gpu: "T4-16GB",
      estimated_vram_gb: 8.0,
      default_vram_gb: 8.0,
      estimated_disk_gb: 8,
      model_repo: "old/legacy-7b",
      license_name: "Apache-2.0",
      params_b: 7,
      default_quant: "Q4_K_M",
      release_label: "2024-08",
      created_at: "2024-08-01T00:00:00Z",
      workflow_json: {
        engine: "llama-server",
        l4_speed_source: "estimated",
        l4_speed_label: "估算 35 词元/秒",
        vram_ledger: "权重 6.2G + KV 1.8G"
      },
      guide: {
        tier: "legacy",
        badge: "旧代兼容兜底",
        best_for: ["老工作流兼容"],
        why_choose: "保留给既有提示词回归验证。",
        avoid_when: "新项目请优先选Gemma 4或MiniCPM5。",
        commercial_use: "friendly",
        speed_verified: false,
        recommended_gpus: ["T4-16GB", "L4-24GB"]
      }
    },
    {
      id: "model-specialized-sample",
      name: "Specialized-Coder-24B（场景专精）",
      category: "llm",
      builtin: true,
      description: "专精报错截图调试的代码模型。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 19.0,
      default_vram_gb: 19.0,
      estimated_disk_gb: 20,
      model_repo: "org/specialized-coder-24b",
      license_name: "Apache-2.0",
      params_b: 24,
      default_quant: "Q4_K_M",
      release_label: "2026-09",
      created_at: "2026-09-01T00:00:00Z",
      workflow_json: { engine: "llama-server" },
      guide: {
        tier: "specialized",
        badge: "看图代码专精",
        best_for: ["截图调试", "前端页面还原"],
        why_choose: "支持贴报错截图直接定位前端与后端问题。",
        avoid_when: "纯文本吞吐低于MoE模型。",
        commercial_use: "friendly",
        speed_verified: false,
        recommended_gpus: ["L4-24GB", "A100-40GB"]
      }
    },
    {
      id: "custom-no-guide-recipe",
      name: "我的自定义精调副本（无 guide 降级样本）",
      category: "custom",
      builtin: false,
      description: "用户手工导入的自定义模型配方，不含后端 guide 字段。",
      default_gpu: "L4-24GB",
      estimated_vram_gb: 12.0,
      default_vram_gb: 12.0,
      estimated_disk_gb: 14,
      model_repo: "me/my-custom-model",
      license_name: "Apache-2.0",
      params_b: 14,
      default_quant: "Q4_K_M",
      release_label: "",
      created_at: "2026-12-29T12:00:00Z",
      workflow_json: {
        engine: "llama-server",
        l4_speed_source: "estimated",
        l4_speed_label: "估算 28 词元/秒",
        license_warning: "自定义许可请自核",
        vram_ledger: "权重 10.2G + KV 1.8G"
      }
    }
  ];
}

// =========================================================================
// 1. recipeGuide.ts 纯函数 + 144 款实盘 YAML ID 交叉对账 + 决策台选卡逻辑
// =========================================================================

test("S91-01：recipeGuide 四个锁签纯函数、144 款真实清单槽位对账与决策台多视角选卡", () => {
  const samples = makeSampleRecipes();
  const byId = new Map(samples.map((r) => [r.id, r]));

  // 1A. resolveGuideTierMeta：四级映射 + flagship 保留 .flagship + 无 guide 降级 null
  const flagMeta = recipeGuide.resolveGuideTierMeta(byId.get("model-gemma4-26b-a4b-gguf"));
  assert.equal(flagMeta.tier, "flagship");
  assert.equal(flagMeta.label, "首推王者");
  assert.equal(flagMeta.rank, 0);
  assert.match(flagMeta.className, /\bflagship\b/, "首推王者必须保留 .flagship 类");

  const recMeta = recipeGuide.resolveGuideTierMeta(byId.get("model-krea2-turbo"));
  assert.equal(recMeta.tier, "recommended");
  assert.equal(recMeta.label, "强力推荐");
  assert.equal(recMeta.rank, 1);

  const specMeta = recipeGuide.resolveGuideTierMeta(byId.get("model-specialized-sample"));
  assert.equal(specMeta.tier, "specialized");
  assert.equal(specMeta.rank, 2);

  const legMeta = recipeGuide.resolveGuideTierMeta(byId.get("model-legacy-sample"));
  assert.equal(legMeta.tier, "legacy");
  assert.equal(legMeta.rank, 3);

  assert.equal(recipeGuide.resolveGuideTierMeta(byId.get("custom-no-guide-recipe")), null);

  // 1B. resolveCommercialMeta：三种商用合规 + 悬停 title 收纳许可与警示
  const comFriendly = recipeGuide.resolveCommercialMeta(byId.get("model-ming-image-02-design"));
  assert.equal(comFriendly.policy, "friendly");
  assert.equal(comFriendly.label, "可商用");
  assert.match(comFriendly.title, /MIT/);

  const comCond = recipeGuide.resolveCommercialMeta(byId.get("model-ltx-video-13b-distilled"));
  assert.equal(comCond.policy, "conditional");
  assert.equal(comCond.label, "有条件商用");
  assert.match(comCond.title, /LTX-Community/);

  const comNc = recipeGuide.resolveCommercialMeta(byId.get("model-krea2-turbo"));
  assert.equal(comNc.policy, "non_commercial");
  assert.equal(comNc.label, "仅非商用");
  assert.match(comNc.title, /仅限非商用/);

  assert.equal(recipeGuide.resolveCommercialMeta(byId.get("custom-no-guide-recipe")), null);

  // 1C. resolveGuideSpeedMeta：真机实测优先 guide.measured_summary，未实测回退估算，无 guide 优雅回退 l4Meta
  const spdMeasured = recipeGuide.resolveGuideSpeedMeta(byId.get("model-gemma4-26b-a4b-gguf"));
  assert.equal(spdMeasured.verified, true);
  assert.equal(spdMeasured.pillLabel, "真机实测");
  assert.match(spdMeasured.summaryText, /56\.1词元\/秒/);
  assert.match(spdMeasured.vramLedger, /权重 15\.2G/);

  const spdLegacyEst = recipeGuide.resolveGuideSpeedMeta(byId.get("model-legacy-sample"));
  assert.equal(spdLegacyEst.verified, false);
  assert.match(spdLegacyEst.pillLabel, /估算/);
  assert.match(spdLegacyEst.summaryText, /估算 35 词元\/秒/);

  const spdNoGuide = recipeGuide.resolveGuideSpeedMeta(byId.get("custom-no-guide-recipe"));
  assert.equal(spdNoGuide.verified, false);
  assert.match(spdNoGuide.summaryText, /估算 28 词元\/秒/);
  assert.match(spdNoGuide.vramLedger, /权重 10\.2G/);

  // 1D. 实盘 144 款 YAML ID 交叉对账 + 参数规模十倍换算防线：CURATED_DECK_SLOTS 全部槽位须存在、分类一致且无十倍笔误
  const realCatalog = parseBuiltinCatalogMeta();
  assert.equal(realCatalog.size, 144, "实盘内置目录应为 144 款");
  for (const [cat, tierMap] of Object.entries(recipeGuide.CURATED_DECK_SLOTS)) {
    for (const [tier, slots] of Object.entries(tierMap)) {
      const seen = new Set();
      for (const slot of slots) {
        const meta = realCatalog.get(slot.recipeId);
        assert.ok(meta, `槽位 ${cat}/${tier} 的模型 ID 不存在于实盘目录：${slot.recipeId}`);
        assert.equal(meta.category, cat, `槽位 ${cat}/${tier} 的模型 ${slot.recipeId} 分类漂移`);
        assert.ok(!seen.has(slot.recipeId), `槽位 ${cat}/${tier} 出现重复模型：${slot.recipeId}`);
        seen.add(slot.recipeId);
        assert.ok(slot.sceneTitle.trim().length > 0, `槽位 ${cat}/${tier}/${slot.recipeId} 必须有场景头衔`);
        if (meta.params_b >= 100) {
          assert.doesNotMatch(slot.sceneTitle, /百亿/, `槽位 ${slot.recipeId}（${meta.params_b}B 为千亿级）不得错写为百亿：${slot.sceneTitle}`);
        }
        if (meta.params_b >= 70 && meta.params_b < 100) {
          assert.doesNotMatch(slot.sceneTitle, /[七八九]十亿|百亿/, `槽位 ${slot.recipeId}（${meta.params_b}B）不得出现十倍换算错误：${slot.sceneTitle}`);
        }
      }
    }
  }
  const lingA100Slot = recipeGuide.CURATED_DECK_SLOTS.llm.a100.find((s) => s.recipeId === "model-ling-32-air-104b-strata");
  assert.equal(lingA100Slot?.sceneTitle, "MIT 千亿极速王牌", "104B 模型槽位标题必须准确标注为千亿级");

  // 1E-extra. 真 NVFP4 模型在 a100/l4/t4 视角恒返回空数组（含带 guide 与无 guide 两种形态），且不误伤原生 FP8 历史编号模型
  const trueNvfp4Fixtures = [
    { id: "model-qwen4-35b-a3b-nvfp4", category: "llm", vram: 30.0, repo: "RadixArk/Qwen4-35B-A3B-NVFP4" },
    { id: "model-muse-glimmer-15-30b-nvfp4", category: "llm", vram: 22.7, repo: "meta-models/Muse-Glimmer-1.5-30B-NVFP4" },
    { id: "model-qwen3-coder-next-nvfp4", category: "llm", vram: 49.8, repo: "RedHatAI/Qwen3-Coder-Next-NVFP4" },
    { id: "model-qwen36-35b-a3b-nvfp4", category: "llm", vram: 27.2, repo: "unsloth/Qwen3.6-35B-A3B-NVFP4-Fast" },
    { id: "model-nemotron35-lightning-30b-nvfp4", category: "llm", vram: 24.2, repo: "nvidia/Nemotron-3.5-Lightning-NVFP4" },
    { id: "model-qwen4-35b-a3b-abliterated-nvfp4", category: "uncensored", vram: 29.3, repo: "satellitedown/Qwen4-35B-A3B-NVFP4-Abliterated" },
    { id: "model-qwen36-35b-a3b-heretic-nvfp4", category: "uncensored", vram: 26.8, repo: "AEON-7/Qwen3.6-35B-A3B-heretic-NVFP4" },
    { id: "model-qwen38-27b-abliterated-nvfp4", category: "uncensored", vram: 27.5, repo: "huihui-ai/Qwen3.8-27B-abliterated-NVFP4" }
  ];
  for (const fx of trueNvfp4Fixtures) {
    const withGuide = {
      id: fx.id,
      name: fx.id,
      category: fx.category,
      builtin: true,
      description: "G4 原生四比特",
      default_gpu: "G4-Blackwell-96GB",
      estimated_vram_gb: fx.vram,
      default_vram_gb: fx.vram,
      estimated_disk_gb: 30,
      model_repo: fx.repo,
      license_name: "Apache-2.0",
      params_b: 35,
      default_quant: "nvfp4",
      workflow_json: { engine: "vllm", quantization: "nvfp4", model_id: fx.repo },
      guide: {
        tier: "flagship",
        badge: "G4极速",
        best_for: ["G4主力"],
        why_choose: "原生NVFP4",
        avoid_when: "仅限G4",
        commercial_use: "friendly",
        speed_verified: true,
        measured_summary: "G4实测高速",
        recommended_gpus: ["G4-Blackwell-96GB"]
      }
    };
    const withoutGuide = { ...withGuide, guide: null };
    for (const candidate of [withGuide, withoutGuide]) {
      for (const nonBlackwellTier of ["a100", "l4", "t4"]) {
        const res = recipeGuide.pickRecommendedDeck([candidate], fx.category, nonBlackwellTier);
        assert.equal(
          res.length,
          0,
          `真 NVFP4 模型 ${fx.id}（${candidate.guide ? "含guide" : "无guide"}）在 ${nonBlackwellTier} 视角必须返回空数组，实际返回 ${res.length} 条`
        );
      }
      assert.equal(
        recipeGuide.pickRecommendedDeck([candidate], fx.category, "g4").length,
        1,
        `真 NVFP4 模型 ${fx.id} 在 g4 视角应正常推荐`
      );
    }
  }

  // 原生 FP8 历史编号（ID 含 nvfp4，但实际量化为 fp8 且 model_id 为 FP8 仓）：A100-80GB / G4 视角均须合法放行
  const gemmaFp8Alias = {
    id: "model-gemma4-31b-heretic-nvfp4",
    name: "Gemma 4 31B Heretic FP8（跨卡视觉主力）",
    category: "uncensored",
    builtin: true,
    description: "免门禁原生 FP8 权重",
    default_gpu: "A100-80GB",
    estimated_vram_gb: 41.5,
    default_vram_gb: 41.5,
    estimated_disk_gb: 44,
    model_repo: "mradermacher/gemma-4-31B-it-heretic-FP8",
    license_name: "Apache-2.0",
    params_b: 31,
    default_quant: "fp8",
    workflow_json: { engine: "vllm", quantization: "fp8", model_id: "mradermacher/gemma-4-31B-it-heretic-FP8" },
    guide: {
      tier: "recommended",
      badge: "大卡看图视觉主力",
      best_for: ["跨卡视觉理解"],
      why_choose: "原生FP8跨卡兼容A100-80GB与G4",
      avoid_when: "L4装不下",
      commercial_use: "friendly",
      speed_verified: true,
      measured_summary: "G4实测40词元/秒",
      recommended_gpus: ["G4-Blackwell-96GB", "A100-80GB", "H100-80GB"]
    }
  };
  assert.equal(recipeGuide.pickRecommendedDeck([gemmaFp8Alias], "uncensored", "a100").length, 1, "原生 FP8 历史编号模型在 a100 视角不得被误杀");
  assert.equal(recipeGuide.pickRecommendedDeck([{ ...gemmaFp8Alias, guide: null }], "uncensored", "a100").length, 1, "无 guide 时原生 FP8 历史编号模型在 a100 视角亦不得被误杀");
  assert.equal(recipeGuide.pickRecommendedDeck([gemmaFp8Alias], "uncensored", "l4").length, 0, "41.5G 大卡模型不得泄露到 l4 视角");

  // 1E. pickRecommendedDeck：全部分类跨 5 大模态各推 1 张；T4 自动跳过 video；单赛道命中精准头衔并自动兜底补齐
  const allDeck = recipeGuide.pickRecommendedDeck(samples, "all", "all");
  assert.equal(allDeck.length, 5, "all/all 应覆盖 5 大赛道各 1 张王牌");
  assert.deepEqual(Array.from(allDeck.map((d) => d.category)), ["llm", "uncensored", "image", "video", "audio"]);

  const allT4Deck = recipeGuide.pickRecommendedDeck(samples, "all", "t4");
  assert.equal(allT4Deck.length, 4, "all/t4 应自动跳过无兼容模型的 video，保留其余 4 赛道");
  assert.ok(!allT4Deck.some((d) => d.category === "video"), "T4 视角绝不能推荐视频生成模型");

  const videoT4Deck = recipeGuide.pickRecommendedDeck(samples, "video", "t4");
  assert.equal(videoT4Deck.length, 0, "video/t4 必须返回空数组而非硬塞不兼容模型");

  const videoL4Deck = recipeGuide.pickRecommendedDeck(samples, "video", "l4");
  assert.equal(videoL4Deck.length, 2);
  assert.equal(videoL4Deck[0].sceneTitle, "L4 商用视频首选");
  assert.equal(videoL4Deck[1].sceneTitle, "11秒 13B 黑马");

  const imageL4Deck = recipeGuide.pickRecommendedDeck(samples, "image", "l4");
  assert.ok(imageL4Deck.some((d) => d.recipe.id === "model-ming-image-02-design" && d.sceneTitle === "商用中文海报"));
  assert.ok(imageL4Deck.length >= 2, "不足 5 槽时应按分级+实测自动兜底补齐兼容模型");

  const audioL4Deck = recipeGuide.pickRecommendedDeck(samples, "audio", "l4");
  assert.ok(audioL4Deck.some((d) => d.recipe.id === "model-faster-whisper-large-v3-turbo" && d.sceneTitle === "ASR+TTS 共卡黄金搭档"));
});

// =========================================================================
// 2. RecipeRecommendationDeck.vue：E2E 零冲突红线 + safeLocal + 在线卡联动 + 自动退让
// =========================================================================

test("S91-02：RecipeRecommendationDeck 严守 E2E 零冲突红线、safeLocal 持久化、在线卡联动与搜索自动收起", async () => {
  const deckSrc = readSrc("features/recipes/RecipeRecommendationDeck.vue");
  const deckTpl = parseSfc(deckSrc, { filename: "RecipeRecommendationDeck.vue" }).descriptor.template?.content || "";
  // E2E 与存储源码硬防线（校验真实模板节点，避免注释干扰）
  assert.doesNotMatch(deckTpl, /<article\b/i, "决策台模板绝不能使用 <article> 标签以免污染 E2E 卡片定位");
  assert.doesNotMatch(deckTpl, /<h3\b/i, "决策台模板绝不能使用 <h3> 标签以免污染 E2E 标题定位");
  assert.doesNotMatch(deckTpl, /一键部署/, "决策台模板按钮绝不能出现精确文案「一键部署」以免触发 E2E strict mode 冲突");
  assert.match(deckTpl, /快选部署/, "决策台部署按钮必须固定为「快选部署」");
  assert.doesNotMatch(deckSrc, /\b(?:localStorage|sessionStorage)\./, "决策台严禁直调原生存储，必须经 safeLocal 持久化");
  assert.match(deckSrc, /nexus_v2_recipe_deck_collapsed/, "必须使用契约锁定持久化键 nexus_v2_recipe_deck_collapsed");

  const storage = new Map();
  const fakeSafeLocal = {
    getItem: (k) => (storage.has(k) ? storage.get(k) : null),
    setItem: (k, v) => { storage.set(k, String(v)); return true; }
  };

  const emitted = [];
  const props = vue.reactive({
    recipes: makeSampleRecipes(),
    activeCategory: "all",
    onlineGpuType: "L4-24GB",
    onlineNodeLabel: "东京 L4 卡",
    activeListGpuTier: "all",
    isSearching: false,
    onlyStarred: false,
    onlyCustom: false
  });

  const scope = vue.effectScope();
  try {
    const setup = scope.run(() => loadSfcSetup(
      "features/recipes/RecipeRecommendationDeck.vue",
      [
        "userCollapsed", "selectedGpuTier", "matchedOnlineGpu", "isExpanded",
        "isAutoCompacted", "autoCompactReason", "deckItems", "currentTierOption",
        "canSyncListFilter", "isListSyncedWithDeck", "categorySummaryLabel",
        "isVideoOnT4Empty", "toggleCollapsed", "selectPerspectiveTier"
      ],
      {
        vue,
        "@/shared/utils/safeStorage": { safeLocal: fakeSafeLocal },
        "./vramEstimate": vramEstimate,
        "./recipeGuide": recipeGuide
      },
      {
        withDefaults: (d) => d,
        defineProps: () => props,
        defineEmits: () => (ev, payload) => emitted.push({ ev, payload })
      }
    ));

    // 默认跟随在线 L4 卡，且绝不自动派发 apply-gpu-tier 修改下方列表
    assert.equal(setup.selectedGpuTier.value, "l4");
    assert.equal(setup.matchedOnlineGpu.value, true);
    assert.equal(setup.isExpanded.value, true);
    assert.equal(emitted.length, 0, "初始化绝不能自动修改下方列表筛选态");

    // 真实渲染展开态检查 DOM 契约
    const renderDeck = () => renderSfcWithSetup(
      "features/recipes/RecipeRecommendationDeck.vue",
      {
        ...setup,
        ...props,
        DECK_GPU_PERSPECTIVE_OPTIONS: recipeGuide.DECK_GPU_PERSPECTIVE_OPTIONS,
        defaultVramGb: vramEstimate.defaultVramGb,
        splitRecipeTitle: vramEstimate.splitRecipeTitle,
        emit: (ev, payload) => emitted.push({ ev, payload })
      },
      props,
      {
        ChevronDown: iconStub, ChevronUp: iconStub, Compass: iconStub, Cpu: iconStub,
        Crosshair: iconStub, Filter: iconStub, Info: iconStub, Rocket: iconStub, Sparkles: iconStub
      }
    );

    const expandedHtml = await renderDeck();
    assert.match(expandedHtml, /data-testid="recipe-recommendation-deck"/);
    assert.match(expandedHtml, /已匹配当前在线卡/);
    assert.match(expandedHtml, /class="deck-card"/);
    assert.match(expandedHtml, /<h4 class="deck-card-title/);
    assert.match(expandedHtml, /快选部署/);
    assert.match(expandedHtml, /定位卡片/);
    assert.match(expandedHtml, /按此档位筛全列表/);
    assert.doesNotMatch(expandedHtml, /<article\b/i, "渲染出的决策台 DOM 绝不能含 <article>");
    assert.doesNotMatch(expandedHtml, /<h3\b/i, "渲染出的决策台 DOM 绝不能含 <h3>");
    assert.doesNotMatch(expandedHtml, />一键部署</, "渲染出的决策台 DOM 绝不能含「一键部署」");

    // 切换决策台档位到 T4 仅预演不改列表；在 video + t4 下展示客观提醒
    setup.selectPerspectiveTier("t4");
    assert.equal(emitted.length, 0, "切换决策台视角绝不能自动触发下方列表过滤");
    props.activeCategory = "video";
    await vue.nextTick();
    assert.equal(setup.isVideoOnT4Empty.value, true);
    const t4VideoHtml = await renderDeck();
    assert.match(t4VideoHtml, /data-testid="deck-t4-video-notice"/);
    assert.match(t4VideoHtml, /不建议在 T4 上运行视频/);

    // 手动折叠并持久化到 safeLocal
    props.activeCategory = "all";
    await vue.nextTick();
    setup.toggleCollapsed();
    assert.equal(setup.isExpanded.value, false);
    assert.equal(storage.get("nexus_v2_recipe_deck_collapsed"), "1");
    const collapsedHtml = await renderDeck();
    assert.match(collapsedHtml, /展开一键抄作业/);
    assert.doesNotMatch(collapsedHtml, /class="deck-card"/);

    // 重新展开后进入搜索态：自动收起为 1 行提示条，手动点展开可临时恢复
    setup.toggleCollapsed();
    assert.equal(setup.isExpanded.value, true);
    assert.equal(storage.get("nexus_v2_recipe_deck_collapsed"), "0");
    props.isSearching = true;
    await vue.nextTick();
    assert.equal(setup.isAutoCompacted.value, true);
    assert.equal(setup.isExpanded.value, false, "处于搜索态时应自动退让收起");
    setup.toggleCollapsed();
    assert.equal(setup.isExpanded.value, true, "处于自动退让态时应允许手动展开");
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 3. useRecipeFilters.ts：推荐排序升级、3 枚选型快筛计数/清零、中文同义词全文搜索
// =========================================================================

test("S91-03：useRecipeFilters 推荐分级排序、newest 排序、3 枚选型快筛与中文同义词搜索全量验证", () => {
  const filtersMod = loadTs("features/recipes/useRecipeFilters.ts", {
    vue: { ...vue, onMounted: () => {}, onBeforeUnmount: () => {} },
    "vue-router": { useRoute: () => vue.reactive({ query: {} }) },
    "@/shared/stores/uiStore": { useUiStore: () => ({ privacyMask: false, notify() {} }) },
    "@/shared/stores/draftStore": { useDraftStore: () => ({ consumeDeployNodeDraft: () => null }) },
    "@/shared/utils/format": formatUtil,
    "@/shared/utils/gpuTiers": gpuTiers,
    "./vramEstimate": vramEstimate
  }, { window: { addEventListener() {}, removeEventListener() {}, setTimeout, clearTimeout } });

  const scope = vue.effectScope();
  try {
    const recipesRef = vue.ref(makeSampleRecipes());
    const guideNodeRef = vue.ref(null);
    const selectedIdRef = vue.ref("");
    const f = scope.run(() => filtersMod.useRecipeFilters(recipesRef, guideNodeRef, selectedIdRef));

    // 3A. 默认推荐排序：flagship(实测) > flagship(未实测) > recommended > 无导购自定义 > specialized > legacy
    const defaultIds = f.filteredRecipes.value.map((r) => r.id);
    const pos = (id) => defaultIds.indexOf(id);
    assert.ok(pos("model-gemma4-26b-a4b-gguf") < pos("model-minicpm5-15b-a25b-gguf"), "同为 flagship 时真机实测必须排在未实测前面");
    assert.ok(pos("model-minicpm5-15b-a25b-gguf") < pos("model-krea2-turbo"), "flagship 必须排在 recommended 前面");
    assert.ok(pos("model-krea2-turbo") < pos("custom-no-guide-recipe"), "recommended 必须排在无导购自定义配方前面");
    assert.ok(pos("custom-no-guide-recipe") < pos("model-specialized-sample"), "无导购自定义必须排在 specialized 前面");
    assert.ok(pos("model-specialized-sample") < pos("model-legacy-sample"), "specialized 必须排在 legacy 前面");

    // 收藏置顶高于普通 flagship；新建/克隆高于收藏
    f.toggleStar(recipesRef.value.find((r) => r.id === "model-legacy-sample"));
    assert.equal(f.filteredRecipes.value[0].id, "model-legacy-sample", "收藏模型必须置顶");
    f.recentCustomId.value = "custom-no-guide-recipe";
    assert.equal(f.filteredRecipes.value[0].id, "custom-no-guide-recipe", "刚新建/克隆副本必须排在收藏之前");
    // 复原
    f.recentCustomId.value = "";
    f.toggleStar(recipesRef.value.find((r) => r.id === "model-legacy-sample"));

    // 3B. newest 与 name_asc 排序
    f.controls.sortBy.value = "newest";
    const newestIds = f.filteredRecipes.value.map((r) => r.id);
    assert.equal(newestIds[0], "custom-no-guide-recipe", "最新创建的自定义副本在 newest 排序中应靠前");
    assert.equal(newestIds[newestIds.length - 1], "model-legacy-sample", "2024 旧档在 newest 排序中应靠后");

    f.controls.sortBy.value = "name_asc";
    const nameAscFirst = f.filteredRecipes.value[0].name;
    const nameAscLast = f.filteredRecipes.value[f.filteredRecipes.value.length - 1].name;
    assert.ok(nameAscFirst.localeCompare(nameAscLast, "zh-Hans-CN", { numeric: true, sensitivity: "base" }) <= 0);
    f.controls.sortBy.value = "default";

    // 3C. 3 枚选型快筛过滤 + 动态计数 + activeAdvancedFilterCount + resetAllFilters 清零
    assert.equal(f.controls.recommendedCount.value, 13, "样本中 flagship+recommended 应为 13 款");
    assert.equal(f.controls.verifiedSpeedCount.value, 11, "样本中真机实测应为 11 款");
    assert.equal(f.controls.commercialFriendlyCount.value, 13, "样本中商用友好应为 13 款");

    f.controls.onlyRecommended.value = true;
    assert.equal(f.controls.activeAdvancedFilterCount.value, 1);
    assert.ok(f.filteredRecipes.value.every((r) => r.guide?.tier === "flagship" || r.guide?.tier === "recommended"));

    f.controls.onlyVerifiedSpeed.value = true;
    assert.equal(f.controls.activeAdvancedFilterCount.value, 2);
    assert.ok(f.filteredRecipes.value.every((r) => r.guide?.speed_verified === true));

    f.controls.onlyCommercialFriendly.value = true;
    assert.equal(f.controls.activeAdvancedFilterCount.value, 3);
    assert.ok(f.filteredRecipes.value.every((r) => r.guide?.commercial_use === "friendly"));
    assert.ok(!f.filteredRecipes.value.some((r) => r.id === "model-krea2-turbo"), "非商用模型必须被「仅看商用友好」过滤");
    assert.ok(!f.filteredRecipes.value.some((r) => r.id === "model-ltx-video-13b-distilled"), "有条件商用模型不得命中「仅看商用友好」");

    f.resetAllFilters();
    assert.equal(f.controls.onlyRecommended.value, false);
    assert.equal(f.controls.onlyVerifiedSpeed.value, false);
    assert.equal(f.controls.onlyCommercialFriendly.value, false);
    assert.equal(f.controls.activeAdvancedFilterCount.value, 0);

    // 3D. 全文检索索引命中 guide 全字段与中文同义词
    for (const [kw, expectId] of [
      ["中文海报", "model-ming-image-02-design"],
      ["摄影", "model-krea2-turbo"],
      ["克隆", "model-voxcpm2-l4"],
      ["11秒", "model-ltx-video-13b-distilled"],
      ["商用", "model-gemma4-26b-a4b-gguf"],
      ["真机实测", "model-faster-whisper-large-v3-turbo"]
    ]) {
      f.handlePickCapability(kw);
      const hitIds = f.filteredRecipes.value.map((r) => r.id);
      assert.ok(hitIds.includes(expectId), `搜索「${kw}」必须命中 ${expectId}，实际：${hitIds.join(",")}`);
    }
    // 验证精确搜索 Kokoro-82M 不受其他模型导购文案污染
    f.handlePickCapability("Kokoro-82M");
    assert.deepEqual(Array.from(f.filteredRecipes.value.map((r) => r.id)), ["model-kokoro-82m"]);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 4. RecipeFilterBar.vue：移动端收起无空行结构红线、搜索前缀与 3 枚选型快筛
// =========================================================================

test("S91-04：RecipeFilterBar 选型快筛严格置于 #recipe-advanced 内部、搜索框以「搜模型名」开头并支持 6 种排序", async () => {
  const src = readSrc("features/recipes/RecipeFilterBar.vue");
  const { descriptor } = parseSfc(src, { filename: "RecipeFilterBar.vue" });
  const tpl = descriptor.template?.content || "";

  assert.match(tpl, /placeholder="搜模型名/, "搜索框 placeholder 必须以「搜模型名」开头（兼容 E2E 正则）");
  assert.match(tpl, /aria-label="搜索模型配方"/);
  for (const val of ["default", "vram_asc", "vram_desc", "params_desc", "name_asc", "newest"]) {
    assert.match(tpl, new RegExp(`<option value="${val}"`), `排序下拉必须包含选项 ${val}`);
  }

  // 移动端红线：3 枚选型快筛必须位于 #recipe-advanced 容器内部
  const advMatch = tpl.match(/<div id="recipe-advanced"[^>]*>([\s\S]*?)<\/div>\s*<\/div>/);
  assert.ok(advMatch, "未找到 #recipe-advanced 容器");
  const advInner = advMatch[1];
  for (const testId of ["filter-only-recommended", "filter-only-verified", "filter-only-commercial"]) {
    assert.ok(advInner.includes(testId), `${testId} 必须位于 #recipe-advanced 内部以确保移动端收起无空行`);
  }

  // 真实 SSR 渲染校验动态计数与无障碍组标签
  const controls = {
    activeCategory: vue.ref("all"),
    gpuTierFilter: vue.ref("all"),
    sceneFilter: vue.ref("all"),
    onlyStarred: vue.ref(false),
    onlyCustom: vue.ref(false),
    onlyRecommended: vue.ref(true),
    onlyVerifiedSpeed: vue.ref(false),
    onlyCommercialFriendly: vue.ref(false),
    mobileFiltersOpen: vue.ref(false),
    activeAdvancedFilterCount: vue.computed(() => 1),
    visibleCategoryTabs: vue.computed(() => [{ key: "all", label: "全部最新" }]),
    categoryCounts: vue.computed(() => ({ all: 16 })),
    gpuTierCounts: vue.computed(() => ({ all: 16, t4: 4, l4: 10, a100: 12, g4: 14 })),
    customRecipesCount: vue.computed(() => 1),
    recommendedCount: vue.computed(() => 13),
    verifiedSpeedCount: vue.computed(() => 9),
    commercialFriendlyCount: vue.computed(() => 13),
    starredIds: vue.ref([]),
    searchInputRef: vue.ref(null),
    searchQuery: vue.ref(""),
    sortBy: vue.ref("default"),
    handleSearchEscape() {},
    toggleSceneFilter() {}
  };
  const props = vue.reactive({ controls, initialLoading: false, compareCount: 0 });
  const scope = vue.effectScope();
  try {
    const setup = scope.run(() => loadSfcSetup(
      "features/recipes/RecipeFilterBar.vue",
      [
        "activeCategory", "gpuTierFilter", "sceneFilter", "onlyStarred", "onlyCustom",
        "onlyRecommended", "onlyVerifiedSpeed", "onlyCommercialFriendly", "mobileFiltersOpen",
        "activeAdvancedFilterCount", "visibleCategoryTabs", "categoryCounts", "gpuTierCounts",
        "customRecipesCount", "recommendedCount", "verifiedSpeedCount", "commercialFriendlyCount",
        "starredIds", "searchInputRef", "searchQuery", "sortBy", "handleSearchEscape",
        "toggleSceneFilter", "NOVICE_SCENE_CHIPS"
      ],
      { vue, "./vramEstimate": vramEstimate },
      { defineProps: () => props, defineEmits: () => () => {} }
    ));
    const html = await renderSfcWithSetup(
      "features/recipes/RecipeFilterBar.vue",
      { ...setup, ...props, RECIPE_GPU_TIER_OPTIONS: vramEstimate.RECIPE_GPU_TIER_OPTIONS, emit: () => {} },
      props,
      {
        RecipeCategoryIcon: passthroughComponent("RecipeCategoryIcon"),
        Brain: iconStub, CheckCircle2: iconStub, ChevronDown: iconStub, ChevronUp: iconStub,
        Code2: iconStub, Cpu: iconStub, Feather: iconStub, Images: iconStub, Layers: iconStub,
        Mic: iconStub, Search: iconStub, ShieldCheck: iconStub, SlidersHorizontal: iconStub,
        Sparkles: iconStub, Star: iconStub, X: iconStub
      }
    );
    assert.match(html, /aria-label="选型快筛"/);
    assert.match(html, /data-testid="filter-only-recommended"[^>]*aria-pressed="true"/);
    assert.match(html, /仅看首推\/强推/);
    assert.match(html, /仅看真机实测/);
    assert.match(html, /仅看商用友好/);
    assert.match(html, /最新收录优先/);
  } finally {
    scope.stop();
  }
});

// =========================================================================
// 5. RecipeCard.vue + recipeCard.css：7 层导购渲染、无 guide 优雅降级与保留守卫
// =========================================================================

test("S91-05：RecipeCard 渲染 7 层导购信息、首推高光/定位高亮、三态商用徽标，并在无 guide 时 100% 优雅降级", async () => {
  const StatusBadgeStub = vue.defineComponent({
    name: "StatusBadge",
    props: ["label", "tone", "dot", "size"],
    render() { return vue.h("span", { class: "badge-stub" }, this.label); }
  });

  async function renderCard(recipe, extra = {}) {
    const props = vue.reactive({
      recipe,
      categoryLabel: "图像生成",
      fitLevel: "safe",
      fitTone: "success",
      fitLabel: "空卡余量充足",
      referenceVramGb: 24,
      runningCount: 0,
      starred: false,
      compared: false,
      compareFull: false,
      cloning: false,
      highlighted: false,
      ...extra
    });
    const scope = vue.effectScope();
    try {
      const setup = scope.run(() => loadSfcSetup(
        "features/recipes/RecipeCard.vue",
        [
          "titleParts", "capabilityBadges", "isAsrRecipe", "isFlagship", "isStrata",
          "ramBounds", "showRamTriple", "compactQuantTag", "l4Meta",
          "guideTierMeta", "guideTier", "guideBadge", "commercialMeta", "guideSpeedMeta",
          "guideWhyChoose", "guideAvoidWhen", "hasGuideSummary", "displaySceneChips",
          "isL4LargeGpuOnly", "displayCategoryLabel", "vramPercent", "vramBarClass"
        ],
        {
          vue,
          "@/shared/utils/safeUrl": { safeHref: (u) => u || "" },
          "./vramEstimate": vramEstimate,
          "./recipeGuide": recipeGuide
        },
        { defineProps: () => props, defineEmits: () => () => {} }
      ));
      return await renderSfcWithSetup(
        "features/recipes/RecipeCard.vue",
        { ...setup, ...props, defaultVramGb: vramEstimate.defaultVramGb, safeHref: (u) => u || "", emit: () => {} },
        props,
        {
          ModelMark: passthroughComponent("ModelMark"),
          StatusBadge: StatusBadgeStub,
          ArrowRight: iconStub, Check: iconStub, Copy: iconStub, Cpu: iconStub, Download: iconStub,
          Edit3: iconStub, ExternalLink: iconStub, Rocket: iconStub, Scale: iconStub,
          SlidersHorizontal: iconStub, Sparkles: iconStub, Star: iconStub, Trash2: iconStub
        }
      );
    } finally {
      scope.stop();
    }
  }

  const samples = makeSampleRecipes();
  const ming = samples.find((r) => r.id === "model-ming-image-02-design");
  const krea = samples.find((r) => r.id === "model-krea2-turbo");
  const customNoGuide = samples.find((r) => r.id === "custom-no-guide-recipe");

  // 5A. 带 guide 首推王者 + 定位高亮
  const mingHtml = await renderCard(ming, { highlighted: true });
  assert.match(mingHtml, /data-recipe-id="model-ming-image-02-design"/);
  assert.match(mingHtml, /is-tier-flagship/);
  assert.match(mingHtml, /is-highlighted/);
  assert.match(mingHtml, /data-testid="guide-tier-badge"[^>]*flagship/);
  assert.match(mingHtml, /首推王者/);
  assert.match(mingHtml, /data-testid="guide-badge"[^>]*>MIT平面设计王</);
  assert.match(mingHtml, /data-testid="guide-commercial-badge"[^>]*is-commercial-friendly[^>]*>可商用</);
  assert.match(mingHtml, /data-testid="guide-why-choose"/);
  assert.match(mingHtml, /data-testid="guide-avoid-when"/);
  assert.match(mingHtml, /l4-source-pill is-measured[^>]*>真机实测</);
  assert.match(mingHtml, /显存账：DiT INT8 5\.75G/);
  assert.match(mingHtml, /中文海报/);
  assert.match(mingHtml, /一键部署/);

  // 5B. 非商用模型：商用徽标标「仅非商用」且不再重复堆叠外露的 l4Meta.licenseWarning 红色徽章
  const kreaHtml = await renderCard(krea);
  assert.match(kreaHtml, /data-testid="guide-commercial-badge"[^>]*is-commercial-non-commercial[^>]*>仅非商用</);
  assert.match(kreaHtml, /title="[^"]*仅限非商用/);
  assert.doesNotMatch(kreaHtml, />仅限非商用（krea-2-community-license）</, "有商用徽标时应将详细许可警示收纳至 title 防重复堆叠");

  // 5C. 无 guide 自定义配方：100% 优雅降级旧展示
  const noGuideHtml = await renderCard(customNoGuide, { categoryLabel: "自定义配方" });
  assert.doesNotMatch(noGuideHtml, /data-testid="guide-tier-badge"/);
  assert.doesNotMatch(noGuideHtml, /data-testid="guide-badge"/);
  assert.doesNotMatch(noGuideHtml, /data-testid="guide-commercial-badge"/);
  assert.doesNotMatch(noGuideHtml, /data-testid="guide-why-choose"/);
  assert.doesNotMatch(noGuideHtml, /data-testid="guide-avoid-when"/);
  assert.match(noGuideHtml, /class="model-description line-clamp-2"/, "无 guide 时必须原样回退显示旧 description");
  assert.match(noGuideHtml, /自定义许可请自核/, "无 guide 时必须保留旧 licenseWarning 展示");
  assert.match(noGuideHtml, /显存账：权重 10\.2G/);
});

// =========================================================================
// 6. ModelCompareDrawer.vue：4 组选型对照行渲染与无 guide 优雅降级
// =========================================================================

test("S91-06：ModelCompareDrawer 新增 4 组选型对照行且在无 guide 时优雅降级", async () => {
  const StatusBadgeStub = vue.defineComponent({
    name: "StatusBadge",
    props: ["label", "tone", "dot", "size"],
    render() { return vue.h("span", { class: "badge-stub" }, this.label); }
  });

  async function renderCompare(models) {
    const props = vue.reactive({ open: true, models, maxActiveVramGb: 24, maxActiveRamGb: 50 });
    const scope = vue.effectScope();
    try {
      const setup = scope.run(() => loadSfcSetup(
        "features/recipes/ModelCompareDrawer.vue",
        [
          "MAX_COLAB_DISK_GB", "hasAnyRamRequirement", "isRamExceededForCompare",
          "resolveModalityMeta", "evaluateFit", "compareTierBadgeClass", "compareCommercialBadgeClass",
          "minVramId", "maxParamId", "gridColsClass"
        ],
        { vue, "./vramEstimate": vramEstimate, "./recipeGuide": recipeGuide },
        { withDefaults: (d) => d, defineProps: () => props, defineEmits: () => () => {} }
      ));
      return await renderSfcWithSetup(
        "features/recipes/ModelCompareDrawer.vue",
        { ...setup, ...props, ...vramEstimate, ...recipeGuide, emit: () => {} },
        props,
        {
          ModalDialog: passthroughComponent("ModalDialog"),
          StatusBadge: StatusBadgeStub,
          ArrowRight: iconStub, Cpu: iconStub, Flame: iconStub, HardDrive: iconStub,
          Layers: iconStub, Rocket: iconStub, Scale: iconStub, Trash2: iconStub, X: iconStub
        }
      );
    } finally {
      scope.stop();
    }
  }

  const samples = makeSampleRecipes();
  const ming = samples.find((r) => r.id === "model-ming-image-02-design");
  const customNoGuide = samples.find((r) => r.id === "custom-no-guide-recipe");

  const withGuideHtml = await renderCompare([ming]);
  assert.match(withGuideHtml, /data-testid="compare-guide-tier"/);
  assert.match(withGuideHtml, /首推王者/);
  assert.match(withGuideHtml, /MIT平面设计王/);
  assert.match(withGuideHtml, /data-testid="compare-guide-commercial"/);
  assert.match(withGuideHtml, /可商用/);
  assert.match(withGuideHtml, /data-testid="compare-guide-speed"/);
  assert.match(withGuideHtml, /真机实测/);
  assert.match(withGuideHtml, /显存账：DiT INT8 5\.75G/);
  assert.match(withGuideHtml, /data-testid="compare-guide-advice"/);
  assert.match(withGuideHtml, /为什么选它/);
  assert.match(withGuideHtml, /避坑 \/ 替代：/);

  const withoutGuideHtml = await renderCompare([customNoGuide]);
  assert.doesNotMatch(withoutGuideHtml, /data-testid="compare-guide-tier"/);
  assert.doesNotMatch(withoutGuideHtml, /data-testid="compare-guide-commercial"/);
  assert.doesNotMatch(withoutGuideHtml, /data-testid="compare-guide-advice"/);
  assert.match(withoutGuideHtml, /不含后端 guide 字段/, "无 guide 对比模型应优雅回退显示原简介");
});

// =========================================================================
// 7. RecipesPage.vue：决策台挂载、定位高亮与既有关键契约守卫
// =========================================================================

test("S91-07：RecipesPage 接入决策台、实现定位高亮防漏清理并完整保留全部既有守卫标识", () => {
  const pageSrc = readSrc("features/recipes/RecipesPage.vue");
  assert.match(pageSrc, /<RecipeRecommendationDeck\b/, "广场主页面必须挂载智能选型决策台");
  assert.match(pageSrc, /@locate="locateRecipeCard"/);
  assert.match(pageSrc, /@apply-gpu-tier="applyDeckGpuTier"/);
  assert.match(pageSrc, /:highlighted="highlightedRecipeId === rec\.id"/);
  assert.match(pageSrc, /scrollIntoView\(\{\s*behavior:\s*"smooth",\s*block:\s*"center"\s*\}\)/);
  assert.match(pageSrc, /1800/, "定位高亮须保持 1.8 秒后自动复位");
  // 契约五保留防线
  assert.match(pageSrc, /144\s*款/);
  assert.match(pageSrc, /function openDeployWizard/);
  assert.match(pageSrc, /@refresh-nodes=/);
  assert.match(pageSrc, /nodes-updated-at="nodesQuery\.dataUpdatedAt/);
  assert.match(pageSrc, /delete query\.deployRecipe/);
  assert.match(pageSrc, /apiKey:\s*first\.gateway_access\?\.api_key/);
});

// =========================================================================
// 8. RecipeRecommendationDeck.vue：浅色高对比按钮语义守卫、商用标右上角防折行与宽屏五卡网格
// =========================================================================

function parseRgbTriplet(cssBlock, varName) {
  const m = cssBlock.match(new RegExp(`${varName}\\s*:\\s*(\\d+)\\s+(\\d+)\\s+(\\d+)`));
  assert.ok(m, `未在主题样式块中找到权威变量 ${varName}`);
  return [Number(m[1]), Number(m[2]), Number(m[3])];
}

function wcagContrastRatio(rgbA, rgbB) {
  const relLum = ([r, g, b]) => {
    const lin = [r, g, b].map((v) => {
      const s = v / 255;
      return s <= 0.03928 ? s / 12.92 : Math.pow((s + 0.055) / 1.055, 2.4);
    });
    return 0.2126 * lin[0] + 0.7152 * lin[1] + 0.0722 * lin[2];
  };
  const l1 = relLum(rgbA);
  const l2 = relLum(rgbB);
  return (Math.max(l1, l2) + 0.05) / (Math.min(l1, l2) + 0.05);
}

test("S91-08：决策台浅色高对比按钮语义变量（>=7:1）、零过渡残影、商用标定构防折行与宽屏五卡网格守卫", async () => {
  const indexCss = readSrc("index.css");
  const rootMatch = indexCss.match(/:root\s*\{([\s\S]*?)\}/);
  const darkMatch = indexCss.match(/html\.dark\s*\{([\s\S]*?)\}/);
  assert.ok(rootMatch && darkMatch, "web/src/index.css 必须同时定义 :root 与 html.dark 权威主题变量块");

  const lightElevated = parseRgbTriplet(rootMatch[1], "--nexus-elevated-rgb");
  const lightSurface = parseRgbTriplet(rootMatch[1], "--nexus-surface-rgb");
  const lightText = parseRgbTriplet(rootMatch[1], "--nexus-text-rgb");
  const lightAccent = parseRgbTriplet(rootMatch[1], "--nexus-accent-rgb");
  const darkElevated = parseRgbTriplet(darkMatch[1], "--nexus-elevated-rgb");
  const darkSurface = parseRgbTriplet(darkMatch[1], "--nexus-surface-rgb");
  const darkSecondary = parseRgbTriplet(darkMatch[1], "--nexus-secondary-rgb");
  const darkAccent = parseRgbTriplet(darkMatch[1], "--nexus-accent-rgb");

  // 校验权威主题色板在浅色与深色模式下均满足高对比度（未选中档位与辅助按钮严格 >= 7:1，选中主题色 >= 6.5:1）
  assert.ok(wcagContrastRatio(lightText, lightElevated) >= 7, "浅色未选中档位文字（--nexus-text / --nexus-elevated）对比度必须 >= 7:1");
  assert.ok(wcagContrastRatio(lightText, lightSurface) >= 7, "浅色辅助按钮文字（--nexus-text / --nexus-surface）对比度必须 >= 7:1");
  assert.ok(wcagContrastRatio(lightAccent, lightSurface) >= 6.5, "浅色选中档位文字（--nexus-accent / --nexus-surface）对比度必须 >= 6.5:1");
  assert.ok(wcagContrastRatio(darkSecondary, darkElevated) >= 7, "深色未选中档位文字对比度必须 >= 7:1");
  assert.ok(wcagContrastRatio(darkAccent, darkSurface) >= 7, "深色选中档位文字对比度必须 >= 7:1");

  const deckSrc = readSrc("features/recipes/RecipeRecommendationDeck.vue");
  const { descriptor } = parseSfc(deckSrc, { filename: "RecipeRecommendationDeck.vue" });
  const tpl = descriptor.template?.content || "";
  const css = descriptor.styles.map((s) => s.content).join("\n");

  // 1. 浅色未选中档位按钮与辅助按钮必须绑定高对比权威语义变量且不带滞后变色过渡
  const tierPillRule = css.match(/\.deck-tier-pill\s*\{([^}]*)\}/);
  assert.ok(tierPillRule, "缺少 .deck-tier-pill 样式规则");
  assert.match(tierPillRule[1], /color:\s*var\(--nexus-text\)/, "浅色模式下未选中档位按钮必须采用高对比 var(--nexus-text)");
  assert.doesNotMatch(tierPillRule[1], /transition\s*:[^;]*(?:color|background-color)/, "档位按钮不得保留引发亮暗切换残影的 color/background-color 过渡");

  const auxBtnRule = css.match(/\.deck-sync-btn,\s*\.deck-toggle-btn\s*\{([^}]*)\}/);
  assert.ok(auxBtnRule, "缺少 .deck-sync-btn / .deck-toggle-btn 样式规则");
  assert.match(auxBtnRule[1], /background(?:-color)?:\s*var\(--nexus-surface\)/, "辅助按钮背景必须使用权威 var(--nexus-surface)");
  assert.match(auxBtnRule[1], /color:\s*var\(--nexus-text\)/, "浅色辅助按钮文字必须使用高对比 var(--nexus-text)");
  assert.doesNotMatch(auxBtnRule[1], /transition\s*:[^;]*(?:color|background-color)/, "辅助按钮不得保留引发亮暗切换深底残影的过渡");

  const locateBtnRule = css.match(/(?:^|\n)\.deck-btn-locate\s*\{([^}]*)\}/);
  assert.ok(locateBtnRule, "缺少独立的 .deck-btn-locate 明暗同步高对比规则");
  assert.match(locateBtnRule[1], /background(?:-color)?:\s*var\(--nexus-surface\)/, "定位卡片按钮必须显式绑定 var(--nexus-surface)");
  assert.match(locateBtnRule[1], /color:\s*var\(--nexus-text\)/, "定位卡片按钮浅色文字必须显式绑定 var(--nexus-text)");
  assert.match(locateBtnRule[1], /transition\s*:/, "定位卡片按钮必须显式覆盖基类 transition 以消除切浅色瞬间深底残影");
  assert.doesNotMatch(locateBtnRule[1], /transition\s*:[^;]*(?:color|background-color)/, "定位卡片按钮过渡不得包含 color 或 background-color");

  assert.match(css, /html\.dark\s+\.deck-tier-pill\b/, "深色模式须显式配套 .deck-tier-pill 语义文字");
  assert.match(css, /html\.dark\s+\.deck-btn-locate\b/, "深色模式须显式配套 .deck-btn-locate 语义配色");

  // 2. 卡片头部采用两行定构，商用标锁定首行右侧绝不折行
  assert.match(tpl, /class="deck-card-head-primary"/, "卡片头部须拆出首行容器 .deck-card-head-primary");
  assert.match(tpl, /class="deck-card-head-meta"/, "卡片头部须拆出次行容器 .deck-card-head-meta");
  const comChipRule = css.match(/\.deck-commercial-dot-chip\s*\{([^}]*)\}/);
  assert.ok(comChipRule, "缺少 .deck-commercial-dot-chip 样式规则");
  assert.match(comChipRule[1], /flex-shrink:\s*0/, "商用标必须设置 flex-shrink: 0 防止被挤压折行");
  assert.match(comChipRule[1], /white-space:\s*nowrap/, "商用标必须设置 white-space: nowrap 防止换行");

  // 3. 宽屏动态列数按 data-count 匹配（5卡5列/4卡4列/3卡3列）+ 平板2列 + 手机单列
  assert.match(tpl, /:data-count="deckItems\.length"/, ".deck-grid 必须输出 :data-count 动态卡数属性");
  assert.match(css, /\.deck-grid\[data-count="5"\]\s*\{[^}]*repeat\(5,\s*minmax\(0,\s*1fr\)\)/, "宽屏 5 张卡须采用 5 列等宽排布避免孤儿卡");
  assert.match(css, /\.deck-grid\[data-count="4"\]\s*\{[^}]*repeat\(4,\s*minmax\(0,\s*1fr\)\)/, "宽屏 4 张卡须采用 4 列等宽排布");
  assert.match(css, /\.deck-grid\[data-count="3"\]\s*\{[^}]*repeat\(3,\s*minmax\(0,\s*1fr\)\)/, "宽屏 3 张卡须采用 3 列等宽排布");
  assert.match(css, /repeat\(2,\s*minmax\(0,\s*1fr\)\)/, "平板容器宽度须采用 2 列排布");
  assert.match(css, /\.deck-grid\s*\{[^}]*grid-template-columns:\s*minmax\(0,\s*1fr\)/, "移动端默认须为单列零横向溢出排布");

  // 4. 真实渲染 5 卡视图验证 data-count="5" 与固定两行头部 DOM 输出
  const props = vue.reactive({
    recipes: makeSampleRecipes(),
    activeCategory: "all",
    onlineGpuType: "",
    onlineNodeLabel: "",
    activeListGpuTier: "all",
    isSearching: false,
    onlyStarred: false,
    onlyCustom: false
  });
  const scope = vue.effectScope();
  try {
    const setup = scope.run(() => loadSfcSetup(
      "features/recipes/RecipeRecommendationDeck.vue",
      [
        "userCollapsed", "selectedGpuTier", "matchedOnlineGpu", "isExpanded",
        "isAutoCompacted", "autoCompactReason", "deckItems", "currentTierOption",
        "canSyncListFilter", "isListSyncedWithDeck", "categorySummaryLabel",
        "isVideoOnT4Empty", "toggleCollapsed", "selectPerspectiveTier"
      ],
      {
        vue,
        "@/shared/utils/safeStorage": { safeLocal: { getItem: () => null, setItem: () => true } },
        "./vramEstimate": vramEstimate,
        "./recipeGuide": recipeGuide
      },
      {
        withDefaults: (d) => d,
        defineProps: () => props,
        defineEmits: () => () => {}
      }
    ));
    const html = await renderSfcWithSetup(
      "features/recipes/RecipeRecommendationDeck.vue",
      {
        ...setup,
        ...props,
        DECK_GPU_PERSPECTIVE_OPTIONS: recipeGuide.DECK_GPU_PERSPECTIVE_OPTIONS,
        defaultVramGb: vramEstimate.defaultVramGb,
        splitRecipeTitle: vramEstimate.splitRecipeTitle,
        emit: () => {}
      },
      props,
      {
        ChevronDown: iconStub, ChevronUp: iconStub, Compass: iconStub, Cpu: iconStub,
        Crosshair: iconStub, Filter: iconStub, Info: iconStub, Rocket: iconStub, Sparkles: iconStub
      }
    );
    assert.match(html, /class="deck-grid" data-count="5"/, "5 大赛道展开态必须渲染 data-count=\"5\"");
    assert.equal((html.match(/class="deck-card-head-primary"/g) || []).length, 5, "5 张卡须全部具备首行定构容器");
    assert.equal((html.match(/class="deck-card-head-meta"/g) || []).length, 5, "5 张卡须全部具备次行元信息容器");
  } finally {
    scope.stop();
  }
});
