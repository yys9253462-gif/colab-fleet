// 部署向导、显存矩阵预检与原位重配的公共参数映射模块（统一重导出自零依赖纯逻辑源）
export {
  buildDeployMatrixRequest,
  buildReconfigureMatrixRequest,
  buildReconfigureSubmitParams,
  extractReconfigureInitialState,
  findRecipeQuantParam,
  isDeploymentReadyForExperience,
  normalizeLowRamMode,
  normalizeParallelSlots,
  normalizeVisionMode,
  partitionRecipeDeployments,
  resolveEffectiveQuantization,
  resolveMatrixEngineKind,
  type BuildDeployMatrixInput,
  type BuildReconfigureMatrixInput,
  type BuildReconfigureSubmitInput,
  type ExtendedVRAMMatrixRequest,
  type MatrixExtractedParamLike,
  type NormalizedEngineKind,
  type ReconfigFormState
} from "./vramEstimate";
