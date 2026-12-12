// 包 recipes 的优先空闲卡选卡、一键部署、部署列表与历史清理逻辑。
package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/catalog"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/bus"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/infra/db"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/runtimes"
)

type candidateNode struct {
	ID             string
	Name           string
	GPUType        string
	VRAMTotalGB    float64
	VRAMUsedGB     float64
	DiskTotalGB    float64
	Status         string
	Mode           string
	CreatedAt      string
	ActiveDepCount int
	OccupiedVRAMGB float64
}

var nativeFP8RepoRe = regexp.MustCompile(`(?i)(?:^|[^A-Z0-9])(?:FP8|NVFP4)(?:$|[^A-Z0-9])`)

var prequantRepoMarkers = []string{
	"-fp8", "_fp8", ".fp8", "nvfp4", "-awq", "_awq", "-gptq", "_gptq",
	"-int4", "_int4", "-int8", "_int8", "bnb-4bit", "bnb_4bit", "4bit",
}

func isNativeFP8Repo(modelID string) bool {
	return nativeFP8RepoRe.MatchString(strings.TrimSpace(modelID))
}

func isPrequantizedRepo(modelID, defaultQuant string) bool {
	if isNativeFP8Repo(modelID) {
		return true
	}
	q := strings.ToLower(strings.TrimSpace(defaultQuant))
	switch q {
	case "fp8", "awq", "gptq", "int4", "int8":
		low := strings.ToLower(strings.TrimSpace(modelID))
		for _, mk := range prequantRepoMarkers {
			if strings.Contains(low, mk) {
				return true
			}
		}
	}
	return false
}

type activeNodeDeployment struct {
	ID       string
	Port     int
	APIKeyID string
}

func (s *Service) listNodeActiveDeployments(ctx context.Context, nodeID, mode string) ([]activeNodeDeployment, error) {
	rows, err := s.store.SQL.QueryContext(ctx, `
SELECT id, params_json, gateway_protocol, access_url, COALESCE(api_key_id, '')
FROM recipe_deployments
WHERE node_id = ? AND mode = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, nodeID, mode)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make([]activeNodeDeployment, 0)
	for rows.Next() {
		var item activeNodeDeployment
		var rawParams, protocol string
		var access sql.NullString
		if scanErr := rows.Scan(&item.ID, &rawParams, &protocol, &access, &item.APIKeyID); scanErr != nil {
			_ = rows.Close()
			return nil, scanErr
		}
		var params map[string]any
		_ = json.Unmarshal([]byte(rawParams), &params)
		fallback := defaultPortForProtocol(protocol)
		if u, uErr := url.Parse(access.String); uErr == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
			if n, aErr := strconv.Atoi(u.Port()); aErr == nil && n > 0 && n <= 65535 {
				fallback = n
			}
		}
		item.Port = extractPort(params, nil, fallback)
		out = append(out, item)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	return out, rowsErr
}

// disableOrphanedDeploymentKeysInTx 在部署置为 stopped 后的同一事务内停用无其他活跃部署复用的专属网关密钥。
// 铁律保障：① 绝不误杀原地重配继承同一 api_key_id 的活跃密钥；② 绝不触碰任何手工创建的通用密钥。
func disableOrphanedDeploymentKeysInTx(ctx context.Context, tx *sql.Tx, keyIDs []string) error {
	seen := make(map[string]bool, len(keyIDs))
	for _, rawID := range keyIDs {
		kid := strings.TrimSpace(rawID)
		if kid == "" || seen[kid] {
			continue
		}
		seen[kid] = true
		query := fmt.Sprintf(`
UPDATE gateway_keys
SET enabled = 0
WHERE id = ?
  AND NOT EXISTS (
      SELECT 1 FROM recipe_deployments d
      WHERE d.api_key_id = gateway_keys.id
        AND d.status IN (%s)
  )`, core.ActiveDeploymentStatusSQLIn)
		if _, err := tx.ExecContext(ctx, query, kid); err != nil {
			return fmt.Errorf("停用旧部署专属密钥 %s 失败: %w", kid, err)
		}
	}
	return nil
}

// disableDeploymentKeyInTx 停用该部署的专属密钥（若没有其他活跃部署复用它）。
func disableDeploymentKeyInTx(ctx context.Context, tx *sql.Tx, depID string) error {
	var keyID sql.NullString
	if err := tx.QueryRowContext(ctx, `SELECT api_key_id FROM recipe_deployments WHERE id = ?`, depID).Scan(&keyID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	}
	if !keyID.Valid || strings.TrimSpace(keyID.String) == "" {
		return nil
	}
	return disableOrphanedDeploymentKeysInTx(ctx, tx, []string{keyID.String})
}

// DeployRecipe 按「空闲卡绝对优先」自动或按指定节点一键部署模型，签发专属网关密钥并返回接入三件套。
func (s *Service) DeployRecipe(ctx context.Context, req RecipeDeployRequest, publicOrigin, actor string) (RecipeDeploymentOut, error) {
	rec, err := s.GetRecipe(ctx, req.RecipeID)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	mode := s.currentMode(ctx)
	mergedParams := mergeRecipeParams(rec, req.Params)
	protocol, scopes := resolveProtocolAndScopes(rec)
	port := extractPort(mergedParams, rec.WorkflowJSON, defaultPortForProtocol(protocol))
	mergedParams["port"] = port
	requiredVRAMGB := EstimateDynamicVRAMGB(rec, mergedParams)

	node, err := s.selectTargetNode(ctx, rec, mergedParams, req.NodeID, mode, req.ForceOverride, req.ReplaceExisting, requiredVRAMGB, port)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}

	ctx, release, err := s.lockNodeOperation(ctx, mode, node.ID)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}
	defer release()
	// 节点加锁后再次校验，避免锁等待期间并发操作改变显存或端口占用状态
	node, err = s.selectTargetNode(ctx, rec, mergedParams, &node.ID, mode, req.ForceOverride, req.ReplaceExisting, requiredVRAMGB, port)
	if err != nil {
		return RecipeDeploymentOut{}, err
	}

	modelName := resolveModelName(rec, mergedParams)
	now := s.nowISO()
	logs := []string{
		fmt.Sprintf("[%s] 选定目标显卡：%s（%s，总显存 %.1f GB，动态预估显存 %.2f GB，当前活跃部署 %d 个）", now, node.Name, node.GPUType, node.VRAMTotalGB, requiredVRAMGB, node.ActiveDepCount),
		fmt.Sprintf("[%s] 引擎适配器：%s，端口：%d，协议：%s", now, ResolveAdapter(rec).EngineKind(), port, protocol),
	}

	// T4（sm_75）旧架构硬件预检：拦截原生 FP8/NVFP4 仓库；对动态 fp8 自动无感降级为 bitsandbytes 四比特量化
	isT4Node := strings.Contains(strings.ToUpper(node.GPUType), "T4")
	if isT4Node && ResolveAdapter(rec).EngineKind() == string(catalog.EngineVLLM) {
		if isNativeFP8Repo(modelName) && !req.ForceOverride {
			return RecipeDeploymentOut{}, fmt.Errorf(
				"%w: 显卡架构不兼容拦截：目标显卡为入门 T4（16GB，Turing sm_75），硬件不支持原生 FP8 模型「%s」；建议改选 GGUF 量化模型或换用 L4/A100/G4 显卡",
				ErrBadRequest, rec.Name,
			)
		}
		curQuant := strings.ToLower(strings.TrimSpace(toString(mergedParams["quantization"])))
		if curQuant == "" {
			curQuant = strings.ToLower(strings.TrimSpace(toString(rec.WorkflowJSON["quantization"])))
		}
		if curQuant == "fp8" {
			mergedParams["quantization"] = "bitsandbytes"
			requiredVRAMGB = EstimateDynamicVRAMGB(rec, mergedParams)
			logs = append(logs, fmt.Sprintf("[%s] 显卡兼容自动适配：检测到入门 T4（sm_75）不支持 FP8 与 BF16，已自动降级为 bitsandbytes 4-bit 量化 + float16 防崩溃", core.UTCNowISO()))
		}
	}

	var replacedDeps []activeNodeDeployment
	if req.ReplaceExisting {
		replacedDeps, err = s.listNodeActiveDeployments(ctx, node.ID, mode)
		if err != nil {
			return RecipeDeploymentOut{}, fmt.Errorf("查询待替换活跃部署失败: %w", err)
		}
	}

	hfEndpoint, hfToken := resolveHFEnvFromOS()
	script, err := RenderDeployScriptWithEnv(rec, mergedParams, hfEndpoint, hfToken)
	if err != nil {
		return RecipeDeploymentOut{}, fmt.Errorf("%w: 渲染部署脚本失败: %v", ErrBadRequest, err)
	}

	baseURL, endpointURL := s.buildGatewayURLs(publicOrigin, protocol)

	// 签发专属 sk-nexus- 网关密钥（库内仅存不可逆哈希，本次响应一次性返还明文）
	rawKey, keyHash, keyPrefix, err := core.GenerateGatewayAPIKey()
	if err != nil {
		return RecipeDeploymentOut{}, fmt.Errorf("签发专属网关密钥失败: %w", err)
	}
	keyID := "gwk-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]
	depID := "dep-" + strings.ReplaceAll(uuid.NewString(), "-", "")[:10]

	status := "running"
	if mode == string(core.ModeLive) {
		if s.executor == nil {
			return RecipeDeploymentOut{}, fmt.Errorf("实时云端模式未挂载远端执行器，无法下发部署脚本")
		}
		if len(replacedDeps) > 0 {
			cleanedPorts := map[int]bool{}
			for _, oldDep := range replacedDeps {
				if oldDep.Port > 0 && !cleanedPorts[oldDep.Port] {
					if cleanErr := s.cleanDeploymentPort(ctx, node.ID, oldDep.Port); cleanErr != nil {
						if len(cleanedPorts) > 0 {
							// 同一端口可能有多条历史部署，按已确认清理的端口回写。
							stopped := slices.DeleteFunc(replacedDeps, func(dep activeNodeDeployment) bool {
								return !cleanedPorts[dep.Port]
							})
							s.stopReplacedAfterFailedDeploy(ctx, stopped)
						}
						return RecipeDeploymentOut{}, fmt.Errorf("替换部署前清理旧端口 %d 进程失败: %w", oldDep.Port, cleanErr)
					}
					cleanedPorts[oldDep.Port] = true
				}
			}
			logs = append(logs, fmt.Sprintf("[%s] 替换模式已先清理目标节点 %d 个旧活跃部署进程释放显存", core.UTCNowISO(), len(replacedDeps)))
		}
		stdout, stderr, exitCode, execErr := s.executor.ExecNodeCommand(ctx, node.ID, script, 180*time.Second)
		if execErr != nil || exitCode != 0 {
			logs = append(logs, fmt.Sprintf("[%s] 远端部署执行失败（退出码 %d）：%s %s", core.UTCNowISO(), exitCode, trimSnippet(stderr, 260), trimSnippet(stdout, 260)))
			// 旧部署进程已在上面被清理，若不回写，库里仍是 running，网关会继续把流量路由到已死端口。
			if len(replacedDeps) > 0 {
				s.stopReplacedAfterFailedDeploy(ctx, replacedDeps)
			}
			return RecipeDeploymentOut{}, fmt.Errorf("远端节点部署脚本执行失败（退出码 %d）: %v", exitCode, execErr)
		}
		// 节点已明确受理启动；即使页面断开，也要在释放节点锁之前登记此次部署及被替换的路由。
		var finish context.CancelFunc
		ctx, finish = context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer finish()
		status = "starting"
		logs = append(logs, fmt.Sprintf("[%s] 远端启动脚本下发成功，后台正拉取权重并加载显存", core.UTCNowISO()))
	} else {
		if len(replacedDeps) > 0 {
			logs = append(logs, fmt.Sprintf("[%s] 离线演练替换模式已模拟下线目标节点 %d 个旧活跃部署", core.UTCNowISO(), len(replacedDeps)))
		}
		logs = append(logs, fmt.Sprintf("[%s] 离线演练模式已验证完整启动脚本（%d 字节），节点就绪", core.UTCNowISO(), len(script)))
	}

	paramsBytes, _ := json.Marshal(mergedParams)
	logsBytes, _ := json.Marshal(logs)
	scopesBytes, _ := json.Marshal(scopes)
	// 一键部署签发的专属密钥默认绑定当前部署模型白名单，用户可在密钥页手动放开为空 []
	allowedModels := make([]string, 0, 1)
	if cleanModel := strings.TrimSpace(modelName); cleanModel != "" {
		allowedModels = append(allowedModels, cleanModel)
	}
	allowedModelsBytes, _ := json.Marshal(allowedModels)
	// 仅对话协议默认初始化 thinking_mode="auto"；图像/视频/音频非对话模态保持洁净空对象
	initTuning := RuntimeTuningConfig{}
	if protocol == string(catalog.ProtocolChat) {
		initTuning.ThinkingMode = "auto"
	}
	tuningBytes, _ := json.Marshal(initTuning)
	accessURL := fmt.Sprintf("http://127.0.0.1:%d", port)

	keyEnc, encErr := s.encryptGatewayKey(rawKey)
	if encErr != nil {
		return RecipeDeploymentOut{}, fmt.Errorf("加密专属网关密钥失败: %w", encErr)
	}

	err = db.RunWithRetry(ctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(ctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()

		if len(replacedDeps) > 0 {
			oldKeyIDs := make([]string, 0, len(replacedDeps))
			for _, oldDep := range replacedDeps {
				if _, execErr := tx.ExecContext(ctx, `UPDATE recipe_deployments SET status = 'stopped' WHERE id = ?`, oldDep.ID); execErr != nil {
					return fmt.Errorf("停用旧部署 %s 失败: %w", oldDep.ID, execErr)
				}
				if oldDep.APIKeyID != "" {
					oldKeyIDs = append(oldKeyIDs, oldDep.APIKeyID)
				}
			}
			if err := disableOrphanedDeploymentKeysInTx(ctx, tx, oldKeyIDs); err != nil {
				return err
			}
		}

		if _, execErr := tx.ExecContext(ctx, `
INSERT INTO gateway_keys (id, name, key_hash, key_prefix, key_encrypted, scopes_json, allowed_models_json, rate_limit_rpm, enabled, created_at)
VALUES (?, ?, ?, ?, ?, ?, ?, 120, 1, ?)`,
			keyID, fmt.Sprintf("模型专属 · %s (%s)", rec.Name, depID), keyHash, keyPrefix, keyEnc, string(scopesBytes), string(allowedModelsBytes), now,
		); execErr != nil {
			return fmt.Errorf("保存专属网关密钥失败: %w", execErr)
		}

		if _, execErr := tx.ExecContext(ctx, `
INSERT INTO recipe_deployments (
	id, recipe_id, recipe_name, node_id, node_name, status,
	params_json, access_url, logs_json, model_name,
	gateway_base_url, gateway_endpoint_url, gateway_protocol,
	api_key_id, api_key_prefix, runtime_tuning_json, mode, created_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
			depID, rec.ID, rec.Name, node.ID, node.Name, status,
			string(paramsBytes), accessURL, string(logsBytes), modelName,
			baseURL, endpointURL, protocol,
			keyID, keyPrefix, string(tuningBytes), mode, now,
		); execErr != nil {
			return fmt.Errorf("保存部署记录失败: %w", execErr)
		}
		return tx.Commit()
	})
	if err != nil {
		return RecipeDeploymentOut{}, err
	}

	s.writeAudit(ctx, actor, "recipe.deploy", depID, "ok", fmt.Sprintf("部署模型 %s 至节点 %s（模式 %s，替换旧部署 %d 个）", modelName, node.ID, mode, len(replacedDeps)))
	return s.getDeploymentOut(ctx, depID, publicOrigin, &rawKey)
}

// calcNodeOccupiedVRAMGB 按节点当前活跃部署的实际运行参数动态估算已占显存总和（排除 excludeDepID）。
func (s *Service) calcNodeOccupiedVRAMGB(ctx context.Context, nodeID, mode, excludeDepID string) (float64, error) {
	rows, err := s.store.SQL.QueryContext(ctx, `
SELECT d.recipe_id, COALESCE(d.params_json, '{}'), COALESCE(r.estimated_vram_gb, 0)
FROM recipe_deployments d
LEFT JOIN recipes r ON r.id = d.recipe_id
WHERE d.node_id = ? AND d.mode = ? AND d.id != ?
  AND d.status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, nodeID, mode, excludeDepID)
	if err != nil {
		return 0, err
	}
	type depItem struct {
		recipeID  string
		paramsRaw string
		staticGB  float64
	}
	var items []depItem
	for rows.Next() {
		var it depItem
		if scanErr := rows.Scan(&it.recipeID, &it.paramsRaw, &it.staticGB); scanErr != nil {
			_ = rows.Close()
			return 0, scanErr
		}
		items = append(items, it)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return 0, rowsErr
	}

	var total float64
	if len(items) == 0 {
		return 0, nil
	}
	recipeIDs := make([]string, 0, len(items))
	for _, it := range items {
		if strings.TrimSpace(it.recipeID) != "" {
			recipeIDs = append(recipeIDs, it.recipeID)
		}
	}
	recMap, _ := s.getRecipesByIDs(ctx, recipeIDs)
	for _, it := range items {
		rec, ok := recMap[it.recipeID]
		if !ok {
			total += it.staticGB
			continue
		}
		var params map[string]any
		_ = json.Unmarshal([]byte(it.paramsRaw), &params)
		total += EstimateDynamicVRAMGB(rec, params)
	}
	return roundTo(total, 2), nil
}

// selectTargetNode 按「空闲卡绝对优先 → 扣除已占显存后 92% 显存安全够用 → 最小够用显存 → 最新上线卡」精准选卡。
func (s *Service) selectTargetNode(ctx context.Context, rec RecipeOut, params map[string]any, requestedNodeID *string, mode string, forceOverride, replaceExisting bool, requiredVRAMGB float64, port int) (candidateNode, error) {
	query := fmt.Sprintf(`
SELECT n.id, n.name, n.gpu_type, n.vram_total_gb, COALESCE(n.vram_used_gb, 0), n.disk_total_gb, n.status, n.mode, n.created_at,
       (SELECT COUNT(*) FROM recipe_deployments d
        WHERE d.node_id = n.id AND d.mode = n.mode
          AND d.status IN (%s)) AS active_dep_count,
       COALESCE((SELECT SUM(COALESCE(r.estimated_vram_gb, 0))
        FROM recipe_deployments d
        LEFT JOIN recipes r ON r.id = d.recipe_id
        WHERE d.node_id = n.id AND d.mode = n.mode
          AND d.status IN (%s)), 0) AS occupied_vram_gb
FROM pool_nodes n
WHERE n.mode = ? AND n.status IN ('running', 'warm')`, core.ActiveDeploymentStatusSQLIn, core.ActiveDeploymentStatusSQLIn)
	rows, err := s.store.SQL.QueryContext(ctx, query, mode)
	if err != nil {
		return candidateNode{}, fmt.Errorf("查询可用算力节点失败: %w", err)
	}
	defer rows.Close()

	var nodes []candidateNode
	for rows.Next() {
		var n candidateNode
		if scanErr := rows.Scan(&n.ID, &n.Name, &n.GPUType, &n.VRAMTotalGB, &n.VRAMUsedGB, &n.DiskTotalGB, &n.Status, &n.Mode, &n.CreatedAt, &n.ActiveDepCount, &n.OccupiedVRAMGB); scanErr != nil {
			_ = rows.Close()
			return candidateNode{}, scanErr
		}
		// 综合同卡活跃部署预计显存与 nvidia-smi 实测已占显存，取较大值严防混部爆显存
		if n.VRAMUsedGB > n.OccupiedVRAMGB {
			n.OccupiedVRAMGB = n.VRAMUsedGB
		}
		nodes = append(nodes, n)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return candidateNode{}, rowsErr
	}
	for i := range nodes {
		if nodes[i].ActiveDepCount > 0 {
			if dynOcc, occErr := s.calcNodeOccupiedVRAMGB(ctx, nodes[i].ID, mode, ""); occErr == nil {
				nodes[i].OccupiedVRAMGB = dynOcc
				if nodes[i].VRAMUsedGB > nodes[i].OccupiedVRAMGB {
					nodes[i].OccupiedVRAMGB = nodes[i].VRAMUsedGB
				}
			}
		}
	}
	if len(nodes) == 0 {
		return candidateNode{}, ErrNoAvailableNode
	}

	// 若用户显式指定节点，直接校验该节点显存与磁盘阈值
	if requestedNodeID != nil && strings.TrimSpace(*requestedNodeID) != "" {
		wantID := strings.TrimSpace(*requestedNodeID)
		for _, n := range nodes {
			if n.ID == wantID {
				evalNode := n
				if replaceExisting && evalNode.ActiveDepCount > 0 {
					// 替换模式下将清掉该节点全部活跃旧部署，核算时扣除其占用的显存，且放行同端口替换
					evalNode.OccupiedVRAMGB = 0
				}
				if err := checkNodeResourceGuard(evalNode, rec, params, requiredVRAMGB, forceOverride); err != nil {
					return candidateNode{}, err
				}
				if replaceExisting {
					return n, nil
				}
				return n, s.checkNodePort(ctx, n.ID, mode, "", port)
			}
		}
		return candidateNode{}, fmt.Errorf("%w: 指定算力节点 %s 不在线或不属于当前模式", ErrNotFound, wantID)
	}

	// 自动选卡：先筛选满足显存 92% 与磁盘安全线的候选卡（若全部超限且未强行覆盖则明确拦截）
	suitable := make([]candidateNode, 0, len(nodes))
	for _, n := range nodes {
		evalNode := n
		if replaceExisting && evalNode.ActiveDepCount > 0 {
			evalNode.OccupiedVRAMGB = 0
		}
		if checkNodeResourceGuard(evalNode, rec, params, requiredVRAMGB, forceOverride) == nil {
			suitable = append(suitable, n)
		}
	}
	if len(suitable) == 0 {
		return candidateNode{}, fmt.Errorf("%w: 当前在线显卡显存或磁盘均不足以安全运行「%s」（动态预计显存 %.2f GB、磁盘 %.1f GB）",
			ErrVRAMBlocked, rec.Name, requiredVRAMGB, rec.EstimatedDiskGB)
	}

	// 铁律排序：空闲卡绝对优先（active_dep_count ASC）→ 最小够用显存（VRAMTotalGB ASC）→ 最新上线卡（CreatedAt DESC）
	sort.SliceStable(suitable, func(i, j int) bool {
		if suitable[i].ActiveDepCount != suitable[j].ActiveDepCount {
			return suitable[i].ActiveDepCount < suitable[j].ActiveDepCount
		}
		if suitable[i].VRAMTotalGB != suitable[j].VRAMTotalGB {
			return suitable[i].VRAMTotalGB < suitable[j].VRAMTotalGB
		}
		return suitable[i].CreatedAt > suitable[j].CreatedAt
	})
	for _, n := range suitable {
		if replaceExisting {
			return n, nil
		}
		if err := s.checkNodePort(ctx, n.ID, mode, "", port); err != nil {
			if errors.Is(err, ErrConflict) {
				continue
			}
			return candidateNode{}, err
		}
		return n, nil
	}
	return candidateNode{}, fmt.Errorf("%w: 可用节点的端口 %d 均有活跃部署，请指定其他端口或勾选替换已有部署", ErrConflict, port)
}

// The lease covers both remote commands (at most 30s + 180s) and the recording transaction.
// stopReplacedAfterFailedDeploy 仅回写替换失败前已确认清理的端口及其部署，停用对应的孤立专属密钥。
// 使用脱离请求取消的短超时上下文，保证调用方超时后仍能完成回写。
func (s *Service) stopReplacedAfterFailedDeploy(ctx context.Context, deps []activeNodeDeployment) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	_ = db.RunWithRetry(wctx, 5, func() error {
		tx, txErr := s.store.SQL.BeginTx(wctx, nil)
		if txErr != nil {
			return txErr
		}
		defer func() { _ = tx.Rollback() }()
		keyIDs := make([]string, 0, len(deps))
		for _, d := range deps {
			if _, err := tx.ExecContext(wctx, `UPDATE recipe_deployments SET status = 'stopped' WHERE id = ?`, d.ID); err != nil {
				return err
			}
			if d.APIKeyID != "" {
				keyIDs = append(keyIDs, d.APIKeyID)
			}
		}
		if err := disableOrphanedDeploymentKeysInTx(wctx, tx, keyIDs); err != nil {
			return err
		}
		return tx.Commit()
	})
}

// markDeploymentAfterFailedReload 在原地重配下发失败后回写部署状态：旧进程确定已被清理时落为 failed，停止网关路由到已死端口，
// 并停用其专属密钥；不确定时落为 starting 交由巡检探活裁决，密钥保留。
func (s *Service) markDeploymentAfterFailedReload(ctx context.Context, depID string, oldKilled bool, reason string) error {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	next := "starting"
	if oldKilled {
		next = "failed"
	}
	err := db.RunWithRetry(wctx, 5, func() error {
		tx, err := s.store.SQL.BeginTx(wctx, nil)
		if err != nil {
			return err
		}
		defer tx.Rollback()
		result, err := tx.ExecContext(wctx, `UPDATE recipe_deployments SET status = ? WHERE id = ? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, next, depID)
		if err != nil {
			return err
		}
		if n, err := result.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return errDeploymentNoLongerActive
		}
		// 失败的部署不能再重配（只接受活跃部署），专属密钥已无用处，同事务停用。
		if next == "failed" {
			if err := disableDeploymentKeyInTx(wctx, tx, depID); err != nil {
				return err
			}
		}
		return tx.Commit()
	})
	switch {
	case errors.Is(err, errDeploymentNoLongerActive):
		reason += "，原部署已不再运行，保留已生效的状态"
	case err != nil:
		reason += "，" + errReloadWriteFailed.Error()
		err = fmt.Errorf("%w: %w", errReloadWriteFailed, err)
	default:
		s.resetProbeFailure(depID)
		reason += "，部署已标记为 " + next
	}
	s.writeAudit(wctx, "system", "deployment.reconfigure_failed", depID, "failed", reason)
	return err
}

func (s *Service) lockNodeOperation(ctx context.Context, mode, nodeID string) (context.Context, func(), error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	unlock, acquired, err := bus.TryLockRenewing(ctx, s.nodeLocks, "recipes:node:"+mode+":"+nodeID, 5*time.Minute, 10*time.Minute)
	if err != nil || !acquired {
		cancel()
		if err != nil {
			return nil, nil, err
		}
		return nil, nil, fmt.Errorf("%w: 节点正在处理另一项部署操作，请稍后重试", ErrConflict)
	}
	return ctx, func() { cancel(); unlock() }, nil
}

func (s *Service) checkNodePort(ctx context.Context, nodeID, mode, excludeID string, port int) error {
	rows, err := s.store.SQL.QueryContext(ctx, `SELECT params_json, gateway_protocol, access_url
		FROM recipe_deployments WHERE node_id = ? AND mode = ? AND id != ?
		AND status IN (`+core.ActiveDeploymentStatusSQLIn+`)`, nodeID, mode, excludeID)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var raw, protocol string
		var access sql.NullString
		if err := rows.Scan(&raw, &protocol, &access); err != nil {
			return err
		}
		var params map[string]any
		_ = json.Unmarshal([]byte(raw), &params)
		fallback := defaultPortForProtocol(protocol)
		if u, err := url.Parse(access.String); err == nil && (u.Hostname() == "127.0.0.1" || u.Hostname() == "localhost") {
			if n, err := strconv.Atoi(u.Port()); err == nil && n > 0 && n <= 65535 {
				fallback = n
			}
		}
		if extractPort(params, nil, fallback) == port {
			return fmt.Errorf("%w: 节点端口 %d 已有活跃部署，请使用其他端口或先停止原部署", ErrConflict, port)
		}
	}
	return rows.Err()
}

func checkNodeResourceGuard(node candidateNode, rec RecipeOut, params map[string]any, requiredVRAMGB float64, forceOverride bool) error {
	if usesQwen4NativeKV(rec, params) && (!supportsQwen4NativeKVRecipe(rec, params) || !supportsQwen4NativeKVGPU(node.GPUType)) {
		return fmt.Errorf("%w: NVFP4 缓存档仅支持 %s 的 vLLM 配方和 G4（RTX PRO 6000 Blackwell）显卡", ErrBadRequest, runtimes.Qwen4NativeKVModel)
	}
	if forceOverride {
		return nil
	}
	needVRAM := requiredVRAMGB
	if needVRAM <= 0 {
		needVRAM = rec.EstimatedVRAMGB
	}
	safeVRAM := node.VRAMTotalGB * VRAMHardLimitRatio
	occupied := maxFloat(0, node.OccupiedVRAMGB)
	availableVRAM := maxFloat(0, safeVRAM-occupied)
	if needVRAM > availableVRAM {
		if occupied > 0 {
			return fmt.Errorf("%w: 模型预计显存 %.2f GB 超过节点 %s 扣除同卡已占显存 %.1f GB 后的剩余安全显存 %.1f GB（总 %.1f GB × 92%%）",
				ErrVRAMBlocked, needVRAM, node.Name, occupied, availableVRAM, node.VRAMTotalGB)
		}
		return fmt.Errorf("%w: 模型预计显存 %.2f GB 超过节点 %s 安全上限 %.1f GB（总 %.1f GB × 92%%）",
			ErrVRAMBlocked, needVRAM, node.Name, safeVRAM, node.VRAMTotalGB)
	}
	diskCap := node.DiskTotalGB
	if diskCap <= 0 {
		diskCap = DiskLimitGB
	}
	if rec.EstimatedDiskGB > diskCap {
		return fmt.Errorf("%w: 模型预计磁盘 %.1f GB 超过节点 %s 容量上限 %.1f GB",
			ErrVRAMBlocked, rec.EstimatedDiskGB, node.Name, diskCap)
	}
	return nil
}

type deploymentRawRecord struct {
	out         RecipeDeploymentOut
	paramsRaw   string
	accessURL   sql.NullString
	logsRaw     string
	baseURL     string
	endpointURL string
	protocol    string
	apiKeyID    sql.NullString
	apiKeyPref  string
	apiKeyEnc   string
	apiKeyHash  string
	tuningRaw   string
}

func scanDeploymentRaw(scanner interface{ Scan(dest ...any) error }) (deploymentRawRecord, error) {
	var r deploymentRawRecord
	err := scanner.Scan(
		&r.out.ID, &r.out.RecipeID, &r.out.RecipeName, &r.out.NodeID, &r.out.NodeName, &r.out.Status,
		&r.paramsRaw, &r.accessURL, &r.logsRaw, &r.out.ModelName,
		&r.baseURL, &r.endpointURL, &r.protocol,
		&r.apiKeyID, &r.apiKeyPref, &r.tuningRaw, &r.out.Mode, &r.out.CreatedAt,
		&r.out.ReadyAt, &r.apiKeyEnc, &r.apiKeyHash,
	)
	return r, err
}

// getRecipesByIDs 单条 SQL 批量拉取去重后的模型配方集合，彻底根除列表接口 1+N 查询风暴。
func (s *Service) getRecipesByIDs(ctx context.Context, ids []string) (map[string]RecipeOut, error) {
	seen := make(map[string]struct{}, len(ids))
	unique := make([]string, 0, len(ids))
	for _, raw := range ids {
		clean := strings.TrimSpace(raw)
		if clean == "" {
			continue
		}
		if _, dup := seen[clean]; dup {
			continue
		}
		seen[clean] = struct{}{}
		unique = append(unique, clean)
	}
	res := make(map[string]RecipeOut, len(unique))
	if len(unique) == 0 {
		return res, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(unique)), ",")
	args := make([]any, len(unique))
	for i, id := range unique {
		args[i] = id
	}
	query := fmt.Sprintf(`
SELECT id, name, category, description, builtin, default_gpu,
       estimated_vram_gb, estimated_disk_gb, model_repo, license_name,
       params_b, default_quant, release_label, source_url,
       workflow_json, extracted_params_json, created_at, updated_at
FROM recipes WHERE id IN (%s)`, placeholders)
	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("批量查询模型配方失败: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		item, scanErr := scanRecipeRow(rows)
		if scanErr != nil {
			return nil, scanErr
		}
		res[item.ID] = item
	}
	return res, rows.Err()
}

// buildDeploymentStatusFilter 解析并校验部署列表的可选状态筛选条件，返回 SQL 片段、绑定参数与统计口径桶名。
func buildDeploymentStatusFilter(raw string) (clause string, args []any, bucket string, err error) {
	clean := strings.ToLower(strings.TrimSpace(raw))
	switch clean {
	case "", "all":
		return "", nil, "all", nil
	case "active", "running":
		return "status IN (" + core.ActiveDeploymentStatusSQLIn + ")", nil, "running", nil
	case "failed":
		return "status = ?", []any{"failed"}, "failed", nil
	case "stopped":
		return "status NOT IN (" + core.ActiveDeploymentStatusSQLIn + ") AND status <> 'failed'", nil, "stopped", nil
	case "ended":
		return "status NOT IN (" + core.ActiveDeploymentStatusSQLIn + ")", nil, "ended", nil
	case "deployed", "deploying", "starting", "loading", "downloading":
		return "status = ?", []any{clean}, "exact", nil
	default:
		return "", nil, "", fmt.Errorf("%w: 不支持的部署状态筛选值 %q（可选 all/active/running/failed/stopped/ended）", ErrBadRequest, strings.TrimSpace(raw))
	}
}

func (s *Service) queryDeploymentItems(
	ctx context.Context,
	mode string,
	allModes bool,
	statusClause string,
	statusArgs []any,
	limit, offset int,
	publicOrigin string,
) ([]RecipeDeploymentOut, int64, error) {
	query := `
SELECT d.id, d.recipe_id, d.recipe_name, d.node_id, d.node_name, d.status,
       d.params_json, d.access_url, d.logs_json, d.model_name,
       d.gateway_base_url, d.gateway_endpoint_url, d.gateway_protocol,
       d.api_key_id, d.api_key_prefix, d.runtime_tuning_json, d.mode, d.created_at,
       COALESCE(d.ready_at, ''), COALESCE(k.key_encrypted, ''), COALESCE(k.key_hash, '')
FROM recipe_deployments d
LEFT JOIN gateway_keys k ON k.id = d.api_key_id`
	var conds []string
	var args []any
	if !allModes {
		conds = append(conds, "d.mode = ?")
		args = append(args, mode)
	}
	if statusClause != "" {
		conds = append(conds, statusClause)
		args = append(args, statusArgs...)
	}
	if len(conds) > 0 {
		query += " WHERE " + strings.Join(conds, " AND ")
	}
	query += ` ORDER BY d.created_at DESC, d.id DESC LIMIT ? OFFSET ?`
	args = append(args, limit, offset)

	var sqlCount int64 = 1
	rows, err := s.store.Reader().QueryContext(ctx, query, args...)
	if err != nil {
		return nil, sqlCount, fmt.Errorf("查询部署列表失败: %w", err)
	}
	defer rows.Close()

	rawRecords := make([]deploymentRawRecord, 0, min(limit, 50))
	recipeIDs := make([]string, 0, min(limit, 50))
	for rows.Next() {
		rec, scanErr := scanDeploymentRaw(rows)
		if scanErr != nil {
			_ = rows.Close()
			return nil, sqlCount, scanErr
		}
		rawRecords = append(rawRecords, rec)
		recipeIDs = append(recipeIDs, rec.out.RecipeID)
	}
	rowsErr := rows.Err()
	_ = rows.Close()
	if rowsErr != nil {
		return nil, sqlCount, rowsErr
	}
	if len(rawRecords) == 0 {
		return []RecipeDeploymentOut{}, sqlCount, nil
	}

	sqlCount++
	recipeMap, err := s.getRecipesByIDs(ctx, recipeIDs)
	if err != nil {
		return nil, sqlCount, err
	}

	out := make([]RecipeDeploymentOut, 0, len(rawRecords))
	for _, raw := range rawRecords {
		var recPtr *RecipeOut
		if rec, ok := recipeMap[raw.out.RecipeID]; ok {
			recCopy := rec
			recPtr = &recCopy
		}
		out = append(out, s.assembleDeploymentOut(raw, recPtr, publicOrigin, nil))
	}
	return out, sqlCount, nil
}

// ListDeployments 按恒定 <=3 条批量 SQL 查询当前模式（或全模式）部署列表，彻底消除 1+2N 串行查询瓶颈，绝不返回明文密钥。
func (s *Service) ListDeployments(ctx context.Context, limit int, allModes bool, publicOrigin string) ([]RecipeDeploymentOut, error) {
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	var sqlCount int64
	var mode string
	if !allModes {
		mode = s.currentMode(ctx)
		sqlCount++
	}
	items, queryCount, err := s.queryDeploymentItems(ctx, mode, allModes, "", nil, limit, 0, publicOrigin)
	sqlCount += queryCount
	if err != nil {
		return nil, err
	}
	s.lastListDeploySQLCount.Store(sqlCount)
	return items, nil
}

// ListDeploymentsPage 分页查询部署列表并同步返回库内该模式（或全模式）精准全量统计，彻底根除 limit 截断导致的累计总数失真。
func (s *Service) ListDeploymentsPage(ctx context.Context, q DeploymentListQuery, publicOrigin string) (DeploymentListResponse, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 200 {
		limit = 200
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}
	if offset > 100000 {
		offset = 100000
	}
	statusClause, statusArgs, bucket, err := buildDeploymentStatusFilter(q.Status)
	if err != nil {
		return DeploymentListResponse{}, err
	}

	var sqlCount int64
	var mode string
	if !q.AllModes {
		mode = s.currentMode(ctx)
		sqlCount++
	}

	// 单条轻量聚合 SQL 一次性精准汇总全库总数与三态互斥分组计数（恒有 running + failed + stopped == total）
	statsQuery := fmt.Sprintf(`
SELECT COUNT(*),
       COALESCE(SUM(CASE WHEN status IN (%s) THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status = 'failed' THEN 1 ELSE 0 END), 0),
       COALESCE(SUM(CASE WHEN status NOT IN (%s) AND status <> 'failed' THEN 1 ELSE 0 END), 0)
FROM recipe_deployments`, core.ActiveDeploymentStatusSQLIn, core.ActiveDeploymentStatusSQLIn)
	var statsArgs []any
	if !q.AllModes {
		statsQuery += ` WHERE mode = ?`
		statsArgs = append(statsArgs, mode)
	}
	var total, runningCount, failedCount, stoppedCount int
	sqlCount++
	if scanErr := s.store.Reader().QueryRowContext(ctx, statsQuery, statsArgs...).Scan(&total, &runningCount, &failedCount, &stoppedCount); scanErr != nil {
		return DeploymentListResponse{}, fmt.Errorf("统计模型部署全量概览失败: %w", scanErr)
	}

	var filteredTotal int
	switch bucket {
	case "all":
		filteredTotal = total
	case "running":
		filteredTotal = runningCount
	case "failed":
		filteredTotal = failedCount
	case "stopped":
		filteredTotal = stoppedCount
	case "ended":
		filteredTotal = failedCount + stoppedCount
	default:
		cntQuery := `SELECT COUNT(*) FROM recipe_deployments WHERE `
		var cntConds []string
		var cntArgs []any
		if !q.AllModes {
			cntConds = append(cntConds, "mode = ?")
			cntArgs = append(cntArgs, mode)
		}
		cntConds = append(cntConds, statusClause)
		cntArgs = append(cntArgs, statusArgs...)
		cntQuery += strings.Join(cntConds, " AND ")
		sqlCount++
		if cntErr := s.store.Reader().QueryRowContext(ctx, cntQuery, cntArgs...).Scan(&filteredTotal); cntErr != nil {
			return DeploymentListResponse{}, fmt.Errorf("统计筛选后部署条数失败: %w", cntErr)
		}
	}

	items, queryCount, err := s.queryDeploymentItems(ctx, mode, q.AllModes, statusClause, statusArgs, limit, offset, publicOrigin)
	sqlCount += queryCount
	if err != nil {
		return DeploymentListResponse{}, err
	}
	s.lastListDeploySQLCount.Store(sqlCount)

	return DeploymentListResponse{
		Items:         items,
		Total:         total,
		RunningCount:  runningCount,
		FailedCount:   failedCount,
		StoppedCount:  stoppedCount,
		FilteredTotal: filteredTotal,
		Limit:         limit,
		Offset:        offset,
	}, nil
}

// PruneDeployments 按正向白名单清理超期已停用或失败的历史部署，铁血保护全部活跃状态。
func (s *Service) PruneDeployments(ctx context.Context, olderThanDays int, actor string) (DeploymentsPruneResponse, error) {
	if olderThanDays < 1 || olderThanDays > 3650 {
		return DeploymentsPruneResponse{}, fmt.Errorf("%w: older_than_days 必须在 1~3650 之间", ErrBadRequest)
	}
	mode := s.currentMode(ctx)
	cutoff := time.Now().UTC().Add(-time.Duration(olderThanDays) * 24 * time.Hour).Format("2006-01-02T15:04:05Z")

	var protectedActive, remaining int
	var deleted int64
	err := db.RunWithRetry(ctx, 5, func() error {
		activeSQL := fmt.Sprintf(`
SELECT COUNT(*) FROM recipe_deployments
WHERE mode = ? AND status IN (%s)`, core.ActiveDeploymentStatusSQLIn)
		_ = s.store.SQL.QueryRowContext(ctx, activeSQL, mode).Scan(&protectedActive)

		res, execErr := s.store.SQL.ExecContext(ctx, `
DELETE FROM recipe_deployments
WHERE mode = ? AND status IN ('stopped', 'failed') AND created_at < ?`, mode, cutoff)
		if execErr != nil {
			return execErr
		}
		deleted, _ = res.RowsAffected()
		_ = s.store.SQL.QueryRowContext(ctx, `SELECT COUNT(*) FROM recipe_deployments WHERE mode = ?`, mode).Scan(&remaining)
		return nil
	})
	if err != nil {
		return DeploymentsPruneResponse{}, fmt.Errorf("清理历史部署记录失败: %w", err)
	}
	s.writeAudit(ctx, actor, "deployment.prune", mode, "ok", fmt.Sprintf("清理 %d 条超期停用/失败部署，保护 %d 条活跃部署", deleted, protectedActive))
	return DeploymentsPruneResponse{
		OK:                   true,
		Mode:                 mode,
		OlderThanDays:        olderThanDays,
		DeletedCount:         int(deleted),
		ProtectedActiveCount: protectedActive,
		RemainingCount:       remaining,
		Message:              fmt.Sprintf("已清理 %d 条早于 %d 天的历史停用记录（已保护 %d 条活跃部署）", deleted, olderThanDays, protectedActive),
	}, nil
}

func (s *Service) getDeploymentOut(ctx context.Context, depID, publicOrigin string, oneTimeRawKey *string) (RecipeDeploymentOut, error) {
	row := s.store.Reader().QueryRowContext(ctx, `
SELECT d.id, d.recipe_id, d.recipe_name, d.node_id, d.node_name, d.status,
       d.params_json, d.access_url, d.logs_json, d.model_name,
       d.gateway_base_url, d.gateway_endpoint_url, d.gateway_protocol,
       d.api_key_id, d.api_key_prefix, d.runtime_tuning_json, d.mode, d.created_at,
       COALESCE(d.ready_at, ''), COALESCE(k.key_encrypted, ''), COALESCE(k.key_hash, '')
FROM recipe_deployments d
LEFT JOIN gateway_keys k ON k.id = d.api_key_id
WHERE d.id = ?`, strings.TrimSpace(depID))
	raw, err := scanDeploymentRaw(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return RecipeDeploymentOut{}, ErrNotFound
		}
		return RecipeDeploymentOut{}, fmt.Errorf("查询部署详情失败: %w", err)
	}
	var recPtr *RecipeOut
	if rec, recErr := s.GetRecipe(ctx, raw.out.RecipeID); recErr == nil {
		recPtr = &rec
	}
	return s.assembleDeploymentOut(raw, recPtr, publicOrigin, oneTimeRawKey), nil
}

func (s *Service) assembleDeploymentOut(raw deploymentRawRecord, rec *RecipeOut, publicOrigin string, oneTimeRawKey *string) RecipeDeploymentOut {
	out := raw.out
	out.ElapsedSeconds = computeDeploymentElapsedSeconds(out.CreatedAt, out.ReadyAt, out.Status, s.nowUTC())
	out.Params = map[string]any{}
	_ = json.Unmarshal([]byte(raw.paramsRaw), &out.Params)
	if raw.accessURL.Valid && raw.accessURL.String != "" {
		v := raw.accessURL.String
		out.AccessURL = &v
	}
	out.Logs = []string{}
	_ = json.Unmarshal([]byte(raw.logsRaw), &out.Logs)

	protocol := raw.protocol
	if protocol == "" {
		protocol = string(catalog.ProtocolChat)
	}
	if rec != nil {
		out.EngineType = ResolveAdapter(*rec).EngineKind()
		// 历史内置音频合成部署兼容：旧版 openai-audio 自动识别为 audio-speech，但不影响内置语音转写 ASR。
		if rec.Builtin && rec.Category == string(catalog.CategoryAudio) && protocol == string(catalog.ProtocolAudio) {
			if declaredGatewayProtocol(rec.WorkflowJSON) == catalog.ProtocolAudioTranscriptions {
				protocol = string(catalog.ProtocolAudioTranscriptions)
			} else {
				protocol = string(catalog.ProtocolAudioSpeech)
			}
		}
		out.TuningProtocol = protocol
		deriveTuningParamMeta(&out, *rec)
	} else {
		out.TuningProtocol = protocol
	}
	out.RuntimeTuning = parseRuntimeTuning(raw.tuningRaw, out.TuningProtocol)
	out.SupportsTuning = catalog.SupportsTuningProtocol(catalog.Protocol(out.TuningProtocol))

	// 动态刷新公网接入地址与开箱即用客户端代码模板
	baseURL, endpointURL := raw.baseURL, raw.endpointURL
	if strings.TrimSpace(publicOrigin) != "" {
		baseURL, endpointURL = s.buildGatewayURLs(publicOrigin, protocol)
	}
	// 优先使用本次刚签发/重签的明文，否则自动解密库内静态密文（历史空密文老密钥安全回退仅展示前缀）
	effectiveKeyPtr := oneTimeRawKey
	if effectiveKeyPtr == nil || strings.TrimSpace(*effectiveKeyPtr) == "" {
		if dec := s.decryptGatewayKey(raw.apiKeyEnc, raw.apiKeyHash); dec != "" {
			effectiveKeyPtr = &dec
		} else {
			effectiveKeyPtr = nil
		}
	}
	keyShow := raw.apiKeyPref
	if effectiveKeyPtr != nil && *effectiveKeyPtr != "" {
		keyShow = *effectiveKeyPtr
	} else if keyShow == "" {
		keyShow = "sk-nexus-YOUR_API_KEY"
	}
	curlEx, pyEx, presets := buildGatewayExamples(baseURL, endpointURL, protocol, out.ModelName, keyShow)
	var keyIDPtr *string
	if raw.apiKeyID.Valid && raw.apiKeyID.String != "" {
		v := raw.apiKeyID.String
		keyIDPtr = &v
	}
	keyNotice := "历史早期密钥未存静态密文，当前仅展示前缀；如需明文展示与一键复制可随时重签新密钥。"
	if effectiveKeyPtr != nil {
		keyNotice = "专属接口密钥已采用 AES-256-GCM 静态加密落盘，管理后台可直接复制使用。"
	}
	out.GatewayAccess = &GatewayAccessInfo{
		BaseURL:       baseURL,
		EndpointURL:   endpointURL,
		Protocol:      protocol,
		ModelName:     out.ModelName,
		APIKey:        effectiveKeyPtr,
		APIKeyPrefix:  raw.apiKeyPref,
		APIKeyID:      keyIDPtr,
		CurlExample:   curlEx,
		PythonExample: pyEx,
		ClientPresets: presets,
		KeyNotice:     keyNotice,
	}
	return out
}

func deriveTuningParamMeta(out *RecipeDeploymentOut, rec RecipeOut) {
	out.AvailableQuantOptions = []string{}
	out.QuantParamKey = nil
	out.ContextParamKey = nil
	if out.TuningProtocol != string(catalog.ProtocolChat) {
		return
	}

	paramByKey := make(map[string]map[string]any, len(rec.ExtractedParams))
	for _, p := range rec.ExtractedParams {
		if k := strings.TrimSpace(toString(p["key"])); k != "" {
			paramByKey[k] = p
		}
	}
	for _, qk := range []string{"quantization", "quant_tag"} {
		if p, ok := paramByKey[qk]; ok {
			keyCopy := qk
			out.QuantParamKey = &keyCopy
			switch opts := p["options"].(type) {
			case []any:
				for _, raw := range opts {
					if s := strings.TrimSpace(toString(raw)); s != "" {
						out.AvailableQuantOptions = append(out.AvailableQuantOptions, s)
					}
				}
			case []string:
				for _, raw := range opts {
					if s := strings.TrimSpace(raw); s != "" {
						out.AvailableQuantOptions = append(out.AvailableQuantOptions, s)
					}
				}
			}
			break
		}
	}
	for _, ck := range []string{"max_model_len", "ctx_size"} {
		if _, ok := paramByKey[ck]; ok {
			keyCopy := ck
			out.ContextParamKey = &keyCopy
			break
		}
	}

	switch out.EngineType {
	case string(catalog.EngineVLLM):
		if out.ContextParamKey == nil {
			ck := "max_model_len"
			out.ContextParamKey = &ck
		}
		if len(out.AvailableQuantOptions) == 0 {
			repoOrModel := strings.TrimSpace(rec.ModelRepo)
			if repoOrModel == "" {
				repoOrModel = out.ModelName
			}
			// 原生预量化仓库（如 -FP8 / -AWQ / -GPTQ / -NVFP4）禁止硬塞非法的动态量化档位
			if !isPrequantizedRepo(repoOrModel, rec.DefaultQuant) {
				if out.QuantParamKey == nil {
					qk := "quantization"
					out.QuantParamKey = &qk
				}
				out.AvailableQuantOptions = []string{"bf16", "fp8", "bitsandbytes"}
			}
		}
	case string(catalog.EngineLlamaServer):
		if out.ContextParamKey == nil {
			ck := "ctx_size"
			out.ContextParamKey = &ck
		}
		if out.QuantParamKey == nil {
			qk := "quant_tag"
			out.QuantParamKey = &qk
		}
		if len(out.AvailableQuantOptions) == 0 {
			out.AvailableQuantOptions = []string{"Q4_K_M", "Q4_K_S", "IQ4_XS", "Q5_K_M", "Q6_K", "Q8_0"}
		}
	}
}

func (s *Service) currentMode(ctx context.Context) string {
	return string(core.ResolveRuntimeMode(ctx, s.store.Reader(), s.settings.Mode))
}

func (s *Service) buildGatewayURLs(publicOrigin, protocol string) (baseURL, endpointURL string) {
	origin := strings.TrimRight(strings.TrimSpace(publicOrigin), "/")
	if origin == "" {
		origin = strings.TrimRight(strings.TrimSpace(s.settings.PublicBaseURL), "/")
	}
	if origin == "" {
		port := s.settings.Port
		if port <= 0 {
			port = 8765
		}
		origin = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	baseURL = origin + "/v1"
	endpointURL = origin + endpointPathForProtocol(protocol)
	return baseURL, endpointURL
}

func mergeRecipeParams(rec RecipeOut, overrides map[string]any) map[string]any {
	merged := map[string]any{}
	for _, p := range rec.ExtractedParams {
		if k := strings.TrimSpace(toString(p["key"])); k != "" {
			merged[k] = p["default"]
		}
	}
	for k, v := range overrides {
		if strings.TrimSpace(k) != "" && v != nil {
			merged[k] = v
		}
	}
	return merged
}

func defaultPortForProtocol(protocol string) int {
	switch protocol {
	case string(catalog.ProtocolImage):
		return 8188
	case string(catalog.ProtocolVideo):
		return 8200
	case string(catalog.ProtocolAudio), string(catalog.ProtocolAudioSpeech), string(catalog.ProtocolAudioTranscriptions):
		return 8090
	default:
		return 8000
	}
}

func parseRuntimeTuning(raw, protocol string) RuntimeTuningConfig {
	isChat := strings.EqualFold(strings.TrimSpace(protocol), string(catalog.ProtocolChat))
	var cfg RuntimeTuningConfig
	if isChat {
		cfg.ThinkingMode = "auto"
	}
	if strings.TrimSpace(raw) != "" {
		_ = json.Unmarshal([]byte(raw), &cfg)
	}
	if isChat {
		if cfg.ThinkingMode == "" {
			cfg.ThinkingMode = "auto"
		}
	} else {
		// 非对话模态不携带 thinking_mode，确保图像/视频/音频部署读回洁净无污染
		cfg.ThinkingMode = ""
	}
	return cfg
}

func trimSnippet(s string, maxLen int) string {
	clean := strings.TrimSpace(strings.ReplaceAll(s, "\r", " "))
	if len(clean) <= maxLen {
		return clean
	}
	return clean[:maxLen] + "..."
}
