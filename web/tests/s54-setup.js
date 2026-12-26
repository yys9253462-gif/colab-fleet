import * as stopReceipts from "../src/shared/api/stopReceipts.ts";
// 第 54 轮前端行为回归测试公用装载器（支持单文件组件脚本运行与服务端渲染断言）
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { runInNewContext } from "node:vm";
import ts from "typescript";
import * as vue from "vue";
import * as safeStorageUtil from "../src/shared/utils/safeStorage.ts";
import { parse as parseSfc, compileTemplate } from "vue/compiler-sfc";
import { renderToString } from "vue/server-renderer";

export const readSrc = (rel) => readFileSync(new URL("../src/" + rel, import.meta.url), "utf8");

export const iconStub = vue.defineComponent({ name: "IconStub", render: () => null });
export const iconProxy = new Proxy({}, { get: () => iconStub });

export const passthroughComponent = (name) =>
  vue.defineComponent({
    name,
    inheritAttrs: false,
    setup(_, { slots, attrs }) {
      return () => vue.h("div", { "data-stub": name, ...attrs }, slots.default ? slots.default() : []);
    }
  });

export class FakeApiError extends Error {
  constructor(status, message, detail = message) {
    super(message);
    this.status = status;
    this.detail = detail;
  }
}

export const flushMicrotasks = () => new Promise((resolve) => setImmediate(resolve));

export function makeFakeMutation() {
  return (opts) => {
    const isPending = vue.ref(false);
    const data = vue.ref(undefined);
    const variables = vue.ref(undefined);
    return {
      isPending,
      data,
      variables,
      mutationFn: opts.mutationFn,
      onSuccess: opts.onSuccess,
      onError: opts.onError,
      onSettled: opts.onSettled,
      async mutate(vars) {
        variables.value = vars;
        isPending.value = true;
        try {
          const res = await opts.mutationFn(vars);
          data.value = res;
          await opts.onSuccess?.(res, vars);
          await opts.onSettled?.(res, null, vars);
          return res;
        } catch (err) {
          await opts.onError?.(err, vars);
          await opts.onSettled?.(undefined, err, vars);
          return undefined;
        } finally {
          isPending.value = false;
        }
      }
    };
  };
}

export function runTranspiled(code, imports = {}, globals = {}) {
  const exports = {};
  const { outputText } = ts.transpileModule(code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022, module: ts.ModuleKind.CommonJS }
  });
  runInNewContext(outputText, {
    console,
    Date,
    Math,
    Number,
    String,
    Array,
    Object,
    Set,
    Map,
    RegExp,
    Error,
    Promise,
    URL,
    URLSearchParams,
    Blob,
    DOMException,
    Event,
    EventTarget,
    AbortController,
    AbortSignal,
    TextEncoder,
    Uint8Array,
    crypto: globalThis.crypto,
    performance,
    setTimeout,
    clearTimeout,
    setInterval,
    clearInterval,
    ...globals,
    exports,
    require(name) {
      if (Object.hasOwn(imports, name)) return imports[name];
      if (name === "@/shared/api/stopReceipts") return stopReceipts;
      if (name === "@/shared/utils/safeStorage") return safeStorageUtil;
      if (name === "@/shared/lazyModule") return { lazyModule: (_n, load) => load };
      if (name === "@/shared/stores/authStore") return { useAuthStore: () => vue.reactive({ runtimeMode: "live" }) };
      if (name === "lucide-vue-next") return iconProxy;
      if (name.endsWith(".css")) return {};
      if (name.endsWith(".vue")) return passthroughComponent(name.split("/").pop());
      throw new Error("行为测试未提供依赖：" + name);
    }
  });
  return exports;
}

export function loadTs(rel, imports = {}, globals = {}) {
  return runTranspiled(readSrc(rel), imports, globals);
}

export function loadSfcSetup(rel, extraExportNames = [], imports = {}, globals = {}) {
  const raw = readSrc(rel);
  const { descriptor } = parseSfc(raw, { filename: rel });
  const scriptContent = descriptor.scriptSetup?.content ?? descriptor.script?.content ?? "";
  const exportLine = extraExportNames.length ? `\nexport { ${extraExportNames.join(", ")} };\n` : "";
  return runTranspiled(scriptContent + exportLine, imports, globals);
}

export async function renderSfcWithSetup(rel, setupBindings, propsData = {}, components = {}) {
  const raw = readSrc(rel);
  const { descriptor } = parseSfc(raw, { filename: rel });
  const compiled = compileTemplate({
    source: descriptor.template.content,
    filename: rel,
    id: rel,
    ssr: false,
    compilerOptions: { mode: "function", expressionPlugins: ["typescript"] }
  });
  assert.equal(compiled.errors.length, 0, `模板编译失败(${rel}): ${compiled.errors.join("; ")}`);
  const { outputText: jsRenderCode } = ts.transpileModule(compiled.code, {
    compilerOptions: { target: ts.ScriptTarget.ES2022 }
  });
  const renderFn = new Function("Vue", jsRenderCode)(vue);
  const app = vue.createSSRApp(
    vue.defineComponent({
      components,
      props: Object.keys(propsData),
      setup() {
        return setupBindings;
      },
      render: renderFn
    }),
    propsData
  );
  app.config.warnHandler = () => {};
  return renderToString(app);
}
