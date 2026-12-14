import { readFileSync, readdirSync } from "node:fs";
import { fileURLToPath } from "node:url";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";

const root = fileURLToPath(new URL("../src/", import.meta.url));
const files = readdirSync(root, { recursive: true });
export function source(name) {
  const matches = files.filter(f => f.split(/[\\/]/).at(-1) === name);
  if (matches.length !== 1) throw Error(name);
  return readFileSync(root + matches[0], "utf8");
}

// 取真实组合逻辑执行，仅替换网络、生命周期和未涉及的页面状态。
export function section(name, from, to, bindings, result) {
  const src = source(name);
  const i = src.indexOf(from);
  const j = src.indexOf(to, i + from.length);
  if (i < 0 || j < 0) throw Error(name + " 缺少测试区段 " + from + " … " + to);
  return execute(src.slice(i,j), bindings, result);
}

export function execute(src, bindings, result) {
  const { outputText } = ts.transpileModule(src + "\n;Object.assign(exports, {" + result + "})", {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  const exports = {};
  runInNewContext(outputText, {
    ...vue, Date, Error, Promise, URL, AbortController, DOMException, performance, setTimeout, clearTimeout,
    ...bindings, exports
  });
  return exports;
}
