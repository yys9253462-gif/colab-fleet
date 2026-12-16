// 零依赖安全标记文本解析器（预计算代码块行数、支持流式按块增量复用与严格超链接协议校验）

export interface InlineNode {
  kind: "text" | "code" | "strong" | "em" | "del" | "link";
  text: string;
  href?: string;
}

export type MdBlock =
  | { kind: "code"; lang: string; code: string; lineCount: number; closed: boolean }
  | { kind: "heading"; level: number; nodes: InlineNode[] }
  | { kind: "hr" }
  | { kind: "blockquote"; lines: InlineNode[][] }
  | { kind: "ul"; items: InlineNode[][] }
  | { kind: "ol"; start: number; items: InlineNode[][] }
  | { kind: "table"; headers: InlineNode[][]; rows: InlineNode[][][] }
  | { kind: "paragraph"; lines: InlineNode[][] };

interface ParsedBlockEntry {
  block: MdBlock;
  startLine: number;
  endLine: number;
  selfClosed: boolean;
}

export interface MarkdownIncrementalState {
  normalized: string;
  lineCount: number;
  entries: ParsedBlockEntry[];
  blocks: MdBlock[];
}

function isSafeHttpUrl(raw: string): boolean {
  const trimmed = raw.trim();
  return /^https?:\/\/[^\s<>]+$/i.test(trimmed);
}

export function parseInline(input: string): InlineNode[] {
  const nodes: InlineNode[] = [];
  if (!input) return nodes;
  const pattern =
    /(`[^`\n]+`|\*\*[^*\n]+?\*\*|~~[^~\n]+?~~|\*[^*\n]+?\*|\[[^\]\n]+\]\((https?:\/\/[^\s)]+)\))/g;
  let lastIdx = 0;
  let match: RegExpExecArray | null = pattern.exec(input);
  while (match !== null) {
    if (match.index > lastIdx) {
      nodes.push({ kind: "text", text: input.slice(lastIdx, match.index) });
    }
    const token = match[0];
    if (token.startsWith("`") && token.endsWith("`")) {
      nodes.push({ kind: "code", text: token.slice(1, -1) });
    } else if (token.startsWith("**") && token.endsWith("**")) {
      nodes.push({ kind: "strong", text: token.slice(2, -2) });
    } else if (token.startsWith("~~") && token.endsWith("~~")) {
      nodes.push({ kind: "del", text: token.slice(2, -2) });
    } else if (token.startsWith("*") && token.endsWith("*")) {
      nodes.push({ kind: "em", text: token.slice(1, -1) });
    } else if (token.startsWith("[")) {
      const sepIdx = token.indexOf("](");
      const label = sepIdx > 1 ? token.slice(1, sepIdx) : token;
      const href = sepIdx > 1 ? token.slice(sepIdx + 2, -1) : "";
      if (isSafeHttpUrl(href)) {
        nodes.push({ kind: "link", text: label, href });
      } else {
        nodes.push({ kind: "text", text: token });
      }
    } else {
      nodes.push({ kind: "text", text: token });
    }
    lastIdx = match.index + token.length;
    match = pattern.exec(input);
  }
  if (lastIdx < input.length) {
    nodes.push({ kind: "text", text: input.slice(lastIdx) });
  }
  return nodes;
}

function splitTableRow(line: string): string[] {
  let clean = line.trim();
  if (clean.startsWith("|")) clean = clean.slice(1);
  if (clean.endsWith("|")) clean = clean.slice(0, -1);
  return clean.split("|").map((cell) => cell.trim());
}

function isTableSeparator(line: string): boolean {
  const trimmed = line.trim();
  if (!trimmed.includes("|") || !trimmed.includes("-")) return false;
  const cells = splitTableRow(trimmed);
  return cells.length > 0 && cells.every((c) => /^:?-{3,}:?$/.test(c));
}

function isBlockStarter(line: string, nextLine?: string): boolean {
  const t = line.trim();
  if (!t) return true;
  if (/^```/.test(t)) return true;
  if (/^#{1,6}\s+/.test(t)) return true;
  if (/^([-*_])\1{2,}$/.test(t)) return true;
  if (/^>\s?/.test(t)) return true;
  if (/^[-*+]\s+/.test(t)) return true;
  if (/^\d+\.\s+/.test(t)) return true;
  if (t.includes("|") && nextLine !== undefined && isTableSeparator(nextLine)) return true;
  return false;
}

function parseLinesRange(lines: string[], startIndex: number): ParsedBlockEntry[] {
  const entries: ParsedBlockEntry[] = [];
  let i = startIndex;

  while (i < lines.length) {
    const line = lines[i];
    const trimmed = line.trim();

    if (!trimmed) {
      i += 1;
      continue;
    }

    const blockStart = i;

    // 围栏代码块（兼容流式尚未闭合的代码块，预计算行数缓存于块对象）
    const fenceMatch = /^```([^\s`]*)/.exec(trimmed);
    if (fenceMatch) {
      const lang = fenceMatch[1] || "";
      const codeLines: string[] = [];
      let closed = false;
      i += 1;
      while (i < lines.length && !/^```\s*$/.test(lines[i].trim())) {
        codeLines.push(lines[i]);
        i += 1;
      }
      if (i < lines.length && /^```\s*$/.test(lines[i].trim())) {
        closed = true;
        i += 1;
      }
      const code = codeLines.join("\n");
      entries.push({
        block: {
          kind: "code",
          lang,
          code,
          lineCount: code ? codeLines.length : 0,
          closed
        },
        startLine: blockStart,
        endLine: i,
        selfClosed: closed
      });
      continue;
    }

    // 标题
    const headingMatch = /^(#{1,6})\s+(.+)$/.exec(trimmed);
    if (headingMatch) {
      i += 1;
      entries.push({
        block: {
          kind: "heading",
          level: Math.min(4, headingMatch[1].length),
          nodes: parseInline(headingMatch[2].trim())
        },
        startLine: blockStart,
        endLine: i,
        selfClosed: true
      });
      continue;
    }

    // 水平分割线
    if (/^([-*_])\1{2,}$/.test(trimmed)) {
      i += 1;
      entries.push({
        block: { kind: "hr" },
        startLine: blockStart,
        endLine: i,
        selfClosed: true
      });
      continue;
    }

    // 扩展表格
    if (trimmed.includes("|") && i + 1 < lines.length && isTableSeparator(lines[i + 1])) {
      const headers = splitTableRow(trimmed).map((cell) => parseInline(cell));
      i += 2;
      const rows: InlineNode[][][] = [];
      while (i < lines.length && lines[i].trim().includes("|") && !/^```/.test(lines[i].trim())) {
        const cells = splitTableRow(lines[i]);
        while (cells.length < headers.length) cells.push("");
        rows.push(cells.slice(0, headers.length).map((cell) => parseInline(cell)));
        i += 1;
      }
      entries.push({
        block: { kind: "table", headers, rows },
        startLine: blockStart,
        endLine: i,
        selfClosed: false
      });
      continue;
    }

    // 引用块
    if (/^>\s?/.test(trimmed)) {
      const qLines: InlineNode[][] = [];
      while (i < lines.length && /^>\s?/.test(lines[i].trim())) {
        qLines.push(parseInline(lines[i].trim().replace(/^>\s?/, "")));
        i += 1;
      }
      entries.push({
        block: { kind: "blockquote", lines: qLines },
        startLine: blockStart,
        endLine: i,
        selfClosed: false
      });
      continue;
    }

    // 无序列表
    if (/^[-*+]\s+/.test(trimmed)) {
      const items: InlineNode[][] = [];
      while (i < lines.length && /^\s*[-*+]\s+/.test(lines[i])) {
        items.push(parseInline(lines[i].replace(/^\s*[-*+]\s+/, "")));
        i += 1;
      }
      entries.push({
        block: { kind: "ul", items },
        startLine: blockStart,
        endLine: i,
        selfClosed: false
      });
      continue;
    }

    // 有序列表
    const olFirst = /^\s*(\d+)\.\s+(.+)$/.exec(line);
    if (olFirst) {
      const start = Math.max(1, Number(olFirst[1]) || 1);
      const items: InlineNode[][] = [];
      while (i < lines.length) {
        const m = /^\s*\d+\.\s+(.+)$/.exec(lines[i]);
        if (!m) break;
        items.push(parseInline(m[1]));
        i += 1;
      }
      entries.push({
        block: { kind: "ol", start, items },
        startLine: blockStart,
        endLine: i,
        selfClosed: false
      });
      continue;
    }

    // 普通段落
    const pLines: InlineNode[][] = [];
    while (i < lines.length) {
      if (pLines.length > 0 && isBlockStarter(lines[i], lines[i + 1])) break;
      pLines.push(parseInline(lines[i]));
      i += 1;
    }
    entries.push({
      block: { kind: "paragraph", lines: pLines },
      startLine: blockStart,
      endLine: i,
      selfClosed: false
    });
  }

  return entries;
}

export function parseMarkdown(raw: string): MdBlock[] {
  const normalized = (raw || "").replace(/\r\n?/g, "\n");
  if (!normalized) return [];
  const lines = normalized.split("\n");
  return parseLinesRange(lines, 0).map((entry) => entry.block);
}

// 流式追加场景按已稳定闭合的块前缀增量复用，避免长文每帧全量重解析。
export function parseMarkdownIncremental(
  raw: string,
  prev: MarkdownIncrementalState | null
): MarkdownIncrementalState {
  const normalized = (raw || "").replace(/\r\n?/g, "\n");
  if (!normalized) {
    return { normalized: "", lineCount: 0, entries: [], blocks: [] };
  }
  if (prev && prev.normalized === normalized) {
    return prev;
  }
  const lines = normalized.split("\n");
  if (prev && prev.normalized && normalized.startsWith(prev.normalized) && prev.entries.length > 0) {
    let reuseCount = 0;
    for (let idx = 0; idx < prev.entries.length; idx += 1) {
      const entry = prev.entries[idx];
      const maxSafeEnd = entry.selfClosed ? prev.lineCount - 1 : prev.lineCount - 2;
      if (entry.endLine <= maxSafeEnd) {
        reuseCount = idx + 1;
      } else {
        break;
      }
    }
    if (reuseCount > 0) {
      const keptEntries = prev.entries.slice(0, reuseCount);
      const resumeLine = keptEntries[keptEntries.length - 1].endLine;
      const tailEntries = parseLinesRange(lines, resumeLine);
      const entries = [...keptEntries, ...tailEntries];
      return {
        normalized,
        lineCount: lines.length,
        entries,
        blocks: entries.map((entry) => entry.block)
      };
    }
  }
  const entries = parseLinesRange(lines, 0);
  return {
    normalized,
    lineCount: lines.length,
    entries,
    blocks: entries.map((entry) => entry.block)
  };
}
