<script setup lang="ts">
import { computed, ref, useId, watch } from "vue";
import { useRoute } from "vue-router";
import { ChevronDown } from "lucide-vue-next";
import { safeLocal } from "@/shared/utils/safeStorage";
import { navGroups, overviewItem, type NavItem } from "./navigation";

const props = defineProps<{
  collapsed?: boolean;
  mobile?: boolean;
  activeNodesCount: number;
  healthyProxiesCount: number;
  proxyRegionsCount: number;
  runningDeploymentsCount: number;
}>();
const emit = defineEmits<{ navigate: [] }>();
const route = useRoute();
const id = useId();
const sections = [{ key: "overview", title: "", items: [overviewItem] }, ...navGroups];
const storageKey = "nexus_v2_navigation_closed_groups";

function readClosedGroups(): string[] {
  if (props.mobile) return [];
  try {
    const saved: unknown = JSON.parse(safeLocal.getItem(storageKey) || "[]");
    return Array.isArray(saved) ? navGroups.map(group => group.key).filter(key => saved.includes(key)) : [];
  } catch {
    return [];
  }
}

const closedGroups = ref(readClosedGroups());
function toggleGroup(key: string) {
  closedGroups.value = closedGroups.value.includes(key)
    ? closedGroups.value.filter(closed => closed !== key)
    : [...closedGroups.value, key];
  if (!props.mobile) {
    safeLocal.setItem(storageKey, JSON.stringify(closedGroups.value));
  }
}

const badges = computed<Record<string, string>>(() => ({
  "/gpu-pool": props.activeNodesCount ? `${props.activeNodesCount} 在线` : "",
  "/deployments": props.runningDeploymentsCount ? `${props.runningDeploymentsCount} 在线` : "",
  "/proxies": props.healthyProxiesCount ? `${props.healthyProxiesCount} 可用`
    : props.proxyRegionsCount ? `${props.proxyRegionsCount} 区域` : ""
}));

const tooltip = ref<{ item: NavItem; left: number; top: number } | null>(null);
function showTooltip(event: Event, item: NavItem) {
  if (!props.collapsed || !(event.currentTarget instanceof HTMLElement)) return;
  const bounds = event.currentTarget.getBoundingClientRect();
  tooltip.value = { item, left: bounds.right + 10, top: bounds.top + bounds.height / 2 };
}

watch(() => route.path, path => {
  tooltip.value = null;
  const current = navGroups.find(group => group.items.some(item => item.to === path));
  if (current && closedGroups.value.includes(current.key)) toggleGroup(current.key);
}, { immediate: true });
</script>

<template>
  <nav
    class="page-menu"
    :class="{ 'menu-rail': collapsed, 'menu-mobile': mobile }"
    :aria-label="mobile ? '手机页面导航' : '桌面页面导航'"
    @scroll.passive="tooltip = null"
    @keydown.esc="tooltip = null"
  >
    <div v-for="section in sections" :key="section.key" class="menu-section" :data-group="section.key">
      <button
        v-if="section.title && !collapsed"
        type="button"
        class="group-heading"
        :aria-expanded="!closedGroups.includes(section.key)"
        :aria-controls="id + '-' + section.key"
        @click="toggleGroup(section.key)"
      >
        <span class="group-name">{{ section.title }}</span>
        <ChevronDown class="group-chevron" aria-hidden="true" />
      </button>
      <div
        v-show="collapsed || !closedGroups.includes(section.key)"
        :id="id + '-' + section.key"
        class="group-links"
      >
        <RouterLink
          v-for="item in section.items"
          :key="item.to"
          :to="item.to"
          :aria-label="item.label"
          :aria-description="badges[item.to] || undefined"
          class="page-link"
          exact-active-class="selected"
          @click="emit('navigate')"
          @mouseenter="showTooltip($event, item)"
          @mouseleave="tooltip = null"
          @focus="showTooltip($event, item)"
          @blur="tooltip = null"
        >
          <span class="icon-frame">
            <component :is="item.icon" aria-hidden="true" />
            <span v-if="collapsed && badges[item.to]" class="rail-marker" aria-hidden="true"></span>
          </span>
          <template v-if="!collapsed">
            <span class="min-w-0 flex-1 truncate">{{ item.label }}</span>
            <span v-if="badges[item.to]" class="status-count">{{ badges[item.to] }}</span>
          </template>
        </RouterLink>
      </div>
    </div>
    <Teleport to="body">
      <div
        v-if="collapsed && tooltip"
        aria-hidden="true"
        class="rail-hint"
        :style="{ left: tooltip.left + 'px', top: tooltip.top + 'px' }"
      >
        {{ tooltip.item.label }}
        <span v-if="badges[tooltip.item.to]" class="status-count">{{ badges[tooltip.item.to] }}</span>
        <kbd v-if="tooltip.item.shortcutDigit">Alt+{{ tooltip.item.shortcutDigit }}</kbd>
      </div>
    </Teleport>
  </nav>
</template>

<style scoped>
.page-menu {
  flex: 1 1 0%;
  min-height: 0;
  overflow-y: auto;
  overscroll-behavior: contain;
  padding: 17px 14px;
  scrollbar-color: rgb(171 204 253 / .25) transparent;
  scrollbar-width: thin;
}
.menu-section { --group-ink: #90c8ff; }
.menu-section[data-group="models"] { --group-ink: #c1bbff; }
.menu-section[data-group="ops"] { --group-ink: #89e3d2; }
.menu-section + .menu-section { margin-top: 14px; }
.group-name { display: inline-flex; align-items: center; gap: .5rem; }
.group-name::before {
  content: "";
  height: .4rem;
  width: .4rem;
  border-radius: 50%;
  background: var(--group-ink);
  box-shadow: 0 0 0 3px color-mix(in srgb, var(--group-ink) 9%, transparent);
}
.menu-section:first-child {
  border-bottom: 1px solid var(--nexus-border);
  padding-bottom: 15px;
}
.group-heading {
  display: flex;
  align-items: center;
  justify-content: space-between;
  width: 100%;
  min-height: 32px;
  padding: 0 10px;
  border-radius: 6px;
  color: var(--nexus-muted);
  font-size: calc(.75rem * var(--nexus-font-scale));
  font-weight: 600;
  letter-spacing: .1em;
}
.group-heading::after {
  content: "";
  height: 1px;
  flex: 1;
  background: linear-gradient(90deg, var(--nexus-border-strong), transparent);
  margin-inline: .75rem;
}
.group-chevron { order: 1; width: 13px; height: 13px; }
.group-heading[aria-expanded="false"] .group-chevron { transform: rotate(-90deg); }
.group-links { display: grid; gap: 3px; }
.page-link {
  position: relative;
  display: flex;
  min-height: 44px;
  align-items: center;
  gap: 9px;
  padding: 5px 11px;
  border-radius: 10px;
  color: var(--nexus-secondary);
  font-size: calc(.875rem * var(--nexus-font-scale, 1));
  font-weight: 500;
}
.group-heading:hover, .page-link:hover { background: var(--nexus-elevated); color: var(--nexus-text); }
.icon-frame {
  position: relative;
  display: grid;
  place-items: center;
  width: 28px;
  height: 28px;
  flex-shrink: 0;
  border-radius: 8px;
  color: var(--group-ink);
  background: color-mix(in srgb, var(--group-ink) 7%, transparent);
}
.icon-frame svg { width: 18px; height: 18px; stroke-width: 1.8; }
.page-link:hover .icon-frame { color: var(--nexus-text); }
.page-link:hover:not(.selected) .icon-frame {
  background: color-mix(in srgb, var(--group-ink) 14%, transparent);
}
.rail-marker {
  position: absolute;
  top: -1px;
  right: -1px;
  width: 7px;
  height: 7px;
  border-radius: 50%;
  background: var(--nexus-accent);
  box-shadow: 0 0 0 2px var(--nexus-surface);
}
.page-link.selected {
  color: #fff;
  background: linear-gradient(110deg, #1952c5, #235ed9 60%, #2963d7);
  outline: 1px solid rgb(167 213 255 / .24);
  outline-offset: -1px;
  font-weight: 600;
  box-shadow: inset 0 1px 0 rgb(255 255 255 / .12), 0 4px 12px -3px rgb(5 42 128 / .45);
}
.selected .icon-frame {
  color: white;
  background: rgb(255 255 255 / .15);
  box-shadow: inset 0 0 0 1px rgb(255 255 255 / .12);
}
.selected::before {
  content: "";
  position: absolute;
  left: 0;
  width: 3px;
  height: 17px;
  border-radius: 0 3px 3px 0;
  background-color: #bdefff;
}
.menu-rail .selected::before { display: none; }
.selected .status-count { color: white; background: rgb(8 39 113 / .35); }
.status-count {
  white-space: nowrap;
  border-radius: 7px;
  background: rgb(67 218 194 / .09);
  color: var(--rail-current, var(--nexus-secondary));
  padding: 2px 6px;
  font-size: calc(.6875rem * var(--nexus-font-scale));
  font-weight: 600;
  line-height: 1rem;
  font-variant-numeric: tabular-nums;
}
.group-heading:focus-visible, .page-link:focus-visible { outline: 2px solid var(--nexus-accent); outline-offset: -2px; }
.menu-rail { padding-inline: 10px; }
.menu-rail .page-link { justify-content: center; padding-inline: 0; }
.menu-rail .menu-section + .menu-section { margin-top: 8px; }
.menu-rail .menu-section:nth-child(n + 3) { border-top: 1px solid var(--nexus-border); padding-top: 8px; }
.menu-mobile .page-link, .menu-mobile .group-heading { min-height: 44px; }
.rail-hint {
  position: fixed;
  z-index: 60;
  transform: translateY(-50%);
  pointer-events: none;
  white-space: nowrap;
  padding: 6px 9px;
  border: 1px solid var(--nexus-border-strong);
  border-radius: 6px;
  background: var(--nexus-surface);
  color: var(--nexus-text);
  box-shadow: 0 4px 14px rgb(0 0 0 / 12%);
  font-size: calc(.75rem * var(--nexus-font-scale, 1));
}
.rail-hint kbd { margin-left: 4px; color: var(--nexus-muted); }
@media (max-height: 800px) and (min-width: 1024px) {
  .page-menu { padding-block: 12px; }
  .page-link { min-height: 37px; }
  .menu-section + .menu-section { margin-top: 10px; }
}
@media (min-width: 1024px) and (min-height: 801px) and (max-height: 935px) {
  .page-menu { padding-block: 12px; }
  .page-link { min-height: clamp(38px, 4.65vh, 43px); }
  .menu-section + .menu-section { margin-top: 10px; }
}
.page-menu:not(.menu-rail) .page-link:has(.status-count) { padding-right: 8px; }
@media (max-height: 780px) and (min-width: 1024px) {
  .page-menu { padding-block: 6px; }
  .menu-section:first-child { padding-bottom: 6px; }
  .menu-section + .menu-section { margin-top: 6px; }
  .group-heading { min-height: 26px; }
  .group-links { gap: 1px; }
  .page-link { padding-block: 4px; min-height: 36px; }
}
@media (max-width: 1023px) {
  .rail-hint { display: none; }
}
@media (prefers-reduced-motion: no-preference) {
  .page-link:hover:not(.selected) .icon-frame { transform: translateX(2px); }
  .icon-frame { transition: transform 180ms var(--nexus-ease), color 180ms; }
  .page-link, .group-heading { transition: background-color 140ms ease, color 140ms ease; }
  .group-chevron { transition: transform 140ms ease; }
}
</style>
