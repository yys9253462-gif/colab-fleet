package gateway

import (
	"errors"
	"strings"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

func validateSpeechTarget(t RouteTarget, payload map[string]any) error {
	var voice string
	if rawVoice, exists := payload["voice"]; exists && rawVoice != nil {
		v, ok := rawVoice.(string)
		if !ok {
			return errors.New("音色参数 voice 必须为字符串类型")
		}
		voice = v
	}
	if !t.builtinAudio {
		return nil
	}
	format, _ := payload["response_format"].(string)
	speed, ok := payload["speed"].(float64)
	if !ok {
		speed = 1
	}
	controls := catalog.BuiltinAudioControls(t.ModelName)
	return controls.Validate(voice, format, speed, payload["steps"] != nil || payload["num_inference_steps"] != nil, payload["seed"] != nil)
}

func compatibleSpeechTargets(targets []RouteTarget, payload map[string]any) ([]RouteTarget, error) {
	var unsupported error
	eligible := targets[:0]
	for _, t := range targets {
		if err := validateSpeechTarget(t, payload); err != nil {
			unsupported = err
			continue
		}
		eligible = append(eligible, t)
	}
	if len(eligible) == 0 {
		return nil, unsupported
	}
	return eligible, nil
}

// Ignore obsolete deployment defaults when forwarding without modifying the saved profile.
func compatibleAudioTuning(t RouteTarget) *RuntimeTuning {
	if !t.builtinAudio || t.Tuning == nil {
		return t.Tuning
	}
	cfg := *t.Tuning
	controls := catalog.BuiltinAudioControls(t.ModelName)
	if !strings.EqualFold(strings.TrimSpace(cfg.ResponseFormat), "wav") {
		cfg.ResponseFormat = ""
	}
	if !controls.AcceptsVoice(cfg.Voice) {
		cfg.Voice = ""
	}
	if !controls.Speed {
		cfg.Speed = nil
	}
	if !controls.Steps {
		cfg.Steps = nil
	}
	if !controls.Seed {
		cfg.Seed = nil
	}
	return &cfg
}
