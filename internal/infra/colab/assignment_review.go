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

// PublicOperationPending 单次查询创建操作，不能将仍在排队的请求当作已拒绝。
func (c *Client) PublicOperationPending(ctx context.Context, token, name string) (bool, error) {
	if !c.publicV1Beta || !validPublicOperation(name) {
		return false, ErrInvalidAllocationReply
	}
	var op publicOperation
	if err := c.publicRequest(ctx, http.MethodGet, "/v1/"+name, nil, token, nil, &op); err != nil {
		return false, err
	}
	if op.Name != name {
		return false, ErrInvalidAllocationReply
	}
	return !op.Done, nil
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
