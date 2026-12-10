// 统一网关试验场多模态异常分级中文排障助手与 Base64 安全 Blob 转换工具

export type PlaygroundErrorAction = "issue_key" | "change_key" | "deploy_model" | "retry" | "none";

export interface PlaygroundErrorGuide {
  kind: "missing_key" | "auth_invalid" | "no_model" | "timeout_or_busy" | "generic";
  hint: string;
  action: PlaygroundErrorAction;
  actionLabel: string;
}

/** 按 HTTP 状态码与中文/英文错误特征生成分级排障建议与一键补救动作 */
export function classifyPlaygroundError(statusCode: number, message: string): PlaygroundErrorGuide {
  const text = (message || "").toLowerCase();

  if (statusCode === 401 || statusCode === 403 || /(unauthorized|invalid.*api.?key|密钥无效|鉴权失败|未授权|作用域|权限不足|已停用)/.test(text)) {
    return {
      kind: "auth_invalid",
      hint: "当前密钥可能已吊销、写错或缺少该模态授权作用域，建议更换或重新签发全权限会话密钥。",
      action: "change_key",
      actionLabel: "更换 / 重签密钥"
    };
  }

  if (
    statusCode === 404 ||
    statusCode === 503 ||
    /(model.?not.?found|no.?available|没有在线|尚未就绪|未找到.*模型|服务不可用|暂不可用|已停服|熔断)/.test(text)
  ) {
    return {
      kind: "no_model",
      hint: "当前没有匹配的在线推理实例承接该模型或模态，请先在模型广场部署或切选顶部已有在线模型。",
      action: "deploy_model",
      actionLabel: "去广场部署模型"
    };
  }

  if (
    statusCode === 408 ||
    statusCode === 429 ||
    statusCode === 502 ||
    statusCode === 504 ||
    /(timeout|timed out|限流|rate.?limit|502|504|gateway|连接中断|网络|failed to fetch|忙碌)/.test(text)
  ) {
    return {
      kind: "timeout_or_busy",
      hint: "云端节点可能正处于模型冷加载、高并发排队或短时网络抖动，稍候几秒点击重试通常即可恢复。",
      action: "retry",
      actionLabel: "一键重试"
    };
  }

  return {
    kind: "generic",
    hint: "可微调参数或提示词后直接点击重试。",
    action: "retry",
    actionLabel: "重新尝试"
  };
}

/** 将 Base64（含或不含 data: 前缀）转为轻量浏览器 Blob URL，显著降低大媒体字符串驻留内存 */
export function decodeBase64ToBlobUrl(b64: string, defaultMime: string): string {
  let mime = defaultMime;
  let pure = b64;
  if (b64.startsWith("data:")) {
    const commaIdx = b64.indexOf(",");
    if (commaIdx !== -1) {
      const header = b64.slice(5, commaIdx);
      const semiIdx = header.indexOf(";");
      if (semiIdx > 0) mime = header.slice(0, semiIdx);
      pure = b64.slice(commaIdx + 1);
    }
  }
  const bin = window.atob(pure);
  const bytes = new Uint8Array(bin.length);
  for (let i = 0; i < bin.length; i += 1) {
    bytes[i] = bin.charCodeAt(i);
  }
  return URL.createObjectURL(new Blob([bytes], { type: mime }));
}
