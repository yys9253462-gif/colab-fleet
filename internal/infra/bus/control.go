// 本文件定义跨副本集群控制广播频道（cluster:control）及四类轻量控制信号编解码辅助。
package bus

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// TopicClusterControl 是多实例协同使用的轻量控制广播频道（仅传递无敏感数据的失效/取消指令）。
const TopicClusterControl = "cluster:control"

const (
	// ControlInvalidateRecipeCatalog 通知其他副本重新核对配方目录。
	ControlInvalidateRecipeCatalog = "recipe_catalog_invalidate"
	// ControlInvalidateGatewayConfig 通知所有副本立即失效推理网关配置与延迟缓存。
	ControlInvalidateGatewayConfig = "gateway_config_invalidate"
	// ControlResetGatewayCircuit 通知所有副本复位指定节点（或空串表示全池）的网关熔断状态。
	ControlResetGatewayCircuit = "gateway_circuit_reset"
	// ControlInvalidateNodeTunnel 通知所有副本销毁并清理指定节点的缓存远端隧道。
	ControlInvalidateNodeTunnel = "node_tunnel_invalidate"
	ControlInvalidateAccount    = "account_invalidate"
	ControlInvalidatePreflight  = "preflight_invalidate"
	// ControlCancelRacerTask 通知正在执行目标抢卡任务的副本毫秒级中断本地上下文。
	ControlCancelRacerTask = "racer_task_cancel"
	// ControlClusterReconnected 表示跨副本控制总线经历断线重连，期间可能存在漏控窗口，供订阅方触发全量缓存失效与状态复核。
	ControlClusterReconnected = "cluster_reconnected"
)

// ClusterControlMessage 描述集群内跨进程传递的一条轻量控制广播消息。
type ClusterControlMessage struct {
	OriginID string `json:"origin_id"`
	Action   string `json:"action"`
	Target   string `json:"target,omitempty"`
	SentAt   string `json:"sent_at"`
}

func marshalClusterControl(originID, action, target string) ([]byte, error) {
	return json.Marshal(ClusterControlMessage{
		OriginID: strings.TrimSpace(originID),
		Action:   strings.TrimSpace(action),
		Target:   strings.TrimSpace(target),
		SentAt:   time.Now().UTC().Format(time.RFC3339),
	})
}

// PublishClusterControl 向 cluster:control 频道发布一条集群控制广播（总线为空时静默降级无副作用）。
func PublishClusterControl(ctx context.Context, eb EventBus, originID, action, target string) error {
	if eb == nil {
		return nil
	}
	cleanAction := strings.TrimSpace(action)
	if cleanAction == "" {
		return errors.New("集群控制广播动作不能为空")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	raw, err := marshalClusterControl(originID, cleanAction, target)
	if err != nil {
		return err
	}
	return eb.Publish(ctx, TopicClusterControl, raw)
}

// ParseClusterControl 反序列化 cluster:control 频道载荷并校验动作非空。
func ParseClusterControl(payload []byte) (ClusterControlMessage, error) {
	var msg ClusterControlMessage
	if err := json.Unmarshal(payload, &msg); err != nil {
		return ClusterControlMessage{}, err
	}
	msg.OriginID = strings.TrimSpace(msg.OriginID)
	msg.Action = strings.TrimSpace(msg.Action)
	msg.Target = strings.TrimSpace(msg.Target)
	if msg.Action == "" {
		return ClusterControlMessage{}, errors.New("集群控制广播缺少 action 字段")
	}
	return msg, nil
}
