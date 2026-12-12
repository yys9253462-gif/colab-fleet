import type { components } from "@/shared/api/schema.generated";

type OnboardingState = components["schemas"]["OnboardingStateOut"];
const steps = [
  { id: "account", key: "has_compute_source" },
  { id: "node", key: "has_active_node" },
  { id: "deployment", key: "has_deployment" },
  { id: "inference", key: "has_inference" }
] as const;

export type OnboardingStepId = (typeof steps)[number]["id"];
export const onboardingProgressKey = ["settings-onboarding"] as const;
export const onboardingStepCount = steps.length;

export function resolveOnboardingProgress(state?: OnboardingState) {
  return steps.map(({ id, key }) => {
    const autoDone = Boolean(state?.detected_steps?.[key]);
    return { id, autoDone, done: autoDone || Boolean(state?.completed_steps?.includes(id)) };
  });
}
