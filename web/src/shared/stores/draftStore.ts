// 跨页跳转预填草稿仓（用于抢卡目标显卡、部署锁定节点、试验场直达模型与工作台精准锁卡）
import { defineStore } from "pinia";
import { computed, ref } from "vue";

// 草稿默认有效期（10 分钟），防止跨时区或久置残留误触发旧上下文
const DRAFT_TTL_MS = 10 * 60 * 1000;

export type PlaygroundModality =
  | "chat"
  | "image"
  | "video"
  | "audio"
  | "transcription"
  | "embedding";

export interface RacerTargetDraft {
  /** 目标优先显卡档位列表（如 ["G4-Blackwell-96GB", "A100-40GB"]） */
  gpuTiers: string[];
  /** 最低显存防降级门槛（GB） */
  minVramGb?: number;
  /** 预选参与竞速的账号编号列表 */
  accountIds?: string[];
  /** 预选多区域国家代码列表（如 ["US", "JP"]） */
  regionCodes?: string[];
  /** 结构化来源账号编号（用于抢卡页按实时隐私状态渲染，绝不冻结未掩码文本） */
  sourceAccountId?: string;
  /** 结构化来源账号原始别名（仅驻留内存，渲染层随隐私开关实时脱敏） */
  sourceAccountAlias?: string;
  /** 结构化来源显卡档位标签 */
  sourceGpuTier?: string;
  /** 跳转来源说明，便于目标页展示友好引导提示 */
  sourceLabel?: string;
  /** 创建时间戳（毫秒） */
  createdAt: number;
}

export interface DeployNodeDraft {
  /** 预锁定的在线显卡节点编号 */
  nodeId: string;
  nodeMode?: string;
  /** 显卡节点展示名称 */
  nodeName?: string;
  /** 显卡型号名称 */
  gpuType?: string;
  /** 显卡总显存（GB） */
  vramTotalGb?: number;
  /** 可选同步定位的模型配方编号 */
  recipeId?: string;
  /** 可选预设筛选分类 */
  category?: string;
  /** 跳转来源说明 */
  sourceLabel?: string;
  /** 创建时间戳（毫秒） */
  createdAt: number;
}

export interface PlaygroundLaunchDraft {
  /** 目标在线模型标识 */
  model: string;
  /** 试验场模态分类（对话/生图/生视频/生音频/向量） */
  modality?: PlaygroundModality;
  /** 关联的在线部署记录编号 */
  deploymentId?: string;
  /** 承载该模型的显卡节点编号 */
  nodeId?: string;
  /** 可选一次性会话级明文密钥（仅驻留内存，绝不落本地存储，消费后立即清空） */
  apiKey?: string;
  /** 训练完成后试用的音色编号 */
  voiceId?: string;
  /** 可选预填体验提示词 */
  prompt?: string;
  /** 跳转来源说明 */
  sourceLabel?: string;
  /** 创建时间戳（毫秒） */
  createdAt: number;
}

// 兼容别名，便于各页面按简短名引用
export type PlaygroundDraft = PlaygroundLaunchDraft;

export interface WorkbenchNodeDraft {
  /** 目标显卡节点编号 */
  nodeId: string;
  /** 创建时间戳（毫秒） */
  createdAt: number;
}

function isExpired(createdAt: number): boolean {
  return Date.now() - createdAt > DRAFT_TTL_MS;
}

export interface PlaygroundPinnedDeployment {
  /** 精确锁定的在线部署编号（非敏感身份，可安全跨刷新恢复） */
  deploymentId: string;
  /** 对应的模型标识 */
  model: string;
  /** 对应的试验场模态页签 */
  tab: string;
}

const PINNED_PLAYGROUND_DEP_KEY = "nexus_v2_playground_pinned_deployment";

function readStoragePinnedDeployment(): PlaygroundPinnedDeployment | null {
  try {
    if (typeof globalThis === "undefined" || !("sessionStorage" in globalThis) || !globalThis.sessionStorage) {
      return null;
    }
    const raw = globalThis.sessionStorage.getItem(PINNED_PLAYGROUND_DEP_KEY);
    if (!raw) return null;
    const parsed = JSON.parse(raw) as Record<string, unknown> | null;
    if (!parsed || typeof parsed !== "object") return null;
    const deploymentId = typeof parsed.deploymentId === "string" ? parsed.deploymentId.trim() : "";
    const model = typeof parsed.model === "string" ? parsed.model.trim() : "";
    const tab = typeof parsed.tab === "string" ? parsed.tab.trim() : "";
    return deploymentId && model ? { deploymentId, model, tab } : null;
  } catch {
    return null;
  }
}

function writeStoragePinnedDeployment(val: PlaygroundPinnedDeployment | null): void {
  try {
    if (typeof globalThis === "undefined" || !("sessionStorage" in globalThis) || !globalThis.sessionStorage) {
      return;
    }
    if (!val || !val.deploymentId.trim() || !val.model.trim()) {
      globalThis.sessionStorage.removeItem(PINNED_PLAYGROUND_DEP_KEY);
    } else {
      globalThis.sessionStorage.setItem(PINNED_PLAYGROUND_DEP_KEY, JSON.stringify(val));
    }
  } catch {
    /* 浏览器禁用存储时静默降级为内存态 */
  }
}

export const useDraftStore = defineStore("draft", () => {
  const racerDraft = ref<RacerTargetDraft | null>(null);
  const deployNodeDraft = ref<DeployNodeDraft | null>(null);
  const playgroundDraft = ref<PlaygroundLaunchDraft | null>(null);
  const workbenchNodeDraft = ref<WorkbenchNodeDraft | null>(null);
  const pinnedPlaygroundDeployment = ref<PlaygroundPinnedDeployment | null>(readStoragePinnedDeployment());

  const hasPendingRacerDraft = computed(
    () => racerDraft.value !== null && !isExpired(racerDraft.value.createdAt)
  );
  const hasPendingDeployDraft = computed(
    () => deployNodeDraft.value !== null && !isExpired(deployNodeDraft.value.createdAt)
  );
  const hasPendingPlaygroundDraft = computed(
    () => playgroundDraft.value !== null && !isExpired(playgroundDraft.value.createdAt)
  );
  const hasPendingWorkbenchDraft = computed(
    () => workbenchNodeDraft.value !== null && !isExpired(workbenchNodeDraft.value.createdAt)
  );

  /**
   * 写入跨页抢卡目标草稿
   */
  function setRacerDraft(draft: Omit<RacerTargetDraft, "createdAt">): void {
    racerDraft.value = {
      ...draft,
      gpuTiers: [...draft.gpuTiers],
      accountIds: draft.accountIds ? [...draft.accountIds] : undefined,
      regionCodes: draft.regionCodes ? [...draft.regionCodes] : undefined,
      createdAt: Date.now()
    };
  }

  /**
   * 消费并清空抢卡目标草稿（过期自动丢弃）
   */
  function consumeRacerDraft(): RacerTargetDraft | null {
    const current = racerDraft.value;
    racerDraft.value = null;
    if (!current || isExpired(current.createdAt)) {
      return null;
    }
    return current;
  }

  /**
   * 写入部署锁定显卡节点草稿
   */
  function setDeployNodeDraft(draft: Omit<DeployNodeDraft, "createdAt">): void {
    deployNodeDraft.value = {
      ...draft,
      createdAt: Date.now()
    };
  }

  /**
   * 消费并清空部署锁定节点草稿（过期自动丢弃）
   */
  function consumeDeployNodeDraft(): DeployNodeDraft | null {
    const current = deployNodeDraft.value;
    deployNodeDraft.value = null;
    if (!current || isExpired(current.createdAt)) {
      return null;
    }
    return current;
  }

  /**
   * 写入统一网关试验场直达模型草稿（含一次性内存密钥，绝不持久化）
   */
  function setPlaygroundDraft(draft: Omit<PlaygroundLaunchDraft, "createdAt">): void {
    playgroundDraft.value = {
      ...draft,
      createdAt: Date.now()
    };
  }

  /**
   * 消费并清空试验场直达模型草稿（过期自动丢弃）
   */
  function consumePlaygroundDraft(): PlaygroundLaunchDraft | null {
    const current = playgroundDraft.value;
    playgroundDraft.value = null;
    if (!current || isExpired(current.createdAt)) {
      return null;
    }
    return current;
  }

  /**
   * 写入远端工作台锁定节点草稿（供总览页节点卡直达精准锁卡）
   */
  function setWorkbenchNodeDraft(nodeId: string): void {
    const trimmed = nodeId.trim();
    if (!trimmed) return;
    workbenchNodeDraft.value = {
      nodeId: trimmed,
      createdAt: Date.now()
    };
  }

  /**
   * 消费并清空远端工作台锁定节点草稿（过期自动丢弃）
   */
  function consumeWorkbenchNodeDraft(): string | null {
    const current = workbenchNodeDraft.value;
    workbenchNodeDraft.value = null;
    if (!current || isExpired(current.createdAt)) {
      return null;
    }
    return current.nodeId;
  }

  /**
   * 持久化试验场精确部署实例身份（仅存非敏感 deploymentId/model/tab，绝不存密钥，用于刷新后保持精准实例绑定）
   */
  function setPinnedPlaygroundDeployment(pinned: PlaygroundPinnedDeployment | null): void {
    const clean =
      pinned && pinned.deploymentId.trim() && pinned.model.trim()
        ? {
            deploymentId: pinned.deploymentId.trim(),
            model: pinned.model.trim(),
            tab: (pinned.tab || "").trim()
          }
        : null;
    pinnedPlaygroundDeployment.value = clean;
    writeStoragePinnedDeployment(clean);
  }

  /**
   * 读取当前持久化的精确部署实例身份
   */
  function getPinnedPlaygroundDeployment(): PlaygroundPinnedDeployment | null {
    return pinnedPlaygroundDeployment.value ?? readStoragePinnedDeployment();
  }

  /**
   * 清空全部待消费跨页草稿（切换运行模式或退出登录时调用）
   */
  function clearAllDrafts(): void {
    racerDraft.value = null;
    deployNodeDraft.value = null;
    playgroundDraft.value = null;
    workbenchNodeDraft.value = null;
    setPinnedPlaygroundDeployment(null);
  }

  return {
    racerDraft,
    deployNodeDraft,
    playgroundDraft,
    workbenchNodeDraft,
    pinnedPlaygroundDeployment,
    hasPendingRacerDraft,
    hasPendingDeployDraft,
    hasPendingPlaygroundDraft,
    hasPendingWorkbenchDraft,
    setRacerDraft,
    consumeRacerDraft,
    setDeployNodeDraft,
    consumeDeployNodeDraft,
    setPlaygroundDraft,
    consumePlaygroundDraft,
    setWorkbenchNodeDraft,
    consumeWorkbenchNodeDraft,
    setPinnedPlaygroundDeployment,
    getPinnedPlaygroundDeployment,
    clearAllDrafts
  };
});
