<script setup lang="ts">
import { computed } from "vue";

const model = defineModel<string>({ required: true });
type Choices = Record<string, string>;

// 官方属性及中英文对应关系，见同版本 omnivoice/utils/voice_design.py。
// https://github.com/k2-fsa/OmniVoice/blob/4d5ed0f0621507e8aebd4560bde316549e85c553/docs/voice-design.md
const fields: { label: string; choices: Choices }[] = [
  { label: "性别", choices: { male: "男", female: "女" } },
  { label: "年龄", choices: {
    child: "儿童", teenager: "少年", "young adult": "青年", "middle-aged": "中年", elderly: "老年"
  } },
  { label: "音调", choices: {
    "very low pitch": "极低音调", "low pitch": "低音调", "moderate pitch": "中音调",
    "high pitch": "高音调", "very high pitch": "极高音调"
  } },
  { label: "说话方式", choices: { whisper: "耳语" } }
];
const accents: Choices = {
  "american accent": "美国口音", "british accent": "英国口音", "australian accent": "澳大利亚口音",
  "canadian accent": "加拿大口音", "indian accent": "印度口音", "chinese accent": "中国口音",
  "korean accent": "韩国口音", "japanese accent": "日本口音", "portuguese accent": "葡萄牙口音",
  "russian accent": "俄罗斯口音"
};
const dialects = [
  "河南话", "陕西话", "四川话", "贵州话", "云南话", "桂林话",
  "济南话", "石家庄话", "甘肃话", "宁夏话", "青岛话", "东北话"
];
const regions: Choices = { ...accents, ...Object.fromEntries(dialects.map(dialect => [dialect, dialect])) };
const categories = [...fields.map(field => field.choices), regions];
const tokens = computed(() => new Set(model.value.toLowerCase().split(/[,，]/).map(value => value.trim())));

function selected(choices: Choices) {
  return Object.keys(choices).find(value => tokens.value.has(value) || tokens.value.has(choices[value])) ?? "";
}

function update(choices: Choices, event: Event) {
  const value = (event.target as HTMLSelectElement).value;
  model.value = categories.map(category => category === choices ? value : selected(category)).filter(Boolean).join(", ");
}
</script>

<template>
  <div class="grid grid-cols-2 gap-2 sm:grid-cols-3">
    <label v-for="field in fields" :key="field.label" class="min-w-0 space-y-1">
      <span class="text-nexus-muted">{{ field.label }}</span>
      <select class="nexus-select" :value="selected(field.choices)" @change="update(field.choices, $event)">
        <option value="">不限</option>
        <option v-for="(label, value) in field.choices" :key="value" :value="value">{{ label }}</option>
      </select>
    </label>
    <label class="col-span-2 min-w-0 space-y-1">
      <span class="text-nexus-muted">口音或方言</span>
      <select class="nexus-select" :value="selected(regions)" @change="update(regions, $event)">
        <option value="">不限</option>
        <optgroup label="英语口音（用于英文台词）">
          <option v-for="(label, value) in accents" :key="value" :value="value">{{ label }}</option>
        </optgroup>
        <optgroup label="中文方言（用于中文台词）">
          <option v-for="dialect in dialects" :key="dialect" :value="dialect">{{ dialect }}</option>
        </optgroup>
      </select>
    </label>
  </div>
</template>
