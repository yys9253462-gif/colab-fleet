// 第 54 轮 P2-22 回归测试：显卡池节点卡片 PROTOCOL_LABELS 完整映射语音合成与语音转写协议
import test from "node:test";
import assert from "node:assert/strict";
import { section } from "./r33-setup.js";

test("S54 P2-22：PoolNodesSection 正确映射 audio-speech 与 audio-transcriptions 等语音及转写协议徽标", () => {
  const { deploymentKindLabel } = section(
    "PoolNodesSection.vue",
    "const PROTOCOL_LABELS",
    "function isDeploymentOnline",
    {},
    "deploymentKindLabel"
  );

  assert.equal(deploymentKindLabel("audio-speech"), "语音", "audio-speech 必须显示「语音」徽标");
  assert.equal(deploymentKindLabel("openai-audio-speech"), "语音", "openai-audio-speech 必须显示「语音」徽标");
  assert.equal(deploymentKindLabel("openai-audio"), "语音");

  assert.equal(deploymentKindLabel("audio-transcriptions"), "转写", "audio-transcriptions 必须显示「转写」徽标");
  assert.equal(deploymentKindLabel("openai-audio-transcriptions"), "转写", "openai-audio-transcriptions 必须显示「转写」徽标");
  assert.equal(deploymentKindLabel("openai-transcription"), "转写", "openai-transcription 必须显示「转写」徽标");
  assert.equal(deploymentKindLabel("openai-audio-transcription"), "转写", "openai-audio-transcription 必须显示「转写」徽标");

  assert.equal(deploymentKindLabel("AUDIO-SPEECH"), "语音", "大小写不敏感匹配应生效");
  assert.equal(deploymentKindLabel("AUDIO-TRANSCRIPTIONS"), "转写", "大小写不敏感匹配应生效");
});
