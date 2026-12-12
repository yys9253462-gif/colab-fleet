<script setup lang="ts">
import { onMounted, onUnmounted, ref, watch } from "vue";
import { useRoute, useRouter } from "vue-router";
import { Globe, LoaderCircle } from "lucide-vue-next";
import { apiFetch } from "@/shared/api/client";
import type { components } from "@/shared/api/schema.generated";
import { useUiStore } from "@/shared/stores/uiStore";
import { consentLink, currentLoginMarker, loginChangedEvent } from "@/shared/utils/pendingOAuth";

type StartResult = components["schemas"]["CLIWebOAuthStart"];
const props = withDefaults(
  defineProps<{
    disabled?: boolean;
    disabledReason?: string;
  }>(),
  { disabled: false, disabledReason: "" }
);
const emit = defineEmits<{ completed: [] }>();
const ui = useUiStore();
const route = useRoute();
const router = useRouter();
const busy = ref(false);
const pendingKey = "nexus_v2_cli_web_login";
let request: AbortController | undefined;

async function start(): Promise<void> {
  if (busy.value || props.disabled) return;
  busy.value = true;
  const login = currentLoginMarker();
  request = new AbortController();
  try {
    const result = await apiFetch<StartResult>("/api/accounts/cli/oauth/start", { method: "POST", body: {}, signal: request.signal });
    if (login !== currentLoginMarker()) { busy.value = false; return; }
    const link = consentLink(result.auth_url);
    const redirect = link && new URL(link).searchParams.get("redirect_uri");
    if (!link || !redirect || new URL(redirect).origin !== location.origin
      || !result.session_id || !(Date.parse(result.expires_at) > Date.now())) {
      throw new Error("未取得本控制台的有效谷歌授权链接，请重试。");
    }
    sessionStorage.setItem(pendingKey, JSON.stringify({ session: result.session_id, login }));
    window.location.assign(link);
  } catch (error) {
    busy.value = false;
    if (!request.signal.aborted) ui.notify("error", "无法打开本站谷歌网页授权", error instanceof Error ? error.message : "请稍后重试。");
  }
}

function forgetPending(): void {
  sessionStorage.removeItem(pendingKey);
}

function matchesReturn(session: unknown): boolean {
  const stored = sessionStorage.getItem(pendingKey);
  if (!stored || typeof session !== "string" || !session) return false;
  try {
    const pending = JSON.parse(stored);
    return pending?.session === session && pending?.login === currentLoginMarker();
  } catch { return false; }
}

function finish(): void {
  const { cli_oauth: status, cli_session: session, ...rest } = route.query;
  if (route.name !== "accounts" || status === undefined) return;
  const matched = matchesReturn(session);
  // The callback already exchanged the code. Refreshing this URL must not submit another exchange.
  void router.replace({ name: "accounts", query: rest });
  if (!matched && !sessionStorage.getItem(pendingKey)) return;
  if (matched || !session) forgetPending();
  if (!matched && (session || (status !== "expired" && status !== "denied" && status !== "failed"))) {
    ui.notify("error", "无法确认本站谷歌网页授权结果", "请从当前账号页重新发起登录。");
  } else if (status === "registered" || status === "already_registered") {
    emit("completed");
    ui.notify(status === "registered" ? "success" : "info",
      status === "registered" ? "已通过本站谷歌网页授权添加账号" : "本站网页授权所用的谷歌账号已在列表中");
  } else if (status === "denied") {
    ui.notify("info", "本站谷歌网页授权未完成", "如果谷歌提示本站应用正在测试，请确认所选账号已加入该应用的测试名单。");
  } else if (status === "expired") {
    ui.notify("info", "本站谷歌网页授权已过期", "请再次点击「本站谷歌网页授权」。");
  } else {
    ui.notify("error", "本站谷歌网页授权添加账号失败", "请重新发起网页授权。");
  }
}

function returnedWithoutCallback(): void {
  if (route.query.cli_oauth !== undefined || !sessionStorage.getItem(pendingKey)) return;
  ui.notify("info", "尚未收到本站谷歌网页授权结果", "如遇 403 access_denied（授权被拒），请检查所选账号是否在本站谷歌应用的测试名单中。");
}
function onPageShow(event: PageTransitionEvent): void {
  busy.value = false;
  if (event.persisted) returnedWithoutCallback();
}
watch(() => route.fullPath, finish, { immediate: true });
onMounted(() => {
  const navigation = performance.getEntriesByType("navigation")[0] as PerformanceNavigationTiming | undefined;
  if (navigation?.type === "back_forward") returnedWithoutCallback();
  window.addEventListener("pageshow", onPageShow);
  window.addEventListener(loginChangedEvent, forgetPending);
});
onUnmounted(() => {
  request?.abort();
  window.removeEventListener("pageshow", onPageShow);
  window.removeEventListener(loginChangedEvent, forgetPending);
});
</script>

<template>
  <button
    type="button"
    class="nexus-btn-secondary min-w-0 max-w-full py-1.5"
    :aria-busy="busy"
    :disabled="busy || props.disabled"
    :title="props.disabled ? props.disabledReason || '当前环境尚未配置官方命令行或处于仿真演练模式，暂不可发起网页授权' : '通过本站谷歌网页开放授权快速添加账号'"
    @click="start"
  >
    <LoaderCircle v-if="busy" class="h-4 w-4 animate-spin text-nexus-accent" aria-hidden="true" />
    <Globe v-else class="h-4 w-4 text-nexus-accent" aria-hidden="true" />
    <span>{{ busy ? "正在前往谷歌授权…" : "本站谷歌网页授权" }}</span>
  </button>
</template>
