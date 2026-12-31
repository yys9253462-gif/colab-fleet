package recipes

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"math"
	"strconv"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

func speedSourceMatchesEngine(speed *DeploymentInferenceSpeed, engine string) bool {
	if speed == nil {
		return false
	}
	return (speed.Source == "llamacpp_metrics" && engine == string(catalog.EngineLlamaServer)) ||
		(speed.Source == "vllm_metrics" && engine == string(catalog.EngineVLLM)) ||
		((speed.Source == "strata_metrics" || speed.Source == "strata_timings") && (engine == string(catalog.EngineStrata) || engine == "strata-q4-lite")) ||
		((speed.Source == "basalt_metrics" || speed.Source == "basalt_timings") && engine == string(catalog.EngineBasalt))
}

func parseInferenceSpeed(raw string) *DeploymentInferenceSpeed {
	fields := strings.Split(raw, ",")
	if len(fields) != 3 || (fields[0] != "llamacpp_metrics" && fields[0] != "vllm_metrics" &&
		fields[0] != "strata_metrics" && fields[0] != "strata_timings" &&
		fields[0] != "basalt_metrics" && fields[0] != "basalt_timings") {
		return nil
	}
	rate := func(field string) *float64 {
		value, err := strconv.ParseFloat(field, 64)
		if err != nil || !validSpeed(&value) {
			return nil
		}
		return &value
	}
	gen, prompt := rate(fields[1]), rate(fields[2])
	if gen == nil && prompt == nil {
		return nil
	}
	return &DeploymentInferenceSpeed{Source: fields[0], GenerationTokensPerSecond: gen, PromptTokensPerSecond: prompt}
}

func (s *Service) latestLlamaResponseSpeed(ctx context.Context, deploymentID string) *DeploymentInferenceSpeed {
	return s.latestResponseSpeed(ctx, deploymentID, "llamacpp_response")
}

func (s *Service) latestResponseSpeed(ctx context.Context, deploymentID, source string) *DeploymentInferenceSpeed {
	var sample DeploymentInferenceSpeed
	err := s.store.Reader().QueryRowContext(ctx, `SELECT timings_prompt_tps, timings_generation_tps, timings_observed_at
		FROM gateway_requests WHERE timings_deployment_id = ?
		ORDER BY timings_observed_at DESC LIMIT 1`, deploymentID).Scan(
		&sample.PromptTokensPerSecond, &sample.GenerationTokensPerSecond, &sample.SampledAt)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) && ctx.Err() == nil {
			slog.Warn("读取部署的推理速度样本失败", "deployment_id", deploymentID, "error", err)
		}
		return nil
	}
	if _, err := time.Parse(time.RFC3339Nano, sample.SampledAt); err != nil {
		return nil
	}
	if !validSpeed(sample.PromptTokensPerSecond) {
		sample.PromptTokensPerSecond = nil
	}
	if !validSpeed(sample.GenerationTokensPerSecond) {
		sample.GenerationTokensPerSecond = nil
	}
	if sample.PromptTokensPerSecond == nil && sample.GenerationTokensPerSecond == nil {
		return nil
	}
	sample.Source = source
	return &sample
}

func validSpeed(rate *float64) bool {
	return rate != nil && *rate > 0 && !math.IsInf(*rate, 0) && !math.IsNaN(*rate)
}
