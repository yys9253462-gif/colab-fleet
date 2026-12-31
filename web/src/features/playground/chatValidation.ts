// 统一对话试验场采样参数范围常量与发送前严格校验函数（杜绝超上限与小数静默取整，与 chatReply 同源）
export {
  CHAT_MAX_TOKENS_MIN,
  CHAT_MAX_TOKENS_MAX,
  validateMaxTokensInput,
  type MaxTokensValidationResult
} from "./chatReply";
