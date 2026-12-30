# 三分钟新增一款开源模型指南（星穹算力台二代）

星穹算力台二代已将模型目录彻底与业务代码解耦。所有官方内置模型均以纯声明式 `YAML`（结构化配置）存放在 `internal/catalog/models/` 目录下，编译时自动内嵌并接受强类型校验。

## 第一步：按模态选择清单文件

- 通用大语言模型：`internal/catalog/models/llm.yaml`（15 款）、`internal/catalog/models/llm_l4.yaml`（11 款 L4 极速双轨）、`internal/catalog/models/g4_blackwell.yaml`（含 6 款 G4 通用旗舰）与 `internal/catalog/models/strata.yaml`（含 2 款 Strata 通用稀疏专家，合计 34 款）
- 无审查大语言模型：`internal/catalog/models/uncensored.yaml`（14 款）、`internal/catalog/models/uncensored_l4.yaml`（11 款 L4 专精）、`internal/catalog/models/g4_blackwell.yaml`（含 4 款 G4 无审查旗舰）与 `internal/catalog/models/strata.yaml`（含 2 款 Strata 无审查稀疏专家，合计 31 款）
- 图像生成模型：`internal/catalog/models/image.yaml`（10 款）、`internal/catalog/models/image_l4.yaml`（10 款 L4 专精）与 `internal/catalog/models/image_l4_plus.yaml`（5 款 2026 L4 优胜生图，合计 25 款）
- 视频生成模型：`internal/catalog/models/video.yaml`（当前 11 款，含 3 款 L4 ComfyUI 4~8 步旗舰）
- 语音与音乐模型：`internal/catalog/models/audio.yaml`（14 款）、`internal/catalog/models/audio_l4.yaml`（13 款 L4 专精）与 `internal/catalog/models/audio_l4_plus.yaml`（3 款 Apache-2.0 L4 语音旗舰，合计 30 款）

## 第二步：追加一段模型声明

一个文件只有一个 `models:` 顶层列表。向现有文件追加条目时，从 `- id:` 开始复制，保留缩进。以下模型名和资源用量仅作格式示例，发布前请替换为已验证的参数。直接使用内置引擎时无需引入任意启动命令。

```yaml
models:
  - id: model-demo-14b
    name: 示例开源大模型 14B
    category: llm
    description: 说明模型特点与推荐场景
    default_gpu: A100-40GB
    estimated_vram_gb: 32
    estimated_disk_gb: 34
    model_repo: ExampleOrg/Demo-14B
    license_name: Apache-2.0
    params_b: 14
    default_quant: bf16
    source_url: https://huggingface.co/ExampleOrg/Demo-14B
    supports_tuning: true
    workflow:
      engine: vllm
      model_id: ExampleOrg/Demo-14B
      port: 8000
      health_path: /v1/models
      max_model_len: 8192
      packages: [vllm]
```

## 第三步：校验目录及运行时

当前内置清单受 `ExpectedBuiltinCount = 136` 校验（对应十三份五类清单合计 136 款：`llm=37`、`uncensored=33`、`image=25`、`video=11`、`audio=30`）。替换已有模型时保持数量不变。只想加入个人模型时，请使用配方广场的自定义导入功能。正式扩容需要同时评审总数约束及相关测试。

先完成前端构建，再运行以下检查。

```bash
go test -tags "with_quic,with_utls" -count=1 ./internal/catalog/... ./internal/runtimes/... ./internal/domain/recipes/...
```

目录校验不代表已在真实显卡验证，请单独记录部署及推理结果。
