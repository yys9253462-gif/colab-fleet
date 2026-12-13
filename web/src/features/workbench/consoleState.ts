type Language = "bash" | "python";

export function isOnline(status?: string) {
  return status === "running" || status === "warm";
}

export function heartbeatExpired(lastPacketAt: number, now: number) {
  return now - lastPacketAt >= 45_000;
}

export function canReconnect(status: number) {
  return ![401, 403, 1000, 1008, 4401, 4403].includes(status);
}

export function commandLanguage(value: Language, shortcut: boolean | Language): Language {
  if (shortcut === true) return "bash";
  if (shortcut === "bash" || shortcut === "python") return shortcut;
  return value;
}

// 书签接口没有语言字段。独立的首行注释与旧客户端兼容，编辑和执行时剥离。
// 旧版书签只按首行语言声明或已有特征识别，不改写原有存档。
export function decodeSnippet(raw: string): { command: string; language: Language } {
  const marker = /^# nexus-language: (bash|python)\r?\n/.exec(raw);
  if (marker) return { command: raw.slice(marker[0].length), language: marker[1] === "python" ? "python" : "bash" };
  const python = /^#!.*\bpython[\d.]*\b/.test(raw) ||
    (!raw.startsWith("#!") && /^(?:import\s|from\s|print\(|def\s|class\s)/m.test(raw));
  return { command: raw, language: python ? "python" : "bash" };
}

export function encodeSnippet(command: string, language: Language) {
  return "# nexus-language: " + language + "\n" + command;
}
