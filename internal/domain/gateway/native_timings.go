package gateway

import (
	"encoding/json"
	"math"
	"time"
)

// nativeTimings 只保留引擎计时，与路由选中的部署关联。零值表示这条请求没有样本。
type nativeTimings struct {
	deploymentID             string
	promptTPS, generationTPS *float64
	observedAt               string
}

func jsonFloat64(raw any) (float64, bool) {
	switch v := raw.(type) {
	case float64:
		return v, true
	case json.Number:
		f, err := v.Float64()
		if err != nil {
			return 0, false
		}
		return f, true
	case int:
		return float64(v), true
	case int64:
		return float64(v), true
	default:
		return 0, false
	}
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
	count, _ := jsonFloat64(fields[phase+"_n"])
	ms, _ := jsonFloat64(fields[phase+"_ms"])
	if !(count >= 1 && count == math.Trunc(count) && ms > 0) || math.IsInf(count, 0) || math.IsInf(ms, 0) {
		return nil
	}
	rate := count / ms * 1000
	// 若上游显式给出非 null 的 *_per_second，必须为合法正数，否则判为无效样本拒绝；
	// 仅当字段缺失或为 JSON null 时保留由 count/ms 推导的有效速率，防止 null 覆盖有效样本。
	if raw, exists := fields[phase+"_per_second"]; exists && raw != nil {
		v, ok := jsonFloat64(raw)
		if !ok || math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return nil
		}
		rate = v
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
