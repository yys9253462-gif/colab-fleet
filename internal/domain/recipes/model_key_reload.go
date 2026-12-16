package recipes

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/yys9253462-gif/colab-nexus-v2/internal/core"
	"github.com/yys9253462-gif/colab-nexus-v2/internal/domain/deployments"
)

type reloadKeyPlan struct {
	key              modelCredential
	fixed            bool
	fallbackReason   string
	issueIndependent bool
	updateAllowed    bool
}

// 其他卡可以在下发中原地重签固定密钥。比较包含凭据摘要的版本才能识别主键不变的轮换。
func sameDeploymentKey(before, after RecipeDeploymentOut) bool {
	a, b := before.GatewayAccess, after.GatewayAccess
	if a == nil || b == nil {
		return a == b
	}
	if a.KeyVersion != "" || b.KeyVersion != "" {
		return a.KeyVersion == b.KeyVersion
	}
	// 旧记录可能只有密钥编号和前缀。
	return derefString(a.APIKeyID) == derefString(b.APIKeyID) && a.APIKeyPrefix == b.APIKeyPrefix
}

// 仅当预检通过的固定密钥在远端重载期间失效，才为这张卡签独立密钥。
// 修改的是新密钥的策略副本，原记录及其他卡保持不变。权限、密文和有效期格式仍须验证。
func (s *Service) planFixedReloadKey(k modelCredential, model, protocol, fallbackID string) (reloadKeyPlan, error) {
	plan := reloadKeyPlan{key: k, fixed: true}
	if k.id == fallbackID {
		if k.enabled == 0 {
			plan.key.enabled = 1
			plan.fallbackReason = "停用"
		}
		if at, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(k.expires)); err == nil && !at.After(s.nowUTC()) {
			plan.key.expires = ""
			plan.fallbackReason = "过期"
		}
		plan.issueIndependent = plan.fallbackReason != ""
	}
	return plan, s.validateModelKey(plan.key, model, protocol)
}

// 远端操作前预检，写库时按最新引用重算。不能用旧页面的固定状态判断原密钥能否迁移。
func (s *Service) planReloadKey(ctx context.Context, q keyReader, dep RecipeDeploymentOut, oldID, model, fallbackID string) (reloadKeyPlan, error) {
	var plan reloadKeyPlan
	if model != dep.ModelName {
		if err := validateFixedModelName(model); err != nil {
			return plan, err
		}
		target, err := s.readModelKey(ctx, q, dep.Mode, model, "")
		if err != nil {
			return plan, err
		}
		if target.id != "" {
			return s.planFixedReloadKey(target, model, dep.TuningProtocol, fallbackID)
		}
	}
	previous, err := s.readModelKey(ctx, q, dep.Mode, dep.ModelName, "")
	if err != nil {
		return plan, err
	}
	if previous.id != "" && previous.id == oldID {
		plan, err = s.planFixedReloadKey(previous, dep.ModelName, dep.TuningProtocol, fallbackID)
		plan.issueIndependent = plan.issueIndependent || model != dep.ModelName
		return plan, err
	}
	// 其他卡仍可能使用旧固定密钥，本卡回退后再次重载要沿用它自己的独立密钥。
	if oldID != "" {
		previous, err = s.readModelKey(ctx, q, dep.Mode, dep.ModelName, oldID)
		if err != nil {
			return plan, err
		}
	}
	if previous.id != oldID || (previous.mode != "" && previous.mode != dep.Mode) {
		return plan, fmt.Errorf("%w: 原部署的密钥已删除或绑定已变化，请核对后重试", ErrConflict)
	}
	plan.key = previous
	if oldID == "" {
		plan.key.prefix = dep.GatewayAccess.APIKeyPrefix
		return plan, nil
	}
	if previous.mode != "" {
		// 取消固定后，原密钥可能仍在其他客户端使用。不能让它随重配获得新模型的权限。
		plan.issueIndependent = model != dep.ModelName
		return plan, s.validateModelKey(previous, dep.ModelName, dep.TuningProtocol)
	}
	if strings.EqualFold(model, strings.TrimSpace(dep.ModelName)) {
		return plan, nil
	}
	// 独占的普通密钥沿用原有单模型同步规则；保留手工授权的空白名单及多模型白名单。
	var allowed []string
	if json.Unmarshal([]byte(previous.allowed), &allowed) != nil || len(allowed) != 1 || !strings.EqualFold(strings.TrimSpace(allowed[0]), strings.TrimSpace(dep.ModelName)) {
		return plan, nil
	}
	var shared bool
	if err := q.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM recipe_deployments WHERE api_key_id=? AND id<>? AND status IN (`+core.ActiveDeploymentStatusSQLIn+`))`, oldID, dep.ID).Scan(&shared); err != nil {
		return plan, err
	}
	plan.issueIndependent, plan.updateAllowed = shared, !shared
	return plan, nil
}

func (plan reloadKeyPlan) apply(ctx context.Context, tx *sql.Tx, oldDepID, newDepID, oldID, model, now string, candidate modelCredential) (modelCredential, error) {
	k := plan.key
	if plan.issueIndependent || plan.updateAllowed {
		models, _ := json.Marshal([]string{model})
		if plan.issueIndependent {
			if candidate.encrypted == "" {
				return modelCredential{}, fmt.Errorf("%w: 无法加密保存新模型密钥", ErrConflict)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO gateway_keys(id,name,key_hash,key_prefix,key_encrypted,scopes_json,allowed_models_json,expires_at,rate_limit_rpm,enabled,created_at,fixed_mode)
                SELECT ?,?,?,?,?,scopes_json,?,NULLIF(?,''),rate_limit_rpm,?,?,fixed_mode FROM gateway_keys WHERE id=?`,
				candidate.id, "模型专属 · "+newDepID, candidate.hash, candidate.prefix, candidate.encrypted, string(models), k.expires, k.enabled, now, k.id); err != nil {
				return modelCredential{}, err
			}
			k = candidate
		} else if _, err := tx.ExecContext(ctx, `UPDATE gateway_keys SET allowed_models_json=? WHERE id=? AND fixed_mode='' AND fixed_model=''`, string(models), k.id); err != nil {
			return modelCredential{}, err
		}
	}
	if k.id != oldID {
		if err := deployments.DisableEndedKeysInTx(ctx, tx, oldDepID); err != nil {
			return modelCredential{}, err
		}
	}
	return k, nil
}
