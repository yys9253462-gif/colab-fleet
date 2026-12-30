package gateway

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
)

const (
	// maxAudioInputRunes 与内置音频运行时 _AudReq.input 字符上限保持单一事实源对齐。
	maxAudioInputRunes = 8000
	// maxAudioInstructionsRunes 音频方言/风格/音色指令 instructions 的最大允许字符数。
	maxAudioInstructionsRunes = 1000
	minAudioSteps             = 1
	maxAudioSteps             = 200
	minAudioSeed              = 0
	maxAudioSeed              = math.MaxInt32
)

// extractStrictInt64 严格提取 JSON 整数值，兼容 json.Number 与整值浮点，拒绝字符串数字、小数、科学计数、布尔、非有限浮点与越界大数。
func extractStrictInt64(raw any) (int64, bool) {
	switch n := raw.(type) {
	case int:
		return int64(n), true
	case int64:
		return n, true
	case json.Number:
		s := strings.TrimSpace(n.String())
		if s == "" {
			return 0, false
		}
		if v, err := strconv.ParseInt(s, 10, 64); err == nil {
			return v, true
		}
		// 仅兼容纯十进制零小数部分字面量（如 30.0），严格拒绝非零小数、科学计数法与溢出大数。
		if !strings.ContainsAny(s, "eE") {
			if intPart, fracPart, ok := strings.Cut(s, "."); ok && intPart != "" && fracPart != "" {
				allZero := true
				for i := 0; i < len(fracPart); i++ {
					if fracPart[i] != '0' {
						allZero = false
						break
					}
				}
				if allZero {
					if v, err := strconv.ParseInt(intPart, 10, 64); err == nil {
						return v, true
					}
				}
			}
		}
		return 0, false
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n {
			return 0, false
		}
		if n < float64(math.MinInt64) || n >= float64(math.MaxInt64) {
			return 0, false
		}
		return int64(n), true
	default:
		return 0, false
	}
}

// isPrivateAudioReferenceField 识别仅允许由网关按已登记音色安全写入的私有参考音频字段。
func isPrivateAudioReferenceField(key string) bool {
	switch strings.ToLower(strings.TrimSpace(key)) {
	case "references", "ref_audio", "spk_audio_prompt":
		return true
	default:
		return false
	}
}

// stripPrivateAudioReferenceFields 剥离客户端传入的私有训练/克隆参考音频字段（含大小写变体），防止伪造直达上游。
func stripPrivateAudioReferenceFields(payload map[string]any) {
	for k := range payload {
		switch strings.ToLower(strings.TrimSpace(k)) {
		case "lora_id", "reference_audio_b64", "reference_text", "references", "ref_audio", "spk_audio_prompt":
			delete(payload, k)
		}
	}
}

func validateSpeechTarget(t RouteTarget, payload map[string]any) error {
	// 纵深防御：拒绝未经剥离直接传入的私有参考音频字段（含 Drama-3 references、ref_audio、spk_audio_prompt）。
	for k, v := range payload {
		if v != nil && isPrivateAudioReferenceField(k) {
			return errors.New("禁止直接传入私有参考音频字段，请先在「我的音色」登记后通过 voice 指定")
		}
	}
	if rawInput, exists := payload["input"]; exists && rawInput != nil {
		inputStr, ok := rawInput.(string)
		if !ok {
			return errors.New("合成文本 input 必须为字符串类型")
		}
		if utf8.RuneCountInString(inputStr) > maxAudioInputRunes {
			return fmt.Errorf("合成文本 input 长度超出 %d 字符上限", maxAudioInputRunes)
		}
	}
	// 合法放行 CosyVoice3 / MOSS-TTS 等模型的方言与风格指令 instructions 字段，并校验类型、长度与内置模型能力契约。
	var instStr string
	if rawInst, exists := payload["instructions"]; exists && rawInst != nil {
		var ok bool
		instStr, ok = rawInst.(string)
		if !ok {
			return errors.New("音频指令参数 instructions 必须为字符串类型")
		}
		if utf8.RuneCountInString(instStr) > maxAudioInstructionsRunes {
			return fmt.Errorf("音频指令参数 instructions 长度超出 %d 字符上限", maxAudioInstructionsRunes)
		}
	}
	var voice string
	if rawVoice, exists := payload["voice"]; exists && rawVoice != nil {
		v, ok := rawVoice.(string)
		if !ok {
			return errors.New("音色参数 voice 必须为字符串类型")
		}
		voice = v
	}
	if f := payload["response_format"]; f != nil {
		s, ok := f.(string)
		if !ok {
			return errors.New("音频格式必须是字符串")
		}
		if s != "" && strings.TrimSpace(s) == "" {
			return errors.New("音频格式不能为空白字符串")
		}
	}
	if v := payload["speed"]; v != nil {
		sp, ok := v.(float64)
		if !ok || math.IsNaN(sp) || math.IsInf(sp, 0) {
			return errors.New("语速必须是有效数字")
		}
	}
	for _, key := range []string{"steps", "num_inference_steps"} {
		if payload[key] == nil {
			continue
		}
		n, ok := extractStrictInt64(payload[key])
		if !ok {
			return errors.New("步数与种子必须为整数")
		}
		if n < minAudioSteps || n > maxAudioSteps {
			return fmt.Errorf("音频推理步数必须是 %d 至 %d 的整数", minAudioSteps, maxAudioSteps)
		}
	}
	if payload["seed"] != nil {
		n, ok := extractStrictInt64(payload[keySeed])
		if !ok {
			return errors.New("步数与种子必须为整数")
		}
		if n < minAudioSeed || n > maxAudioSeed {
			return fmt.Errorf("随机种子 seed 必须是 %d 至 %d 的整数", minAudioSeed, maxAudioSeed)
		}
	}
	if !t.builtinAudio {
		return nil
	}
	format, _ := payload["response_format"].(string)
	speed, ok := payload["speed"].(float64)
	if !ok {
		speed = 1
	}
	controls := catalog.BuiltinAudioControlsForBackend(t.ModelName, t.AudioBackend, t.PipelineKind)
	if err := controls.ValidateInstructions(instStr); err != nil {
		return err
	}
	return controls.Validate(voice, format, speed, payload["steps"] != nil || payload["num_inference_steps"] != nil, payload["seed"] != nil)
}

const keySeed = "seed"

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
	controls := catalog.BuiltinAudioControlsForBackend(t.ModelName, t.AudioBackend, t.PipelineKind)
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
	if !controls.SupportsInstructions() {
		cfg.Instructions = ""
	}
	return &cfg
}
