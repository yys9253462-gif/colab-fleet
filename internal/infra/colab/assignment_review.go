package colab

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

func validPublicOperation(name string) bool {
	parts := strings.Split(name, "/")
	if len(parts) < 2 || parts[0] != "operations" {
		return false
	}
	for _, part := range parts {
		if !publicResourceSegment.MatchString(part) {
			return false
		}
	}
	return true
}

// PublicOperationStatus 描述公开接口后台创建操作的三态结果。
type PublicOperationStatus int

const (
	// PublicOperationStatusPending 表示后台创建操作仍在排队，尚未落定。
	PublicOperationStatusPending PublicOperationStatus = iota
	// PublicOperationStatusFailed 表示后台创建操作已结束且谷歌返回明确错误，确认未建出实例。
	PublicOperationStatusFailed
	// PublicOperationStatusSucceeded 表示后台创建操作已成功结束，云端可能已建出付费实例。
	PublicOperationStatusSucceeded
)

// PublicOperationState 单次查询创建操作的三态结果，明确区分排队中、明确失败与已成功三种状态。
func (c *Client) PublicOperationState(ctx context.Context, token, name string) (PublicOperationStatus, error) {
	if !c.publicV1Beta || !validPublicOperation(name) {
		return PublicOperationStatusPending, ErrInvalidAllocationReply
	}
	var op publicOperation
	if err := c.publicRequest(ctx, http.MethodGet, "/v1/"+name, nil, token, nil, &op); err != nil {
		return PublicOperationStatusPending, err
	}
	if op.Name != name {
		return PublicOperationStatusPending, ErrInvalidAllocationReply
	}
	if !op.Done {
		return PublicOperationStatusPending, nil
	}
	if op.Error == nil {
		return PublicOperationStatusSucceeded, nil
	}
	if !op.hasValidError() {
		return PublicOperationStatusPending, ErrInvalidAllocationReply
	}
	return PublicOperationStatusFailed, nil
}

// PublicOperationPending 单次查询创建操作是否仍不能放行闭合线索：
// 仅在后台操作明确完成且带有效错误（确认未建卡）时返回 false；
// 仍在排队或操作已成功（即使先前 GetAssignment 撞上 404 最终一致性窗口）均返回 true，禁止静默闭合线索。
func (c *Client) PublicOperationPending(ctx context.Context, token, name string) (bool, error) {
	state, err := c.PublicOperationState(ctx, token, name)
	if err != nil {
		return false, err
	}
	return state != PublicOperationStatusFailed, nil
}

// LookupNotebookAssignment 仅做旧接口第一步，只接受对应笔记本已分配的实例。禁止在核对中发起 POST。
func (c *Client) LookupNotebookAssignment(ctx context.Context, token, hash, accel string) (*ListedAssignment, error) {
	if c.publicV1Beta || ValidateNotebookHash(hash) != nil || strings.TrimSpace(accel) == "" {
		return nil, ErrInvalidAllocationReply
	}
	// 与 client.go 中 Assign 规则保持一致：按加速器类型推导 variant，NONE 时不传 accelerator 参数。
	targetAccel := ToAccelerator(accel)
	variant := "GPU"
	if targetAccel == "NONE" {
		variant = "DEFAULT"
	}
	query := url.Values{
		"nbh":     {hash},
		"variant": {variant},
	}
	if targetAccel != "" && targetAccel != "NONE" {
		query.Set("accelerator", targetAccel)
	}
	raw, err := c.doTunnelRequest(ctx, http.MethodGet, "/tun/m/assign", query, nil, token)
	if err != nil {
		return nil, err
	}
	var reply struct {
		Hash        string           `json:"nbh"`
		Endpoint    string           `json:"endpoint"`
		Accelerator string           `json:"accelerator"`
		Acc         string           `json:"acc"`
		Proxy       RuntimeProxyInfo `json:"runtimeProxyInfo"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return nil, fmt.Errorf("%w：无法读取笔记本回执", ErrInvalidAllocationReply)
	}
	if reply.Hash != "" && reply.Hash != hash {
		return nil, ErrInvalidAllocationReply
	}
	if strings.TrimSpace(reply.Endpoint) == "" {
		return nil, nil
	}
	resolvedAccel := strings.TrimSpace(reply.Accelerator)
	if resolvedAccel == "" {
		resolvedAccel = strings.TrimSpace(reply.Acc)
	}
	return &ListedAssignment{
		Endpoint:         strings.TrimSpace(reply.Endpoint),
		Accelerator:      resolvedAccel,
		RuntimeProxyInfo: reply.Proxy,
	}, nil
}
