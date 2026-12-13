<script setup lang="ts">
// 跨平台零依赖矢量圆角国旗与特殊区域徽章组件（全覆盖后端 35 国/地区 + 未知地球 + 本机直连，杜绝字母灰框回退）
import { computed, useId } from "vue";

const props = withDefaults(
  defineProps<{
    /** ISO 两位国家/地区代码（如 US / JP / SG / ES / TR / MO / SY / UN / DIRECT） */
    code?: string;
    /** 尺寸规格：xs 用于紧凑标签，sm 用于表格行，md 用于国家墙卡片 */
    size?: "xs" | "sm" | "md";
  }>(),
  {
    code: "",
    size: "sm"
  }
);

const gradientId = useId();
const normCode = computed(() => (props.code || "").trim().toUpperCase());

const boxClass = computed(() => {
  if (props.size === "xs") return "h-3.5 w-5 rounded-[3px]";
  if (props.size === "md") return "h-7 w-10 rounded-md shadow-sm";
  return "h-4 w-6 rounded-[4px]";
});

const KNOWN_SVG_CODES = new Set([
  "US", "JP", "SG", "DE", "GB", "UK", "FR", "NL", "KR", "TW", "HK",
  "CA", "AU", "IN", "BR", "SE", "CH", "IE", "IT", "FI", "NO", "PL",
  "ES", "TR", "VN", "TH", "MY", "PH", "ID", "CN", "RU", "BY", "IR",
  "KP", "CU", "MO", "SY", "UN", "DIRECT"
]);

const hasSvgFlag = computed(() => KNOWN_SVG_CODES.has(normCode.value));

const fallbackGradient = computed(() => {
  const c = normCode.value;
  const palettes = [
    "from-blue-600 to-indigo-600",
    "from-emerald-600 to-teal-600",
    "from-violet-600 to-purple-600",
    "from-amber-600 to-orange-600",
    "from-cyan-600 to-sky-600",
    "from-rose-600 to-pink-600"
  ];
  let sum = 0;
  for (let i = 0; i < c.length; i += 1) sum += c.charCodeAt(i);
  return palettes[sum % palettes.length];
});
</script>

<template>
  <span
    class="relative inline-flex shrink-0 items-center justify-center overflow-hidden border border-black/10 align-middle dark:border-white/15"
    :class="boxClass"
    aria-hidden="true"
  >
    <!-- 美国 US -->
    <svg v-if="normCode === 'US'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#ffffff" />
      <rect y="0" width="28" height="2.2" fill="#dc2626" />
      <rect y="4.4" width="28" height="2.2" fill="#dc2626" />
      <rect y="8.8" width="28" height="2.2" fill="#dc2626" />
      <rect y="13.2" width="28" height="2.2" fill="#dc2626" />
      <rect y="17.6" width="28" height="2.4" fill="#dc2626" />
      <rect width="12.5" height="11" fill="#1d4ed8" />
      <circle cx="3" cy="3" r="0.9" fill="#fff" />
      <circle cx="6.2" cy="3" r="0.9" fill="#fff" />
      <circle cx="9.4" cy="3" r="0.9" fill="#fff" />
      <circle cx="4.6" cy="5.5" r="0.9" fill="#fff" />
      <circle cx="7.8" cy="5.5" r="0.9" fill="#fff" />
      <circle cx="3" cy="8" r="0.9" fill="#fff" />
      <circle cx="6.2" cy="8" r="0.9" fill="#fff" />
      <circle cx="9.4" cy="8" r="0.9" fill="#fff" />
    </svg>

    <!-- 日本 JP -->
    <svg v-else-if="normCode === 'JP'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#ffffff" />
      <circle cx="14" cy="10" r="5.5" fill="#dc2626" />
    </svg>

    <!-- 新加坡 SG -->
    <svg v-else-if="normCode === 'SG'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="10" fill="#ef4444" />
      <rect y="10" width="28" height="10" fill="#ffffff" />
      <circle cx="7.2" cy="5.1" r="3.2" fill="#ffffff" />
      <circle cx="8.5" cy="5.1" r="2.7" fill="#ef4444" />
      <circle cx="10.6" cy="3.7" r="0.7" fill="#ffffff" />
      <circle cx="12.2" cy="5.1" r="0.7" fill="#ffffff" />
      <circle cx="10.6" cy="6.6" r="0.7" fill="#ffffff" />
    </svg>

    <!-- 德国 DE -->
    <svg v-else-if="normCode === 'DE'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="6.67" fill="#18181b" />
      <rect y="6.67" width="28" height="6.67" fill="#dc2626" />
      <rect y="13.34" width="28" height="6.66" fill="#facc15" />
    </svg>

    <!-- 英国 GB / UK -->
    <svg v-else-if="normCode === 'GB' || normCode === 'UK'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#1e3a8a" />
      <path d="M0 0 L28 20 M28 0 L0 20" stroke="#ffffff" stroke-width="3.6" />
      <path d="M0 0 L28 20 M28 0 L0 20" stroke="#dc2626" stroke-width="1.6" />
      <path d="M14 0 V20 M0 10 H28" stroke="#ffffff" stroke-width="5.2" />
      <path d="M14 0 V20 M0 10 H28" stroke="#dc2626" stroke-width="2.8" />
    </svg>

    <!-- 法国 FR -->
    <svg v-else-if="normCode === 'FR'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="9.33" height="20" fill="#1d4ed8" />
      <rect x="9.33" width="9.34" height="20" fill="#ffffff" />
      <rect x="18.67" width="9.33" height="20" fill="#dc2626" />
    </svg>

    <!-- 荷兰 NL -->
    <svg v-else-if="normCode === 'NL'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="6.67" fill="#dc2626" />
      <rect y="6.67" width="28" height="6.67" fill="#ffffff" />
      <rect y="13.34" width="28" height="6.66" fill="#1d4ed8" />
    </svg>

    <!-- 韩国 KR -->
    <svg v-else-if="normCode === 'KR'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#ffffff" />
      <path d="M14 5.5 A4.5 4.5 0 0 1 14 14.5 A2.25 2.25 0 0 1 14 10 A2.25 2.25 0 0 0 14 5.5 Z" fill="#dc2626" />
      <path d="M14 14.5 A4.5 4.5 0 0 1 14 5.5 A2.25 2.25 0 0 1 14 10 A2.25 2.25 0 0 0 14 14.5 Z" fill="#2563eb" />
      <rect x="4" y="4" width="3.5" height="1.1" transform="rotate(-35 5.5 4.5)" fill="#18181b" />
      <rect x="20.5" y="4" width="3.5" height="1.1" transform="rotate(35 22 4.5)" fill="#18181b" />
      <rect x="4" y="14.5" width="3.5" height="1.1" transform="rotate(35 5.5 15)" fill="#18181b" />
      <rect x="20.5" y="14.5" width="3.5" height="1.1" transform="rotate(-35 22 15)" fill="#18181b" />
    </svg>

    <!-- 中国台湾 TW -->
    <svg v-else-if="normCode === 'TW'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#dc2626" />
      <rect width="14" height="10" fill="#1e3a8a" />
      <circle cx="7" cy="5" r="2.7" fill="#ffffff" />
    </svg>

    <!-- 中国香港 HK -->
    <svg v-else-if="normCode === 'HK'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#dc2626" />
      <circle cx="14" cy="10" r="4.2" fill="none" stroke="#ffffff" stroke-width="1.8" stroke-dasharray="2.8 1.5" />
      <circle cx="14" cy="10" r="1.4" fill="#ffffff" />
    </svg>

    <!-- 中国澳门 MO -->
    <svg v-else-if="normCode === 'MO'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#047857" />
      <path d="M14 6.2 C15.8 8.6 15.8 11.4 14 13.2 C12.2 11.4 12.2 8.6 14 6.2 Z" fill="#ffffff" />
      <path d="M9.6 11.4 C11.6 10.6 13.2 11.6 13.6 13.4 C11.4 13.5 10 12.6 9.6 11.4 Z" fill="#ffffff" />
      <path d="M18.4 11.4 C16.4 10.6 14.8 11.6 14.4 13.4 C16.6 13.5 18 12.6 18.4 11.4 Z" fill="#ffffff" />
      <rect x="8.5" y="14.6" width="11" height="1.1" rx="0.5" fill="#ffffff" />
      <circle cx="14" cy="3.8" r="1.1" fill="#facc15" />
      <circle cx="10.5" cy="5" r="0.7" fill="#facc15" />
      <circle cx="17.5" cy="5" r="0.7" fill="#facc15" />
    </svg>

    <!-- 中国大陆 CN -->
    <svg v-else-if="normCode === 'CN'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#dc2626" />
      <polygon points="6.2,3.4 7,5.7 9.4,5.7 7.4,7.1 8.2,9.4 6.2,8 4.2,9.4 5,7.1 3,5.7 5.4,5.7" fill="#facc15" />
      <circle cx="11.2" cy="3.2" r="0.85" fill="#facc15" />
      <circle cx="12.6" cy="5.2" r="0.85" fill="#facc15" />
      <circle cx="12.4" cy="7.6" r="0.85" fill="#facc15" />
      <circle cx="10.9" cy="9.4" r="0.85" fill="#facc15" />
    </svg>

    <!-- 加拿大 CA -->
    <svg v-else-if="normCode === 'CA'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="7" height="20" fill="#dc2626" />
      <rect x="7" width="14" height="20" fill="#ffffff" />
      <rect x="21" width="7" height="20" fill="#dc2626" />
      <polygon points="14,5 15.5,8.5 18.5,8.2 16.2,10.5 17,13.5 14,12 11,13.5 11.8,10.5 9.5,8.2 12.5,8.5" fill="#dc2626" />
    </svg>

    <!-- 澳大利亚 AU -->
    <svg v-else-if="normCode === 'AU'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#1e3a8a" />
      <rect width="12" height="9" fill="#1e40af" />
      <path d="M6 0 V9 M0 4.5 H12" stroke="#ffffff" stroke-width="2.2" />
      <path d="M6 0 V9 M0 4.5 H12" stroke="#dc2626" stroke-width="1.1" />
      <circle cx="21" cy="6" r="1.1" fill="#ffffff" />
      <circle cx="23.5" cy="10" r="1.1" fill="#ffffff" />
      <circle cx="20.5" cy="14" r="1.2" fill="#ffffff" />
      <circle cx="7" cy="14.5" r="1.5" fill="#ffffff" />
    </svg>

    <!-- 印度 IN -->
    <svg v-else-if="normCode === 'IN'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="6.67" fill="#f97316" />
      <rect y="6.67" width="28" height="6.67" fill="#ffffff" />
      <rect y="13.34" width="28" height="6.66" fill="#16a34a" />
      <circle cx="14" cy="10" r="2.2" fill="none" stroke="#1d4ed8" stroke-width="1.1" />
    </svg>

    <!-- 巴西 BR -->
    <svg v-else-if="normCode === 'BR'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#16a34a" />
      <polygon points="14,2.5 25,10 14,17.5 3,10" fill="#facc15" />
      <circle cx="14" cy="10" r="3.6" fill="#1d4ed8" />
    </svg>

    <!-- 瑞典 SE -->
    <svg v-else-if="normCode === 'SE'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#1d4ed8" />
      <rect x="8.5" width="3.5" height="20" fill="#facc15" />
      <rect y="8.2" width="28" height="3.5" fill="#facc15" />
    </svg>

    <!-- 瑞士 CH -->
    <svg v-else-if="normCode === 'CH'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#dc2626" />
      <rect x="12" y="4.5" width="4" height="11" fill="#ffffff" />
      <rect x="8.5" y="8" width="11" height="4" fill="#ffffff" />
    </svg>

    <!-- 爱尔兰 IE -->
    <svg v-else-if="normCode === 'IE'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="9.33" height="20" fill="#16a34a" />
      <rect x="9.33" width="9.34" height="20" fill="#ffffff" />
      <rect x="18.67" width="9.33" height="20" fill="#f97316" />
    </svg>

    <!-- 意大利 IT -->
    <svg v-else-if="normCode === 'IT'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="9.33" height="20" fill="#16a34a" />
      <rect x="9.33" width="9.34" height="20" fill="#ffffff" />
      <rect x="18.67" width="9.33" height="20" fill="#dc2626" />
    </svg>

    <!-- 芬兰 FI -->
    <svg v-else-if="normCode === 'FI'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#ffffff" />
      <rect x="8.5" width="3.8" height="20" fill="#1d4ed8" />
      <rect y="8.1" width="28" height="3.8" fill="#1d4ed8" />
    </svg>

    <!-- 挪威 NO -->
    <svg v-else-if="normCode === 'NO'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#dc2626" />
      <rect x="7.8" width="5" height="20" fill="#ffffff" />
      <rect y="7.5" width="28" height="5" fill="#ffffff" />
      <rect x="9" width="2.6" height="20" fill="#1d4ed8" />
      <rect y="8.7" width="28" height="2.6" fill="#1d4ed8" />
    </svg>

    <!-- 波兰 PL -->
    <svg v-else-if="normCode === 'PL'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="10" fill="#ffffff" />
      <rect y="10" width="28" height="10" fill="#dc2626" />
    </svg>

    <!-- 西班牙 ES -->
    <svg v-else-if="normCode === 'ES'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="5" fill="#dc2626" />
      <rect y="5" width="28" height="10" fill="#facc15" />
      <rect y="15" width="28" height="5" fill="#dc2626" />
      <rect x="6.5" y="7.4" width="3.6" height="5.2" rx="0.8" fill="#b91c1c" />
      <rect x="7.4" y="8.3" width="1.8" height="2" fill="#facc15" />
    </svg>

    <!-- 土耳其 TR -->
    <svg v-else-if="normCode === 'TR'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#dc2626" />
      <circle cx="11.2" cy="10" r="4.6" fill="#ffffff" />
      <circle cx="12.6" cy="10" r="3.7" fill="#dc2626" />
      <polygon points="17.8,7.4 18.5,9.3 20.5,9.3 18.9,10.5 19.5,12.4 17.8,11.2 16.1,12.4 16.7,10.5 15.1,9.3 17.1,9.3" fill="#ffffff" />
    </svg>

    <!-- 越南 VN -->
    <svg v-else-if="normCode === 'VN'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#dc2626" />
      <polygon points="14,4.2 15.4,8.4 19.8,8.4 16.2,11 17.6,15.2 14,12.6 10.4,15.2 11.8,11 8.2,8.4 12.6,8.4" fill="#facc15" />
    </svg>

    <!-- 泰国 TH -->
    <svg v-else-if="normCode === 'TH'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="3.33" fill="#dc2626" />
      <rect y="3.33" width="28" height="3.33" fill="#ffffff" />
      <rect y="6.66" width="28" height="6.68" fill="#1e3a8a" />
      <rect y="13.34" width="28" height="3.33" fill="#ffffff" />
      <rect y="16.67" width="28" height="3.33" fill="#dc2626" />
    </svg>

    <!-- 马来西亚 MY -->
    <svg v-else-if="normCode === 'MY'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="20" fill="#ffffff" />
      <rect y="0" width="28" height="2.2" fill="#dc2626" />
      <rect y="4.4" width="28" height="2.2" fill="#dc2626" />
      <rect y="8.8" width="28" height="2.2" fill="#dc2626" />
      <rect y="13.2" width="28" height="2.2" fill="#dc2626" />
      <rect y="17.6" width="28" height="2.4" fill="#dc2626" />
      <rect width="13.5" height="11" fill="#1e3a8a" />
      <circle cx="5.8" cy="5.5" r="3.1" fill="#facc15" />
      <circle cx="6.9" cy="5.5" r="2.5" fill="#1e3a8a" />
      <circle cx="10" cy="5.5" r="1.4" fill="#facc15" />
    </svg>

    <!-- 菲律宾 PH -->
    <svg v-else-if="normCode === 'PH'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="10" fill="#1d4ed8" />
      <rect y="10" width="28" height="10" fill="#dc2626" />
      <polygon points="0,0 13,10 0,20" fill="#ffffff" />
      <circle cx="4.8" cy="10" r="2.1" fill="#facc15" />
      <circle cx="2" cy="4.2" r="0.7" fill="#facc15" />
      <circle cx="2" cy="15.8" r="0.7" fill="#facc15" />
      <circle cx="9.6" cy="10" r="0.7" fill="#facc15" />
    </svg>

    <!-- 印度尼西亚 ID -->
    <svg v-else-if="normCode === 'ID'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="10" fill="#dc2626" />
      <rect y="10" width="28" height="10" fill="#ffffff" />
    </svg>

    <!-- 俄罗斯 RU -->
    <svg v-else-if="normCode === 'RU'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="6.67" fill="#ffffff" />
      <rect y="6.67" width="28" height="6.67" fill="#1d4ed8" />
      <rect y="13.34" width="28" height="6.66" fill="#dc2626" />
    </svg>

    <!-- 白俄罗斯 BY -->
    <svg v-else-if="normCode === 'BY'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="13.3" fill="#dc2626" />
      <rect y="13.3" width="28" height="6.7" fill="#16a34a" />
      <rect width="4.2" height="20" fill="#ffffff" />
      <path d="M1.2 2 L3 5 L1.2 8 L3 11 L1.2 14 L3 17" fill="none" stroke="#dc2626" stroke-width="1" />
    </svg>

    <!-- 伊朗 IR -->
    <svg v-else-if="normCode === 'IR'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="6.67" fill="#16a34a" />
      <rect y="6.67" width="28" height="6.67" fill="#ffffff" />
      <rect y="13.34" width="28" height="6.66" fill="#dc2626" />
      <circle cx="14" cy="10" r="1.9" fill="none" stroke="#dc2626" stroke-width="1.1" />
      <rect x="13.5" y="7.8" width="1" height="4.4" fill="#dc2626" />
    </svg>

    <!-- 朝鲜 KP -->
    <svg v-else-if="normCode === 'KP'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="3.2" fill="#1d4ed8" />
      <rect y="3.2" width="28" height="1" fill="#ffffff" />
      <rect y="4.2" width="28" height="11.6" fill="#dc2626" />
      <rect y="15.8" width="28" height="1" fill="#ffffff" />
      <rect y="16.8" width="28" height="3.2" fill="#1d4ed8" />
      <circle cx="9.8" cy="10" r="3.4" fill="#ffffff" />
      <polygon points="9.8,7.2 10.6,9.2 12.7,9.2 11,10.5 11.6,12.5 9.8,11.3 8,12.5 8.6,10.5 6.9,9.2 9,9.2" fill="#dc2626" />
    </svg>

    <!-- 古巴 CU -->
    <svg v-else-if="normCode === 'CU'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="4" fill="#1d4ed8" />
      <rect y="4" width="28" height="4" fill="#ffffff" />
      <rect y="8" width="28" height="4" fill="#1d4ed8" />
      <rect y="12" width="28" height="4" fill="#ffffff" />
      <rect y="16" width="28" height="4" fill="#1d4ed8" />
      <polygon points="0,0 13,10 0,20" fill="#dc2626" />
      <polygon points="4.6,7.4 5.2,9.2 7.1,9.2 5.6,10.3 6.2,12.1 4.6,11 3,12.1 3.6,10.3 2.1,9.2 4,9.2" fill="#ffffff" />
    </svg>

    <!-- 叙利亚 SY -->
    <svg v-else-if="normCode === 'SY'" viewBox="0 0 28 20" class="h-full w-full">
      <rect width="28" height="6.67" fill="#dc2626" />
      <rect y="6.67" width="28" height="6.67" fill="#ffffff" />
      <rect y="13.34" width="28" height="6.66" fill="#18181b" />
      <polygon points="10.2,8.1 10.7,9.5 12.2,9.5 11,10.3 11.4,11.7 10.2,10.8 9,11.7 9.4,10.3 8.2,9.5 9.7,9.5" fill="#16a34a" />
      <polygon points="17.8,8.1 18.3,9.5 19.8,9.5 18.6,10.3 19,11.7 17.8,10.8 16.6,11.7 17,10.3 15.8,9.5 17.3,9.5" fill="#16a34a" />
    </svg>

    <!-- 未知/其他地区 UN（经纬地球矢量微标） -->
    <svg v-else-if="normCode === 'UN'" viewBox="0 0 28 20" class="h-full w-full">
      <defs>
        <linearGradient :id="gradientId + '-nf-un-bg'" x1="0" y1="0" x2="1" y2="1">
          <stop offset="0%" stop-color="#0284c7" />
          <stop offset="100%" stop-color="#4f46e5" />
        </linearGradient>
      </defs>
      <rect width="28" height="20" :fill="`url(#${gradientId}-nf-un-bg)`" />
      <circle cx="14" cy="10" r="6.2" fill="none" stroke="#ffffff" stroke-width="1.35" />
      <ellipse cx="14" cy="10" rx="2.9" ry="6.2" fill="none" stroke="#ffffff" stroke-width="1.15" />
      <path d="M8.1 10 H19.9 M9.5 6.8 H18.5 M9.5 13.2 H18.5" stroke="#ffffff" stroke-width="1.05" />
    </svg>

    <!-- 本机直连 DIRECT（节点直连矢量微标） -->
    <svg v-else-if="normCode === 'DIRECT'" viewBox="0 0 28 20" class="h-full w-full">
      <defs>
        <linearGradient :id="gradientId + '-nf-direct-bg'" x1="0" y1="0" x2="1" y2="1">
          <stop offset="0%" stop-color="#059669" />
          <stop offset="100%" stop-color="#0d9488" />
        </linearGradient>
      </defs>
      <rect width="28" height="20" :fill="`url(#${gradientId}-nf-direct-bg)`" />
      <path d="M7.5 10.5 L14 5 L20.5 10.5" fill="none" stroke="#ffffff" stroke-width="1.7" stroke-linecap="round" stroke-linejoin="round" />
      <path d="M9.8 10 V15.2 H18.2 V10" fill="none" stroke="#ffffff" stroke-width="1.55" stroke-linejoin="round" />
      <rect x="12.8" y="11.8" width="2.4" height="3.4" rx="0.4" fill="#ffffff" />
    </svg>

    <!-- 兜底：其余未收录小国优雅彩色国别微章 -->
    <span
      v-else-if="!hasSvgFlag"
      class="flex h-full w-full items-center justify-center bg-gradient-to-br font-mono font-bold tracking-tight text-white"
      :class="[fallbackGradient, size === 'md' ? 'text-[11px]' : 'text-[9px]']"
    >
      {{ normCode.slice(0, 2) || "GL" }}
    </span>
  </span>
</template>
