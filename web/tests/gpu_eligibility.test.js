import test from "node:test";
import assert from "node:assert/strict";
import { gpuEligibility, preferredRaceTier } from "../src/features/accounts/gpuEligibility.ts";

test("官方资格优先于会员标记，A100 的两种容量沿用同一系列", () => {
  const account = {
    recommended_gpu: "H100-80GB",
    entitlements: { hardware_status: "ok", hardware_fresh: true, google_ai_plan: "ultra_20x",
      eligible_gpus: ["A100", "H100"], ineligible_gpus: ["H100"] }
  };
  assert.equal(gpuEligibility(account, "A100-80GB"), "allowed");
  assert.equal(gpuEligibility(account, "A100-40GB"), "allowed");
  assert.equal(gpuEligibility(account, "H100-80GB"), "denied");
  assert.equal(preferredRaceTier(account), "A100-40GB");
  assert.equal(gpuEligibility(account, "H100/A100"), "allowed");
  account.entitlements.eligible_gpus = [];
  assert.equal(gpuEligibility(account, "A100/H100"), "unknown");
  assert.equal(preferredRaceTier(account), "L4-24GB");
  account.entitlements.eligible_gpus = null;
  assert.equal(gpuEligibility(account, "A100/H100"), "unknown");
  account.entitlements.ineligible_gpus = ["T4", "L4", "G4", "A100", "H100"];
  assert.equal(gpuEligibility(account, "A100/H100"), "denied");
  assert.equal(preferredRaceTier(account), undefined);
  account.entitlements.hardware_fresh = false;
  assert.equal(gpuEligibility(account, "H100"), "unknown");
});

test("仅新鲜清单明确排除的型号禁用，允许名单未提及、过期和读取失败均放行", () => {
  const rights = { hardware_status: "ok", hardware_fresh: true, eligible_gpus: ["T4"], ineligible_gpus: ["A100"] };
  const account = { recommended_gpu: "H100-80GB", entitlements: rights };
  assert.equal(gpuEligibility(account, "H100"), "unknown");
  assert.equal(preferredRaceTier(account), "H100-80GB");
  assert.equal(gpuEligibility(account, "A100-80GB"), "denied");
  rights.hardware_fresh = false;
  assert.equal(gpuEligibility(account, "A100-40GB"), "unknown");
  assert.equal(gpuEligibility(account, "T4"), "unknown");
  rights.hardware_fresh = true;
  rights.hardware_status = "unavailable";
  assert.equal(gpuEligibility(account, "A100-40GB"), "unknown");
});
