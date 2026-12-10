package gateway

import "testing"

func TestBuiltinSpeechDefaultsAndExplicitRequests(t *testing.T) {
	speed, steps, seed := 1.5, 8, int64(12)
	old := &RuntimeTuning{Voice: "温暖自然女声", ResponseFormat: "mp3", Speed: &speed, Steps: &steps, Seed: &seed, OverrideClient: true}
	kokoro := RouteTarget{ModelName: "hexgrad/Kokoro-82M", builtinAudio: true, Tuning: old}
	custom := RouteTarget{ModelName: "user/Kokoro-82M", Tuning: old}
	music := RouteTarget{ModelName: "MiniMaxAI/MiniMax-Music3", builtinAudio: true, Tuning: old}
	for _, tc := range []struct {
		target             RouteTarget
		voice, format      string
		speed, steps, seed bool
	}{
		{kokoro, "", "", true, false, false},
		{music, old.Voice, "", false, true, true},
		{custom, old.Voice, "mp3", true, true, true},
	} {
		cfg := compatibleAudioTuning(tc.target)
		if cfg.Voice != tc.voice || cfg.ResponseFormat != tc.format || (cfg.Speed != nil) != tc.speed || (cfg.Steps != nil) != tc.steps || (cfg.Seed != nil) != tc.seed {
			t.Fatalf("incorrect effective defaults for %s", tc.target.ModelName)
		}
	}
	if old.ResponseFormat != "mp3" || old.Voice != "温暖自然女声" || old.Steps == nil || old.Seed == nil {
		t.Fatal("modified stored tuning")
	}
	for _, tc := range []struct {
		target   RouteTarget
		p        map[string]any
		accepted bool
	}{
		{kokoro, map[string]any{"voice": "af_heart,zf_xiaobei", "response_format": "wav"}, true},
		{kokoro, map[string]any{"voice": old.Voice}, false},
		{music, map[string]any{"speed": 2.0}, false},
		{music, map[string]any{"voice": old.Voice, "steps": 8.0, "seed": 2.0}, true},
		{music, map[string]any{"response_format": "mp3"}, false},
		{custom, map[string]any{"response_format": "mp3"}, true},
	} {
		out, err := compatibleSpeechTargets([]RouteTarget{tc.target}, tc.p)
		if tc.accepted != (err == nil && len(out) == 1) {
			t.Errorf("target=%s payload=%v err=%v", tc.target.ModelName, tc.p, err)
		}
	}
	out, err := compatibleSpeechTargets([]RouteTarget{kokoro, custom}, map[string]any{"response_format": "mp3"})
	if err != nil || len(out) != 1 || out[0].builtinAudio {
		t.Fatal("mixed short-name request lost compatible custom target")
	}
}
