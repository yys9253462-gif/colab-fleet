// 零依赖八语言线性词法语法着色引擎（纯 TypeScript O(n) 扫描，供 Vue 模板节点安全渲染，绝不拼接 HTML 字符串）

export type HighlightLang =
  | "python"
  | "javascript"
  | "typescript"
  | "go"
  | "bash"
  | "json"
  | "sql"
  | "yaml"
  | "plain";

export type CodeTokenKind =
  | "plain"
  | "keyword"
  | "string"
  | "comment"
  | "number"
  | "func"
  | "property"
  | "type";

export interface CodeToken {
  kind: CodeTokenKind;
  text: string;
}

export const TOKEN_COLOR_CLASS: Record<CodeTokenKind, string> = {
  plain: "text-slate-100",
  keyword: "text-violet-300 font-medium",
  string: "text-emerald-300",
  comment: "text-slate-500 italic",
  number: "text-amber-300",
  func: "text-sky-300",
  property: "text-cyan-300",
  type: "text-indigo-300"
};

const LANG_ALIAS_MAP: Record<string, { id: HighlightLang; label: string }> = {
  py: { id: "python", label: "Python" },
  python: { id: "python", label: "Python" },
  python3: { id: "python", label: "Python" },
  js: { id: "javascript", label: "JavaScript" },
  jsx: { id: "javascript", label: "JSX" },
  mjs: { id: "javascript", label: "JavaScript" },
  cjs: { id: "javascript", label: "JavaScript" },
  javascript: { id: "javascript", label: "JavaScript" },
  ts: { id: "typescript", label: "TypeScript" },
  tsx: { id: "typescript", label: "TSX" },
  mts: { id: "typescript", label: "TypeScript" },
  typescript: { id: "typescript", label: "TypeScript" },
  go: { id: "go", label: "Go" },
  golang: { id: "go", label: "Go" },
  sh: { id: "bash", label: "Bash" },
  bash: { id: "bash", label: "Bash" },
  shell: { id: "bash", label: "Shell" },
  zsh: { id: "bash", label: "Zsh" },
  curl: { id: "bash", label: "cURL" },
  console: { id: "bash", label: "终端命令" },
  json: { id: "json", label: "JSON" },
  jsonc: { id: "json", label: "JSON" },
  sql: { id: "sql", label: "SQL" },
  postgres: { id: "sql", label: "PostgreSQL" },
  postgresql: { id: "sql", label: "PostgreSQL" },
  mysql: { id: "sql", label: "MySQL" },
  sqlite: { id: "sql", label: "SQLite" },
  yml: { id: "yaml", label: "YAML" },
  yaml: { id: "yaml", label: "YAML" }
};

export function normalizeCodeLang(raw?: string | null): { id: HighlightLang; label: string } {
  const clean = (raw || "").trim().toLowerCase();
  if (!clean) return { id: "plain", label: "代码片段" };
  const known = LANG_ALIAS_MAP[clean];
  if (known) return known;
  return { id: "plain", label: clean.toUpperCase().slice(0, 16) };
}

const KEYWORDS_BY_LANG: Record<HighlightLang, Set<string>> = {
  python: new Set([
    "and", "as", "assert", "async", "await", "break", "class", "continue", "def", "del",
    "elif", "else", "except", "False", "finally", "for", "from", "global", "if", "import",
    "in", "is", "lambda", "None", "nonlocal", "not", "or", "pass", "raise", "return",
    "True", "try", "while", "with", "yield", "match", "case"
  ]),
  javascript: new Set([
    "async", "await", "break", "case", "catch", "class", "const", "continue", "debugger",
    "default", "delete", "do", "else", "export", "extends", "false", "finally", "for",
    "from", "function", "if", "import", "in", "instanceof", "let", "new", "null", "of",
    "return", "static", "super", "switch", "this", "throw", "true", "try", "typeof",
    "undefined", "var", "void", "while", "yield"
  ]),
  typescript: new Set([
    "abstract", "as", "async", "await", "break", "case", "catch", "class", "const", "continue",
    "declare", "default", "delete", "do", "else", "enum", "export", "extends", "false",
    "finally", "for", "from", "function", "if", "implements", "import", "in", "infer",
    "instanceof", "interface", "is", "keyof", "let", "module", "namespace", "never", "new",
    "null", "of", "override", "private", "protected", "public", "readonly", "return",
    "satisfies", "static", "super", "switch", "this", "throw", "true", "try", "type",
    "typeof", "undefined", "unknown", "var", "void", "while", "yield"
  ]),
  go: new Set([
    "break", "case", "chan", "const", "continue", "default", "defer", "else", "fallthrough",
    "false", "for", "func", "go", "goto", "if", "import", "interface", "iota", "map",
    "nil", "package", "range", "return", "select", "struct", "switch", "true", "type", "var"
  ]),
  bash: new Set([
    "if", "then", "else", "elif", "fi", "for", "in", "do", "done", "while", "until",
    "case", "esac", "function", "return", "local", "export", "unset", "readonly", "source",
    "set", "exit", "true", "false"
  ]),
  json: new Set(["true", "false", "null"]),
  sql: new Set([
    "SELECT", "FROM", "WHERE", "INSERT", "INTO", "VALUES", "UPDATE", "SET", "DELETE",
    "CREATE", "ALTER", "DROP", "TABLE", "INDEX", "VIEW", "JOIN", "LEFT", "RIGHT", "INNER",
    "OUTER", "FULL", "ON", "AS", "AND", "OR", "NOT", "IN", "IS", "NULL", "LIKE", "ILIKE",
    "BETWEEN", "EXISTS", "CASE", "WHEN", "THEN", "ELSE", "END", "GROUP", "BY", "ORDER",
    "ASC", "DESC", "HAVING", "LIMIT", "OFFSET", "UNION", "ALL", "DISTINCT", "PRIMARY",
    "KEY", "FOREIGN", "REFERENCES", "DEFAULT", "CONSTRAINT", "WITH", "RETURNING", "TRUE", "FALSE"
  ]),
  yaml: new Set(["true", "false", "null", "yes", "no", "on", "off"]),
  plain: new Set(["true", "false", "null", "None", "True", "False"])
};

const BASH_BUILTINS = new Set([
  "curl", "wget", "echo", "printf", "cat", "grep", "awk", "sed", "head", "tail", "ls",
  "cd", "pwd", "mkdir", "rm", "cp", "mv", "chmod", "chown", "find", "du", "df", "free",
  "ps", "ss", "netstat", "kill", "nvidia-smi", "python", "python3", "pip", "pip3", "git",
  "docker", "node", "npm", "pnpm", "go", "uv", "uvicorn", "vllm", "llama-server"
]);

const GO_BUILTIN_TYPES = new Set([
  "any", "bool", "byte", "error", "float32", "float64", "int", "int8", "int16", "int32",
  "int64", "rune", "string", "uint", "uint8", "uint16", "uint32", "uint64", "uintptr"
]);

function isIdentStart(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return (c >= 65 && c <= 90) || (c >= 97 && c <= 122) || c === 95 || c === 36;
}

function isIdentPart(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return (
    (c >= 65 && c <= 90) ||
    (c >= 97 && c <= 122) ||
    (c >= 48 && c <= 57) ||
    c === 95 ||
    c === 36
  );
}

function isDigit(ch: string): boolean {
  const c = ch.charCodeAt(0);
  return c >= 48 && c <= 57;
}

function pushToken(out: CodeToken[], kind: CodeTokenKind, text: string): void {
  if (!text) return;
  const prev = out[out.length - 1];
  if (prev && prev.kind === kind) {
    prev.text += text;
  } else {
    out.push({ kind, text });
  }
}

function scanQuoted(line: string, start: number, quote: string): number {
  let i = start + 1;
  while (i < line.length) {
    const ch = line[i];
    if (ch === "\\" && quote !== "'") {
      i += 2;
      continue;
    }
    if (ch === quote) {
      return i + 1;
    }
    i += 1;
  }
  return line.length;
}

function tokenizeLine(
  line: string,
  lang: HighlightLang,
  inBlockComment: boolean
): { tokens: CodeToken[]; inBlockComment: boolean } {
  const tokens: CodeToken[] = [];
  const keywords = KEYWORDS_BY_LANG[lang];
  const n = line.length;
  let i = 0;
  let blockComment = inBlockComment;

  // 若延续上一行块注释（/* ... */）
  if (blockComment) {
    const endIdx = line.indexOf("*/");
    if (endIdx === -1) {
      pushToken(tokens, "comment", line);
      return { tokens, inBlockComment: true };
    }
    pushToken(tokens, "comment", line.slice(0, endIdx + 2));
    i = endIdx + 2;
    blockComment = false;
  }

  // YAML 键名快速前置扫描（如 `  model_id: "xxx"`）
  if (lang === "yaml") {
    const yamlKeyMatch = /^(\s*(?:-\s+)?)([A-Za-z0-9_.-]+)(\s*:)(.*)$/.exec(line);
    if (yamlKeyMatch && !line.trimStart().startsWith("#")) {
      pushToken(tokens, "plain", yamlKeyMatch[1]);
      pushToken(tokens, "property", yamlKeyMatch[2]);
      pushToken(tokens, "plain", yamlKeyMatch[3]);
      i = yamlKeyMatch[1].length + yamlKeyMatch[2].length + yamlKeyMatch[3].length;
    }
  }

  while (i < n) {
    const ch = line[i];
    const next = i + 1 < n ? line[i + 1] : "";

    // 行尾注释
    if (
      (ch === "#" && (lang === "python" || lang === "bash" || lang === "yaml" || lang === "plain")) ||
      (ch === "/" && next === "/" && (lang === "javascript" || lang === "typescript" || lang === "go" || lang === "json" || lang === "plain")) ||
      (ch === "-" && next === "-" && lang === "sql")
    ) {
      pushToken(tokens, "comment", line.slice(i));
      break;
    }

    // C 风格块注释 /* ... */
    if (
      ch === "/" &&
      next === "*" &&
      (lang === "javascript" || lang === "typescript" || lang === "go" || lang === "sql")
    ) {
      const endIdx = line.indexOf("*/", i + 2);
      if (endIdx === -1) {
        pushToken(tokens, "comment", line.slice(i));
        blockComment = true;
        break;
      }
      pushToken(tokens, "comment", line.slice(i, endIdx + 2));
      i = endIdx + 2;
      continue;
    }

    // 字符串字面量（双引号、单引号、反引号）
    if (ch === '"' || ch === "'" || (ch === "`" && (lang === "javascript" || lang === "typescript" || lang === "go" || lang === "bash"))) {
      const end = scanQuoted(line, i, ch);
      const rawStr = line.slice(i, end);
      if (lang === "json") {
        // JSON 键名后紧跟冒号高亮为属性青色
        let look = end;
        while (look < n && (line[look] === " " || line[look] === "\t")) look += 1;
        pushToken(tokens, line[look] === ":" ? "property" : "string", rawStr);
      } else {
        pushToken(tokens, "string", rawStr);
      }
      i = end;
      continue;
    }

    // Python 装饰器 @xxx
    if (ch === "@" && lang === "python" && next && isIdentStart(next)) {
      let j = i + 1;
      while (j < n && (isIdentPart(line[j]) || line[j] === ".")) j += 1;
      pushToken(tokens, "property", line.slice(i, j));
      i = j;
      continue;
    }

    // Bash 变量 $VAR / ${VAR} 与短长选项 -H / --data-raw
    if (lang === "bash") {
      if (ch === "$" && next) {
        if (next === "{") {
          const close = line.indexOf("}", i + 2);
          const end = close === -1 ? n : close + 1;
          pushToken(tokens, "property", line.slice(i, end));
          i = end;
          continue;
        }
        if (isIdentStart(next) || isDigit(next) || next === "?" || next === "@") {
          let j = i + 2;
          while (j < n && isIdentPart(line[j])) j += 1;
          pushToken(tokens, "property", line.slice(i, j));
          i = j;
          continue;
        }
      }
      if (ch === "-" && (i === 0 || line[i - 1] === " " || line[i - 1] === "\t") && /[A-Za-z-]/.test(next)) {
        let j = i + 1;
        while (j < n && /[A-Za-z0-9_-]/.test(line[j])) j += 1;
        pushToken(tokens, "property", line.slice(i, j));
        i = j;
        continue;
      }
    }

    // 数字字面量
    if (isDigit(ch) && (i === 0 || !isIdentPart(line[i - 1]))) {
      let j = i + 1;
      while (j < n && /[0-9a-fA-FxXoObB._eE]/.test(line[j])) j += 1;
      pushToken(tokens, "number", line.slice(i, j));
      i = j;
      continue;
    }

    // 标识符 / 关键字 / 类型 / 函数名
    if (isIdentStart(ch)) {
      let j = i + 1;
      while (j < n && (isIdentPart(line[j]) || (lang === "bash" && line[j] === "-"))) j += 1;
      const word = line.slice(i, j);

      let look = j;
      while (look < n && line[look] === " ") look += 1;
      const followedByParen = look < n && line[look] === "(";
      const lookupWord = lang === "sql" ? word.toUpperCase() : word;

      if (keywords.has(lookupWord)) {
        const isBoolOrNull =
          word === "true" || word === "false" || word === "null" ||
          word === "True" || word === "False" || word === "None" || word === "nil" ||
          lookupWord === "TRUE" || lookupWord === "FALSE" || lookupWord === "NULL";
        pushToken(tokens, isBoolOrNull ? "number" : "keyword", word);
      } else if (lang === "bash" && BASH_BUILTINS.has(word)) {
        pushToken(tokens, "func", word);
      } else if (lang === "go" && GO_BUILTIN_TYPES.has(word)) {
        pushToken(tokens, "type", word);
      } else if (followedByParen) {
        pushToken(tokens, "func", word);
      } else if (
        (lang === "typescript" || lang === "javascript" || lang === "python" || lang === "go") &&
        /^[A-Z][A-Za-z0-9_]*$/.test(word) &&
        word.length > 1
      ) {
        pushToken(tokens, "type", word);
      } else {
        pushToken(tokens, "plain", word);
      }
      i = j;
      continue;
    }

    // 其余符号按普通文本合并
    pushToken(tokens, "plain", ch);
    i += 1;
  }

  return { tokens, inBlockComment: blockComment };
}

/** 将整段源码按行分词，返回安全的纯数据词元二维数组（供 Vue 模板循环渲染） */
export function highlightCodeLines(code: string, rawLang?: string | null): CodeToken[][] {
  const { id: lang } = normalizeCodeLang(rawLang);
  const rawLines = (code || "").replace(/\r\n?/g, "\n").split("\n");
  const result: CodeToken[][] = [];
  let inBlockComment = false;

  for (const line of rawLines) {
    const { tokens, inBlockComment: nextBlock } = tokenizeLine(line, lang, inBlockComment);
    inBlockComment = nextBlock;
    result.push(tokens);
  }
  return result;
}
