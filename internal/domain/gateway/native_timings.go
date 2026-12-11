package gateway

import (
	"math"
	"time"
)

// nativeTimings 只保留引擎计时，与路由选中的部署关联。零值表示这条请求没有样本。
type nativeTimings struct {
	deploymentID             string
	promptTPS, generationTPS *float64
	observedAt               string
}

func engineTimings(deploymentID string, response map[string]any) nativeTimings {
	fields, _ := response["timings"].(map[string]any)
	if fields == nil || deploymentID == "" {
		return nativeTimings{}
	}
	prompt := phaseTPS(fields, "prompt")
	generation := phaseTPS(fields, "predicted")
	if prompt == nil && generation == nil {
		return nativeTimings{}
	}
	return nativeTimings{deploymentID, prompt, generation, time.Now().UTC().Format("2006-01-02T15:04:05.000000000Z")}
}

func phaseTPS(fields map[string]any, phase string) *float64 {
	count, _ := fields[phase+"_n"].(float64)
	ms, _ := fields[phase+"_ms"].(float64)
	if !(count >= 1 && count == math.Trunc(count) && ms > 0) || math.IsInf(count, 0) || math.IsInf(ms, 0) {
		return nil
	}
	rate := count / ms * 1000
	if value, present := fields[phase+"_per_second"]; present {
		rate, _ = value.(float64)
	}
	if !(rate > 0) || math.IsInf(rate, 0) {
		return nil
	}
	return &rate
}

// 启用逐词元计时时，中间分片也可能带 timings。仅采信结束分片或随后的 usage 尾帧。
func (sample *nativeTimings) observeChunk(deploymentID string, chunk map[string]any, sawChoices bool) {
	if chunk["timings"] == nil {
		return
	}
	choices, _ := chunk["choices"].([]any)
	_, hasUsage := chunk["usage"].(map[string]any)
	final := len(choices) == 0 && sawChoices && hasUsage
	for _, item := range choices {
		choice, _ := item.(map[string]any)
		reason, _ := choice["finish_reason"].(string)
		if reason != "" {
			final = true
			break
		}
	}
	if final {
		if next := engineTimings(deploymentID, chunk); next.deploymentID != "" {
			*sample = next
		}
	}
}
