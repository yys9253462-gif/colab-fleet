// 第 55 轮 M28-05 回归测试：sanitizeEmbeddedTechnicalTail 将解析与参数校验类英文尾串精确译为中文原因，不再误译为「底层连接异常」
import test from "node:test";
import assert from "node:assert/strict";
import { formatFriendlyError, translateHttpError } from "../src/shared/utils/friendlyErrors.ts";

test("S55 M28-05：长中文业务报错末尾附带解析或参数校验英文尾串时，不得误译为底层连接异常", () => {
  const parseDetail =
    "读取或导入当前节点配置快照失败，请核对文件结构与字段内容：invalid character '}' looking for beginning of value";
  const translatedParse = translateHttpError(400, { detail: parseDetail });
  assert.doesNotMatch(translatedParse, /底层连接异常/, "JSON 解析报错绝不能误译为底层连接异常");
  assert.doesNotMatch(translatedParse, /invalid character/i, "底层英文解析尾串应翻译为中文");
  assert.match(translatedParse, /格式解析失败/, "JSON 语法/反序列化尾串应明确提示格式解析失败");
  assert.match(translatedParse, /读取或导入当前节点配置快照失败/, "应保留完整中文业务提示前缀");

  const unmarshalDetail =
    "同步云端节点元数据及任务检查点失败，请核对最新配置格式：json: cannot unmarshal number into Go struct field";
  const translatedUnmarshal = translateHttpError(422, { detail: unmarshalDetail });
  assert.doesNotMatch(translatedUnmarshal, /底层连接异常/, "unmarshal 解析报错绝不能误译为底层连接异常");
  assert.doesNotMatch(translatedUnmarshal, /unmarshal/i);
  assert.match(translatedUnmarshal, /格式解析失败/);

  const syntaxDetail =
    "加载自定义工作流模板与启动参数定义失败，请检查模板内容：syntax error near unexpected token";
  const translatedSyntax = formatFriendlyError(new Error(syntaxDetail));
  assert.doesNotMatch(translatedSyntax, /底层连接异常/, "syntax error 不得误译为底层连接异常");
  assert.doesNotMatch(translatedSyntax, /syntax error/i);
  assert.match(translatedSyntax, /格式解析失败/);

  const validationDetail =
    "提交节点调度配置与配额策略未能生效，请核对已填写参数：validation failed (expected number >= 1)";
  const translatedValidation = translateHttpError(422, { detail: validationDetail });
  assert.doesNotMatch(translatedValidation, /底层连接异常/, "validation failed 绝不能误译为底层连接异常");
  assert.doesNotMatch(translatedValidation, /validation failed|expected number/i);
  assert.match(translatedValidation, /参数校验未通过$/);

  const expectedStrDetail =
    "更新网关密钥访问白名单与权限范围失败，请重新核对输入项：expected string length <= 64";
  const translatedExpectedStr = translateHttpError(422, { detail: expectedStrDetail });
  assert.doesNotMatch(translatedExpectedStr, /底层连接异常/, "expected string/length 校验报错不得误译为底层连接异常");
  assert.doesNotMatch(translatedExpectedStr, /expected string|expected length/i);
  assert.match(translatedExpectedStr, /参数校验未通过/);
});

test("S55 M28-05：网络与超时英文尾串仍保持原有连接异常精准翻译", () => {
  const dialDetail =
    "连接远端显卡节点执行健康探测失败，请检查节点隧道与代理状态：dial tcp 10.0.0.1:443: i/o timeout";
  const translatedDial = translateHttpError(503, { detail: dialDetail });
  assert.match(translatedDial, /等待超时/);
  assert.doesNotMatch(translatedDial, /dial tcp|i\/o timeout/i);

  const genericTcp =
    "向远端节点转发实时状态探针失败，请稍后核对节点连通状态：dial tcp 10.0.0.1:443: no route to host";
  const translatedTcp = translateHttpError(503, { detail: genericTcp });
  assert.match(translatedTcp, /底层连接异常/);
  assert.doesNotMatch(translatedTcp, /dial tcp/i);
});
