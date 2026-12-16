import type { Component } from "vue";
import {
  Activity, Blocks, Cpu, Globe, GraduationCap, Layers, ReceiptText,
  Settings, Sparkles, Terminal, Users, Zap
} from "lucide-vue-next";

export interface NavItem {
  to: string;
  label: string;
  mobileLabel: string;
  icon: Component;
  description: string;
  keywords: string;
  shortcutDigit?: string;
  mobilePrimary?: boolean;
}

interface NavGroup {
  key: string;
  title: string;
  items: NavItem[];
}

export const overviewItem: NavItem = {
  to: "/dashboard", label: "算力总览", mobileLabel: "总览", icon: Activity, shortcutDigit: "1", mobilePrimary: true,
  description: "查看总余额、消耗速率、近 30 天走势和在线显卡", keywords: "dashboard 总览 首页"
};

export const navGroups: NavGroup[] = [
  {
    key: "compute",
    title: "算力资源",
    items: [
      {
        to: "/accounts", label: "账号", mobileLabel: "账号", icon: Users, shortcutDigit: "2", mobilePrimary: true,
        description: "接入 Colab 账号、同步余额和管理计算单元批次", keywords: "accounts 账号 授权 余额 批次"
      },
      {
        to: "/gpu-pool", label: "显卡池", mobileLabel: "显卡池", icon: Cpu, shortcutDigit: "-", mobilePrimary: true,
        description: "查看云端显卡、纳管自有主机和管理节点保活", keywords: "gpu 显卡池 算力池 节点 主机"
      },
      {
        to: "/racer", label: "多区域抢卡", mobileLabel: "抢卡", icon: Zap, shortcutDigit: "3", mobilePrimary: true,
        description: "按账号和地区申请显卡，查看任务进度和日志", keywords: "racer 抢卡 竞速 显卡"
      },
      {
        to: "/proxies", label: "代理节点池", mobileLabel: "代理", icon: Globe, shortcutDigit: "4",
        description: "管理代理订阅、检测节点连通性和启停地区", keywords: "proxy 代理 订阅 节点 测活"
      }
    ]
  },
  {
    key: "models",
    title: "模型服务",
    items: [
      {
        to: "/recipes", label: "模型配方", mobileLabel: "模型", icon: Blocks, shortcutDigit: "5", mobilePrimary: true,
        description: "按显存和模型类型选配方，将模型部署到显卡", keywords: "recipes 模型配方广场 模型 广场 配方 部署"
      },
      {
        to: "/deployments", label: "在线模型", mobileLabel: "在线", icon: Layers, shortcutDigit: "6",
        description: "查看运行中的模型、显卡占用和推理配置", keywords: "deployments 我的在线模型 在线模型 调优 密钥"
      },
      {
        to: "/training", label: "模型训练", mobileLabel: "训练", icon: GraduationCap, shortcutDigit: "=",
        description: "训练专属音色、查看训练进度和保存结果", keywords: "training 模型训练 训练 音色 语音 微调"
      },
      {
        to: "/playground", label: "网关试验场", mobileLabel: "网关", icon: Sparkles, shortcutDigit: "7",
        description: "测试对话、图像、视频、语音和向量接口", keywords: "playground 统一网关 统一网关试验场 试验场 对话 生图 视频 音频"
      }
    ]
  },
  {
    key: "ops",
    title: "运维管理",
    items: [
      {
        to: "/workbench", label: "远端工作台", mobileLabel: "工作台", icon: Terminal, shortcutDigit: "8",
        description: "管理远端文件、运行脚本和打开交互终端", keywords: "workbench 工作台 终端 文件 书签"
      },
      {
        to: "/ledger", label: "算力账本", mobileLabel: "账单", icon: ReceiptText, shortcutDigit: "9",
        description: "核对算力消耗、导出账单和查阅审计记录", keywords: "ledger 算力账本审计 账本 账单 审计 导出"
      },
      {
        to: "/settings", label: "系统设置", mobileLabel: "设置", icon: Settings, shortcutDigit: "0",
        description: "管理会话、告警、反向代理和备份设置", keywords: "settings 设置 口令 反代 备份 告警"
      }
    ]
  }
];

const SHORTCUT_DIGIT_TO_CODE: Record<string, string> = {
  "0": "Digit0",
  "1": "Digit1",
  "2": "Digit2",
  "3": "Digit3",
  "4": "Digit4",
  "5": "Digit5",
  "6": "Digit6",
  "7": "Digit7",
  "8": "Digit8",
  "9": "Digit9",
  "-": "Minus",
  "=": "Equal"
};

export const navItems = [overviewItem, ...navGroups.flatMap((group) => group.items)];
export const mobilePrimaryNav = navItems.filter((item) => item.mobilePrimary);
export const shortcutRoutes = new Map<string, string>();
export const shortcutCodeRoutes = new Map<string, string>();
for (const item of navItems) {
  if (item.shortcutDigit) {
    shortcutRoutes.set(item.shortcutDigit, item.to);
    const code = SHORTCUT_DIGIT_TO_CODE[item.shortcutDigit];
    if (code) shortcutCodeRoutes.set(code, item.to);
  }
}

/**
 * 优先按物理键位（ev.code）映射切页快捷键，兼容 macOS Option 组合键产出特殊字符的场景。
 */
export function resolveShortcutRoute(ev: Pick<KeyboardEvent, "code" | "key">): string | undefined {
  if (ev.code) {
    const byCode = shortcutCodeRoutes.get(ev.code);
    if (byCode) return byCode;
  }
  return shortcutRoutes.get(ev.key);
}
