// 音色标识和语言分组来自 Kokoro-82M 同一版本的 voices/*.pt 和 VOICES.md。
// https://huggingface.co/hexgrad/Kokoro-82M/blob/f3ff3571791e39611d31c381e3a41a3af07b4987/VOICES.md
function speakerGroup(label: string, identifiers: string[]) {
  const speakers = identifiers.map(value => {
    const [prefix, name] = value.split("_");
    const shortName = name.charAt(0).toUpperCase() + name.slice(1);
    const gender = prefix.endsWith("f") ? "女声" : "男声";
    return { value, label: `${shortName}（${gender}）` };
  });
  return { label, speakers };
}

export const kokoroSpeakerGroups = [
  speakerGroup("普通话", [
    "zf_xiaobei", "zf_xiaoni", "zf_xiaoxiao", "zf_xiaoyi",
    "zm_yunjian", "zm_yunxi", "zm_yunxia", "zm_yunyang"
  ]),
  speakerGroup("美式英语", [
    "af_alloy", "af_aoede", "af_bella", "af_heart", "af_jessica", "af_kore",
    "af_nicole", "af_nova", "af_river", "af_sarah", "af_sky",
    "am_adam", "am_echo", "am_eric", "am_fenrir", "am_liam", "am_michael",
    "am_onyx", "am_puck", "am_santa"
  ]),
  speakerGroup("英式英语", [
    "bf_alice", "bf_emma", "bf_isabella", "bf_lily",
    "bm_daniel", "bm_fable", "bm_george", "bm_lewis"
  ]),
  speakerGroup("日语", ["jf_alpha", "jf_gongitsune", "jf_nezumi", "jf_tebukuro", "jm_kumo"]),
  speakerGroup("西班牙语", ["ef_dora", "em_alex", "em_santa"]),
  speakerGroup("法语", ["ff_siwis"]),
  speakerGroup("印地语", ["hf_alpha", "hf_beta", "hm_omega", "hm_psi"]),
  speakerGroup("意大利语", ["if_sara", "im_nicola"]),
  speakerGroup("巴西葡萄牙语", ["pf_dora", "pm_alex", "pm_santa"])
];
