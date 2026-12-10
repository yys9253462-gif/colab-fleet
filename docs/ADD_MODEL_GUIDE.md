# 三分钟新增一款开源模型指南（星穹算力台二代）

星穹算力台二代已将模型目录彻底与业务代码解耦。所有官方内置模型均以纯声明式 `YAML`（结构化配置）存放在 `internal/catalog/models/` 目录下，编译时自动内嵌并接受强类型校验。

## 第一步：按模态选择清单文件

- 通用大语言模型：`internal/catalog/models/llm.yaml`
- 无审查大语言模型：`internal/catalog/models/uncensored.yaml`
- 图像生成模型：`internal/catalog/models/image.yaml`
- 视频生成模型：`internal/catalog/models/video.yaml`
- 语音与音乐模型：`internal/catalog/models/audio.yaml`

## 第二步：追加一段模型声明

按对应文件中已有条目格式追加声明（注意纯 `LF` 换行符、单文件保持在 `500` 行以内）：

```yaml
- id: model-demo-14b
  name: 示例开源大模型 14B
  category: llm
  description: 清晰说明模型特点与推荐场景
  default_gpu: L4-24GB
  estimated_vram_gb: 18
  estimated_disk_gb: 30
  model_repo: ExampleOrg/Demo-14B
  license_name: Apache-2.0
  params_b: 14
  default_quant: bf16
  engine: vllm
  gateway_protocol: openai-chat
  supports_tuning: true
  default_port: 8000
```

## 第三步：一行命令自动校验并编译

```bash
go test -v -count=1 ./internal/catalog/... ./internal/runtimes/... ./internal/domain/recipes/...
```

只要测试全绿，你的新模型即刻具备：
- 六档显卡显存与 `195 GB` 磁盘自动防爆预检；
- 统一网关自动路由与四模态运行时热调优；
- 网页端模型配方广场自动展示与一键部署。
